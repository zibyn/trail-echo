package com.starsdom.trail.track

// 同步 (spec §2.12): 轨迹, 标注组 and 标注 of the logged-in account, once 开启同步. Push what changed here (only the
// attributes that changed: the server keeps the last write of each), then pull what changed there. Runs on
// opening the app, after a recording ends and a few seconds after any change (TrackDb). Photos go up only
// on an unmetered network unless the user allows mobile data; over the 1 GB quota they stay on the phone.

import android.content.Context
import android.content.SharedPreferences
import android.net.ConnectivityManager
import android.net.Uri
import android.util.Log
import com.starsdom.trail.OfflineError
import com.starsdom.trail.account.Account
import com.starsdom.trail.account.AccountRuntime
import com.starsdom.trail.account.AccountSession
import com.starsdom.trail.account.SignOutReason
import com.starsdom.trail.net.client.BaseApi
import com.starsdom.trail.net.model.DatumDto
import com.starsdom.trail.net.model.SyncChangesDto
import com.starsdom.trail.net.model.SyncDto
import com.starsdom.trail.net.model.SyncGroupChangeDto
import com.starsdom.trail.net.model.SyncPointDto
import com.starsdom.trail.net.model.SyncTrackChangeDto
import com.starsdom.trail.net.model.SyncWaypointChangeDto
import com.starsdom.trail.net.option
import com.starsdom.trail.net.orNull
import com.starsdom.trail.offline.trailClient
import com.starsdom.trail.team.shrinkPhoto
import de.quati.kotlin.util.Option
import io.ktor.client.statement.bodyAsBytes
import io.ktor.util.reflect.typeInfo
import java.io.File
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.launch
import kotlinx.coroutines.runBlocking

/** SharedPreferences: 同步 on; the account it last synced (another one uploads everything again); the pull cursor; photos on mobile data too. */
const val PREF_SYNC = "sync"
/** Pre-Polaris ownership: a bare phone number. Kept until the user confirms where that data may go. */
const val PREF_SYNC_ACCOUNT = "sync_account"
/** Who the phone's sync data belongs to: environment and numeric 山应 id (spec §2.12, ticket 05). */
const val PREF_SYNC_OWNER_ENV = "sync_owner_env"
const val PREF_SYNC_OWNER_ID = "sync_owner_id"
/** A deletion happened while this phone held sync data: reopening needs consent before uploading it again. */
const val PREF_SYNC_DELETED = "sync_deleted"
const val PREF_SYNC_CURSOR = "sync_cursor"
const val PREF_SYNC_MOBILE_PHOTOS = "sync_mobile_photos"
/** When a sync last got through (ms), for the 状态条. */
const val PREF_SYNC_LAST = "sync_last"

/** The account whose data this phone's sync belongs to. */
data class SyncOwnership(val environment: String, val accountId: Long)

/** Why sync waits for consent before any upload, pull, cursor reset or photo change. */
enum class SyncConsentReason { LegacyPhone, DifferentAccount, DeletedAccount, UnknownOwner }

/** Local content that confirming sync under a target account will upload. */
data class SyncUploadScope(val tracks: Int, val waypoints: Int, val photos: Int, val groups: Int)

/** Observable sync permission for an account. */
sealed interface SyncPermission {
  data object Off : SyncPermission
  data object Enabled : SyncPermission
  data class NeedsConsent(val reason: SyncConsentReason, val upload: SyncUploadScope) : SyncPermission
}

/** What the user sees before allowing sync under [account]. */
data class SyncConsent(val account: Account, val reason: SyncConsentReason, val upload: SyncUploadScope)

/** Test seam for the process's account session, business HTTP, SQLite and scheduler. */
internal class SyncEnv(
  val session: (Context) -> AccountSession,
  val api: (Context) -> BaseApi,
  val db: (Context) -> TrackDb,
  val schedule: (Long, () -> Unit) -> () -> Unit,
)

/**
 * TrackDb dirty bits: which attributes changed since the last push. A 轨迹 has name, datum and public (公开轨迹, §2.8),
 * a 标注 name, description, photo and group (its 标注组), a 标注组 its name.
 */
