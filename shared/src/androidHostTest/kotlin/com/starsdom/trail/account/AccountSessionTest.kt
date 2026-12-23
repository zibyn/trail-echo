package com.starsdom.trail.account

import com.starsdom.trail.OfflineError
import de.quati.kotlin.util.Option
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFails
import kotlin.test.assertIs
import kotlin.test.assertNotNull
import kotlin.test.assertNull
import kotlin.test.assertTrue
import io.ktor.http.HttpHeaders
import io.ktor.http.HttpStatusCode
import java.net.SocketTimeoutException
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.async
import kotlinx.coroutines.awaitAll
import kotlinx.coroutines.test.runTest
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import kotlinx.coroutines.test.UnconfinedTestDispatcher
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.async
import java.io.IOException

internal fun cachedTokens(access: String = "at1", refresh: String = "rt1", expiresAt: Long = 4102444800) =
  """{"accessToken":"$access","refreshToken":"$refresh","idToken":"id1","expiresAt":$expiresAt}"""

internal fun me(id: Long = 5, nickname: String = "岩羊27", avatar: String? = null) =
  com.starsdom.trail.net.model.MeDto(id, nickname, avatar?.let { Option.Some(it) } ?: Option.Undefined)

class AccountSessionTest {
  private val polarisServer = FakePolaris()
  private val polaris = polarisServer.auth()
  private val cache = MemoryAccountCache()
  private val api = FakeApi()
  private val session = AccountSession(polaris, "test", cache)

  private val cached = CachedAccount(5, "test", "+86 138****8000", "岩羊27", "av1")

  @Test
  fun restoresTheCachedAccountOfflineWithoutNetwork() = runTest {
    polarisServer.store.value = cachedTokens()
    cache.value = cached
    val restored = assertIs<RestoreResult.Restored>(session.restore())
    assertEquals(5L, restored.account.id)
    assertEquals("test", restored.account.environment)
    assertEquals("+86 138****8000", restored.account.maskedPhone)
    assertEquals("岩羊27", restored.account.nickname)
    assertEquals("av1", restored.account.avatar)
    assertEquals(restored.account, session.account.value)
    assertEquals(0, polarisServer.forms.size)
    assertEquals(cached, cache.value)
  }

  @Test
  fun unreadableTokensClearTheAccountCacheSafely() = runTest {
    polarisServer.store.value = null
    cache.value = cached
    assertEquals(RestoreResult.SignedOut, session.restore())
    assertNull(session.account.value)
    assertNull(cache.value)
    assertNull(polarisServer.store.value)
  }

  @Test
  fun undecodableStoredTokensAreRemovedOnRestore() = runTest {
    polarisServer.store.value = "{not-json"
    cache.value = cached
    assertEquals(RestoreResult.SignedOut, session.restore())
    assertNull(session.account.value)
    assertNull(cache.value)
    assertNull(polarisServer.store.value)
  }

  @Test
  fun tokensWithoutACachedAccountAreNotATrailEchoSignIn() = runTest {
    polarisServer.store.value = cachedTokens()
    cache.value = null
    assertEquals(RestoreResult.SignedOut, session.restore())
    assertNull(session.account.value)
    assertNull(polarisServer.store.value)
  }

  @Test
  fun aCachedAccountForAnotherEnvironmentIsCleared() = runTest {
    polarisServer.store.value = cachedTokens()
    cache.value = cached.copy(environment = "other")
    assertEquals(RestoreResult.SignedOut, session.restore())
    assertNull(session.account.value)
    assertNull(cache.value)
    assertNull(polarisServer.store.value)
  }

  @Test
  fun publishRequiresACompletedPolarisSession() = runTest {
    polarisServer.store.value = null
    val e = assertFails { session.publish(me(), "+86 138****8000") }
    assertEquals("unauthorized", (e as OfflineError).code)
    assertNull(session.account.value)
    assertNull(cache.value)
  }

  @Test
  fun protectedRequestsCarryALiveBearerAndPublicOnesCarryNone() = runTest {
    polarisServer.store.value = cachedTokens()
    var lastAuth: String? = null
    api.handler = { req ->
      lastAuth = req.headers[HttpHeaders.Authorization]
      if (req.url.encodedPath == "/v1/me") json("""{"id":5,"nickname":"岩羊27"}""") else json("""{"version":"7"}""")
    }
    val acct = session.publish(me(), "+86 138****8000")
    val base = api.baseApi()

    assertEquals(5L, base.getMe(block = acct.auth()).body().id)
    assertEquals("Bearer at1", lastAuth)
    assertEquals("7", base.getOfflineVersion().body().version)
    assertNull(lastAuth)
    assertEquals(2, api.requests.size)
    assertTrue(polarisServer.authHeaders.all { it.second == null })
  }

