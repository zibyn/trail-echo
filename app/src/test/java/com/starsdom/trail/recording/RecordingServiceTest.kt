package com.starsdom.trail.recording

import android.content.Intent
import android.content.res.Resources
import android.location.Location
import android.location.LocationManager
import com.starsdom.trail.track.TrackDb
import com.starsdom.trail.track.TrackPoint
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Before
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.Robolectric
import org.robolectric.RobolectricTestRunner
import org.robolectric.RuntimeEnvironment
import org.robolectric.android.controller.ServiceController
import org.robolectric.annotation.Config
import org.robolectric.annotation.Implementation
import org.robolectric.annotation.Implements
import org.robolectric.shadows.ShadowResources

// Unit tests are built without Android resources; the service's notification strings only need a value.
@Implements(Resources::class)
class PlaceholderResources : ShadowResources() {
  @Implementation fun getString(id: Int): String = ""
  @Implementation fun getString(id: Int, vararg formatArgs: Any?): String = ""
  @Implementation fun getText(id: Int): CharSequence = ""
}

// 02: an interrupted recording resumes the same track, never a second one.
@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35], shadows = [PlaceholderResources::class])
class RecordingServiceTest {
  private val app = RuntimeEnvironment.getApplication()
  private val db get() = TrackDb.get(app)
  private var controller: ServiceController<RecordingService>? = null
  private val service get() = controller!!.get()

  @Before fun clean() = clear()

  @After fun close() {
    controller?.destroy()
    controller = null
    clear()
  }

  private fun clear() {
    db.trackIds().forEach { db.deleteTrack(it) }
    db.waypoints().forEach { db.deleteWaypoint(it.id) }
  }

  private fun startService(): RecordingService {
    controller = Robolectric.buildService(RecordingService::class.java).create()
    return service
  }

  private fun command(action: String, track: Long? = null) {
    val intent = Intent(app, RecordingService::class.java).setAction(action)
    if (track != null) intent.putExtra(RecordingService.EXTRA_TRACK, track)
    service.onStartCommand(intent, 0, 1)
  }

  /** Another unfinished track left by an older version, beyond the one [TrackDb.startTrack] makes (02). */
  private fun legacyUnfinished(startedAt: Long): Long = db.atomically {
    val id = insertOrThrow("track", null, android.content.ContentValues().apply { put("started_at", startedAt); put("added_at", startedAt) })
    db.addPoint(id, 0, TrackPoint(startedAt, 34.0, 108.0, null))
    id
  }

  private fun fix(time: Long, lat: Double = 34.001, lon: Double = 108.0) =
    Location(LocationManager.GPS_PROVIDER).apply {
      this.time = time
      latitude = lat
      longitude = lon
      accuracy = 5f
    }

  @Test fun startingWithAnUnfinishedTrackResumesItInANewSegment() {
    val id = db.startTrack(1000)
    db.addPoint(id, 0, TrackPoint(2000, 34.0, 108.0, null))
    val mark = db.addWaypoint(id, 3000, 34.0, 108.0, null)
    val svc = startService()

    command(RecordingService.ACTION_RECORD)

    assertEquals(id, RecordingService.activeTrack.value)
    svc.onLocationChanged(fix(6000))
    assertEquals(setOf(id), db.trackIds())
    assertEquals(listOf(0, 1), db.rawPoints(id).map { it.segment })
    assertEquals(listOf(1, 1), db.segments(id).map { it.size })
    assertEquals(listOf(mark to id), db.waypoints().map { it.id to it.trackId })
  }

  @Test fun bothEntriesStartingQuicklyResumeOnceInOneNewSegment() {
    val id = db.startTrack(1000)
    db.addPoint(id, 0, TrackPoint(2000, 34.0, 108.0, null))
    val svc = startService()

    command(RecordingService.ACTION_RECORD)
    command(RecordingService.ACTION_RECORD, id)
    svc.onLocationChanged(fix(6000))

    assertEquals(id, RecordingService.activeTrack.value)
    assertEquals(setOf(id), db.trackIds())
    assertEquals(listOf(0, 1), db.rawPoints(id).map { it.segment })
  }

  @Test fun endingThenStartingAgainMakesANewTrack() {
    val id = db.startTrack(1000)
    db.addPoint(id, 0, TrackPoint(2000, 34.0, 108.0, null))
    val svc = startService()
    command(RecordingService.ACTION_RECORD, id)
    assertEquals(id, RecordingService.activeTrack.value)

    command("stop")
    assertNull(RecordingService.activeTrack.value)
    assertNull(db.openTrack())

    command(RecordingService.ACTION_RECORD)

    val next = RecordingService.activeTrack.value
    assertNotNull(next)
    assertTrue(next != id)
    assertEquals(setOf(id, next), db.trackIds())
    assertEquals(listOf(0), db.rawPoints(id).map { it.segment })
    assertEquals(emptyList<Any>(), db.rawPoints(next!!))
  }

  // 04: several unfinished tracks left over: a new start adopts none of them without the user's choice.
  @Test fun aStartWithSeveralUnfinishedTracksAdoptsNone() {
    val older = db.startTrack(1000)
    db.addPoint(older, 0, TrackPoint(2000, 34.0, 108.0, null))
    val newer = legacyUnfinished(3000)
    val svc = startService()

    command(RecordingService.ACTION_RECORD)

    assertNull(RecordingService.activeTrack.value)
    svc.onLocationChanged(fix(6000))
    assertEquals(setOf(older, newer), db.trackIds())
    assertEquals(listOf(0), db.rawPoints(older).map { it.segment })
    assertEquals(listOf(0), db.rawPoints(newer).map { it.segment })
    assertEquals(newer, db.openTrack())
  }

  @Test fun ordinaryStartPauseResumeAndStopStillWork() {
    val svc = startService()
    command(RecordingService.ACTION_RECORD)
    val id = RecordingService.activeTrack.value!!
    svc.onLocationChanged(fix(6000))
    command("pause")
    assertTrue(RecordingService.paused.value)
    svc.onLocationChanged(fix(12000))
    command("resume")
    assertFalse(RecordingService.paused.value)
    svc.onLocationChanged(fix(18000))
    command("stop")

    assertNull(RecordingService.activeTrack.value)
    assertEquals(setOf(id), db.trackIds())
    assertEquals(listOf(0, 1), db.rawPoints(id).map { it.segment })
    assertEquals(listOf(1, 1), db.segments(id).map { it.size })
  }

  @Test fun resumingAnEndedTrackStartsNothing() {
    val id = db.startTrack(1000)
    db.addPoint(id, 0, TrackPoint(2000, 34.0, 108.0, null))
    db.endTrack(id, 3000)
    val svc = startService()

    command(RecordingService.ACTION_RECORD, id)

    assertNull(RecordingService.activeTrack.value)
    svc.onLocationChanged(fix(6000))
    assertEquals(listOf(0), db.rawPoints(id).map { it.segment })
    assertEquals(setOf(id), db.trackIds())
    assertNull(db.openTrack())
  }
}
