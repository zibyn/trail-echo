package com.starsdom.trail.account

import android.content.Context
import com.starsdom.trail.BuildConfig
import com.starsdom.trail.offline.trailClient
import com.zibyn.polaris.KeystoreTokenStore
import com.zibyn.polaris.Polaris
import com.zibyn.polaris.PolarisConfig
import com.zibyn.polaris.passkeyPrompt
import io.ktor.client.request.bearerAuth
import kotlinx.coroutines.runBlocking

/**
 * The process's one Polaris SDK, KeystoreTokenStore, account session and sign-in flow. Only the issuer and public
 * client ID come from the build; no secret is in the APK.
 */
object AccountRuntime {
  @Volatile private var runtime: Runtime? = null
  @Volatile private var restored: RestoreResult? = null

  fun session(context: Context): AccountSession = get(context).session

  fun signIn(context: Context): PolarisSignIn = get(context).signIn

  /** Restores the current account once per process (the old encrypted credential is cleared safely). */
  fun restore(context: Context): RestoreResult {
    val r = get(context)
    return synchronized(this) {
      restored ?: runBlocking { r.session.restore() }.also { restored = it }
    }
  }

  private fun get(context: Context): Runtime = runtime ?: synchronized(this) {
    runtime ?: create(context.applicationContext).also { runtime = it }
  }

  private fun create(ctx: Context): Runtime {
    val prefs = ctx.getSharedPreferences("prefs", Context.MODE_PRIVATE)
    val polaris = Polaris(
      PolarisConfig(issuer = BuildConfig.POLARIS_ISSUER, clientId = BuildConfig.POLARIS_CLIENT_ID),
      KeystoreTokenStore(ctx),
      passkeys = passkeyPrompt(ctx),
    )
    val environment = "${BuildConfig.API_URL}|${BuildConfig.POLARIS_ISSUER}"
    val session = AccountSession(polaris, environment, AccountCacheStore(prefs))
    val net = trailClient(prefs)
    val signIn = PolarisSignIn(polaris, session) { token: String, idToken: String? ->
      // The ID token is login proof for provisioning only: never a Bearer credential, never logged.
      net.postMe(xPolarisIdToken = idToken?.takeIf { it.isNotBlank() }, block = { bearerAuth(token) }).body()
    }
    return Runtime(session, signIn)
  }

  private class Runtime(val session: AccountSession, val signIn: PolarisSignIn)
}
