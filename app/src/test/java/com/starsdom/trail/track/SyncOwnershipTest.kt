package com.starsdom.trail.track

import android.content.Context
import android.net.ConnectivityManager
import android.net.NetworkInfo
import com.starsdom.trail.account.Account
import com.starsdom.trail.account.AccountCache
import com.starsdom.trail.account.AccountSession
import com.starsdom.trail.account.CachedAccount
import com.starsdom.trail.account.SignOutReason
import com.starsdom.trail.net.model.MeDto
import com.starsdom.trail.net.model.SyncChangesDto
import com.starsdom.trail.net.orNull
import com.starsdom.trail.net.trailClient
import com.starsdom.trail.net.wire
import com.zibyn.polaris.Polaris
import com.zibyn.polaris.PolarisConfig
import com.zibyn.polaris.TokenStore
import de.quati.kotlin.util.Option
import io.ktor.client.HttpClient
import io.ktor.client.engine.mock.MockEngine
import io.ktor.client.engine.mock.MockRequestHandleScope
import io.ktor.client.engine.mock.respond
import io.ktor.client.request.HttpRequestData
import io.ktor.client.request.HttpResponseData
import io.ktor.http.HttpHeaders
import io.ktor.http.HttpMethod
import io.ktor.http.HttpStatusCode
import io.ktor.http.content.OutgoingContent
import io.ktor.http.headersOf
import io.ktor.http.parseQueryString
import java.io.File
import kotlinx.coroutines.runBlocking
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Before
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.RobolectricTestRunner
import org.robolectric.RuntimeEnvironment
import org.robolectric.Shadows.shadowOf
import org.robolectric.annotation.Config
import org.robolectric.shadows.ShadowNetworkInfo

@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35])
class SyncOwnershipTest {
  private val app = RuntimeEnvironment.getApplication()
  private val prefs = app.getSharedPreferences("prefs", Context.MODE_PRIVATE)
  private lateinit var db: TrackDb
  private val polarisServer = FakePolaris()
  private lateinit var session: AccountSession
  private val requests = mutableListOf<HttpRequestData>()
  private var answer: suspend MockRequestHandleScope.(HttpRequestData) -> HttpResponseData = { emptySyncResponse() }
  private val api = trailClient("https://api.test", "device", 12, MockEngine { req -> requests += req; answer(req) }) {}
  private val queued = mutableListOf<Queued>()
  private val env = SyncEnv(
    session = { session },
    api = { api },
    db = { db },
    schedule = { delayMs, task ->
      val q = Queued(delayMs, task)
      queued += q
      ({ q.cancelled = true })
    },
  )

  private class Queued(val delayMs: Long, val task: () -> Unit) {
    var cancelled = false
    var ran = false
  }

  @Before fun setUp() {
    CloudSync.resetForTest()
    CloudSync.env = env
    app.deleteDatabase("tracks.db")
    db = TrackDb(app)
    prefs.edit().clear().commit()
    session = AccountSession(polarisServer.auth(), ENV, MemoryAccountCache())
    polarisServer.store.value = cachedTokens()
  }

  @After fun close() {
    CloudSync.resetForTest()
    db.close()
  }

  private fun cachedTokens(access: String = "at1", refresh: String = "rt1", expiresAt: Long = 4102444800) =
    """{"accessToken":"$access","refreshToken":"$refresh","idToken":"id1","expiresAt":$expiresAt}"""

  private fun me(id: Long, nickname: String) = MeDto(id, nickname, Option.Undefined)

  private fun signIn(id: Long, nickname: String, phone: String): Account = runBlocking { session.publish(me(id, nickname), phone) }

  private fun MockRequestHandleScope.emptySyncResponse() =
    respond("""{"cursor":1,"more":false,"tracks":[],"groups":[],"waypoints":[]}""", HttpStatusCode.OK, headersOf(HttpHeaders.ContentType, "application/json"))

  private fun MockRequestHandleScope.json(body: String) =
    respond(body, HttpStatusCode.OK, headersOf(HttpHeaders.ContentType, "application/json"))

  private fun HttpRequestData.bodyText() =
    (body as? OutgoingContent.ByteArrayContent)?.bytes()?.decodeToString().orEmpty()

  private fun runQueued() {
    var guard = 0
    while (guard++ < 20) {
      val q = queued.firstOrNull { !it.ran && !it.cancelled && it.delayMs <= 0L } ?: break
      q.ran = true
      q.task()
    }
  }

  private val line = ParsedTrack("t", false, listOf(listOf(TrackPoint(1000, 34.0, 108.0, null), TrackPoint(2000, 34.001, 108.0, null))))

  /** A pre-Polaris install: a synced track made public and a synced 标注 with an optional photo, plus a new offline 标注. */
  private fun seedLegacy(withPhoto: Boolean = true): Long {
    prefs.edit()
      .putBoolean(PREF_SYNC, true)
      .putString(PREF_SYNC_ACCOUNT, "13800138000")
      .putLong(PREF_SYNC_CURSOR, 77)
      .commit()
    val id = db.importTrack(line, "旧轨迹", emptyList(), 0)
    db.setPublic(id, true)
    val t = db.pendingTracks().single()
    db.pushed("track", id, SYNC_ALL, t.edits)

    val photo = if (withPhoto) File(app.filesDir, "photos/old.jpg").apply {
      parentFile!!.mkdirs()
      javax.imageio.ImageIO.write(java.awt.image.BufferedImage(2, 2, java.awt.image.BufferedImage.TYPE_INT_RGB), "jpg", this)
    } else null
    val old = db.addWaypoint(id, 1500, 34.0, 108.0, null)
    db.updateWaypoint(old, "旧标注", "", photo?.path)
    val w = db.pendingWaypoints().single()
    db.pushed("waypoint", old, SYNC_ALL, w.edits)
    if (photo != null) db.setPhotoId(old, photo.path, "old-photo-id")
    // A local rename since the last sync: pending modification that must survive until consent.
    db.updateWaypoint(old, "旧标注改名", "", photo?.path)
    db.addWaypoint(null, 2500, 34.1, 108.0, null).also { db.updateWaypoint(it, "离线标注", "", null) }
    return id
  }

