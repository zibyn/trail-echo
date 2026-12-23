package com.starsdom.trail.account

import com.starsdom.trail.net.trailClient
import com.zibyn.polaris.PasskeyPrompt
import com.zibyn.polaris.Polaris
import com.zibyn.polaris.PolarisConfig
import com.zibyn.polaris.TokenStore
import io.ktor.client.HttpClient
import io.ktor.client.engine.mock.MockEngine
import io.ktor.client.engine.mock.MockRequestHandleScope
import io.ktor.client.engine.mock.respond
import io.ktor.client.request.HttpRequestData
import io.ktor.client.request.HttpResponseData
import io.ktor.http.HttpHeaders
import io.ktor.http.HttpStatusCode
import io.ktor.http.content.OutgoingContent
import io.ktor.http.headersOf
import io.ktor.http.parseQueryString

internal class TestTokenStore(var value: String? = null) : TokenStore {
  override fun read() = value
  override fun write(value: String?) { this.value = value }
}

internal fun MockRequestHandleScope.json(body: String, status: HttpStatusCode = HttpStatusCode.OK) =
  respond(body, status, headersOf(HttpHeaders.ContentType, "application/json"))

internal const val SOLVABLE_CHALLENGE =
  """{"parameters":{"algorithm":"PBKDF2/SHA-256","nonce":"554e47b3e19cb6fd8f7e8c23ead53957","salt":"2c5905e1896874850e3377650b76c0ff","cost":1,"keyLength":32,"keyPrefix":""},"signature":"x"}"""

internal fun tokens(n: Int, expiresIn: Int = 600) =
  """{"access_token":"at$n","refresh_token":"rt$n","id_token":"id$n","token_type":"Bearer","expires_in":$expiresIn}"""

/** A Polaris that answers by path and records the form and headers of each request. */
internal class FakePolaris {
  val forms = mutableListOf<Pair<String, Map<String, String>>>()
  val authHeaders = mutableListOf<Pair<String, String?>>()
  var handlers = mutableMapOf<String, suspend MockRequestHandleScope.(Map<String, String>) -> HttpResponseData>()
  var store = TestTokenStore()
  val engine = MockEngine { req ->
    val body = (req.body as? OutgoingContent.ByteArrayContent)?.bytes()?.decodeToString().orEmpty()
    val form = parseQueryString(body).entries().associate { it.key to it.value.firstOrNull().orEmpty() }
    forms += req.url.encodedPath to form
    authHeaders += req.url.encodedPath to req.headers[HttpHeaders.Authorization]
    handlers[req.url.encodedPath]?.invoke(this, form) ?: respond("", HttpStatusCode.NotFound)
  }

  fun auth(passkeys: PasskeyPrompt? = null) =
    Polaris(PolarisConfig(issuer = "https://auth.test", clientId = "trail"), store, HttpClient(engine), passkeys)
  fun calls(path: String) = forms.count { it.first == path }
  fun lastForm(path: String) = forms.last { it.first == path }.second
}

/** The app API's engine: records each request and answers from [handler]. */
internal class FakeApi {
  val requests = mutableListOf<HttpRequestData>()
  var handler: suspend MockRequestHandleScope.(HttpRequestData) -> HttpResponseData = { respond("", HttpStatusCode.NotFound) }
  val engine = MockEngine { req -> requests += req; handler(req) }
  fun baseApi() = trailClient("https://api.test", "device", 12, engine) {}
}

internal fun HttpRequestData.form(): Map<String, String> {
  val body = (this.body as? OutgoingContent.ByteArrayContent)?.bytes()?.decodeToString().orEmpty()
  return parseQueryString(body).entries().associate { it.key to it.value.firstOrNull().orEmpty() }
}

internal fun HttpRequestData.jsonBody(): String =
  (body as? OutgoingContent.ByteArrayContent)?.bytes()?.decodeToString().orEmpty()

internal class MemoryAccountCache(var value: CachedAccount? = null, var legacy: Boolean = false) : AccountCache {
  override fun read() = value
  override fun write(account: CachedAccount?) { value = account }
  override fun clearLegacy(): Boolean {
    val had = legacy
    legacy = false
    if (had) value = null
    return had
  }
}

internal class FakePasskeys(
  override val available: Boolean = true,
  var response: String? = """{"id":"cred"}""",
) : PasskeyPrompt {
  val given = mutableListOf<String>()
  override suspend fun create(optionsJson: String): String? = response.also { given += optionsJson }
  override suspend fun get(optionsJson: String): String? = response.also { given += optionsJson }
}

