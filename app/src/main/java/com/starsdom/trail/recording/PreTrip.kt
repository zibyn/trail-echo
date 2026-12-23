package com.starsdom.trail.recording

import androidx.annotation.DrawableRes
import androidx.annotation.StringRes
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.unit.dp
import com.starsdom.trail.R
import com.starsdom.trail.offline.alongTrack
import com.starsdom.trail.track.ActionSheet
import com.starsdom.trail.track.TrackPoint
import com.starsdom.trail.track.alongTrack
import com.starsdom.trail.ui.Icon
import com.starsdom.trail.ui.Space
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.double
import kotlinx.serialization.json.jsonArray
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive

// 出发前检查 (ux-v3 §8.3 第 1–5 条): what the phone itself says, read back each time; the brands' own autostart
// settings can't be read, so they aren't one.

/**
 * The five, in the drawer's order (C6-15), each with its [label], [icon], the button that fixes it (C6-16) and, for
 * the three that don't stop a recording, its reminder (C3-04…07). Without the first two nothing can be recorded.
 */
enum class Check(@StringRes val label: Int, @DrawableRes val icon: Int, @StringRes val action: Int, @StringRes val remind: Int = 0) {
  Precise(R.string.check_precise, R.drawable.location_on_wght500_24px, R.string.action_open_settings),
  LocationOn(R.string.check_location_on, R.drawable.location_off_wght500_24px, R.string.action_open_location),
  Notifications(R.string.check_notifications, R.drawable.notifications_wght500_24px, R.string.action_open_settings, R.string.remind_notifications),
  Battery(R.string.check_battery, R.drawable.battery_alert_wght500_24px, R.string.action_turn_off, R.string.remind_battery),
  Offline(R.string.check_offline, R.drawable.map_wght500_24px, R.string.action_download, R.string.remind_offline),
}

/** What the offline map check looked at: the 参考轨迹, or without one where I am. */
enum class OfflineTarget { Track, Nearby }

/**
 * Whether the offline map is there (01): [Covered] by a completed local package; [Uncovered] (with an executable
 * [Uncovered.download] only online); [Unknown] when there's no target to check yet.
 */
sealed interface OfflineStatus {
  data object Covered : OfflineStatus
  data class Uncovered(val target: OfflineTarget, val download: Boolean) : OfflineStatus
  data object Unknown : OfflineStatus
}

/**
 * The phone as it is: location permission [precise] (approximate isn't enough), the system location switch, whether
 * notifications show, battery optimisation off for us, and how the 离线地图 covers the 参考轨迹 (or, without one,
 * where I am).
 */
data class PhoneState(val precise: Boolean, val locationOn: Boolean, val notifications: Boolean, val batteryUnrestricted: Boolean, val offline: OfflineStatus)

/** The 出发前检查's result, shared by 设置, 轨迹详情, the 小抽屉 and the reminders: what isn't right and the offline detail. */
data class PreTripResult(val failing: Set<Check>, val offline: OfflineStatus)

fun failing(s: PhoneState): Set<Check> = buildSet {
  if (!s.precise) add(Check.Precise)
  if (!s.locationOn) add(Check.LocationOn)
  if (!s.notifications) add(Check.Notifications)
  if (!s.batteryUnrestricted) add(Check.Battery)
  if (s.offline !is OfflineStatus.Covered) add(Check.Offline)
}

fun preTrip(s: PhoneState): PreTripResult = PreTripResult(failing(s), s.offline)

/**
 * Whether the 参考轨迹, or without one where I am, is covered by the completed offline [packages] (their request
 * bodies). [reference] is the track's segments, null while it loads; [here] is where I am, null without a fix.
 * [online] only says whether an uncovered target can be downloaded now.
 */
fun offlineStatus(
  online: Boolean,
  hasReference: Boolean,
  reference: List<List<TrackPoint>>?,
  here: TrackPoint?,
  packages: List<String>,
): OfflineStatus {
  if (hasReference) {
    val points = reference?.flatten() ?: return OfflineStatus.Unknown
    if (points.isEmpty()) return OfflineStatus.Unknown
    val step = maxOf(1, points.size / 50)
    val sampled = points.filterIndexed { i, _ -> i % step == 0 || i == points.lastIndex }
    return if (sampled.all { covered(it.lat, it.lon, packages) }) OfflineStatus.Covered
    else OfflineStatus.Uncovered(OfflineTarget.Track, download = online)
  }
  val at = here ?: return OfflineStatus.Unknown
  return if (covered(at.lat, at.lon, packages)) OfflineStatus.Covered
  else OfflineStatus.Uncovered(OfflineTarget.Nearby, download = online)
}

/** Skipped this many times in a row, it's no longer brought up on starting (§8.3 第 4 条). */
const val SKIPS_ENOUGH = 3

/**
 * What to bring up once recording starts (第 3、4 条), one 提示条 at a time: battery, offline, notifications; not
 * one [skips] [SKIPS_ENOUGH] times in a row, and offline only [online] (it'd download).
 */
fun reminders(failing: Set<Check>, skips: (Check) -> Int, online: Boolean): List<Check> =
  listOf(Check.Battery, Check.Offline, Check.Notifications).filter { it in failing && skips(it) < SKIPS_ENOUGH && (it != Check.Offline || online) }