  // Ticket 05: an upgraded install with only a legacy phone fact pauses sync; nothing leaves the phone or is reset.
  @Test fun legacyPhonePausesWithoutRequestsOrResettingLocalData() {
    val trackId = seedLegacy()
    val acct = signIn(7, "新号", "+86 139****0007")

    val permission = CloudSync.onSignedIn(app, acct)

    assertEquals(
      SyncPermission.NeedsConsent(SyncConsentReason.LegacyPhone, SyncUploadScope(tracks = 1, waypoints = 2, photos = 1, groups = 0)),
      permission,
    )
    assertEquals(permission, CloudSync.permission(app, acct))
    assertNull(CloudSync.ownership(app))
    assertFalse(prefs.getBoolean(PREF_SYNC, true))
    assertEquals(77L, prefs.getLong(PREF_SYNC_CURSOR, 0))
    assertTrue(prefs.contains(PREF_SYNC_ACCOUNT))

    CloudSync.request(app)
    CloudSync.request(app, 1_000)
    runQueued()
    assertTrue(requests.isEmpty())

    assertTrue(db.isPublic(trackId))
    val pending = db.pendingWaypoints().associateBy { it.name }
    assertEquals(setOf("旧标注改名", "离线标注"), pending.keys)
    assertEquals("old-photo-id", pending.getValue("旧标注改名").photoId)
    assertEquals(SYNC_NAME, pending.getValue("旧标注改名").dirty)
    assertEquals(SYNC_ALL, pending.getValue("离线标注").dirty)
  }

  // Consent initializes the target once: legacy data is uploaded as private under the target, server records merge in,
  // and the cursor starts again at zero. Repeating consent or login must not reset it or re-upload everything.
  @Test fun consentInitializesTargetOnceAndMergesLocalWithServerData() {
    val trackId = seedLegacy(withPhoto = false)
    prefs.edit().putBoolean(PREF_SYNC_MOBILE_PHOTOS, true).commit()
    val pushes = mutableListOf<SyncChangesDto>()
    val afterValues = mutableListOf<String?>()
    answer = { req ->
      when {
        req.method == HttpMethod.Post && req.url.encodedPath == "/v1/sync" -> {
          pushes += wire.decodeFromString<SyncChangesDto>(req.bodyText())
          respond("", HttpStatusCode.NoContent)
        }
        req.method == HttpMethod.Post && req.url.encodedPath == "/v1/sync/photos" ->
          json("""{"photo":"new-photo"}""")
        req.method == HttpMethod.Get && req.url.encodedPath == "/v1/sync" -> {
          afterValues += req.url.parameters["after"]
          json(
            """{"cursor":42,"more":false,"tracks":[{"id":"server-t","startedAt":500,"endedAt":600,"planned":false,"source":"","points":[],"name":"云端轨迹","datum":"WGS84","public":false,"deleted":false}],"groups":[],"waypoints":[]}""",
          )
        }
        else -> respond("", HttpStatusCode.NotFound)
      }
    }
    val acct = signIn(7, "新号", "+86 139****0007")
    assertEquals(SyncPermission.NeedsConsent(SyncConsentReason.LegacyPhone, SyncUploadScope(1, 2, 0, 0)), CloudSync.onSignedIn(app, acct))
    assertTrue(requests.isEmpty())

    val permission = CloudSync.consent(app, acct)
    assertEquals(SyncPermission.Enabled, permission)
    runQueued()

    assertEquals(SyncOwnership(ENV, 7), CloudSync.ownership(app))
    assertFalse(prefs.contains(PREF_SYNC_ACCOUNT))
    assertFalse(prefs.getBoolean(PREF_SYNC_DELETED, false))
    assertTrue(prefs.getBoolean(PREF_SYNC, true))
    assertTrue(prefs.getBoolean(PREF_SYNC_MOBILE_PHOTOS, true))
    assertEquals(42L, prefs.getLong(PREF_SYNC_CURSOR, 0))
    assertEquals(listOf("0"), afterValues)

    // 1 track + 2 标注 + one photo upload for the reset association.
    val trackChanges = pushes.flatMap { it.tracks }
    val waypointChanges = pushes.flatMap { it.waypoints }
    assertEquals(1, trackChanges.size)
    assertEquals("旧轨迹", trackChanges.single().name.orNull())
    assertEquals(false, trackChanges.single().`public`.orNull())
    assertEquals(2, waypointChanges.size)
    assertEquals(setOf("旧标注改名", "离线标注"), waypointChanges.map { it.name.orNull() }.toSet())
    assertTrue(waypointChanges.all { it.photo.orNull() == null || it.photo.orNull() == "" })
    assertNotNull(db.idOf("server-t"))
    assertEquals(setOf("旧轨迹", "云端轨迹"), db.tracks().map { it.name }.toSet())
    assertFalse(db.isPublic(trackId))
    assertEquals(emptyList<PendingTrack>(), db.pendingTracks())
    assertEquals(emptyList<PendingWaypoint>(), db.pendingWaypoints())

    // Repeating consent and re-login keep the cursor and do not reset or re-upload the same data.
    val countBefore = requests.size
    assertEquals(SyncPermission.Enabled, CloudSync.consent(app, acct))
    assertEquals(SyncPermission.Enabled, CloudSync.onSignedIn(app, acct))
    runQueued()
    assertEquals(42L, prefs.getLong(PREF_SYNC_CURSOR, 0))
    val pushesAfter = requests.drop(countBefore).count { it.method == HttpMethod.Post && it.url.encodedPath == "/v1/sync" }
    assertEquals(0, pushesAfter)
    assertEquals(listOf("旧轨迹"), db.tracks().map { it.name }.filter { it == "旧轨迹" })
  }

