package com.starsdom.trail.account

import com.starsdom.trail.OfflineError
import com.starsdom.trail.net.trailClient
import com.zibyn.polaris.Polaris
import com.zibyn.polaris.PasskeyPrompt
import com.zibyn.polaris.PolarisConfig
import com.zibyn.polaris.SignInStep
import com.zibyn.polaris.TokenStore
import com.zibyn.polaris.TwoFactorMethod
import io.ktor.client.HttpClient
import io.ktor.client.engine.mock.MockEngine
import io.ktor.client.engine.mock.MockRequestHandleScope
import io.ktor.client.engine.mock.respond
import io.ktor.client.request.HttpRequestData
import io.ktor.client.request.bearerAuth
import io.ktor.client.request.header
import io.ktor.client.request.HttpResponseData
import io.ktor.http.HttpHeaders
import io.ktor.http.HttpStatusCode
import io.ktor.http.content.OutgoingContent
import io.ktor.http.headersOf
import io.ktor.http.parseQueryString
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFails
import kotlin.test.assertIs
import kotlin.test.assertTrue
import java.net.SocketTimeoutException
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.async
import kotlinx.coroutines.cancelAndJoin
import kotlinx.coroutines.launch
import kotlinx.coroutines.test.runTest

class PolarisSignInTest {
  private val polarisServer = FakePolaris()
  private val api = FakeApi()
  private val polaris = polarisServer.auth()
  private val session = AccountSession(polaris, "test", MemoryAccountCache())
  private val signIn = PolarisSignIn(polaris, session) { token, idToken ->
    api.baseApi().postMe(block = {
      bearerAuth(token)
      if (!idToken.isNullOrBlank()) header("X-Polaris-Id-Token", idToken)
    }).body()
  }

  @Test
  fun emailSecondFactorSendsOnlyWhenAskedThenTakesTheCode() = runTest {
    polarisServer.handlers["/altcha/challenge"] = { json(SOLVABLE_CHALLENGE) }
    polarisServer.handlers["/v1/auth/challenge"] = { form ->
      when {
        form["identifier"] == "+8613800138000" -> json(
          """{"error":"insufficient_authorization","auth_session":"s1","next":"code"}""", HttpStatusCode.Forbidden,
        )
        form["auth_session"] == "s1" && form["code"] == "111111" -> json(
          """{"error":"insufficient_authorization","auth_session":"s1","next":"email"}""", HttpStatusCode.Forbidden,
        )
        form["auth_session"] == "s1" && form["two_factor"] == "email" -> json(
          """{"error":"insufficient_authorization","auth_session":"s1","next":"code"}""", HttpStatusCode.Forbidden,
        )
        form["auth_session"] == "s1" && form["code"] == "222222" -> json("""{"authorization_code":"c1"}""")
        else -> error("unexpected challenge: $form")
      }
    }
    polarisServer.handlers["/token"] = { json(tokens(1)) }
    api.handler = { json("""{"id":16,"nickname":"岩羊16"}""") }

    signIn.sendCode("13800138000", "v1")
    val step = assertIs<SignInState.Step>(signIn.verifyCode("111111"))
    assertEquals(TwoFactorMethod.EMAIL, assertIs<SignInStep.TwoFactorCodeRequired>(step.step).method)
    assertEquals(2, polarisServer.calls("/v1/auth/challenge"))
    assertEquals(SignInState.CodeSent, signIn.sendTwoFactorCode(TwoFactorMethod.EMAIL))
    assertEquals(1, polarisServer.calls("/altcha/challenge"))
    val done = assertIs<SignInState.SignedIn>(signIn.verifyCode("222222"))
    assertEquals(16L, done.account.id)
  }

