package com.starsdom.trail.account

import com.starsdom.trail.OfflineError
import com.starsdom.trail.networkCode
import com.starsdom.trail.net.model.MeDto
import com.starsdom.trail.net.orNull
import com.zibyn.polaris.Polaris
import com.zibyn.polaris.PolarisException
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.flow.MutableSharedFlow
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.SharedFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asSharedFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.coroutines.withTimeoutOrNull
import kotlinx.serialization.Serializable

/** What the account cache keeps for the current account: its id, environment, masked login number and display data. */
@Serializable
data class CachedAccount(
  val id: Long,
  val environment: String,
  val maskedPhone: String? = null,
  val nickname: String? = null,
  val avatar: String? = null,
)

/** Process-wide storage for the current account's cache; the Polaris tokens live in the SDK's KeystoreTokenStore. */
interface AccountCache {
  fun read(): CachedAccount?
  fun write(account: CachedAccount?)

  /** Removes pre-Polaris Trail Echo credentials and their profile cache; true if one was found. */
  fun clearLegacy(): Boolean = false
}

enum class SignOutReason { User, Expired, Legacy, Remote }

sealed interface RestoreResult {
  data class Restored(val account: Account) : RestoreResult
  data object SignedOut : RestoreResult
  data object LegacyCleared : RestoreResult
}

sealed interface AccountEvent {
  data class SignedIn(val account: Account) : AccountEvent
  data class SignedOut(val account: Account?, val reason: SignOutReason) : AccountEvent
}

class AccountSession(
  private val polaris: Polaris,
  val environment: String,
  private val cache: AccountCache,
) {
  private val mutex = Mutex()
  private val _account = MutableStateFlow<Account?>(null)
  val account: StateFlow<Account?> = _account.asStateFlow()
  private val _events = MutableSharedFlow<AccountEvent>(extraBufferCapacity = 16)
  val events: SharedFlow<AccountEvent> = _events.asSharedFlow()
  private var generation = 0L

  suspend fun restore(): RestoreResult {
    if (cache.clearLegacy()) {
      clearLocal(SignOutReason.Legacy)
      clearPolarisBestEffort()
      return RestoreResult.LegacyCleared
    }
    val tokens = runCatching { polaris.tokens() }.getOrNull()
    val saved = cache.read()
    if (tokens == null || saved == null || saved.environment != environment || saved.id <= 0) {
      clearLocal(SignOutReason.Expired)
      clearPolarisBestEffort()
      return RestoreResult.SignedOut
    }
    return mutex.withLock {
      generation++
      val gen = generation
      val acct = Account(saved.id, environment, gen, saved.maskedPhone, saved.nickname, saved.avatar) { tokenFor(gen, saved.id) }
      _account.value = acct
      RestoreResult.Restored(acct)
    }
  }

  // Clears the SDK's tokens at startup without risking a long network wait; a cancellation still runs signOut's clear.
  private suspend fun clearPolarisBestEffort() {
    runCatching { withTimeoutOrNull(3_000) { polaris.signOut() } }
  }

  private suspend fun clearLocal(reason: SignOutReason, expected: Account? = null): Account? {
    val old = mutex.withLock {
      val previous = _account.value
      if (expected != null && previous?.sameSession(expected) != true) return@withLock null
      generation++
      _account.value = null
      cache.write(null)
      previous
    }
    if (old != null) _events.tryEmit(AccountEvent.SignedOut(old, reason))
    return old
  }

  suspend fun publish(me: MeDto, maskedPhone: String?): Account {
    runCatching { polaris.tokens() }.getOrNull() ?: throw OfflineError("unauthorized")
    return mutex.withLock {
      generation++
      val gen = generation
      val acct = Account(me.id, environment, gen, maskedPhone, me.nickname, me.avatar.orNull()) { tokenFor(gen, me.id) }
      _account.value = acct
      cache.write(CachedAccount(acct.id, acct.environment, acct.maskedPhone, acct.nickname, acct.avatar))
      _events.tryEmit(AccountEvent.SignedIn(acct))
      acct
    }
  }

  suspend fun updateProfile(account: Account, nickname: String?, avatar: String?): Account? = mutex.withLock {
    val current = _account.value ?: return@withLock null
    if (!current.sameSession(account)) return@withLock null
    val updated = Account(current.id, current.environment, current.generation, current.maskedPhone, nickname, avatar) {
      tokenFor(current.generation, current.id)
    }
    _account.value = updated
    cache.write(CachedAccount(updated.id, updated.environment, updated.maskedPhone, updated.nickname, updated.avatar))
    updated
  }

  suspend fun signOut() {
    clearLocal(SignOutReason.User)
    runCatching { polaris.signOut() }
  }

  suspend fun invalidate(account: Account, reason: SignOutReason = SignOutReason.Remote) {
    if (clearLocal(reason, account) == null) return
    runCatching { polaris.signOut() }
  }

  private suspend fun tokenFor(generation: Long, id: Long): String {
    fun current() = _account.value?.let { it.generation == generation && it.id == id && it.environment == environment } == true
    if (!current()) throw OfflineError("unauthorized")
    val token = try {
      polaris.accessToken()
    } catch (e: CancellationException) {
      throw e
    } catch (e: PolarisException) {
      if (e.error == PolarisException.SIGNED_OUT) {
        invalidateGeneration(generation, SignOutReason.Expired)
        throw OfflineError("unauthorized")
      }
      throw OfflineError(e.error)
    } catch (e: Exception) {
      throw OfflineError(networkCode(e) ?: "offline")
    }
    if (!current()) throw OfflineError("unauthorized")
    return token
  }

  private suspend fun invalidateGeneration(generation: Long, reason: SignOutReason) {
    val old = mutex.withLock {
      val current = _account.value
      if (current == null || current.generation != generation) return@withLock null
      this.generation++
      _account.value = null
      cache.write(null)
      current
    }
    if (old != null) _events.tryEmit(AccountEvent.SignedOut(old, reason))
  }
}