  // A new install's first login auto-enables sync; a later login of the same env+id (even with a changed phone)
  // keeps the cursor and only sends what changed since.
  @Test fun newInstallFirstLoginSyncsAndProvenSameAccountKeepsCursorAcrossPhoneChange() {
    val pushes = mutableListOf<SyncChangesDto>()
    var cursor = 10L
    val afters = mutableListOf<String?>()
    answer = { req ->
      when {
        req.method == HttpMethod.Post && req.url.encodedPath == "/v1/sync" -> {
          pushes += wire.decodeFromString<SyncChangesDto>(req.bodyText())
          respond("", HttpStatusCode.NoContent)
        }
        req.method == HttpMethod.Get && req.url.encodedPath == "/v1/sync" -> {
          afters += req.url.parameters["after"]
          json("""{"cursor":$cursor,"more":false,"tracks":[],"groups":[],"waypoints":[]}""")
        }
        else -> respond("", HttpStatusCode.NotFound)
      }
    }
    val trackId = db.importTrack(line, "本机轨迹", emptyList(), 0)
    val acct = signIn(8, "新用户", "+86 138****0008")

    assertEquals(SyncPermission.Enabled, CloudSync.onSignedIn(app, acct))
    assertEquals(SyncOwnership(ENV, 8), CloudSync.ownership(app))
    assertTrue(prefs.getBoolean(PREF_SYNC, true))
    runQueued()
    assertEquals(listOf("本机轨迹"), pushes.flatMap { it.tracks }.mapNotNull { it.name.orNull() })
    assertEquals(listOf("0"), afters)
    assertEquals(10L, prefs.getLong(PREF_SYNC_CURSOR, 0))
    assertEquals(emptyList<PendingTrack>(), db.pendingTracks())
    assertEquals(listOf("本机轨迹"), db.tracks().map { it.name })

    // Same account, new phone number: cursors and synced rows stay; only the new offline 标注 goes up.
    val wp = db.addWaypoint(null, 3000, 34.2, 108.0, null).also { db.updateWaypoint(it, "新标注", "", null) }
    pushes.clear(); afters.clear()
    cursor = 11L
    val again = signIn(8, "改名用户", "+86 139****0008")
    assertEquals(SyncPermission.Enabled, CloudSync.onSignedIn(app, again))
    runQueued()
    assertEquals(emptyList<Any>(), pushes.flatMap { it.tracks })
    assertEquals(listOf("新标注"), pushes.flatMap { it.waypoints }.mapNotNull { it.name.orNull() })
    assertEquals(listOf("10"), afters)
    assertEquals(11L, prefs.getLong(PREF_SYNC_CURSOR, 0))
    assertEquals(emptyList<PendingWaypoint>(), db.pendingWaypoints())
    assertNotNull(db.idOf(db.uuid(trackId)))
    assertTrue(db.waypoints().any { it.id == wp })
  }

  // 开启同步 from the account page cannot bypass ownership consent; toggling off/on on the proven account keeps data.
  @Test fun accountPageToggleNeedsConsentFirstThenKeepsCursorAndUnsyncedData() {
    seedLegacy(withPhoto = false)
    val acct = signIn(7, "新号", "+86 139****0007")
    assertEquals(SyncPermission.NeedsConsent(SyncConsentReason.LegacyPhone, SyncUploadScope(1, 2, 0, 0)), CloudSync.onSignedIn(app, acct))
    val cursorBefore = prefs.getLong(PREF_SYNC_CURSOR, 0)
    val pendingBefore = db.pendingWaypoints()

    assertEquals(
      SyncPermission.NeedsConsent(SyncConsentReason.LegacyPhone, SyncUploadScope(1, 2, 0, 0)),
      CloudSync.setEnabled(app, acct, true),
    )
    runQueued()
    assertTrue(requests.isEmpty())
    assertEquals(cursorBefore, prefs.getLong(PREF_SYNC_CURSOR, 0))
    assertEquals(pendingBefore, db.pendingWaypoints())

    assertEquals(SyncPermission.Enabled, CloudSync.consent(app, acct))
    runQueued()
    val afterConsent = requests.size
    val cursor = prefs.getLong(PREF_SYNC_CURSOR, 0)
    val syncedWaypoint = db.pendingWaypoints()
    assertEquals(emptyList<PendingWaypoint>(), syncedWaypoint)

    assertEquals(SyncPermission.Off, CloudSync.setEnabled(app, acct, false))
    assertFalse(prefs.getBoolean(PREF_SYNC, true))
    assertEquals(cursor, prefs.getLong(PREF_SYNC_CURSOR, 0))
    assertEquals(SyncPermission.Off, CloudSync.permission(app, acct))
    assertTrue(queued.none { !it.cancelled && !it.ran })

    db.addWaypoint(null, 4000, 34.3, 108.0, null)
    assertEquals(SyncPermission.Enabled, CloudSync.setEnabled(app, acct, true))
    assertEquals(cursor, prefs.getLong(PREF_SYNC_CURSOR, 0))
    runQueued()
    assertEquals(1, requests.drop(afterConsent).count { it.method == HttpMethod.Post && it.url.encodedPath == "/v1/sync" })
  }

  // A switches to B and back to A without consenting as B: B never uploads or resets anything, and A keeps its cursor.
  @Test fun switchingToAnotherAccountPausesAndReturningResumesOriginalWithCursor() {
    val pushes = mutableListOf<SyncChangesDto>()
    val afters = mutableListOf<String?>()
    var cursor = 20L
    answer = { req ->
      when {
        req.method == HttpMethod.Post && req.url.encodedPath == "/v1/sync" -> {
          pushes += wire.decodeFromString<SyncChangesDto>(req.bodyText())
          respond("", HttpStatusCode.NoContent)
        }
        req.method == HttpMethod.Get && req.url.encodedPath == "/v1/sync" -> {
          afters += req.url.parameters["after"]
          json("""{"cursor":$cursor,"more":false,"tracks":[],"groups":[],"waypoints":[]}""")
        }
        else -> respond("", HttpStatusCode.NotFound)
      }
    }
    val acctA = signIn(5, "甲", "+86 138****0005")
    assertEquals(SyncPermission.Enabled, CloudSync.onSignedIn(app, acctA))
    runQueued()
    assertEquals(listOf("0"), afters)
    assertEquals(20L, prefs.getLong(PREF_SYNC_CURSOR, 0))

    // A's local edit since the last sync, then sign out and in as B.
    val pendingWp = db.addWaypoint(null, 3000, 34.2, 108.0, null).also { db.updateWaypoint(it, "甲的新标注", "", null) }
    val acctB = signIn(9, "乙", "+86 139****0009")
    val pause = CloudSync.onSignedIn(app, acctB)
    assertEquals(SyncPermission.NeedsConsent(SyncConsentReason.DifferentAccount, SyncUploadScope(0, 1, 0, 0)), pause)
    assertFalse(prefs.getBoolean(PREF_SYNC, true))
    assertEquals(SyncOwnership(ENV, 5), CloudSync.ownership(app))
    assertEquals(20L, prefs.getLong(PREF_SYNC_CURSOR, 0))
    val requestsBefore = requests.size
    CloudSync.request(app)
    runQueued()
    assertEquals(requestsBefore, requests.size)
    assertEquals(listOf("甲的新标注"), db.pendingWaypoints().map { it.name })

    // Back as A with a changed phone number: auto-sync resumes where A left off.
    val acctA2 = signIn(5, "甲改名", "+86 137****0005")
    assertEquals(SyncPermission.Enabled, CloudSync.onSignedIn(app, acctA2))
    assertEquals(SyncOwnership(ENV, 5), CloudSync.ownership(app))
    assertEquals(20L, prefs.getLong(PREF_SYNC_CURSOR, 0))
    pushes.clear(); afters.clear(); cursor = 25L
    runQueued()
    assertEquals(emptyList<Any>(), pushes.flatMap { it.tracks })
    assertEquals(listOf("甲的新标注"), pushes.flatMap { it.waypoints }.mapNotNull { it.name.orNull() })
    assertEquals(listOf("20"), afters)
    assertEquals(25L, prefs.getLong(PREF_SYNC_CURSOR, 0))
    assertTrue(db.waypoints().any { it.id == pendingWp })
  }