  @Test
  fun cancelDuringProvisionInvalidatesTheLateMeAnswer() = runTest {
    polarisServer.handlers["/altcha/challenge"] = { json(SOLVABLE_CHALLENGE) }
    polarisServer.handlers["/v1/auth/challenge"] = { form ->
      when {
        form["identifier"] == "+8613800138000" -> json(
          """{"error":"insufficient_authorization","auth_session":"s1","next":"code"}""", HttpStatusCode.Forbidden,
        )
        form["auth_session"] == "s1" && form["code"] == "123456" -> json("""{"authorization_code":"c1"}""")
        else -> error("unexpected challenge: $form")
      }
    }
    polarisServer.handlers["/token"] = { json(tokens(1)) }
    val started = CompletableDeferred<Unit>()
    val release = CompletableDeferred<Unit>()
    api.handler = {
      started.complete(Unit)
      release.await()
      json("""{"id":17,"nickname":"岩羊17"}""")
    }

    signIn.sendCode("13800138000", "v1")
    val old = async { runCatching { signIn.verifyCode("123456") } }
    started.await()
    signIn.cancel()
    release.complete(Unit)
    assertEquals("cancelled", (old.await().exceptionOrNull() as OfflineError).code)
    assertEquals(null, session.account.value)
    assertEquals(null, polarisServer.store.value)
    assertEquals(1, api.requests.size)
  }

  @Test
  fun cancellingAfterSignInDoesNotSignTheAccountOut() = runTest {
    polarisServer.handlers["/altcha/challenge"] = { json(SOLVABLE_CHALLENGE) }
    polarisServer.handlers["/v1/auth/challenge"] = { form ->
      when {
        form["identifier"] == "+8613800138000" -> json(
          """{"error":"insufficient_authorization","auth_session":"s1","next":"code"}""", HttpStatusCode.Forbidden,
        )
        form["auth_session"] == "s1" && form["code"] == "123456" -> json("""{"authorization_code":"c1"}""")
        else -> error("unexpected challenge: $form")
      }
    }
    polarisServer.handlers["/token"] = { json(tokens(1)) }
    api.handler = { json("""{"id":18,"nickname":"岩羊18"}""") }

    signIn.sendCode("13800138000", "v1")
    assertIs<SignInState.SignedIn>(signIn.verifyCode("123456"))
    signIn.cancel()
    assertEquals(18L, session.account.value?.id)
    assertEquals("at1", session.account.value?.token())
    assertEquals(0, polarisServer.calls("/revoke"))
  }

  @Test
  fun anInvalidPhoneIsRefusedBeforeAnyRequest() = runTest {
    assertEquals("invalid_phone", assertFails { signIn.sendCode("+85291234567", "v1") }.let { (it as OfflineError).code })
    assertEquals(0, polarisServer.forms.size)
  }

  @Test
  fun provisionFailureCanBeRetriedAndOnlyPublishesAfterMeSucceeds() = runTest {
    polarisServer.handlers["/altcha/challenge"] = { json(SOLVABLE_CHALLENGE) }
    polarisServer.handlers["/v1/auth/challenge"] = { form ->
      when {
        form["identifier"] == "+8613800138000" -> json(
          """{"error":"insufficient_authorization","auth_session":"s1","next":"code"}""", HttpStatusCode.Forbidden,
        )
        form["auth_session"] == "s1" && form["code"] == "123456" -> json("""{"authorization_code":"c1"}""")
        else -> error("unexpected challenge: $form")
      }
    }
    polarisServer.handlers["/token"] = { json(tokens(1)) }
    var calls = 0
    api.handler = {
      calls++
      if (calls == 1) json("""{"error":"data_unavailable"}""", HttpStatusCode.ServiceUnavailable)
      else json("""{"id":42,"nickname":"岩羊27"}""")
    }

    signIn.sendCode("13800138000", "v1")
    val failed = assertIs<SignInState.ProvisionFailed>(signIn.verifyCode("123456"))
    assertEquals("data_unavailable", failed.error.code)
    assertEquals(null, session.account.value)
    assertEquals(1, polarisServer.calls("/token"))

    val done = assertIs<SignInState.SignedIn>(signIn.retryProvision())
    assertEquals(42L, done.account.id)
    assertEquals(done.account, session.account.value)
    assertEquals(2, api.requests.size)
    assertEquals(1, polarisServer.calls("/token"))
    assertEquals(2, polarisServer.calls("/v1/auth/challenge"))
  }