const val SYNC_NAME = 1
const val SYNC_DATUM = 2
const val SYNC_PUBLIC = 4
const val SYNC_DESCRIPTION = 2
const val SYNC_PHOTO = 4
const val SYNC_GROUP = 8
const val SYNC_ALL = 15
/** The bits a 轨迹 has. */
const val SYNC_TRACK = SYNC_NAME or SYNC_DATUM or SYNC_PUBLIC


/** A 轨迹 as the server has it (openapi.yaml SyncTrack); [name] null for a recording shown by its start time. */
data class SyncTrack(
  val uuid: String, val startedAt: Long, val endedAt: Long, val planned: Boolean, val points: List<SyncPoint>,
  val name: String?, val datum: Datum, val public: Boolean, val deleted: Boolean, val source: String? = null,
)

/** A 标注组 as the server has it. */
data class SyncGroup(val uuid: String, val name: String, val deleted: Boolean)

/** A 标注 as the server has it; [track] is its 轨迹's uuid, [group] its 标注组's, [photo] the server's photo id (null: none). */
data class SyncWaypoint(
  val uuid: String, val track: String?, val group: String?, val timeMs: Long, val lat: Double, val lon: Double, val ele: Double?,
  val name: String, val description: String, val photo: String?, val deleted: Boolean,
)

/** A local 轨迹 with changes to push: [synced] false means the server has never seen it. */
data class PendingTrack(
  val id: Long, val uuid: String, val synced: Boolean, val dirty: Int, val edits: Int,
  val startedAt: Long, val endedAt: Long, val planned: Boolean, val name: String?, val datum: String, val public: Boolean,
  val deleted: Boolean, val source: String? = null,
)

/** A local 标注 with changes to push; [photo] the file, [photoId] the server's id for it ('' = stays local, null = not uploaded). */
data class PendingWaypoint(
  val id: Long, val uuid: String, val synced: Boolean, val dirty: Int, val edits: Int, val deleted: Boolean,
  val track: String?, val group: String?, val timeMs: Long, val lat: Double, val lon: Double, val ele: Double?,
  val name: String, val description: String, val photo: String?, val photoId: String?,
)

/** A local 标注组 with changes to push. */
data class PendingGroup(val id: Long, val uuid: String, val synced: Boolean, val dirty: Int, val edits: Int, val name: String, val deleted: Boolean)

/** The SyncGroupChange for [g], and the dirty bits it carries. */
fun groupChange(g: PendingGroup): Pair<SyncGroupChangeDto, Int> {
  if (g.deleted) return SyncGroupChangeDto(g.uuid, deleted = Option.Some(true)) to 0
  val bits = (if (g.synced) g.dirty else SYNC_ALL) and SYNC_NAME
  return SyncGroupChangeDto(g.uuid, name = g.name.takeIf { bits != 0 }.option()) to bits
}

/** The SyncTrackChange for [t] ([points] when the server has never seen it), and the dirty bits it carries. */
fun trackChange(t: PendingTrack, points: List<SyncPoint>?): Pair<SyncTrackChangeDto, Int> {
  if (t.deleted) return SyncTrackChangeDto(t.uuid, deleted = Option.Some(true)) to 0
  val bits = (if (t.synced) t.dirty else SYNC_ALL) and SYNC_TRACK
  val new = !t.synced
  return SyncTrackChangeDto(
    t.uuid,
    startedAt = t.startedAt.takeIf { new }.option(),
    endedAt = t.endedAt.takeIf { new }.option(),
    planned = t.planned.takeIf { new }.option(),
    points = points.orEmpty().map { it.toDto() }.takeIf { new }.option(),
    source = t.source.takeIf { new }.option(),
    name = t.name.orEmpty().takeIf { bits and SYNC_NAME != 0 }.option(),
    datum = DatumDto.fromSerial(t.datum).takeIf { bits and SYNC_DATUM != 0 }.option(),
    public = t.public.takeIf { bits and SYNC_PUBLIC != 0 }.option(),
  ) to bits
}

/**
 * The SyncWaypointChange for [w], and the dirty bits it carries: a photo not uploaded yet (no Wi-Fi) stays
 * dirty and goes with a later push.
 */