  // Deleting the 山应 account keeps local records and the ownership fact; reopening asks again before uploading.
  @Test fun reopeningAfterAccountDeletionPausesThenConsentUploadsLocalRecordsOnce() {
    val pushes = mutableListOf<SyncChangesDto>()
    val afterValues = mutableListOf<String?>()
    var cursor = 30L
    answer = { req ->
      when {
        req.method == HttpMethod.Post && req.url.encodedPath == "/v1/sync" -> {
          pushes += wire.decodeFromString<SyncChangesDto>(req.bodyText())
          respond("", HttpStatusCode.NoContent)
        }
        req.method == HttpMethod.Get && req.url.encodedPath == "/v1/sync" -> {
          afterValues += req.url.parameters["after"]
          json("""{"cursor":$cursor,"more":false,"tracks":[],"groups":[],"waypoints":[]}""")
        }
        else -> respond("", HttpStatusCode.NotFound)
      }
    }
    val acct = signIn(11, "丙", "+86 138****0011")
    val trackId = db.importTrack(line, "丙的轨迹", emptyList(), 0)
    assertEquals(SyncPermission.Enabled, CloudSync.onSignedIn(app, acct))
    runQueued()
    assertEquals(30L, prefs.getLong(PREF_SYNC_CURSOR, 0))
    val wp = db.addWaypoint(trackId, 1500, 34.0, 108.0, null).also { db.updateWaypoint(it, "丙的标注", "", null) }
    val w = db.pendingWaypoints().single()
    db.pushed("waypoint", wp, SYNC_ALL, w.edits)
    val pendingBefore = db.addWaypoint(null, 3500, 34.5, 108.0, null).also { db.updateWaypoint(it, "离线新标注", "", null) }

    CloudSync.forget(app, acct)
    assertEquals(SyncOwnership(ENV, 11), CloudSync.ownership(app))
    assertTrue(prefs.getBoolean(PREF_SYNC_DELETED, false))
    assertFalse(prefs.getBoolean(PREF_SYNC, true))
    assertEquals(30L, prefs.getLong(PREF_SYNC_CURSOR, 0))
    assertEquals(listOf("丙的轨迹"), db.tracks().map { it.name })
    assertEquals(listOf("离线新标注"), db.pendingWaypoints().map { it.name })

    val reopened = signIn(11, "丙", "+86 138****0011")
    val pause = CloudSync.onSignedIn(app, reopened)
    assertEquals(SyncPermission.NeedsConsent(SyncConsentReason.DeletedAccount, SyncUploadScope(1, 2, 0, 0)), pause)
    val requestsBefore = requests.size
    CloudSync.request(app)
    runQueued()
    assertEquals(requestsBefore, requests.size)
    assertEquals(30L, prefs.getLong(PREF_SYNC_CURSOR, 0))
    assertTrue(db.waypoints().any { it.id == pendingBefore })

    pushes.clear(); afterValues.clear(); cursor = 31L
    assertEquals(SyncPermission.Enabled, CloudSync.consent(app, reopened))
    runQueued()
    assertFalse(prefs.getBoolean(PREF_SYNC_DELETED, false))
    assertEquals(listOf("0"), afterValues)
    assertEquals(31L, prefs.getLong(PREF_SYNC_CURSOR, 0))
    assertEquals(setOf("丙的轨迹"), pushes.flatMap { it.tracks }.mapNotNull { it.name.orNull() }.toSet())
    assertEquals(setOf("丙的标注", "离线新标注"), pushes.flatMap { it.waypoints }.mapNotNull { it.name.orNull() }.toSet())
  }

  // Local synced data without an ownership marker (or with a partial/corrupt one) is not assumed to be the new account's.
  @Test fun unknownOwnershipPausesWithoutResetOrRequests() {
    val id = db.importTrack(line, "来源不明", emptyList(), 0)
    val t = db.pendingTracks().single()
    db.pushed("track", id, SYNC_ALL, t.edits)
    val acct = signIn(12, "丁", "+86 138****0012")

    val permission = CloudSync.onSignedIn(app, acct)
    assertEquals(SyncPermission.NeedsConsent(SyncConsentReason.UnknownOwner, SyncUploadScope(1, 0, 0, 0)), permission)
    assertNull(CloudSync.ownership(app))
    assertFalse(prefs.getBoolean(PREF_SYNC, true))
    CloudSync.request(app)
    runQueued()
    assertTrue(requests.isEmpty())
    assertEquals(listOf("来源不明"), db.tracks().map { it.name })
    assertEquals(SyncPermission.Enabled, CloudSync.consent(app, acct))
    runQueued()
    assertEquals(SyncOwnership(ENV, 12), CloudSync.ownership(app))
  }