  @Test
  fun reauthRequiredStopsRetryAndSignsOutForAFreshLogin() = runTest {
    polarisServer.handlers["/altcha/challenge"] = { json(SOLVABLE_CHALLENGE) }
    polarisServer.handlers["/v1/auth/challenge"] = { form ->
      when {
        form["identifier"] == "+8613800138000" -> json(
          """{"error":"insufficient_authorization","auth_session":"s1","next":"code"}""", HttpStatusCode.Forbidden,
        )
        form["auth_session"] == "s1" && form["code"] == "123456" -> json("""{"authorization_code":"c1"}""")
        else -> error("unexpected challenge: $form")
      }
    }
    polarisServer.handlers["/token"] = { json(tokens(1)) }
    api.handler = { json("""{"error":"reauth_required"}""", HttpStatusCode.Unauthorized) }

    signIn.sendCode("13800138000", "v1")
    val failed = assertIs<SignInState.ProvisionFailed>(signIn.verifyCode("123456"))
    assertEquals("reauth_required", failed.error.code)
    assertEquals(null, session.account.value)
    assertEquals(null, polarisServer.store.value)
    assertEquals("invalid_session", assertFails { signIn.retryProvision() }.let { (it as OfflineError).code })
  }

  @Test
  fun weakNetworkKeepsTheChallengeForRetry() = runTest {
    polarisServer.handlers["/altcha/challenge"] = { json(SOLVABLE_CHALLENGE) }
    var fail = true
    polarisServer.handlers["/v1/auth/challenge"] = { form ->
      when {
        form["identifier"] == "+8613800138000" -> json(
          """{"error":"insufficient_authorization","auth_session":"s1","next":"code"}""", HttpStatusCode.Forbidden,
        )
        form["auth_session"] == "s1" && form["code"] == "123456" && fail -> throw SocketTimeoutException("slow")
        form["auth_session"] == "s1" && form["code"] == "123456" -> json("""{"authorization_code":"c1"}""")
        else -> error("unexpected challenge: $form")
      }
    }
    polarisServer.handlers["/token"] = { json(tokens(1)) }
    api.handler = { json("""{"id":12,"nickname":"岩羊12"}""") }

    signIn.sendCode("13800138000", "v1")
    val timedOut = assertFails { signIn.verifyCode("123456") }
    assertEquals("timeout", (timedOut as OfflineError).code)
    assertEquals(null, session.account.value)
    assertEquals(null, polarisServer.store.value)

    fail = false
    val done = assertIs<SignInState.SignedIn>(signIn.verifyCode("123456"))
    assertEquals(12L, done.account.id)
  }

  @Test
  fun cancelInvalidatesAnInFlightVerification() = runTest {
    polarisServer.handlers["/altcha/challenge"] = { json(SOLVABLE_CHALLENGE) }
    val started = CompletableDeferred<Unit>()
    val release = CompletableDeferred<Unit>()
    polarisServer.handlers["/v1/auth/challenge"] = { form ->
      when {
        form["identifier"] == "+8613800138000" -> json(
          """{"error":"insufficient_authorization","auth_session":"s1","next":"code"}""", HttpStatusCode.Forbidden,
        )
        form["auth_session"] == "s1" && form["code"] == "123456" -> {
          started.complete(Unit)
          release.await()
          json("""{"authorization_code":"c1"}""")
        }
        else -> error("unexpected challenge: $form")
      }
    }
    polarisServer.handlers["/token"] = { json(tokens(1)) }
    api.handler = { json("""{"id":13,"nickname":"岩羊13"}""") }

    signIn.sendCode("13800138000", "v1")
    val old = async { runCatching { signIn.verifyCode("123456") } }
    started.await()
    signIn.cancel()
    release.complete(Unit)
    val result = old.await()
    assertEquals("cancelled", (result.exceptionOrNull() as OfflineError).code)
    assertEquals(null, session.account.value)
    assertEquals(null, polarisServer.store.value)
    assertEquals(0, api.requests.size)
    assertEquals("invalid_session", assertFails { signIn.verifyCode("123456") }.let { (it as OfflineError).code })
  }

