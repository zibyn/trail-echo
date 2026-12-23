package com.starsdom.trail.map

import androidx.annotation.DrawableRes
import androidx.annotation.StringRes
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.snapshotFlow
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.geometry.Size
import androidx.compose.ui.graphics.Brush
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.drawscope.DrawScope
import androidx.compose.ui.graphics.painter.Painter
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.unit.dp
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.compose.LocalLifecycleOwner
import androidx.lifecycle.compose.currentStateAsState
import com.starsdom.trail.R
import com.starsdom.trail.team.bearing
import com.starsdom.trail.track.compass
import com.starsdom.trail.ui.Floating
import com.starsdom.trail.ui.Icon
import kotlin.math.roundToInt
import kotlin.time.Duration.Companion.seconds
import kotlinx.coroutines.flow.conflate
import kotlinx.coroutines.flow.emptyFlow
import kotlinx.coroutines.flow.filterNotNull
import kotlinx.coroutines.flow.first
import org.maplibre.compose.camera.CameraMoveReason
import org.maplibre.compose.camera.CubicBezier
import org.maplibre.compose.location.HeadingMeasurement
import org.maplibre.compose.location.HeadingProvider
import org.maplibre.compose.location.HeadingRequest
import org.maplibre.compose.location.LocationState
import org.maplibre.compose.location.rememberDefaultHeadingProvider
import org.maplibre.compose.location.rememberLocationState
import org.maplibre.compose.map.MapState
import org.maplibre.spatialk.units.Bearing
import org.maplibre.spatialk.units.extensions.inDegrees

/** 定位按钮 (§3.5): 未跟随 → 跟随 → 朝向 → 跟随; TalkBack C1-06. */
enum class Follow(@DrawableRes val icon: Int, @StringRes val label: Int) {
  Off(R.drawable.location_searching_wght500_24px, R.string.follow_off),
  On(R.drawable.my_location_wght600fill1_24px, R.string.follow_on),
  Heading(R.drawable.navigation_wght600fill1_24px, R.string.follow_heading);

  val next get() = if (this == On) Heading else On
}

/**
 * Where I am and which way the phone points, for the 我的位置 beam and 朝向: the compass runs while the app is on
 * screen, once a second to match the 1 s camera steps.
 */
@Composable
fun rememberMyLocation(): LocationState {
  val compass = rememberDefaultHeadingProvider()
  val shown = LocalLifecycleOwner.current.lifecycle.currentStateAsState().value.isAtLeast(Lifecycle.State.STARTED)
  return rememberLocationState(headingProvider = if (shown) compass else NoHeading, headingRequest = HeadingRequest(1.seconds))
}

/** 我的位置 (§3.5): a [ring] ([Semantic.stroke]) round [color]. */
class MeDotPainter(private val color: Color, private val ring: Color) : Painter() {
  override val intrinsicSize = Size.Unspecified
  override fun DrawScope.onDraw() {
    drawCircle(ring)
    drawCircle(color, size.minDimension / 2 - 3.dp.toPx())
  }
}

/** The beam the phone points along: a 70° wedge from the centre, fading out; MapLibre turns it to the heading. */
class MeBeamPainter(private val color: Color) : Painter() {
  override val intrinsicSize = Size.Unspecified
  override fun DrawScope.onDraw() {
    val r = size.minDimension / 2
    drawArc(
      Brush.radialGradient(listOf(color.copy(alpha = 0.45f), color.copy(alpha = 0f)), center, r),
      startAngle = -90f - 35f, sweepAngle = 70f, useCenter = true,
    )
  }
}

/** Nothing: the beam while there's no heading (it would point north). */
object NoPainter : Painter() {
  override val intrinsicSize = Size.Unspecified
  override fun DrawScope.onDraw() = Unit
}

private object NoHeading : HeadingProvider {
  override fun updates(request: HeadingRequest) = emptyFlow<HeadingMeasurement>()
}

/**
 * Keeps the camera on me while [follow] (§3.5, §5): 300 ms onto me, then each fix 1 s linear; 跟随 is north-up,
 * 朝向 turns with the phone. [level] (the compass) takes the tilt out on the way in. A drag hands the map back.
 */
@Composable
fun FollowCamera(map: MapState, me: LocationState, follow: Follow, level: Boolean, onLevelled: () -> Unit, onDragged: () -> Unit) {
  val context = LocalContext.current
  LaunchedEffect(follow, level) {
    if (follow == Follow.Off) return@LaunchedEffect
    var first = true
    // Whole degrees, so compass jitter doesn't move the map. Moves chain: each runs out, then goes to the latest.
    snapshotFlow { me.lastLocation?.position?.let { it to if (follow == Follow.Heading) me.lastHeading?.let { h -> (h.bearing - Bearing.North).inDegrees.roundToInt().toDouble() } else 0.0 } }
      .filterNotNull()
      .conflate()
      .collect { (at, bearing) ->
        val c = map.cameraPosition
        val to = c.copy(target = at, bearing = bearing ?: c.bearing, tilt = if (level) 0.0 else c.tilt)
        if (first) map.moveCamera(context, to, Motion.CAMERA) else map.moveCamera(context, to, Motion.FOLLOW, CubicBezier.Linear)
        first = false
        if (level) onLevelled()
      }
  }
  LaunchedEffect(follow) {
    // Also while not following (no live fix): a drag drops the saved choice, not just the visible mode.
    snapshotFlow { map.isCameraMoving && map.cameraMoveReason == CameraMoveReason.GESTURE }.first { it }
    onDragged()
  }
}

/**
 * [fix] as the live position at [nowMs], or null: system location must be on, the fix measured at or after
 * [reenabledAtMs] (when the switch was last turned back on; null: never off) and younger than 30 s.
 * All times are milliseconds on the same clock.
 */
fun <T> liveFix(fix: T?, locationOn: Boolean, reenabledAtMs: Long?, measuredAtMs: Long?, nowMs: Long): T? =
  fix?.takeIf {
    locationOn && measuredAtMs != null && (reenabledAtMs == null || measuredAtMs >= reenabledAtMs) &&
      nowMs - measuredAtMs < 30_000L
  }

/** The last fix if it is live at [nowMs] ([liveFix]): 标注 would store the wrong place, 状态条 says 正在定位. */
fun LocationState.freshFix(locationOn: Boolean, reenabledAtMs: Long?, nowMs: Long) =
  liveFix(lastLocation, locationOn, reenabledAtMs, lastLocation?.measuredAt?.toEpochMilliseconds(), nowMs)

@Composable
fun LocateButton(follow: Follow, onClick: () -> Unit, modifier: Modifier = Modifier) = MapIconButton(follow.icon, stringResource(follow.label), onClick, modifier)

/** Shows while the map isn't north-up or is tilted (§3.5). */
@Composable
fun Compass(onClick: () -> Unit, modifier: Modifier = Modifier) = MapIconButton(R.drawable.explore_wght500_24px, stringResource(R.string.compass), onClick, modifier)

/** A round map button, a [Floating]; 56 dp on the map (§4.1). */
@Composable
internal fun MapIconButton(@DrawableRes icon: Int, description: String, onClick: () -> Unit, modifier: Modifier = Modifier) =
  MapIconButton(onClick, modifier) { Icon(icon, description) }

@Composable
internal fun MapIconButton(onClick: () -> Unit, modifier: Modifier = Modifier, content: @Composable () -> Unit) =
  Floating(modifier.size(56.dp), CircleShape) {
    Box(Modifier.fillMaxSize().clickable(onClick = onClick), contentAlignment = Alignment.Center) { content() }
  }