  // An old batch finishing after a switch may not mark rows synced, advance the cursor, pull or touch the new account.
  @Test fun lateUploadAfterSwitchIsDiscardedAndNewAccountStaysUntouched() {
    val started = java.util.concurrent.CountDownLatch(1)
    val release = java.util.concurrent.CountDownLatch(1)
    answer = { req ->
      when {
        req.method == HttpMethod.Post && req.url.encodedPath == "/v1/sync" -> {
          started.countDown()
          release.await()
          respond("", HttpStatusCode.NoContent)
        }
        req.method == HttpMethod.Get && req.url.encodedPath == "/v1/sync" ->
          json("""{"cursor":99,"more":false,"tracks":[],"groups":[],"waypoints":[]}""")
        else -> respond("", HttpStatusCode.NotFound)
      }
    }
    val acctA = signIn(5, "甲", "+86 138****0005")
    val trackId = db.importTrack(line, "未传完", emptyList(), 0)
    db.addWaypoint(null, 3000, 34.2, 108.0, null).also { db.updateWaypoint(it, "离线标注", "", null) }
    assertEquals(SyncPermission.Enabled, CloudSync.onSignedIn(app, acctA))
    val task = queued.single { !it.ran && !it.cancelled }
    task.ran = true
    val worker = Thread { task.task() }
    worker.start()
    assertTrue("upload did not start", started.await(5, java.util.concurrent.TimeUnit.SECONDS))

    val acctB = signIn(9, "乙", "+86 139****0009")
    assertEquals(
      SyncPermission.NeedsConsent(SyncConsentReason.DifferentAccount, SyncUploadScope(1, 1, 0, 0)),
      CloudSync.onSignedIn(app, acctB),
    )
    release.countDown()
    worker.join(5_000)
    assertFalse("old batch still running", worker.isAlive)

    assertEquals(1, requests.size)
    assertEquals(listOf("未传完"), db.pendingTracks().map { it.name })
    assertEquals(listOf("离线标注"), db.pendingWaypoints().map { it.name })
    assertEquals(0L, prefs.getLong(PREF_SYNC_CURSOR, 0))
    assertEquals(0L, prefs.getLong(PREF_SYNC_LAST, 0))
    assertFalse(CloudSync.failed.value)
    assertFalse(prefs.getBoolean(PREF_SYNC, true))
    assertEquals(SyncOwnership(ENV, 5), CloudSync.ownership(app))
    assertEquals(9L, session.account.value!!.id)
    assertEquals("乙", session.account.value!!.nickname)
    val tasksBefore = queued.size
    CloudSync.request(app)
    runQueued()
    assertEquals(1, requests.size)
    assertEquals(tasksBefore, queued.size)
    assertNotNull(db.idOf(db.uuid(trackId)))
  }

  // Signing out while an upload is in flight stops the batch, keeps the rows pending and schedules no retry.
  @Test fun signOutDuringUploadStopsBatchAndSchedulesNoRetry() {
    val started = java.util.concurrent.CountDownLatch(1)
    val release = java.util.concurrent.CountDownLatch(1)
    var blocking = false
    answer = { req ->
      when {
        req.method == HttpMethod.Post && req.url.encodedPath == "/v1/sync" -> {
          if (blocking) {
            started.countDown()
            release.await()
          }
          respond("", HttpStatusCode.NoContent)
        }
        req.method == HttpMethod.Get && req.url.encodedPath == "/v1/sync" ->
          json("""{"cursor":5,"more":false,"tracks":[],"groups":[],"waypoints":[]}""")
        else -> respond("", HttpStatusCode.NotFound)
      }
    }
    val acct = signIn(13, "戊", "+86 138****0013")
    assertEquals(SyncPermission.Enabled, CloudSync.onSignedIn(app, acct))
    runQueued()
    assertEquals(5L, prefs.getLong(PREF_SYNC_CURSOR, 0))
    val lastBefore = prefs.getLong(PREF_SYNC_LAST, 0)

    val first = db.importTrack(line, "第一条", emptyList(), 0)
    val second = db.importTrack(line, "第二条", emptyList(), 0)
    val loose = db.addWaypoint(null, 1500, 34.0, 108.0, null).also { db.updateWaypoint(it, "待传标注", "", null) }
    blocking = true
    queued.clear()
    CloudSync.request(app)
    val task = queued.single { !it.ran && !it.cancelled }
    task.ran = true
    val requestsBefore = requests.size
    val worker = Thread { task.task() }
    worker.start()
    assertTrue("upload did not start", started.await(5, java.util.concurrent.TimeUnit.SECONDS))

    runBlocking { session.signOut() }
    assertNull(session.account.value)
    release.countDown()
    worker.join(5_000)
    assertFalse("old batch still running", worker.isAlive)

    assertEquals(1, requests.drop(requestsBefore).count { it.method == HttpMethod.Post && it.url.encodedPath == "/v1/sync" })
    assertEquals(1, requests.size - requestsBefore)
    assertEquals(setOf("第一条", "第二条"), db.pendingTracks().map { it.name }.toSet())
    assertEquals(listOf("待传标注"), db.pendingWaypoints().map { it.name })
    assertEquals(5L, prefs.getLong(PREF_SYNC_CURSOR, 0))
    assertEquals(lastBefore, prefs.getLong(PREF_SYNC_LAST, 0))
    assertFalse(CloudSync.failed.value)
    assertFalse(prefs.getBoolean(PREF_SYNC, true))
    assertTrue(prefs.contains(PREF_SYNC_OWNER_ENV))
    assertEquals(listOf("第一条", "第二条"), db.tracks().map { it.name }.sorted())
    assertTrue(db.waypoints().any { it.id == loose && it.name == "待传标注" })
    assertTrue(db.waypoints(first).isEmpty())
    assertTrue(db.waypoints(second).isEmpty())

    val activeBefore = queued.count { !it.cancelled && !it.ran }
    CloudSync.request(app)
    runQueued()
    assertEquals(requests.size, requestsBefore + 1)
    assertEquals(activeBefore, queued.count { !it.cancelled && !it.ran })
  }