  @Test
  fun changingOrResendingThePhoneInvalidatesTheOldResult() = runTest {
    polarisServer.handlers["/altcha/challenge"] = { json(SOLVABLE_CHALLENGE) }
    val started = CompletableDeferred<Unit>()
    val release = CompletableDeferred<Unit>()
    polarisServer.handlers["/v1/auth/challenge"] = { form ->
      when {
        form["identifier"] == "+8613800138000" && form["auth_session"] == null -> json(
          """{"error":"insufficient_authorization","auth_session":"s1","next":"code"}""", HttpStatusCode.Forbidden,
        )
        form["auth_session"] == "s1" && form["code"] == "111111" -> {
          started.complete(Unit)
          release.await()
          json("""{"authorization_code":"c1"}""")
        }
        form["identifier"] == "+8613900139000" -> json(
          """{"error":"insufficient_authorization","auth_session":"s2","next":"code"}""", HttpStatusCode.Forbidden,
        )
        form["auth_session"] == "s2" && form["code"] == "222222" -> json("""{"authorization_code":"c2"}""")
        else -> error("unexpected challenge: $form")
      }
    }
    polarisServer.handlers["/token"] = { json(tokens(1)) }
    api.handler = { json("""{"id":14,"nickname":"岩羊14"}""") }

    signIn.sendCode("13800138000", "v1")
    val old = async { runCatching { signIn.verifyCode("111111") } }
    started.await()
    assertEquals(SignInState.CodeSent, signIn.sendCode("13900139000", "v1"))
    release.complete(Unit)
    assertEquals("cancelled", (old.await().exceptionOrNull() as OfflineError).code)
    assertEquals(null, session.account.value)

    val done = assertIs<SignInState.SignedIn>(signIn.verifyCode("222222"))
    assertEquals(14L, done.account.id)
    assertEquals("+86 139****9000", done.account.maskedPhone)
  }

  @Test
  fun cancellingTheCallerLeavesTheChallengeUsable() = runTest {
    polarisServer.handlers["/altcha/challenge"] = { json(SOLVABLE_CHALLENGE) }
    val started = CompletableDeferred<Unit>()
    polarisServer.handlers["/v1/auth/challenge"] = { form ->
      when {
        form["identifier"] == "+8613800138000" -> json(
          """{"error":"insufficient_authorization","auth_session":"s1","next":"code"}""", HttpStatusCode.Forbidden,
        )
        form["auth_session"] == "s1" && form["code"] == "123456" -> {
          if (!started.isCompleted) started.complete(Unit)
          json("""{"authorization_code":"c1"}""")
        }
        else -> error("unexpected challenge: $form")
      }
    }
    polarisServer.handlers["/token"] = { json(tokens(1)) }
    api.handler = { json("""{"id":15,"nickname":"岩羊15"}""") }

    signIn.sendCode("13800138000", "v1")
    // A cancelled send/verify caller is not a sign-out.
    val job = launch { signIn.verifyCode("999999") }
    job.cancelAndJoin()
    val done = assertIs<SignInState.SignedIn>(signIn.verifyCode("123456"))
    assertEquals(15L, done.account.id)
  }

  @Test
  fun twoFactorChoiceSendsTheChosenSmsCode() = runTest {
    polarisServer.handlers["/altcha/challenge"] = { json(SOLVABLE_CHALLENGE) }
    polarisServer.handlers["/v1/auth/challenge"] = { form ->
      when {
        form["identifier"] == "+8613800138000" -> json(
          """{"error":"insufficient_authorization","auth_session":"s1","next":"code"}""", HttpStatusCode.Forbidden,
        )
        form["auth_session"] == "s1" && form["code"] == "111111" -> json(
          """{"error":"insufficient_authorization","auth_session":"s1","next":"two_factor","methods":["totp","sms","email"]}""", HttpStatusCode.Forbidden,
        )
        form["auth_session"] == "s1" && form["two_factor"] == "sms" -> json(
          """{"error":"insufficient_authorization","auth_session":"s1","next":"code"}""", HttpStatusCode.Forbidden,
        )
        form["auth_session"] == "s1" && form["code"] == "222222" -> json("""{"authorization_code":"c1"}""")
        else -> error("unexpected challenge: $form")
      }
    }
    polarisServer.handlers["/token"] = { json(tokens(1)) }
    api.handler = { json("""{"id":9,"nickname":"松鸦5"}""") }

    signIn.sendCode("13800138000", "v1")
    val choice = assertIs<SignInState.Step>(signIn.verifyCode("111111"))
    val step = assertIs<SignInStep.TwoFactorChoice>(choice.step)
    assertEquals(listOf(TwoFactorMethod.TOTP, TwoFactorMethod.SMS, TwoFactorMethod.EMAIL), step.methods)

    assertEquals(SignInState.CodeSent, signIn.sendTwoFactorCode(TwoFactorMethod.SMS))
    val sent = polarisServer.forms.last { it.first == "/v1/auth/challenge" }.second
    assertEquals("sms", sent["two_factor"])
    assertEquals("s1", sent["auth_session"])
    val done = assertIs<SignInState.SignedIn>(signIn.verifyCode("222222"))
    assertEquals(9L, done.account.id)
  }

