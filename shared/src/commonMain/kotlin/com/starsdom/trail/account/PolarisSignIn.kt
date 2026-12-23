package com.starsdom.trail.account

import com.starsdom.trail.OfflineError
import com.starsdom.trail.networkCode
import com.starsdom.trail.net.model.MeDto
import com.zibyn.polaris.AuthSession
import com.zibyn.polaris.Polaris
import com.zibyn.polaris.PolarisException
import com.zibyn.polaris.SignInStep
import com.zibyn.polaris.Terms
import com.zibyn.polaris.TwoFactorMethod
import kotlinx.coroutines.CancellationException

/** Where the native +86 SMS sign-in is; the SDK keeps the challenge in memory and [AccountSession] the current account. */
sealed interface SignInState {
  /** A code was sent (login phone, bound phone, or second factor); submit it with [PolarisSignIn.verifyCode]. */
  data object CodeSent : SignInState
  /** The next step is required; its session stays in memory. */
  data class Step(val step: SignInStep) : SignInState
  /** Signed in to Polaris and POST /v1/me succeeded; the account is published. */
  data class SignedIn(val account: Account) : SignInState
  /** Signed in to Polaris but POST /v1/me failed; retry with [PolarisSignIn.retryProvision]. */
  data class ProvisionFailed(val error: OfflineError) : SignInState
}