  // Offline failures keep local data, mark the status and retry later with fresh authorization.
  @Test fun offlineFailureKeepsPendingDataAndRetriesLater() {
    var online = false
    answer = { req ->
      if (!online) throw java.io.IOException("offline")
      when {
        req.method == HttpMethod.Post && req.url.encodedPath == "/v1/sync" -> respond("", HttpStatusCode.NoContent)
        req.method == HttpMethod.Get && req.url.encodedPath == "/v1/sync" ->
          json("""{"cursor":7,"more":false,"tracks":[],"groups":[],"waypoints":[]}""")
        else -> respond("", HttpStatusCode.NotFound)
      }
    }
    db.importTrack(line, "离线轨迹", emptyList(), 0)
    val acct = signIn(14, "己", "+86 138****0014")
    assertEquals(SyncPermission.Enabled, CloudSync.onSignedIn(app, acct))
    runQueued()

    assertTrue(CloudSync.failed.value)
    assertEquals(listOf("离线轨迹"), db.pendingTracks().map { it.name })
    assertEquals(0L, prefs.getLong(PREF_SYNC_CURSOR, 0))
    val retry = queued.last { !it.cancelled && !it.ran }
    assertEquals(300_000L, retry.delayMs)
    assertEquals(listOf("离线轨迹"), db.tracks().map { it.name })
    assertEquals(0L, prefs.getLong(PREF_SYNC_LAST, 0))

    online = true
    retry.ran = true
    retry.task()
    assertFalse(CloudSync.failed.value)
    assertEquals(emptyList<PendingTrack>(), db.pendingTracks())
    assertEquals(7L, prefs.getLong(PREF_SYNC_CURSOR, 0))
    assertTrue(prefs.getLong(PREF_SYNC_LAST, 0) > 0)
    assertTrue(requests.any { it.method == HttpMethod.Post && it.url.encodedPath == "/v1/sync" })
    assertTrue(requests.any { it.method == HttpMethod.Get && it.url.encodedPath == "/v1/sync" })
    assertTrue(queued.none { it !== retry && !it.cancelled && !it.ran })
  }

  // A definite session invalidation cancels the retry timer and no later foreground/background trigger schedules work.
  @Test fun explicitInvalidationCancelsScheduledRetryAndStopsScheduling() {
    answer = { throw java.io.IOException("offline") }
    db.importTrack(line, "待重试", emptyList(), 0)
    val acct = signIn(15, "庚", "+86 138****0015")
    assertEquals(SyncPermission.Enabled, CloudSync.onSignedIn(app, acct))
    runQueued()
    assertTrue(CloudSync.failed.value)
    val retry = queued.last { !it.cancelled && !it.ran }
    assertEquals(300_000L, retry.delayMs)

    runBlocking { session.invalidate(acct, SignOutReason.Remote) }

    assertNull(session.account.value)
    assertTrue(retry.cancelled)
    assertFalse(CloudSync.failed.value)
    assertFalse(prefs.getBoolean(PREF_SYNC, true))
    val requestsBefore = requests.size
    val queuedBefore = queued.size
    CloudSync.request(app)
    runQueued()
    assertEquals(requestsBefore, requests.size)
    assertEquals(queuedBefore, queued.size)
    assertEquals(listOf("待重试"), db.pendingTracks().map { it.name })
  }

  // Every batch, pull page and photo request asks the session for authorization at that request.
  @Test fun everySyncRequestCarriesCurrentAuthorizationAndPullsPhotos() {
    answer = { req ->
      when {
        req.method == HttpMethod.Post && req.url.encodedPath == "/v1/sync" -> respond("", HttpStatusCode.NoContent)
        req.method == HttpMethod.Get && req.url.encodedPath == "/v1/sync" ->
          json(
            """{"cursor":9,"more":false,"tracks":[],"groups":[],"waypoints":[{"id":"rw1","track":"","group":"","time":1000,"lat":34.0,"lon":108.0,"ele":10.0,"name":"远程标注","description":"","photo":"p1","deleted":false}]}""",
          )
        req.method == HttpMethod.Get && req.url.encodedPath == "/v1/sync/photos/p1" ->
          respond(byteArrayOf(1, 2, 3), HttpStatusCode.OK, headersOf(HttpHeaders.ContentType, "image/jpeg"))
        else -> respond("", HttpStatusCode.NotFound)
      }
    }
    db.importTrack(line, "本地轨迹", emptyList(), 0)
    db.addGroup("本地组")
    db.addWaypoint(null, 2000, 34.1, 108.1, null).also { db.updateWaypoint(it, "本地标注", "", null) }
    val acct = signIn(16, "辛", "+86 138****0016")
    assertEquals(SyncPermission.Enabled, CloudSync.onSignedIn(app, acct))
    runQueued()

    assertTrue(requests.isNotEmpty())
    assertTrue(requests.all { it.headers[HttpHeaders.Authorization] == "Bearer at1" })
    val paths = requests.map { it.method to it.url.encodedPath }
    assertTrue(paths.any { it == HttpMethod.Post to "/v1/sync" })
    assertTrue(paths.any { it == HttpMethod.Get to "/v1/sync" })
    assertTrue(paths.any { it == HttpMethod.Get to "/v1/sync/photos/p1" })
    val pulled = db.waypoints().single { it.name == "远程标注" }
    assertTrue(java.io.File(pulled.photo!!).isFile)
    assertEquals(9L, prefs.getLong(PREF_SYNC_CURSOR, 0))
  }

  // A pull page arriving after a switch is discarded whole: no remote rows, photo or cursor into the new account.
  @Test fun latePullPageAfterSwitchIsDiscardedBeforeWritesOrPhoto() {
    val started = java.util.concurrent.CountDownLatch(1)
    val release = java.util.concurrent.CountDownLatch(1)
    File(app.filesDir, "photos/sync-p1.jpg").delete()
    answer = { req ->
      when {
        req.method == HttpMethod.Get && req.url.encodedPath == "/v1/sync" -> {
          started.countDown()
          release.await()
          json(
            """{"cursor":50,"more":false,
              "tracks":[{"id":"remote-t","startedAt":500,"endedAt":600,"planned":false,"source":"","points":[],"name":"远程轨迹","datum":"WGS84","public":false,"deleted":false}],
              "groups":[{"id":"remote-g","name":"远程组","deleted":false}],
              "waypoints":[{"id":"remote-w","track":"remote-t","group":"remote-g","time":550,"lat":34.0,"lon":108.0,"name":"远程标注","description":"","photo":"p1","deleted":false}]}""",
          )
        }
        req.method == HttpMethod.Get && req.url.encodedPath == "/v1/sync/photos/p1" ->
          respond(byteArrayOf(1, 2, 3), HttpStatusCode.OK, headersOf(HttpHeaders.ContentType, "image/jpeg"))
        else -> respond("", HttpStatusCode.NotFound)
      }
    }
    val acctA = signIn(17, "壬", "+86 138****0017")
    assertEquals(SyncPermission.Enabled, CloudSync.onSignedIn(app, acctA))
    val local = db.importTrack(line, "本地已有", emptyList(), 0)
    val pending = db.pendingTracks().single()
    db.pushed("track", local, SYNC_ALL, pending.edits)
    queued.clear()
    CloudSync.request(app)
    val task = queued.last { !it.ran && !it.cancelled }
    task.ran = true
    val worker = Thread { task.task() }
    worker.start()
    assertTrue("pull did not start", started.await(5, java.util.concurrent.TimeUnit.SECONDS))

    val acctB = signIn(18, "癸", "+86 139****0018")
    assertEquals(
      SyncPermission.NeedsConsent(SyncConsentReason.DifferentAccount, SyncUploadScope(1, 0, 0, 0)),
      CloudSync.onSignedIn(app, acctB),
    )
    release.countDown()
    worker.join(5_000)
    assertFalse("old pull still running", worker.isAlive)

    assertEquals(1, requests.size)
    assertEquals(HttpMethod.Get, requests.single().method)
    assertNull(db.idOf("remote-t"))
    assertTrue(db.groups().none { it.name == "远程组" })
    assertTrue(db.waypoints().none { it.name == "远程标注" })
    assertFalse(File(app.filesDir, "photos/sync-p1.jpg").exists())
    assertEquals(0L, prefs.getLong(PREF_SYNC_CURSOR, 0))
    assertEquals(0L, prefs.getLong(PREF_SYNC_LAST, 0))
    assertFalse(CloudSync.failed.value)
    assertEquals(listOf("本地已有"), db.tracks().map { it.name })
    assertEquals(18L, session.account.value!!.id)
  }