  @Test
  fun passkeySecondStepCancellationKeepsTheSessionAndRecoveryWorks() = runTest {
    val passkeys = FakePasskeys(response = null)
    polarisServer.handlers["/altcha/challenge"] = { json(SOLVABLE_CHALLENGE) }
    polarisServer.handlers["/v1/auth/challenge"] = { form ->
      when {
        form["identifier"] == "+8613800138000" -> json(
          """{"error":"insufficient_authorization","auth_session":"s1","next":"code"}""", HttpStatusCode.Forbidden,
        )
        form["auth_session"] == "s1" && form["code"] == "111111" -> json(
          """{"error":"insufficient_authorization","auth_session":"s1","next":"passkey"}""", HttpStatusCode.Forbidden,
        )
        form["auth_session"] == "s1" && form["passkey"] == "begin" -> json(
          """{"auth_session":"s1","options":{"publicKey":{"challenge":"ch","allowCredentials":[{"id":"c1"}]}}}""",
        )
        form["auth_session"] == "s1" && form["passkey"] == "assertion" -> json("""{"authorization_code":"c1"}""")
        form["auth_session"] == "s1" && form["recovery_code"] == "abcd-efgh" -> json("""{"authorization_code":"c1"}""")
        else -> error("unexpected challenge: $form")
      }
    }
    polarisServer.handlers["/token"] = { json(tokens(1)) }
    api.handler = { json("""{"id":10,"nickname":"岩羊10"}""") }
    val polaris = polarisServer.auth(passkeys)
    val si = PolarisSignIn(polaris, session) { token, _ ->
      api.baseApi().postMe(block = { bearerAuth(token) }).body()
    }
    assertTrue(si.passkeysAvailable())

    si.sendCode("13800138000", "v1")
    val step = assertIs<SignInState.Step>(si.verifyCode("111111"))
    assertIs<SignInStep.PasskeyRequired>(step.step)

    assertEquals("passkey_cancelled", assertFails { si.verifyPasskey() }.let { (it as com.starsdom.trail.OfflineError).code })
    assertTrue(passkeys.given.single().contains("allowCredentials"))
    assertEquals(null, session.account.value)

    passkeys.response = "assertion"
    val done = assertIs<SignInState.SignedIn>(si.verifyPasskey())
    assertEquals(10L, done.account.id)
    assertEquals(1, api.requests.size)
  }

  @Test
  fun withoutASystemPasskeySheetRecoveryCodeStillSignsIn() = runTest {
    polarisServer.handlers["/altcha/challenge"] = { json(SOLVABLE_CHALLENGE) }
    polarisServer.handlers["/v1/auth/challenge"] = { form ->
      when {
        form["identifier"] == "+8613800138000" -> json(
          """{"error":"insufficient_authorization","auth_session":"s1","next":"code"}""", HttpStatusCode.Forbidden,
        )
        form["auth_session"] == "s1" && form["code"] == "111111" -> json(
          """{"error":"insufficient_authorization","auth_session":"s1","next":"passkey"}""", HttpStatusCode.Forbidden,
        )
        form["auth_session"] == "s1" && form["recovery_code"] == "abcd-efgh" -> json("""{"authorization_code":"c1"}""")
        else -> error("unexpected challenge: $form")
      }
    }
    polarisServer.handlers["/token"] = { json(tokens(1)) }
    api.handler = { json("""{"id":11,"nickname":"岩羊11"}""") }

    signIn.sendCode("13800138000", "v1")
    assertTrue(!signIn.passkeysAvailable())
    val step = assertIs<SignInState.Step>(signIn.verifyCode("111111"))
    assertIs<SignInStep.PasskeyRequired>(step.step)
    assertEquals("passkey_unavailable", assertFails { signIn.verifyPasskey() }.let { (it as com.starsdom.trail.OfflineError).code })
    val done = assertIs<SignInState.SignedIn>(signIn.verifyRecoveryCode("abcd-efgh"))
    assertEquals(11L, done.account.id)
  }