  @Test
  fun concurrentRequestsShareOneTokenRefresh() = runTest {
    polarisServer.store.value = cachedTokens(expiresAt = 0)
    polarisServer.handlers["/token"] = { json(tokens(2)) }
    val acct = session.publish(me(), null)
    val got = withContext(Dispatchers.Default) { (1..10).map { async { acct.token() } }.awaitAll() }
    assertEquals(List(10) { "at2" }, got)
    assertEquals(1, polarisServer.calls("/token"))
    val form = polarisServer.lastForm("/token")
    assertEquals("refresh_token", form["grant_type"])
    assertEquals("rt1", form["refresh_token"])
    assertTrue(polarisServer.store.value!!.contains("rt2"))
  }

  @Test
  fun networkAndServerErrorsKeepTheAccountForRetry() = runTest {
    polarisServer.store.value = cachedTokens(expiresAt = 0)
    var mode = "500"
    polarisServer.handlers["/token"] = {
      when (mode) {
        "500" -> json("""{"error":"server_error"}""", HttpStatusCode.InternalServerError)
        "timeout" -> throw SocketTimeoutException("slow")
        else -> json(tokens(2))
      }
    }
    val acct = session.publish(me(), "+86 138****8000")
    val saved = cache.value

    assertEquals("server_error", assertFails { acct.token() }.let { (it as OfflineError).code })
    assertEquals(acct, session.account.value)
    assertEquals(saved, cache.value)
    assertNotNull(polarisServer.store.value)

    mode = "timeout"
    assertEquals("timeout", assertFails { acct.token() }.let { (it as OfflineError).code })
    assertEquals(acct, session.account.value)
    assertNotNull(polarisServer.store.value)

    mode = "ok"
    assertEquals("at2", acct.token())
    assertEquals(acct, session.account.value)
    assertEquals(saved, cache.value)
  }

  @Test
  fun profileUpdatesOnlyApplyToTheCurrentSession() = runTest {
    polarisServer.store.value = cachedTokens()
    val a = session.publish(me(5, "岩羊27"), "+86 138****8000")
    val updated = assertNotNull(session.updateProfile(a, "新名字", "av2"))
    assertEquals("新名字", updated.nickname)
    assertEquals("av2", updated.avatar)
    assertEquals(a.generation, updated.generation)
    assertEquals(updated, session.account.value)
    assertEquals("新名字", cache.value!!.nickname)
    assertEquals("av2", cache.value!!.avatar)

    val b = session.publish(me(6, "云杉9", "av9"), "+86 139****9000")
    assertNull(session.updateProfile(a, "迟到的改名", "evil"))
    assertEquals(b, session.account.value)
    assertEquals("云杉9", cache.value!!.nickname)
    assertEquals("av9", cache.value!!.avatar)
    assertEquals("unauthorized", assertFails { a.token() }.let { (it as OfflineError).code })
    assertEquals(b, session.account.value)
  }

  @Test
  fun signedOutRefreshInvalidatesTheAccountAndNotifies() = runTest {
    polarisServer.store.value = cachedTokens(expiresAt = 0)
    polarisServer.handlers["/token"] = {
      json("""{"error":"invalid_grant","error_description":"refresh token reused"}""", HttpStatusCode.BadRequest)
    }
    val events = mutableListOf<AccountEvent>()
    val collector = launch(UnconfinedTestDispatcher(testScheduler)) { session.events.collect { events += it } }
    val acct = session.publish(me(), "+86 138****8000")

    assertEquals("unauthorized", assertFails { acct.token() }.let { (it as OfflineError).code })
    assertNull(session.account.value)
    assertNull(cache.value)
    assertNull(polarisServer.store.value)
    val out = events.filterIsInstance<AccountEvent.SignedOut>().single()
    assertEquals(acct, out.account)
    assertEquals(SignOutReason.Expired, out.reason)
    assertEquals("unauthorized", assertFails { acct.token() }.let { (it as OfflineError).code })
    assertEquals(1, polarisServer.calls("/token"))
    collector.cancel()
  }