  // A photo download finishing after a switch writes neither its file nor the 标注/cursor into the new account.
  @Test fun latePhotoDownloadAfterSwitchWritesNothing() {
    val photoStarted = java.util.concurrent.CountDownLatch(1)
    val release = java.util.concurrent.CountDownLatch(1)
    File(app.filesDir, "photos/sync-p1.jpg").delete()
    answer = { req ->
      when {
        req.method == HttpMethod.Get && req.url.encodedPath == "/v1/sync" ->
          json(
            """{"cursor":50,"more":false,"tracks":[],"groups":[],"waypoints":[{"id":"remote-w","track":"","group":"","time":550,"lat":34.0,"lon":108.0,"name":"远程标注","description":"","photo":"p1","deleted":false}]}""",
          )
        req.method == HttpMethod.Get && req.url.encodedPath == "/v1/sync/photos/p1" -> {
          photoStarted.countDown()
          release.await()
          respond(byteArrayOf(1, 2, 3), HttpStatusCode.OK, headersOf(HttpHeaders.ContentType, "image/jpeg"))
        }
        else -> respond("", HttpStatusCode.NotFound)
      }
    }
    val acctA = signIn(19, "子", "+86 138****0019")
    assertEquals(SyncPermission.Enabled, CloudSync.onSignedIn(app, acctA))
    val task = queued.last { !it.ran && !it.cancelled }
    task.ran = true
    val worker = Thread { task.task() }
    worker.start()
    assertTrue("photo download did not start", photoStarted.await(5, java.util.concurrent.TimeUnit.SECONDS))

    val acctB = signIn(20, "丑", "+86 139****0020")
    assertEquals(
      SyncPermission.NeedsConsent(SyncConsentReason.DifferentAccount, SyncUploadScope(0, 0, 0, 0)),
      CloudSync.onSignedIn(app, acctB),
    )
    release.countDown()
    worker.join(5_000)
    assertFalse("old pull still running", worker.isAlive)

    assertEquals(
      listOf(HttpMethod.Get to "/v1/sync", HttpMethod.Get to "/v1/sync/photos/p1"),
      requests.map { it.method to it.url.encodedPath },
    )
    assertTrue(db.waypoints().none { it.name == "远程标注" })
    assertFalse(File(app.filesDir, "photos/sync-p1.jpg").exists())
    assertEquals(0L, prefs.getLong(PREF_SYNC_CURSOR, 0))
    assertEquals(0L, prefs.getLong(PREF_SYNC_LAST, 0))
    assertFalse(CloudSync.failed.value)
    assertEquals(20L, session.account.value!!.id)
  }

  // Consenting on mobile data still respects the Wi-Fi-only photo policy and keeps the unsent photo association.
  @Test fun meteredNetworkKeepsPendingPhotoAndDefaultWifiPolicy() {
    val trackId = seedLegacy(withPhoto = true)
    prefs.edit().putBoolean(PREF_SYNC_MOBILE_PHOTOS, false).commit()
    val mobile = ShadowNetworkInfo.newInstance(NetworkInfo.DetailedState.CONNECTED, ConnectivityManager.TYPE_MOBILE, 0, true, true)
    val cm = shadowOf(app.getSystemService(ConnectivityManager::class.java))
    cm.setActiveNetworkInfo(mobile)
    cm.setDefaultNetworkActive(true)
    val afterValues = mutableListOf<String?>()
    answer = { req ->
      when {
        req.method == HttpMethod.Post && req.url.encodedPath == "/v1/sync" -> respond("", HttpStatusCode.NoContent)
        req.method == HttpMethod.Get && req.url.encodedPath == "/v1/sync" -> {
          afterValues += req.url.parameters["after"]
          json("""{"cursor":20,"more":false,"tracks":[],"groups":[],"waypoints":[]}""")
        }
        else -> respond("", HttpStatusCode.NotFound)
      }
    }
    val acct = signIn(21, "寅", "+86 138****0021")
    assertEquals(SyncPermission.NeedsConsent(SyncConsentReason.LegacyPhone, SyncUploadScope(1, 2, 1, 0)), CloudSync.onSignedIn(app, acct))
    assertEquals(SyncPermission.Enabled, CloudSync.consent(app, acct))
    runQueued()

    assertEquals(false, prefs.getBoolean(PREF_SYNC_MOBILE_PHOTOS, true))
    assertTrue(requests.none { it.method == HttpMethod.Post && it.url.encodedPath == "/v1/sync/photos" })
    assertEquals(listOf("0"), afterValues)
    assertEquals(20L, prefs.getLong(PREF_SYNC_CURSOR, 0))
    assertFalse(db.isPublic(trackId))
    assertEquals(emptyList<PendingTrack>(), db.pendingTracks())
    val pending = db.pendingWaypoints().single()
    assertEquals("旧标注改名", pending.name)
    assertTrue(pending.synced)
    assertEquals(SYNC_PHOTO, pending.dirty)
    assertNotNull(pending.photo)
    assertTrue(File(pending.photo!!).isFile)
    assertNull(pending.photoId)
    assertTrue(db.waypoints().any { it.name == "旧标注改名" && it.photo == pending.photo })
    assertTrue(db.waypoints().any { it.name == "离线标注" })
  }