  @Test
  fun anUnknownStepAsksToUpgrade() = runTest {
    polarisServer.handlers["/altcha/challenge"] = { json(SOLVABLE_CHALLENGE) }
    polarisServer.handlers["/v1/auth/challenge"] = { form ->
      when {
        form["identifier"] == "+8613800138000" -> json(
          """{"error":"insufficient_authorization","auth_session":"s1","next":"code"}""", HttpStatusCode.Forbidden,
        )
        form["code"] == "111111" -> json(
          """{"error":"insufficient_authorization","auth_session":"s1","next":"fingerprint"}""", HttpStatusCode.Forbidden,
        )
        else -> error("unexpected challenge: $form")
      }
    }
    signIn.sendCode("13800138000", "v1")
    assertEquals("unsupported_step", assertFails { signIn.verifyCode("111111") }.let { (it as com.starsdom.trail.OfflineError).code })
    assertEquals(null, session.account.value)
  }

  @Test
  fun firstPasswordThenTotpWithRecoveryFallback() = runTest {
    polarisServer.handlers["/altcha/challenge"] = { json(SOLVABLE_CHALLENGE) }
    polarisServer.handlers["/v1/auth/challenge"] = { form ->
      when {
        form["identifier"] == "+8613800138000" -> json(
          """{"error":"insufficient_authorization","auth_session":"s1","next":"code"}""", HttpStatusCode.Forbidden,
        )
        form["auth_session"] == "s1" && form["code"] == "111111" -> json(
          """{"error":"insufficient_authorization","auth_session":"s1","next":"password"}""", HttpStatusCode.Forbidden,
        )
        form["auth_session"] == "s1" && form["password"] == "short" -> json(
          """{"error":"invalid_request","error_description":"密码至少 8 位","auth_session":"s1"}""", HttpStatusCode.BadRequest,
        )
        form["auth_session"] == "s1" && form["password"] == "longenough" -> json(
          """{"error":"insufficient_authorization","auth_session":"s1","next":"totp"}""", HttpStatusCode.Forbidden,
        )
        form["auth_session"] == "s1" && form["totp"] == "000000" -> json(
          """{"error":"invalid_request","error_description":"验证码不正确或已用过","auth_session":"s1"}""", HttpStatusCode.BadRequest,
        )
        form["auth_session"] == "s1" && form["recovery_code"] == "abcd-efgh" -> json("""{"authorization_code":"c1"}""")
        else -> error("unexpected challenge: $form")
      }
    }
    polarisServer.handlers["/token"] = { json(tokens(1)) }
    api.handler = { json("""{"id":8,"nickname":"冷杉3"}""") }

    signIn.sendCode("13800138000", "v1")
    val password = assertIs<SignInState.Step>(signIn.verifyCode("111111"))
    assertIs<SignInStep.PasswordRequired>(password.step)

    assertEquals("password_invalid", assertFails { signIn.setPassword("short") }.let { (it as com.starsdom.trail.OfflineError).code })
    val totp = assertIs<SignInState.Step>(signIn.setPassword("longenough"))
    assertIs<SignInStep.TotpRequired>(totp.step)

    assertEquals("wrong_code", assertFails { signIn.verifyTotp("000000") }.let { (it as com.starsdom.trail.OfflineError).code })
    assertEquals(null, session.account.value)

    val done = assertIs<SignInState.SignedIn>(signIn.verifyRecoveryCode("abcd-efgh"))
    assertEquals(8L, done.account.id)
    assertEquals(done.account, session.account.value)
    val passwordForms = polarisServer.forms.filter { it.first == "/v1/auth/challenge" }.map { it.second }
    assertTrue(passwordForms.any { it["password"] == "longenough" && it["auth_session"] == "s1" })
    assertEquals(1, polarisServer.calls("/altcha/challenge"))
  }

