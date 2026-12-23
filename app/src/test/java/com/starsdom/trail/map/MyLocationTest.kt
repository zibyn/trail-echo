package com.starsdom.trail.map

import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Test

class MyLocationTest {
  // 04: with system location off, even a fix measured a second ago is not a live position.
  @Test fun locationOffInvalidatesEvenASecondOldFix() {
    val fix = "at the pass"
    assertNull(liveFix(fix, locationOn = false, reenabledAtMs = null, measuredAtMs = 1_000, nowMs = 2_000))
    assertEquals(fix, liveFix(fix, locationOn = true, reenabledAtMs = null, measuredAtMs = 1_000, nowMs = 2_000))
  }

  // Turning location back on doesn't make the old fix live again; a new measurement at the same place does.
  @Test fun reenablingWaitsForANewMeasurementEvenAtTheSameSpot() {
    val sameSpot = "the pass"
    assertNull(liveFix(sameSpot, locationOn = true, reenabledAtMs = 10_000, measuredAtMs = 9_000, nowMs = 11_000))
    assertEquals(sameSpot, liveFix(sameSpot, locationOn = true, reenabledAtMs = 10_000, measuredAtMs = 10_500, nowMs = 11_000))
  }

  // The usual 30 s freshness still applies while location stays on.
  @Test fun fixExpiresAfterThirtySeconds() {
    val fix = "at the pass"
    assertEquals(fix, liveFix(fix, locationOn = true, reenabledAtMs = null, measuredAtMs = 1_000, nowMs = 30_999))
    assertNull(liveFix(fix, locationOn = true, reenabledAtMs = null, measuredAtMs = 1_000, nowMs = 31_000))
  }
}