  // Sync and a team token request racing on one expired session share the one refresh and both use the new token.
  @Test fun syncAndTeamTokenRequestShareOneRefresh() {
    polarisServer.store.value = cachedTokens("at1", "rt1", expiresAt = 0)
    val tokenStarted = java.util.concurrent.CountDownLatch(1)
    val release = java.util.concurrent.CountDownLatch(1)
    polarisServer.handlers["/token"] = {
      tokenStarted.countDown()
      release.await()
      respond(
        """{"access_token":"at2","refresh_token":"rt2","id_token":"id2","token_type":"Bearer","expires_in":600}""",
        HttpStatusCode.OK, headersOf(HttpHeaders.ContentType, "application/json"),
      )
    }
    answer = { req ->
      when {
        req.method == HttpMethod.Post && req.url.encodedPath == "/v1/sync" -> respond("", HttpStatusCode.NoContent)
        req.method == HttpMethod.Get && req.url.encodedPath == "/v1/sync" ->
          json("""{"cursor":8,"more":false,"tracks":[],"groups":[],"waypoints":[]}""")
        else -> respond("", HttpStatusCode.NotFound)
      }
    }
    db.importTrack(line, "并发轨迹", emptyList(), 0)
    val acct = signIn(22, "壬", "+86 138****0022")
    assertEquals(SyncPermission.Enabled, CloudSync.onSignedIn(app, acct))
    val task = queued.last { !it.ran && !it.cancelled }
    task.ran = true
    val worker = Thread { task.task() }
    worker.start()
    assertTrue("refresh did not start", tokenStarted.await(5, java.util.concurrent.TimeUnit.SECONDS))
    var teamToken: String? = null
    val team = Thread { teamToken = runBlocking { acct.token() } }
    team.start()
    Thread.sleep(150)
    release.countDown()
    worker.join(5_000)
    team.join(5_000)
    assertFalse(worker.isAlive)
    assertFalse(team.isAlive)

    assertEquals(1, polarisServer.forms.count { it.first == "/token" })
    assertEquals("at2", teamToken)
    assertTrue(requests.isNotEmpty())
    assertTrue(requests.all { it.headers[HttpHeaders.Authorization] == "Bearer at2" })
    assertEquals(emptyList<PendingTrack>(), db.pendingTracks())
    assertEquals(8L, prefs.getLong(PREF_SYNC_CURSOR, 0))
  }

  // A stale account_deleted response from the previous account must not forget or stop the newly signed-in one.
  @Test fun staleAccountForgetDoesNotAffectTheNewAccountsSessionOrSyncState() {
    val acctA = signIn(24, "甲", "+86 138****0024")
    assertEquals(SyncPermission.Enabled, CloudSync.onSignedIn(app, acctA))
    val acctB = signIn(25, "乙", "+86 139****0025")
    assertEquals(
      SyncPermission.NeedsConsent(SyncConsentReason.DifferentAccount, SyncUploadScope(0, 0, 0, 0)),
      CloudSync.onSignedIn(app, acctB),
    )
    assertEquals(SyncPermission.Enabled, CloudSync.consent(app, acctB))
    val queuedForB = queued.lastOrNull { !it.ran && !it.cancelled }
    assertNotNull(queuedForB)

    CloudSync.forget(app, acctA)

    assertEquals(acctB, session.account.value)
    assertEquals("at1", runBlocking { acctB.token() })
    assertTrue(prefs.getBoolean(PREF_SYNC, false))
    assertFalse(prefs.getBoolean(PREF_SYNC_DELETED, false))
    assertEquals(SyncOwnership(ENV, 25), CloudSync.ownership(app))
    assertFalse(queuedForB!!.cancelled)
  }

  // A confirmed account_deleted result from the server stops uploading, keeps the local data and
  // ownership fact for 05's reopen consent, clears the account association, and schedules no retry.
  @Test fun accountDeletedResultStopsSyncAndClearsAssociation() {
    answer = { respond("""{"error":"account_deleted"}""", HttpStatusCode.Unauthorized, headersOf(HttpHeaders.ContentType, "application/json")) }
    db.importTrack(line, "本机轨迹", emptyList(), 0)
    val acct = signIn(23, "癸", "+86 138****0023")
    assertEquals(SyncPermission.Enabled, CloudSync.onSignedIn(app, acct))
    val task = queued.last { !it.ran && !it.cancelled }
    task.ran = true
    task.task()

    assertFalse(CloudSync.failed.value)
    assertFalse(prefs.getBoolean(PREF_SYNC, true))
    assertTrue(prefs.getBoolean(PREF_SYNC_DELETED, false))
    assertEquals(SyncOwnership(ENV, 23), CloudSync.ownership(app))
    assertEquals(listOf("本机轨迹"), db.pendingTracks().map { it.name })
    assertNull(session.account.value)
    assertTrue(queued.none { !it.cancelled && !it.ran })
    val requestsBefore = requests.size
    val queuedBefore = queued.size
    CloudSync.request(app)
    runQueued()
    assertEquals(requestsBefore, requests.size)
    assertEquals(queuedBefore, queued.size)
  }

  private companion object {
    const val ENV = "https://api.test|https://auth.test"
  }
}

private class TestTokenStore(var value: String? = null) : TokenStore {
  override fun read() = value
  override fun write(value: String?) { this.value = value }
}

private class FakePolaris {
  val forms = mutableListOf<Pair<String, Map<String, String>>>()
  var handlers = mutableMapOf<String, suspend MockRequestHandleScope.(Map<String, String>) -> HttpResponseData>()
  var store = TestTokenStore()
  val engine = MockEngine { req ->
    val body = (req.body as? OutgoingContent.ByteArrayContent)?.bytes()?.decodeToString().orEmpty()
    val form = parseQueryString(body).entries().associate { it.key to it.value.firstOrNull().orEmpty() }
    forms += req.url.encodedPath to form
    handlers[req.url.encodedPath]?.invoke(this, form) ?: respond("", HttpStatusCode.NotFound)
  }
  fun auth() = Polaris(PolarisConfig(issuer = "https://auth.test", clientId = "trail"), store, HttpClient(engine))
}

private class MemoryAccountCache(var value: CachedAccount? = null) : AccountCache {
  override fun read() = value
  override fun write(account: CachedAccount?) { value = account }
}
