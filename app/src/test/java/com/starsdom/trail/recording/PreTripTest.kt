package com.starsdom.trail.recording

import com.starsdom.trail.liveHere
import com.starsdom.trail.offline.bboxRequest
import com.starsdom.trail.offline.trackRequest
import com.starsdom.trail.track.TrackPoint
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

// ux-v3 §8.3 第 1–5 条.
class PreTripTest {
  private val allGood = PhoneState(precise = true, locationOn = true, notifications = true, batteryUnrestricted = true, offline = OfflineStatus.Covered)

  @Test fun allGoodFailsNothing() = assertEquals(emptySet<Check>(), failing(allGood))

  @Test fun eachFailsItsOwn() {
    assertEquals(
      setOf(Check.Precise, Check.LocationOn, Check.Notifications, Check.Battery, Check.Offline),
      failing(PhoneState(precise = false, locationOn = false, notifications = false, batteryUnrestricted = false, offline = OfflineStatus.Unknown)),
    )
  }

  // 01: no package, offline: the check still fails, but doesn't prompt a download that can't be made.
  @Test fun offlineWithNoPackageFailsWithoutDownloadReminder() {
    val track = listOf(listOf(TrackPoint(0, 34.0, 108.0, null)))
    val offline = offlineStatus(online = false, hasReference = true, reference = track, here = null, packages = emptyList())
    assertEquals(OfflineStatus.Uncovered(OfflineTarget.Track, download = false), offline)
    val notRight = failing(allGood.copy(offline = offline))
    assertTrue(Check.Offline in notRight)
    assertEquals(emptyList<Check>(), reminders(notRight, { 0 }, online = false))
  }

  @Test fun uncoveredOffersDownloadOnlyOnlineAndForAKnownTarget() {
    val track = listOf(listOf(TrackPoint(0, 34.0, 108.0, null)))
    val here = TrackPoint(0, 34.0, 108.0, null)
    assertEquals(OfflineStatus.Uncovered(OfflineTarget.Track, download = true), offlineStatus(true, true, track, null, emptyList()))
    assertEquals(OfflineStatus.Uncovered(OfflineTarget.Track, download = false), offlineStatus(false, true, track, null, emptyList()))
    assertEquals(OfflineStatus.Uncovered(OfflineTarget.Nearby, download = true), offlineStatus(true, false, null, here, emptyList()))
    assertEquals(OfflineStatus.Uncovered(OfflineTarget.Nearby, download = false), offlineStatus(false, false, null, here, emptyList()))
  }

  @Test fun networkSwitchKeepsTheLocalPackagesResult() {
    val box = listOf(bboxRequest(107.9, 33.9, 108.1, 34.1))
    val track = listOf(listOf(TrackPoint(0, 34.0, 108.0, null)))
    val online = offlineStatus(true, true, track, null, box)
    val offline = offlineStatus(false, true, track, null, box)
    assertEquals(OfflineStatus.Covered, online)
    assertEquals(OfflineStatus.Covered, offline)
    assertTrue(Check.Offline !in failing(allGood.copy(offline = online)))
    assertTrue(Check.Offline !in failing(allGood.copy(offline = offline)))
  }

  @Test fun referenceIsCheckedAlongItAndWithoutOneWhereIAm() {
    val nearHere = listOf(bboxRequest(107.9, 33.9, 108.1, 34.1))
    val trackFar = listOf(listOf(TrackPoint(0, 34.0, 109.0, null)))
    val here = TrackPoint(0, 34.0, 108.0, null)
    assertEquals(OfflineStatus.Uncovered(OfflineTarget.Track, download = true), offlineStatus(true, true, trackFar, here, nearHere))
    assertEquals(OfflineStatus.Covered, offlineStatus(true, false, null, here, nearHere))
  }

  @Test fun targetOutsidePackagesOrRemovedIsUncovered() {
    val track = listOf(listOf(TrackPoint(0, 34.0, 108.0, null)))
    val packages = listOf(trackRequest(track))
    assertEquals(OfflineStatus.Covered, offlineStatus(true, true, track, null, packages))
    assertEquals(OfflineStatus.Uncovered(OfflineTarget.Track, download = true), offlineStatus(true, true, track, null, emptyList()))
    val elsewhere = listOf(bboxRequest(100.0, 20.0, 101.0, 21.0))
    assertEquals(OfflineStatus.Uncovered(OfflineTarget.Track, download = true), offlineStatus(true, true, track, null, elsewhere))
  }