/**
 * The 连跳 counts kept after reading the phone (§8.3 第 4 条): a check confirmed right starts over (01: offline only
 * when actually covered); one still not right, or not confirmed, keeps its count.
 */
fun keptSkips(failing: Set<Check>, skips: Map<Check, Int>): Map<Check, Int> =
  skips.filter { (c, n) -> c in failing && n > 0 }

/** Whether ([lat], [lon]) is in a package made from one of [requests]: inside its box, or within its track's 2 km corridor. */
fun covered(lat: Double, lon: Double, requests: List<String>): Boolean = requests.any { r ->
  val o = runCatching { Json.parseToJsonElement(r).jsonObject }.getOrNull() ?: return@any false
  o["bbox"]?.jsonArray?.map { it.jsonPrimitive.double }?.let { (w, s, e, n) -> return@any lon in w..e && lat in s..n }
  val points = o["track"]?.jsonArray?.map { p -> p.jsonArray.let { TrackPoint(0, it[1].jsonPrimitive.double, it[0].jsonPrimitive.double, null) } } ?: return@any false
  points.isNotEmpty() && alongTrack(lat, lon, listOf(points)).offM <= 2_000
}

/** Brands whose own battery savers stop background apps, whatever Android's optimisation says (C6-17). */
// ponytail: by maker name; add one when its users report recordings stopping.
fun brandNote(manufacturer: String): Boolean =
  manufacturer.lowercase() in setOf("xiaomi", "redmi", "poco", "huawei", "honor", "oppo", "realme", "oneplus", "vivo", "iqoo")

/**
 * The 出发前检查 小抽屉 (C6-15…17): the five, each ✓ or its button ([onFix]); under 电池优化, on the [brand]s that need it,
 * a line and 去开启 ([onAppSettings]). 离线地图 says why it isn't covered and only offers 下载 when that can be done (01).
 */
@Composable
fun PreTripSheet(result: PreTripResult, brand: Boolean, onFix: (Check) -> Unit, onAppSettings: () -> Unit, onClose: () -> Unit, modifier: Modifier) =
  ActionSheet(stringResource(R.string.pretrip), modifier, onClose) {
    for (c in Check.entries) {
      Row(Modifier.fillMaxWidth().heightIn(min = 48.dp), verticalAlignment = Alignment.CenterVertically) {
        Text(stringResource(c.label), Modifier.weight(1f))
        if (c !in result.failing) Text("✓", Modifier.padding(horizontal = Space.M), MaterialTheme.colorScheme.primary)
        else if (c == Check.Offline) OfflineCheckCell(result.offline, onFix)
        else TextButton({ onFix(c) }, Modifier.heightIn(min = 48.dp)) { Text(stringResource(c.action)) }
      }
      if (c == Check.Battery && brand) Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
        Text(stringResource(R.string.check_brand), Modifier.weight(1f), MaterialTheme.colorScheme.onSurfaceVariant, style = MaterialTheme.typography.bodyMedium)
        TextButton(onAppSettings, Modifier.heightIn(min = 48.dp)) { Text(stringResource(R.string.action_open_settings)) }
      }
    }
  }

@Composable
private fun OfflineCheckCell(offline: OfflineStatus, onFix: (Check) -> Unit) {
  when (offline) {
    is OfflineStatus.Uncovered -> {
      val target = stringResource(if (offline.target == OfflineTarget.Track) R.string.check_offline_track else R.string.check_offline_nearby)
      val reason = if (offline.download) target else stringResource(R.string.check_offline_need_network, target)
      Text(reason, Modifier.padding(horizontal = Space.XS), MaterialTheme.colorScheme.error, style = MaterialTheme.typography.bodyMedium)
      if (offline.download) TextButton({ onFix(Check.Offline) }, Modifier.heightIn(min = 48.dp)) { Text(stringResource(Check.Offline.action)) }
    }
    OfflineStatus.Unknown -> Text(stringResource(R.string.check_offline_unknown), Modifier.padding(horizontal = Space.XS), MaterialTheme.colorScheme.error, style = MaterialTheme.typography.bodyMedium)
    OfflineStatus.Covered -> Text("✓", Modifier.padding(horizontal = Space.M), MaterialTheme.colorScheme.primary)
  }
}

/** 轨迹详情's row on the 参考轨迹 (C2-61): 「出发前检查」, the icons of what isn't right, ›; none when all is. */
@Composable
fun PreTripRow(result: PreTripResult, onClick: () -> Unit) {
  if (result.failing.isEmpty()) return
  Row(
    Modifier.fillMaxWidth().heightIn(min = 48.dp).clickable(onClick = onClick),
    verticalAlignment = Alignment.CenterVertically,
  ) {
    Text(stringResource(R.string.pretrip) + " ·", Modifier.padding(end = Space.XS))
    for (c in Check.entries.filter { it in result.failing }) Icon(c.icon, stringResource(c.label), Modifier.padding(end = Space.XXS), MaterialTheme.colorScheme.error, 20.dp)
    Spacer(Modifier.weight(1f))
    Icon(R.drawable.chevron_right_wght500_24px, null, tint = MaterialTheme.colorScheme.onSurfaceVariant)
  }
}