  @Test
  fun signingOutDuringATokenFetchInvalidatesTheOldResult() = runTest {
    polarisServer.store.value = cachedTokens(expiresAt = 0)
    val started = CompletableDeferred<Unit>()
    val release = CompletableDeferred<Unit>()
    polarisServer.handlers["/token"] = {
      started.complete(Unit)
      release.await()
      json(tokens(2))
    }
    val acct = session.publish(me(), "+86 138****8000")
    val old = async { runCatching { acct.token() } }
    started.await()
    val out = launch(UnconfinedTestDispatcher(testScheduler)) { session.signOut() }
    assertNull(session.account.value)
    release.complete(Unit)
    val got = old.await()
    assertEquals("unauthorized", (got.exceptionOrNull() as OfflineError).code)
    out.join()
    assertNull(polarisServer.store.value)
    assertNull(cache.value)
  }

  @Test
  fun explicitSignOutRevokesAndClears() = runTest {
    polarisServer.store.value = cachedTokens()
    val events = mutableListOf<AccountEvent>()
    val collector = launch(UnconfinedTestDispatcher(testScheduler)) { session.events.collect { events += it } }
    val acct = session.publish(me(), "+86 138****8000")

    session.signOut()
    assertNull(session.account.value)
    assertNull(cache.value)
    assertNull(polarisServer.store.value)
    val revoke = polarisServer.forms.single { it.first == "/revoke" }.second
    assertEquals("rt1", revoke["token"])
    assertEquals("refresh_token", revoke["token_type_hint"])
    assertEquals("trail", revoke["client_id"])
    val out = events.filterIsInstance<AccountEvent.SignedOut>().single()
    assertEquals(acct, out.account)
    assertEquals(SignOutReason.User, out.reason)
    assertNull(session.account.value)
    collector.cancel()
  }

  @Test
  fun explicitSignOutClearsOfflineToo() = runTest {
    polarisServer.store.value = cachedTokens()
    polarisServer.handlers["/revoke"] = { throw IOException("offline") }
    val events = mutableListOf<AccountEvent>()
    val collector = launch(UnconfinedTestDispatcher(testScheduler)) { session.events.collect { events += it } }
    val acct = session.publish(me(), "+86 138****8000")

    session.signOut()
    assertNull(session.account.value)
    assertNull(cache.value)
    assertNull(polarisServer.store.value)
    assertEquals(acct, events.filterIsInstance<AccountEvent.SignedOut>().single().account)
    collector.cancel()
  }

  @Test
  fun explicitInvalidationClearsAndNotifies() = runTest {
    polarisServer.store.value = cachedTokens()
    val events = mutableListOf<AccountEvent>()
    val collector = launch(UnconfinedTestDispatcher(testScheduler)) { session.events.collect { events += it } }
    val acct = session.publish(me(), "+86 138****8000")

    session.invalidate(acct, SignOutReason.Remote)
    assertNull(session.account.value)
    assertNull(cache.value)
    assertNull(polarisServer.store.value)
    val out = events.filterIsInstance<AccountEvent.SignedOut>().single()
    assertEquals(acct, out.account)
    assertEquals(SignOutReason.Remote, out.reason)
    assertEquals("unauthorized", assertFails { acct.token() }.let { (it as OfflineError).code })
    collector.cancel()
  }

  @Test
  fun staleInvalidationFromAnEarlierSessionLeavesTheNewAccountAlone() = runTest {
    polarisServer.store.value = cachedTokens()
    val events = mutableListOf<AccountEvent>()
    val collector = launch(UnconfinedTestDispatcher(testScheduler)) { session.events.collect { events += it } }
    val a = session.publish(me(5, "岩羊27"), "+86 138****8000")
    val b = session.publish(me(6, "云杉9"), "+86 139****9000")

    session.invalidate(a, SignOutReason.Remote)

    assertEquals(b, session.account.value)
    assertEquals("云杉9", cache.value!!.nickname)
    assertEquals("+86 139****9000", cache.value!!.maskedPhone)
    assertEquals(cachedTokens(), polarisServer.store.value)
    assertEquals("at1", b.token())
    assertEquals(0, polarisServer.calls("/revoke"))
    assertTrue(events.filterIsInstance<AccountEvent.SignedOut>().isEmpty())
    collector.cancel()
  }

  @Test
  fun aLegacyEncryptedCredentialIsClearedAndNeverRestored() = runTest {
    polarisServer.store.value = cachedTokens()
    cache.value = cached
    cache.legacy = true
    assertEquals(RestoreResult.LegacyCleared, session.restore())
    assertNull(session.account.value)
    assertNull(cache.value)
    assertNull(polarisServer.store.value)
  }
}