  @Test
  fun bindingAPhoneStaysOnTheSameSessionAndKeepsTheLoginPhone() = runTest {
    polarisServer.handlers["/altcha/challenge"] = { json(SOLVABLE_CHALLENGE) }
    polarisServer.handlers["/v1/auth/challenge"] = { form ->
      when {
        form["identifier"] == "+8613800138000" && form["auth_session"] == null -> json(
          """{"error":"insufficient_authorization","auth_session":"s1","next":"code"}""", HttpStatusCode.Forbidden,
        )
        form["auth_session"] == "s1" && form["code"] == "111111" -> json(
          """{"error":"insufficient_authorization","auth_session":"s1","next":"phone"}""", HttpStatusCode.Forbidden,
        )
        form["auth_session"] == "s1" && form["identifier"] == "+8613900139000" -> json(
          """{"error":"insufficient_authorization","auth_session":"s1","next":"code"}""", HttpStatusCode.Forbidden,
        )
        form["auth_session"] == "s1" && form["code"] == "222222" -> json("""{"authorization_code":"c1"}""")
        else -> error("unexpected challenge: $form")
      }
    }
    polarisServer.handlers["/token"] = { json(tokens(1)) }
    api.handler = { json("""{"id":7,"nickname":"云杉9"}""") }

    assertEquals(SignInState.CodeSent, signIn.sendCode("13800138000", "v1"))
    val step = assertIs<SignInState.Step>(signIn.verifyCode("111111"))
    assertIs<SignInStep.PhoneRequired>(step.step)
    assertEquals(0, api.requests.size)

    assertEquals(SignInState.CodeSent, signIn.sendPhoneCode("139 0013 9000"))
    val phoneForm = polarisServer.forms.last { it.first == "/v1/auth/challenge" }.second
    assertEquals("+8613900139000", phoneForm["identifier"])
    assertEquals("s1", phoneForm["auth_session"])

    val done = assertIs<SignInState.SignedIn>(signIn.verifyCode("222222"))
    assertEquals(7L, done.account.id)
    assertEquals("+86 138****8000", done.account.maskedPhone)
    assertEquals(done.account, session.account.value)
  }

  @Test
  fun termsThenSmsCodeSignsInAndPublishesAccountAfterMe() = runTest {
    polarisServer.handlers["/v1/auth/terms"] = {
      json("""{"terms_url":"https://auth.test/terms","privacy_url":"https://auth.test/privacy","version":"2026-12"}""")
    }
    polarisServer.handlers["/altcha/challenge"] = { json(SOLVABLE_CHALLENGE) }
    polarisServer.handlers["/v1/auth/challenge"] = { form ->
      when {
        form["identifier"] == "+8613800138000" -> json(
          """{"error":"insufficient_authorization","auth_session":"s1","next":"code"}""", HttpStatusCode.Forbidden,
        )
        form["auth_session"] == "s1" && form["code"] == "123456" -> json("""{"authorization_code":"c1"}""")
        else -> error("unexpected challenge: $form")
      }
    }
    polarisServer.handlers["/token"] = { json(tokens(1)) }
    api.handler = { req ->
      assertEquals("/v1/me", req.url.encodedPath)
      assertEquals("Bearer at1", req.headers[HttpHeaders.Authorization])
      assertEquals("id1", req.headers["X-Polaris-Id-Token"])
      json("""{"id":42,"nickname":"岩羊27"}""")
    }

    val terms = signIn.terms()
    assertEquals("https://auth.test/terms", terms.termsUrl)
    assertEquals("https://auth.test/privacy", terms.privacyUrl)
    assertEquals("2026-12", terms.version)

    assertEquals(SignInState.CodeSent, signIn.sendCode("138 0013 8000", terms.version))
    val sent = polarisServer.forms.first { it.first == "/v1/auth/challenge" }.second
    assertEquals("+8613800138000", sent["identifier"])
    assertEquals("2026-12", sent["terms_version"])
    assertEquals(0, api.requests.size)

    val result = assertIs<SignInState.SignedIn>(signIn.verifyCode("123456"))
    assertEquals(42L, result.account.id)
    assertEquals("岩羊27", result.account.nickname)
    assertEquals("+86 138****8000", result.account.maskedPhone)
    assertEquals(result.account, session.account.value)
    assertEquals(1, api.requests.size)
    assertEquals(session.environment, session.account.value!!.environment)
    assertTrue(polarisServer.authHeaders.all { it.second == null })
  }
}
