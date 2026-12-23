package com.starsdom.trail.ui

import androidx.compose.material3.ColorScheme
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.luminance
import com.starsdom.trail.track.overlay
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Test

// ux-v3 §2.2 对比度目标, for both palettes.
class ThemeTest {
  private fun contrast(a: Color, b: Color): Double {
    val (hi, lo) = listOf(a.luminance() + 0.05, b.luminance() + 0.05).sortedDescending()
    return (hi / lo).toDouble()
  }

  private fun check(name: String, fg: Color, bg: Color, min: Double) =
    assertTrue("$name ${"%.2f".format(contrast(fg, bg))} < $min", contrast(fg, bg) >= min)

  private fun check(c: ColorScheme, s: Semantic, theme: String) {
    for ((bg, color) in listOf("surface" to c.surface, "surfaceContainer" to c.surfaceContainer, "surfaceContainerHigh" to c.surfaceContainerHigh)) {
      check("$theme onSurface on $bg", c.onSurface, color, 7.0)
      check("$theme onSurfaceVariant on $bg", c.onSurfaceVariant, color, 4.5)
      check("$theme primary on $bg", c.primary, color, 4.5)
      check("$theme error on $bg", c.error, color, 4.5)
      check("$theme warn on $bg", s.warn, color, 4.5)
      check("$theme outline on $bg", c.outline, color, 3.0)
    }
    check("$theme onPrimary", c.onPrimary, c.primary, 4.5)
    check("$theme onPrimaryContainer", c.onPrimaryContainer, c.primaryContainer, 7.0)
    check("$theme inverseOnSurface", c.inverseOnSurface, c.inverseSurface, 7.0)
    check("$theme inversePrimary", c.inversePrimary, c.inverseSurface, 4.5)
    for ((line, color) in listOf("me" to s.me, "recording" to s.recording, "teammate" to s.teammate, "reference" to s.reference) + s.overlays.map { "overlay" to it })
      check("$theme $line vs stroke", color, s.stroke, 3.0)
  }

  @Test fun light() = check(Light, LightSemantic, "light")

  @Test fun dark() = check(Dark, DarkSemantic, "dark")

  // 05: 暂停时「已暂停」等 12 sp 标签在浅、深主题下合成背景后至少 4.5:1.
  @Test fun lightPausedLabelContrast() {
    val label = StripInk(Light, LightSemantic).textLabel(dim = true, paused = true)
    check("light paused label", label.fg, label.bg, 4.5)
  }

  @Test fun darkPausedLabelContrast() {
    val label = StripInk(Dark, DarkSemantic).textLabel(dim = true, paused = true)
    check("dark paused label", label.fg, label.bg, 4.5)
  }

  // 05: 主数据和暂停计时大字在浅、深主题下至少 7:1.
  @Test fun lightPausedTimerContrast() {
    val value = StripInk(Light, LightSemantic).value(dim = true)
    check("light paused timer", value.fg, value.bg, 7.0)
  }

  @Test fun darkPausedTimerContrast() {
    val value = StripInk(Dark, DarkSemantic).value(dim = true)
    check("dark paused timer", value.fg, value.bg, 7.0)
  }

  // 05: 共用的状态样式不能削弱弱信号（变淡）、低电量（警示）和偏离提醒（警示底）的可读性.
  private fun checkWarnAndAlert(ink: StripInk, theme: String) {
    for (dim in listOf(false, true)) {
      val low = if (dim) "dim" else "normal"
      val warnValue = ink.value(dim, warn = true)
      val warnLabel = ink.textLabel(dim, warn = true)
      check("$theme $low low-battery value", warnValue.fg, warnValue.bg, 4.5)
      check("$theme $low low-battery label", warnLabel.fg, warnLabel.bg, 4.5)
      val alertValue = ink.value(dim, alert = true)
      val alertLabel = ink.textLabel(dim, alert = true)
      check("$theme $low off-track value", alertValue.fg, alertValue.bg, 4.5)
      check("$theme $low off-track label", alertLabel.fg, alertLabel.bg, 4.5)
    }
  }

  @Test fun lightWarnAndAlertContrast() = checkWarnAndAlert(StripInk(Light, LightSemantic), "light")

  @Test fun darkWarnAndAlertContrast() = checkWarnAndAlert(StripInk(Dark, DarkSemantic), "dark")

  // 05: 正常状态下数据窄条与上拉面板的主数据和标签也按实际合成颜色达标.
  @Test fun normalStripInkMeetsTargetsInBothThemes() {
    for ((c, s, theme) in listOf(Triple(Light, LightSemantic, "light"), Triple(Dark, DarkSemantic, "dark"))) {
      val ink = StripInk(c, s)
      val data = ink.value(dim = false)
      check("$theme data", data.fg, data.bg, 7.0)
      val label = ink.textLabel(dim = false)
      check("$theme label", label.fg, label.bg, 4.5)
    }
  }

  // ux-v3 §2.4: no limit on 叠加, the colours go round: the fifth is rose again.
  @Test fun theFifthOverlayIsRoseAgain() {
    val seven = (1L..7L).fold(mapOf<Long, Int>()) { m, id -> m.overlay(id) }
    for (s in listOf(LightSemantic, DarkSemantic)) {
      assertEquals(4, s.overlays.size)
      assertEquals(s.overlays[0], s.overlay(seven.getValue(5)))
    }
  }
}