fun waypointChange(w: PendingWaypoint): Pair<SyncWaypointChangeDto, Int> {
  if (w.deleted) return SyncWaypointChangeDto(w.uuid, deleted = Option.Some(true)) to 0
  var bits = if (w.synced) w.dirty else SYNC_ALL
  val photo = if (w.photo == null) "" else w.photoId
  if (photo == null) bits = bits and SYNC_PHOTO.inv()
  val new = !w.synced
  return SyncWaypointChangeDto(
    w.uuid,
    track = w.track.takeIf { new }.option(),
    time = w.timeMs.takeIf { new }.option(),
    lat = w.lat.takeIf { new }.option(),
    lon = w.lon.takeIf { new }.option(),
    ele = w.ele.takeIf { new }.option(),
    name = w.name.takeIf { bits and SYNC_NAME != 0 }.option(),
    description = w.description.takeIf { bits and SYNC_DESCRIPTION != 0 }.option(),
    photo = photo.takeIf { bits and SYNC_PHOTO != 0 }.option(),
    group = w.group.orEmpty().takeIf { bits and SYNC_GROUP != 0 }.option(),
  ) to bits
}

fun syncChanges(tracks: List<SyncTrackChangeDto>, waypoints: List<SyncWaypointChangeDto>, groups: List<SyncGroupChangeDto> = emptyList()) =
  SyncChangesDto(tracks, Option.Some(groups), waypoints)

/** One pull (openapi.yaml Sync): what changed, the cursor to ask from next, and whether there is more. */
data class SyncPage(val cursor: Long, val more: Boolean, val tracks: List<SyncTrack>, val groups: List<SyncGroup>, val waypoints: List<SyncWaypoint>)

/** The server's empty strings are this app's nulls. */
fun SyncDto.toPage() = SyncPage(
  cursor, more,
  tracks.map { t ->
    SyncTrack(
      t.id, t.startedAt, t.endedAt, t.planned, t.points.map { it.toSyncPoint() },
      t.name.ifEmpty { null }, Datum.valueOf(t.datum.value), t.public, t.deleted, t.source.ifEmpty { null },
    )
  },
  groups.map { SyncGroup(it.id, it.name, it.deleted) },
  waypoints.map { w ->
    SyncWaypoint(
      w.id, w.track.ifEmpty { null }, w.group.ifEmpty { null }, w.time, w.lat, w.lon, w.ele.orNull(), w.name, w.description,
      w.photo.ifEmpty { null }, w.deleted,
    )
  },
)