class PolarisSignIn(
  private val polaris: Polaris,
  private val session: AccountSession,
  /**
   * POST /v1/me with a live Polaris access token and, when available, the current Polaris ID token
   * as the login proof (deleted accounts require a fresh auth_time). The ID token is only sent to
   * provisioning, never used as a bearer token or logged.
   */
  private val provision: suspend (token: String, idToken: String?) -> MeDto,
) {
  private var attempt = 0L
  private var challenge: AuthSession? = null
  private var loginPhone: String? = null
  private var pendingProvision = false

  suspend fun terms(): Terms = try {
    polaris.terms()
  } catch (e: CancellationException) {
    throw e
  } catch (e: Exception) {
    throw offlineOf(e)
  }

  suspend fun sendCode(phone: String, termsVersion: String): SignInState {
    val digits = mainlandPhone(phone) ?: throw OfflineError("invalid_phone")
    val mine = ++attempt
    challenge = null
    pendingProvision = false
    loginPhone = digits
    val sent = try {
      polaris.sendCode("+86$digits", termsVersion)
    } catch (e: CancellationException) {
      throw e
    } catch (e: Exception) {
      if (attempt != mine) stale()
      throw signInError(e, "sms_too_frequent", sending = true)
    }
    if (attempt != mine) stale()
    challenge = sent.session
    return SignInState.CodeSent
  }

  suspend fun sendPhoneCode(phone: String): SignInState {
    val current = challenge ?: throw OfflineError("invalid_session")
    val digits = mainlandPhone(phone) ?: throw OfflineError("invalid_phone")
    val mine = ++attempt
    val sent = try {
      polaris.sendCode("+86$digits", current)
    } catch (e: CancellationException) {
      throw e
    } catch (e: Exception) {
      if (attempt != mine) stale()
      throw signInError(e, "sms_too_frequent", sending = true)
    }
    if (attempt != mine) stale()
    challenge = sent.session
    return SignInState.CodeSent
  }

  suspend fun setPassword(password: String): SignInState = step("password_invalid") { polaris.setPassword(it, password) }

  suspend fun verifyTotp(code: String): SignInState = step("wrong_code") { polaris.verifyTotp(it, code) }

  suspend fun verifyRecoveryCode(code: String): SignInState = step("wrong_code") { polaris.verifyRecoveryCode(it, code) }

  suspend fun sendTwoFactorCode(method: TwoFactorMethod): SignInState {
    val current = challenge ?: throw OfflineError("invalid_session")
    val mine = ++attempt
    val sent = try {
      polaris.sendTwoFactorCode(current, method)
    } catch (e: CancellationException) {
      throw e
    } catch (e: Exception) {
      if (attempt != mine) stale()
      throw signInError(e, "sms_too_frequent", sending = true)
    }
    if (attempt != mine) stale()
    challenge = sent.session
    return SignInState.CodeSent
  }

  suspend fun verifyPasskey(): SignInState = step("passkey_rejected") { polaris.verifyPasskey(it) }

  suspend fun retryProvision(): SignInState {
    if (!pendingProvision) throw OfflineError("invalid_session")
    return provision(attempt)
  }

  suspend fun cancel() {
    val wasActive = challenge != null || pendingProvision
    attempt++
    challenge = null
    pendingProvision = false
    loginPhone = null
    if (wasActive) runCatching { polaris.signOut() }
  }

  fun passkeysAvailable(): Boolean = polaris.passkeysAvailable()

  suspend fun verifyCode(code: String): SignInState = step("wrong_code") { polaris.verifyCode(it, code) }

  private suspend fun step(invalid: String, call: suspend (AuthSession) -> SignInStep): SignInState {
    val current = challenge ?: throw OfflineError("invalid_session")
    val mine = attempt
    val step = try {
      call(current)
    } catch (e: CancellationException) {
      throw e
    } catch (e: Exception) {
      if (attempt != mine) stale()
      throw signInError(e, invalid)
    }
    if (attempt != mine) stale()
    return next(step, mine)
  }

  private suspend fun next(step: SignInStep, mine: Long): SignInState {
    if (step !is SignInStep.SignedIn) {
      challenge = when (step) {
        is SignInStep.PhoneRequired -> step.session
        is SignInStep.PasswordRequired -> step.session
        is SignInStep.TotpRequired -> step.session
        is SignInStep.PasskeyRequired -> step.session
        is SignInStep.TwoFactorCodeRequired -> step.session
        is SignInStep.TwoFactorChoice -> step.session
        SignInStep.SignedIn -> challenge
      }
      return SignInState.Step(step)
    }
    return provision(mine)
  }

  private suspend fun provision(mine: Long): SignInState {
    val token = try {
      polaris.accessToken()
    } catch (e: CancellationException) {
      throw e
    } catch (e: Exception) {
      if (attempt != mine) stale()
      pendingProvision = true
      return SignInState.ProvisionFailed(offlineOf(e))
    }
    if (attempt != mine) stale()
    val idToken = try {
      polaris.tokens()?.idToken
    } catch (e: CancellationException) {
      throw e
    } catch (e: Exception) {
      null
    }
    val me = try {
      provision(token, idToken)
    } catch (e: CancellationException) {
      throw e
    } catch (e: Exception) {
      if (attempt != mine) stale()
      val failure = offlineOf(e)
      if (failure.code == "reauth_required" || failure.code == "account_deleted") {
        // Repeating the same session cannot succeed: require a fresh interactive login instead of retrying forever.
        challenge = null
        loginPhone = null
        pendingProvision = false
        runCatching { polaris.signOut() }
      } else {
        pendingProvision = true
      }
      return SignInState.ProvisionFailed(failure)
    }
    if (attempt != mine) stale()
    val phone = loginPhone.orEmpty()
    pendingProvision = false
    challenge = null
    loginPhone = null
    return SignInState.SignedIn(session.publish(me, maskedPhone(phone)))
  }

  /** The in-flight result belongs to an older attempt or a cancel: discard it and any tokens it just stored. */
  private suspend fun stale(): Nothing {
    if (challenge == null && !pendingProvision && session.account.value == null) runCatching { polaris.signOut() }
    throw OfflineError("cancelled")
  }

  private fun offlineOf(e: Exception): OfflineError = when (e) {
    is OfflineError -> e
    is PolarisException -> OfflineError(e.error)
    else -> OfflineError(networkCode(e) ?: "offline")
  }

  private fun signInError(e: Exception, invalid: String, sending: Boolean = false): OfflineError = when (e) {
    is PolarisException -> OfflineError(
      when (e.error) {
        "invalid_request" -> if (sending) "sms_too_frequent" else invalid
        else -> e.error
      },
    )
    else -> OfflineError(networkCode(e) ?: "offline")
  }
}

/** [text] as the 11-digit number the server takes (spaces, dashes and +86 dropped), or null if it's not a mainland mobile. */
fun mainlandPhone(text: String): String? {
  val digits = text.filterNot { it == ' ' || it == '-' }.removePrefix("+86").let { if (it.length == 13) it.removePrefix("86") else it }
  return digits.takeIf { Regex("1[3-9][0-9]{9}").matches(it) }
}

/** 「+86 138****8000」 (C6-39), or null when [digits] is not an 11-digit number. */
fun maskedPhone(digits: String): String? =
  digits.takeIf { it.length == 11 }?.let { "+86 ${it.take(3)}****${it.takeLast(4)}" }
