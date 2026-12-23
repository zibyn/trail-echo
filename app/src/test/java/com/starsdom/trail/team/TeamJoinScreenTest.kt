package com.starsdom.trail.team

import android.content.res.Resources
import android.graphics.Bitmap
import android.graphics.drawable.BitmapDrawable
import android.graphics.drawable.Drawable
import android.os.Looper
import android.util.TypedValue
import androidx.activity.ComponentActivity
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.runtime.CompositionLocalProvider
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.setValue
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.ComposeView
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalResources
import com.starsdom.trail.ui.AppTheme
import java.util.concurrent.TimeUnit
import org.junit.Assert.assertEquals
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.Robolectric
import org.robolectric.RobolectricTestRunner
import org.robolectric.Shadows.shadowOf
import org.robolectric.annotation.Config

// 06: 队伍页把“登录后继续建队/加入”接在真实 Composable 上：登录成功只续接一次，取消无动作。
@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35])
class TeamJoinScreenTest {
  private val created = Team(1, "4827", initiator = 7, me = 7, ended = false, cursor = 0, members = emptyList())

  private inner class Screen(initialPending: String? = null, initialLoggedIn: Boolean = false) {
    var loggedIn by mutableStateOf(initialLoggedIn)
    var pending by mutableStateOf(initialPending)
    val joins = mutableListOf<String?>()
    var cleared = 0
    var joined = 0
    val activity = Robolectric.buildActivity(ComponentActivity::class.java).setup().get()
    private val view = ComposeView(activity)

    init {
      activity.setContentView(view)
      val resources = FakeResources(activity)
      view.setContent {
        CompositionLocalProvider(LocalResources provides resources, LocalContext provides activity) {
          AppTheme {
            Box(Modifier.fillMaxSize()) {
              TeamJoinScreen(
                loggedIn = loggedIn,
                inTeam = false,
                lookup = { error("no lookup expected for a pending action") },
                onNeedLogin = { pending = it },
                pending = pending,
                onPendingTaken = { cleared++; pending = null },
                join = { code -> joins += code; Result.success(created) },
                onJoined = { joined++ },
                nowMs = 0,
                online = true,
              )
            }
          }
        }
      }
      idle()
    }

    fun idle() {
      repeat(10) {
        shadowOf(Looper.getMainLooper()).idleFor(16, TimeUnit.MILLISECONDS)
      }
    }
  }

  // Unit tests run without packaged app resources; the screen only needs labels and an icon, not their contents.
  @Suppress("DEPRECATION", "OVERRIDE_DEPRECATION")
  private class FakeResources(activity: ComponentActivity) :
    Resources(activity.assets, activity.resources.displayMetrics, activity.resources.configuration) {
    override fun getString(id: Int): String = "s$id"
    override fun getString(id: Int, vararg formatArgs: Any?): String = "s$id"
    override fun getText(id: Int): CharSequence = "s$id"
    override fun getText(id: Int, def: CharSequence?): CharSequence = "s$id"
    override fun getValue(id: Int, outValue: TypedValue, resolveRefs: Boolean) {
      outValue.type = TypedValue.TYPE_STRING
      outValue.string = "fake.png"
    }
    override fun getDrawable(id: Int): Drawable = bitmap()
    override fun getDrawable(id: Int, theme: Theme?): Drawable = bitmap()
    private fun bitmap() = BitmapDrawable(this, Bitmap.createBitmap(1, 1, Bitmap.Config.ARGB_8888))
  }

  @Test fun pendingJoinResumesOnceAfterSignIn() {
    val screen = Screen()
    screen.pending = "4827"
    screen.idle()
    assertEquals(emptyList<String?>(), screen.joins)
    assertEquals(0, screen.cleared)

    screen.loggedIn = true
    screen.idle()
    assertEquals(listOf("4827"), screen.joins)
    assertEquals(1, screen.cleared)
    assertEquals(1, screen.joined)

    screen.idle()
    assertEquals(listOf("4827"), screen.joins)
    assertEquals(1, screen.cleared)
  }

  @Test fun pendingCreateResumesOnceAfterSignIn() {
    val screen = Screen(initialPending = "", initialLoggedIn = true)
    assertEquals(listOf<String?>(null), screen.joins)
    assertEquals(1, screen.cleared)
    screen.idle()
    assertEquals(listOf<String?>(null), screen.joins)
    assertEquals(1, screen.cleared)
  }

  @Test fun cancelledLoginDoesNothing() {
    val screen = Screen()
    screen.pending = "4827"
    screen.idle()
    // Login closed (MainActivity drops the pending action), then a later login succeeds.
    screen.pending = null
    screen.idle()
    screen.loggedIn = true
    screen.idle()
    assertEquals(emptyList<String?>(), screen.joins)
    assertEquals(0, screen.cleared)
  }
}