/** Runs 同步 one at a time on its own thread; [changes] ticks when a pull changed local data. */
object CloudSync {
  private val exec = Executors.newSingleThreadScheduledExecutor()
  private var next: (() -> Unit)? = null
  private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Unconfined)
  private var boundSession: AccountSession? = null
  private var boundContext: Context? = null
  private var boundAccount: Account? = null
  private var bindJob: Job? = null
  @Volatile private var stopGeneration = 0L
  private val productionEnv = SyncEnv(
    session = { AccountRuntime.session(it) },
    api = { ctx -> trailClient(ctx.getSharedPreferences("prefs", Context.MODE_PRIVATE), quiet = true) },
    db = { TrackDb.get(it) },
    schedule = { delayMs, task ->
      val future = exec.schedule(task, delayMs, TimeUnit.MILLISECONDS)
      ({ future.cancel(false) })
    },
  )
  internal var env: SyncEnv = productionEnv
  val changes = MutableStateFlow(0)
  /** The last sync didn't get through (状态条); the app asks again when back online. */
  val failed = MutableStateFlow(false)

  /** No sync starts before this (ms): a 标注 whose 撤销 is still on offer stays off the server (§9.1). */
  @Volatile private var heldUntil = 0L

  internal fun resetForTest() {
    synchronized(this) {
      next?.invoke(); next = null
      bindJob?.cancel(); bindJob = null
      boundSession = null; boundContext = null; boundAccount = null
      stopGeneration++
    }
    failed.value = false
    changes.value = 0
    heldUntil = 0L
  }

  private class SyncStopped : Exception()
  private class AccountDeleted(val account: Account) : Exception()

  /**
   * Watches the process's account session: an explicit sign-out or account switch stops the current batch and cancels
   * scheduled work, while a profile refresh of the same session keeps it running.
   */
  private fun bind(session: AccountSession, context: Context) {
    synchronized(this) {
      if (boundSession === session) { boundContext = context.applicationContext; return }
      bindJob?.cancel()
      boundSession = session
      boundContext = context.applicationContext
      boundAccount = session.account.value
      bindJob = scope.launch {
        session.account.collect { next ->
          var changed = false
          synchronized(this@CloudSync) {
            if (boundSession === session) {
              val previous = boundAccount
              boundAccount = next
              changed = !(previous != null && next != null && previous.sameSession(next)) && !(previous == null && next == null)
            }
          }
          if (changed) {
            boundContext?.let { prefsOf(it).edit().putBoolean(PREF_SYNC, false).apply() }
            stop()
          }
        }
      }
    }
  }

  /** Stops the current batch at its next boundary and cancels waiting work (explicit sign-out, switch, sync off). */
  fun stop() {
    synchronized(this) {
      stopGeneration++
      next?.invoke(); next = null
    }
    failed.value = false
  }

  private fun prefsOf(context: Context) = context.getSharedPreferences("prefs", Context.MODE_PRIVATE)

  private fun ownerOf(prefs: SharedPreferences): SyncOwnership? {
    if (!prefs.contains(PREF_SYNC_OWNER_ENV) && !prefs.contains(PREF_SYNC_OWNER_ID)) return null
    if (!prefs.contains(PREF_SYNC_OWNER_ENV) || !prefs.contains(PREF_SYNC_OWNER_ID)) return null
    val environment = prefs.getString(PREF_SYNC_OWNER_ENV, null) ?: return null
    val id = prefs.getLong(PREF_SYNC_OWNER_ID, 0L)
    return if (environment.isNotEmpty() && id > 0) SyncOwnership(environment, id) else null
  }

  /** Why [account] may not sync the local data without asking; null when ownership is proven or the install is new. */
  private fun consentReason(prefs: SharedPreferences, db: TrackDb, account: Account): SyncConsentReason? {
    if (prefs.contains(PREF_SYNC_ACCOUNT)) return SyncConsentReason.LegacyPhone
    if (prefs.getBoolean(PREF_SYNC_DELETED, false)) return SyncConsentReason.DeletedAccount
    if (prefs.contains(PREF_SYNC_OWNER_ENV) || prefs.contains(PREF_SYNC_OWNER_ID)) {
      val owner = ownerOf(prefs) ?: return SyncConsentReason.UnknownOwner
      if (owner.environment != account.environment || owner.accountId != account.id) return SyncConsentReason.DifferentAccount
      return null
    }
    if (prefs.getLong(PREF_SYNC_CURSOR, 0L) != 0L || db.hasSyncedData()) return SyncConsentReason.UnknownOwner
    return null
  }

  /** Who this phone's sync data belongs to, if marked. */
  fun ownership(context: Context): SyncOwnership? = ownerOf(prefsOf(context))

  /** Observable permission for [account]: nothing syncs unless this says [SyncPermission.Enabled]. */
  fun permission(context: Context, account: Account?): SyncPermission {
    if (account == null) return SyncPermission.Off
    val prefs = prefsOf(context)
    val db = env.db(context)
    consentReason(prefs, db, account)?.let { return SyncPermission.NeedsConsent(it, db.uploadScope()) }
    val owner = ownerOf(prefs)
    val proven = owner != null && owner.environment == account.environment && owner.accountId == account.id
    return if (proven && prefs.getBoolean(PREF_SYNC, false)) SyncPermission.Enabled else SyncPermission.Off
  }

  /**
   * A successful sign-in: a new install's first login or the proven same account keeps auto-sync; anything else stays
   * off until the user sees the target account and upload scope and consents.
   */
  fun onSignedIn(context: Context, account: Account): SyncPermission {
    val prefs = prefsOf(context)
    val db = env.db(context)
    val session = env.session(context)
    bind(session, context)
    if (!account.sameSession(session.account.value)) return SyncPermission.Off
    stop()
    consentReason(prefs, db, account)?.let { reason ->
      prefs.edit().putBoolean(PREF_SYNC, false).apply()
      return SyncPermission.NeedsConsent(reason, db.uploadScope())
    }
    val owner = ownerOf(prefs)
    val proven = owner != null && owner.environment == account.environment && owner.accountId == account.id
    if (proven) {
      prefs.edit().putBoolean(PREF_SYNC, true).apply()
      request(context)
      return SyncPermission.Enabled
    }
    // No ownership yet and no synced data on this phone: a new install's first login.
    prefs.edit()
      .putString(PREF_SYNC_OWNER_ENV, account.environment)
      .putLong(PREF_SYNC_OWNER_ID, account.id)
      .remove(PREF_SYNC_ACCOUNT)
      .remove(PREF_SYNC_DELETED)
      .putBoolean(PREF_SYNC, true)
      .putLong(PREF_SYNC_CURSOR, 0L)
      .remove(PREF_SYNC_LAST)
      .apply()
    db.resetSync()
    request(context)
    return SyncPermission.Enabled
  }

  /** Syncs in [delayMs] (or once [hold] ends), replacing a sync already waiting (edits in a row sync once). Does nothing unless 同步 is on. */
  @Synchronized
  fun request(context: Context, delayMs: Long = 0) {
    val app = context.applicationContext
    val prefs = prefsOf(app)
    val allowed = prefs.getBoolean(PREF_SYNC, false) &&
      !prefs.contains(PREF_SYNC_ACCOUNT) &&
      !prefs.getBoolean(PREF_SYNC_DELETED, false) &&
      ownerOf(prefs) != null
    if (!allowed) { next?.invoke(); next = null; return }
    val session = env.session(app)
    bind(session, app)
    val account = session.account.value
    val owner = ownerOf(prefs)!!
    if (account == null || owner.environment != account.environment || owner.accountId != account.id) {
      next?.invoke(); next = null
      return
    }
    next?.invoke()
    val token = stopGeneration
    // ponytail: a sync already running when the hold starts still takes what it finds.
    next = env.schedule(maxOf(delayMs, heldUntil - System.currentTimeMillis())) { runTask(app, token) }
  }

  private fun runTask(app: Context, token: Long) {
    if (token != stopGeneration) return
    try {
      run(app, token)
      if (token == stopGeneration) failed.value = false
    } catch (_: SyncStopped) {
      failed.value = false
    } catch (e: AccountDeleted) {
      if (token == stopGeneration) {
        // The server explicitly said this account was deleted: stop uploading, keep local records and the
        // ownership fact for 05's reopen consent, and clear the account association. No retry.
        forget(app, e.account)
        scope.launch { env.session(app).invalidate(e.account, SignOutReason.Remote) }
      }
    } catch (e: Throwable) {
      if (token != stopGeneration) return
      val session = env.session(app)
      val prefs = prefsOf(app)
      val current = session.account.value
      val owner = ownerOf(prefs)
      val stillAllowed = prefs.getBoolean(PREF_SYNC, false) && current != null && owner != null &&
        current.environment == owner.environment && current.id == owner.accountId &&
        !prefs.contains(PREF_SYNC_ACCOUNT) && !prefs.getBoolean(PREF_SYNC_DELETED, false)
      if (!stillAllowed) { failed.value = false; return }
      Log.w("sync", "sync failed", e)
      failed.value = true
      // Again in 5 minutes (or when back online).
      request(app, 300_000)
    }
  }

  /** Keeps syncs off for [ms], then syncs. */
  fun hold(context: Context, ms: Long) {
    heldUntil = System.currentTimeMillis() + ms
    request(context, ms)
  }

  /** The user saw the target account and upload scope and confirms: initialize sync for it once. */
  fun consent(context: Context, account: Account): SyncPermission {
    val prefs = prefsOf(context)
    val db = env.db(context)
    val session = env.session(context)
    bind(session, context)
    if (!account.sameSession(session.account.value)) return SyncPermission.Off
    val reason = consentReason(prefs, db, account)
    val owner = ownerOf(prefs)
    val proven = reason == null && owner != null && owner.environment == account.environment && owner.accountId == account.id
    if (proven) {
      val wasEnabled = prefs.getBoolean(PREF_SYNC, false)
      prefs.edit().putBoolean(PREF_SYNC, true).apply()
      if (!wasEnabled) request(context)
      return SyncPermission.Enabled
    }
    prefs.edit()
      .putString(PREF_SYNC_OWNER_ENV, account.environment)
      .putLong(PREF_SYNC_OWNER_ID, account.id)
      .remove(PREF_SYNC_ACCOUNT)
      .remove(PREF_SYNC_DELETED)
      .putLong(PREF_SYNC_CURSOR, 0L)
      .remove(PREF_SYNC_LAST)
      .putBoolean(PREF_SYNC, true)
      .apply()
    db.resetSync()
    request(context)
    return SyncPermission.Enabled
  }

  /** The account page's 同步 switch: on needs proven ownership (or consent); off stops scheduling and keeps local data. */
  fun setEnabled(context: Context, account: Account, on: Boolean): SyncPermission {
    val session = env.session(context)
    bind(session, context)
    if (!account.sameSession(session.account.value)) return SyncPermission.Off
    val prefs = prefsOf(context)
    if (!on) {
      prefs.edit().putBoolean(PREF_SYNC, false).apply()
      stop()
      return SyncPermission.Off
    }
    val db = env.db(context)
    consentReason(prefs, db, account)?.let { reason ->
      prefs.edit().putBoolean(PREF_SYNC, false).apply()
      return SyncPermission.NeedsConsent(reason, db.uploadScope())
    }
    val owner = ownerOf(prefs)
    val proven = owner != null && owner.environment == account.environment && owner.accountId == account.id
    if (!proven) {
      prefs.edit().putBoolean(PREF_SYNC, false).apply()
      return SyncPermission.NeedsConsent(SyncConsentReason.UnknownOwner, db.uploadScope())
    }
    val wasEnabled = prefs.getBoolean(PREF_SYNC, false)
    prefs.edit().putBoolean(PREF_SYNC, true).apply()
    if (!wasEnabled) request(context)
    return SyncPermission.Enabled
  }

  /** 注销账号 done: keep the local records and the ownership fact, but ask before ever uploading them again. */
  fun forget(context: Context, account: Account) {
    if (!account.sameSession(env.session(context).account.value)) return
    val prefs = prefsOf(context)
    prefs.edit().putBoolean(PREF_SYNC, false).putBoolean(PREF_SYNC_DELETED, true).remove(PREF_SYNC_LAST).apply()
    stop()
  }

  private fun checkActive(ctx: Context, account: Account, token: Long) {
    if (token != stopGeneration) throw SyncStopped()
    if (!account.sameSession(env.session(ctx).account.value)) throw SyncStopped()
    if (permission(ctx, account) != SyncPermission.Enabled) throw SyncStopped()
  }

  private fun run(ctx: Context, token: Long) {
    val prefs = prefsOf(ctx)
    if (!prefs.getBoolean(PREF_SYNC, false)) return
    val session = env.session(ctx)
    bind(session, ctx)
    val account = session.account.value ?: return
    if (permission(ctx, account) != SyncPermission.Enabled) return
    checkActive(ctx, account, token)
    val api = env.api(ctx)
    val db = env.db(ctx)
    try {
      runBlocking {
        push(ctx, prefs, api, account, db, token)
        pull(ctx, prefs, api, account, db, token)
      }
    } catch (e: OfflineError) {
      if (e.code == "account_deleted") throw AccountDeleted(account)
      throw e
    }
    checkActive(ctx, account, token)
    prefs.edit().putLong(PREF_SYNC_LAST, System.currentTimeMillis()).apply()
  }

  private suspend fun push(ctx: Context, prefs: SharedPreferences, api: BaseApi, account: Account, db: TrackDb, token: Long) {
    // One request per track: a new one carries all its points. Each request takes a live token for the account.
    for (t in db.pendingTracks()) {
      checkActive(ctx, account, token)
      val (change, bits) = trackChange(t, if (t.synced) null else db.rawPoints(t.id))
      val auth = account.auth()
      checkActive(ctx, account, token)
      api.postSync(syncChangesDto = syncChanges(listOf(change), emptyList()), block = auth)
      checkActive(ctx, account, token)
      if (t.deleted) db.purgeTrack(t.id) else db.pushed("track", t.id, bits, t.edits)
    }
    // Before the 标注 that name them.
    val groups = db.pendingGroups().map { it to groupChange(it) }
    if (groups.isNotEmpty()) {
      checkActive(ctx, account, token)
      val auth = account.auth()
      checkActive(ctx, account, token)
      api.postSync(syncChangesDto = syncChanges(emptyList(), emptyList(), groups.map { it.second.first }), block = auth)
      checkActive(ctx, account, token)
    }
    for ((g, c) in groups) {
      checkActive(ctx, account, token)
      if (g.deleted) db.purgeGroup(g.id) else db.pushed("waypoint_group", g.id, c.second, g.edits)
    }
    val unmetered = !ctx.getSystemService(ConnectivityManager::class.java).isActiveNetworkMetered
    if (unmetered || prefs.getBoolean(PREF_SYNC_MOBILE_PHOTOS, false)) {
      for (w in db.pendingWaypoints()) if (!w.deleted && w.photo != null && w.photoId == null) {
        checkActive(ctx, account, token)
        val id = try {
          val auth = account.auth()
          checkActive(ctx, account, token)
          api.postSyncPhoto(string = shrinkPhoto(ctx, Uri.fromFile(File(w.photo))), bodyType = typeInfo<ByteArray>(), block = auth).body().photo
        } catch (e: SyncStopped) {
          throw e
        } catch (e: Throwable) {
          // Over quota, or the file is gone or unreadable: it stays (or goes) with this phone only.
          if (e is OfflineError && e.code != "photo_quota_exceeded") throw e
          ""
        }
        checkActive(ctx, account, token)
        db.setPhotoId(w.id, w.photo, id)
      }
    }
    // Left out: known ones whose only change is a photo still waiting for Wi-Fi.
    val changes = db.pendingWaypoints().map { it to waypointChange(it) }.filter { (w, c) -> !w.synced || w.deleted || c.second != 0 }
    for (chunk in changes.chunked(500)) {
      checkActive(ctx, account, token)
      val auth = account.auth()
      checkActive(ctx, account, token)
      api.postSync(syncChangesDto = syncChanges(emptyList(), chunk.map { it.second.first }), block = auth)
      checkActive(ctx, account, token)
      for ((w, c) in chunk) {
        checkActive(ctx, account, token)
        if (w.deleted) db.purgeWaypoint(w.id) else db.pushed("waypoint", w.id, c.second, w.edits)
      }
    }
  }

  private suspend fun pull(ctx: Context, prefs: SharedPreferences, api: BaseApi, account: Account, db: TrackDb, token: Long) {
    var cursor = prefs.getLong(PREF_SYNC_CURSOR, 0)
    var changed = false
    // 标注组, then 标注, after every page of tracks, so each finds its 轨迹 or 标注组 however the pages fell.
    val groups = mutableListOf<SyncGroup>()
    val waypoints = mutableListOf<SyncWaypoint>()
    do {
      checkActive(ctx, account, token)
      val auth = account.auth()
      checkActive(ctx, account, token)
      val page = api.getSync(after = cursor, block = auth).body().toPage()
      checkActive(ctx, account, token)
      for (t in page.tracks) {
        checkActive(ctx, account, token)
        changed = db.applyTrack(t) || changed
      }
      groups += page.groups
      waypoints += page.waypoints
      cursor = page.cursor
    } while (page.more)
    for (g in groups) {
      checkActive(ctx, account, token)
      changed = db.applyGroup(g) || changed
    }
    val photos = File(ctx.filesDir, "photos").apply { mkdirs() }
    // TrackDb asks for the photo as it takes the 标注 in, blocking: this thread is the sync's own.
    for (w in waypoints) {
      checkActive(ctx, account, token)
      changed = db.applyWaypoint(w) { id ->
        checkActive(ctx, account, token)
        val jpeg = runBlocking {
          val auth = account.auth()
          checkActive(ctx, account, token)
          api.prepareGetSyncPhoto(photo = id, block = auth).execute { it.bodyAsBytes() }
        }
        checkActive(ctx, account, token)
        File(photos, "sync-$id.jpg").apply { writeBytes(jpeg) }.path
      } || changed
    }
    checkActive(ctx, account, token)
    prefs.edit().putLong(PREF_SYNC_CURSOR, cursor).apply()
    if (changed) changes.value++
  }
}
