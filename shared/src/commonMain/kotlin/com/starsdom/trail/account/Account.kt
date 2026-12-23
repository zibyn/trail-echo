package com.starsdom.trail.account

import com.starsdom.trail.OfflineError
import io.ktor.client.request.HttpRequestBuilder
import io.ktor.client.request.bearerAuth

/**
 * The signed-in Trail Echo account: stable numeric [id] within [environment], issued by [generation]'s session.
 * [maskedPhone] is the login number only for display, never a data key; [nickname] and [avatar] are display caches.
 * [token] and [auth] ask the session for a live Polaris access token for this account on each request.
 */
class Account(
  val id: Long,
  val environment: String,
  val generation: Long,
  val maskedPhone: String? = null,
  val nickname: String? = null,
  val avatar: String? = null,
  private val bearer: suspend () -> String = { throw OfflineError("unauthorized") },
) {
  /** The stable key for this account's data, across devices and sessions. */
  val identity: String get() = "$environment:$id"

  fun sameSession(other: Account?): Boolean =
    other != null && id == other.id && environment == other.environment && generation == other.generation

  /** A live access token for this account, or [OfflineError] "unauthorized" once this session is no longer current. */
  suspend fun token(): String = bearer()

  /** A request's authorization block, with a token fetched for this account now. */
  suspend fun auth(): HttpRequestBuilder.() -> Unit {
    val token = token()
    return { bearerAuth(token) }
  }

  override fun equals(other: Any?): Boolean = other is Account &&
    id == other.id && environment == other.environment && generation == other.generation &&
    maskedPhone == other.maskedPhone && nickname == other.nickname && avatar == other.avatar

  override fun hashCode(): Int {
    var h = id.hashCode()
    h = 31 * h + environment.hashCode()
    h = 31 * h + generation.hashCode()
    h = 31 * h + (maskedPhone?.hashCode() ?: 0)
    h = 31 * h + (nickname?.hashCode() ?: 0)
    h = 31 * h + (avatar?.hashCode() ?: 0)
    return h
  }

  override fun toString(): String = "Account(id=$id, environment=$environment, generation=$generation)"
}