  @Test fun unknownWhileReferenceLoadsIsEmptyOrThereIsNoLocation() {
    val box = listOf(bboxRequest(107.9, 33.9, 108.1, 34.1))
    val here = TrackPoint(0, 34.0, 108.0, null)
    val track = listOf(listOf(TrackPoint(0, 34.0, 108.0, null)))
    assertEquals(OfflineStatus.Unknown, offlineStatus(true, true, null, here, box))
    assertEquals(OfflineStatus.Unknown, offlineStatus(true, true, listOf(emptyList()), here, box))
    assertEquals(OfflineStatus.Unknown, offlineStatus(true, false, null, null, box))
    assertEquals(OfflineStatus.Covered, offlineStatus(true, false, null, here, box))
    assertEquals(OfflineStatus.Covered, offlineStatus(true, true, track, null, box))
  }

  // 第 3、4 条: battery, then offline, then notifications; offline only online; skipped 3 times in a row, no more.
  @Test fun remindersInOrder() {
    val all = setOf(Check.Notifications, Check.Offline, Check.Battery, Check.Precise)
    assertEquals(listOf(Check.Battery, Check.Offline, Check.Notifications), reminders(all, { 0 }, online = true))
    assertEquals(listOf(Check.Battery, Check.Notifications), reminders(all, { 0 }, online = false))
    assertEquals(listOf(Check.Offline, Check.Notifications), reminders(all, { if (it == Check.Battery) 3 else 2 }, online = true))
  }

  @Test fun coveredByABoxOrATracksCorridor() {
    val box = bboxRequest(108.0, 34.0, 108.2, 34.2)
    val track = trackRequest(listOf(listOf(TrackPoint(0, 33.0, 107.0, null), TrackPoint(0, 33.1, 107.0, null))))
    assertTrue(covered(34.1, 108.1, listOf(box)))
    assertFalse(covered(34.3, 108.1, listOf(box)))
    assertTrue(covered(33.05, 107.01, listOf(box, track)))
    assertFalse(covered(33.05, 107.05, listOf(track)))
  }

  // 第 4 条: offline or unknown keeps the 连跳 count; only confirmed covered starts it over.
  @Test fun onlyConfirmedCoveredResetsSkips() {
    val skips = mapOf(Check.Offline to 2, Check.Battery to 1)
    val uncovered = OfflineStatus.Uncovered(OfflineTarget.Track, download = false)
    assertEquals(mapOf(Check.Offline to 2), keptSkips(failing(allGood.copy(offline = uncovered)), skips))
    assertEquals(mapOf(Check.Offline to 2), keptSkips(failing(allGood.copy(offline = OfflineStatus.Unknown)), skips))
    assertEquals(mapOf(Check.Offline to 2, Check.Battery to 1), keptSkips(failing(allGood.copy(offline = uncovered, batteryUnrestricted = false)), skips))
    assertEquals(emptyMap<Check, Int>(), keptSkips(failing(allGood), skips))
    assertEquals(emptyList<Check>(), reminders(failing(allGood.copy(offline = uncovered)), { keptSkips(failing(allGood.copy(offline = uncovered)), skips)[it] ?: 0 }, online = false))
    assertEquals(emptyList<Check>(), reminders(setOf(Check.Offline), { 3 }, online = true))
    assertEquals(listOf(Check.Offline), reminders(setOf(Check.Offline), { 2 }, online = true))
  }

  @Test fun offlineReminderOnlyWhenOnline() {
    val uncovered = OfflineStatus.Uncovered(OfflineTarget.Nearby, download = false)
    val notRight = failing(allGood.copy(offline = uncovered))
    assertEquals(listOf(Check.Offline), reminders(notRight, { 0 }, online = true))
    assertEquals(emptyList<Check>(), reminders(notRight, { 0 }, online = false))
  }

  // 04/01: without a map fix the fallback fix is live only while fresh; once it expires the check is unknown.
  @Test fun fallbackFixExpiresToUnknown() {
    val box = listOf(bboxRequest(107.9, 33.9, 108.1, 34.1))
    val measured = TrackPoint(1_000, 34.0, 108.0, null)
    val live = liveHere(map = null, current = measured, locationOn = true, reenabledAt = null, nowMs = 30_999)
    assertEquals(OfflineStatus.Covered, offlineStatus(true, false, null, live, box))
    val expired = liveHere(map = null, current = measured, locationOn = true, reenabledAt = null, nowMs = 31_000)
    assertNull(expired)
    assertEquals(OfflineStatus.Unknown, offlineStatus(true, false, null, expired, box))
  }

  @Test fun brandsThatKillBackgroundApps() {
    assertTrue(brandNote("Xiaomi"))
    assertTrue(brandNote("HUAWEI"))
    assertFalse(brandNote("Google"))
  }
}
