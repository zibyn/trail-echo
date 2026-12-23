package com.starsdom.trail.account

// 登录 (spec §2.12): +86 numbers only, by a texted code through Polaris. Asked for only by 队伍 and 开启同步; logged out,
// everything else works and data stays on the phone. The Polaris SDK owns the encrypted tokens; here only the current
// account's numeric id and display cache are kept, plus clearing the old Trail Echo encrypted credential on upgrade.

import android.content.SharedPreferences
import com.starsdom.trail.net.wire
import java.security.KeyStore
import kotlinx.serialization.decodeFromString
import kotlinx.serialization.encodeToString

/** SharedPreferences: the account's 昵称 as last heard from the server (ux-v3 §8.4 第 5 条). */
const val PREF_NICKNAME = "nickname"

const val MAX_NICKNAME = 12

/** Characters as the server counts them: an emoji is one. */
fun nicknameLength(s: String) = s.codePointCount(0, s.length)

/** [draft] trimmed, or null if that's empty or over [MAX_NICKNAME] (the server's rule, nickname.go). */
fun nicknameOf(draft: String): String? = draft.trim().takeIf { it.isNotEmpty() && nicknameLength(it) <= MAX_NICKNAME }

/** The 首字 a dot or an avatar shows (ux-v3 §8.4 第 7 条): the first character whole, an emoji included. */
fun initial(name: String) = if (name.isEmpty()) "" else String(Character.toChars(name.codePointAt(0)))

/** 「+86 138****8000」 (C6-39). */
fun maskedPhone(phone: String) = "+86 " + phone.take(3) + "****" + phone.takeLast(4)

/** [text] as the 11-digit number the server takes (spaces, dashes and +86 dropped), or null if it's not a mainland mobile. */
fun mainlandPhone(text: String): String? {
  val digits = text.filterNot { it == ' ' || it == '-' }.removePrefix("+86").let { if (it.length == 13) it.removePrefix("86") else it }
  return digits.takeIf { Regex("1[3-9][0-9]{9}").matches(it) }
}

/**
 * The current account cache, bound to its environment and numeric id. On first start after upgrading it also clears the
 * pre-Polaris encrypted token and its nickname/avatar cache, while leaving local tracks, 标注 and the sync ownership
 * fact for ticket 05.
 */
class AccountCacheStore(private val prefs: SharedPreferences) : AccountCache {
  override fun read(): CachedAccount? = prefs.getString(PREF_ACCOUNT_CACHE, null)?.let { stored ->
    runCatching { wire.decodeFromString<CachedAccount>(stored) }.getOrNull()
  }

  override fun write(account: CachedAccount?) {
    val edit = prefs.edit()
    if (account == null) edit.remove(PREF_ACCOUNT_CACHE).commit()
    else edit.putString(PREF_ACCOUNT_CACHE, wire.encodeToString(account)).commit()
  }

  override fun clearLegacy(): Boolean {
    val legacy = prefs.contains(LEGACY_ACCOUNT)
    if (legacy) {
      runCatching {
        val store = KeyStore.getInstance("AndroidKeyStore").apply { load(null) }
        if (store.containsAlias(LEGACY_ALIAS)) store.deleteEntry(LEGACY_ALIAS)
      }
      prefs.edit().remove(LEGACY_ACCOUNT).remove(PREF_NICKNAME).remove(PREF_AVATAR).remove(PREF_ACCOUNT_CACHE).commit()
      return true
    }
    // Old display cache keys are not used any more; the current account cache stays.
    if (prefs.contains(PREF_NICKNAME) || prefs.contains(PREF_AVATAR)) {
      prefs.edit().remove(PREF_NICKNAME).remove(PREF_AVATAR).commit()
    }
    return false
  }

  private companion object {
    const val PREF_ACCOUNT_CACHE = "account_cache"
    /** The pre-Polaris AccountStore's encrypted phone + token, and its Keystore key alias. */
    const val LEGACY_ACCOUNT = "account"
    const val LEGACY_ALIAS = "account"
  }
}
