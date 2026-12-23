package com.starsdom.trail.account

import android.content.Context
import com.starsdom.trail.track.PREF_SYNC
import com.starsdom.trail.track.PREF_SYNC_ACCOUNT
import com.starsdom.trail.track.PREF_SYNC_CURSOR
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.RobolectricTestRunner
import org.robolectric.RuntimeEnvironment
import org.robolectric.annotation.Config

@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35])
class AccountCacheStoreTest {
  private val prefs = RuntimeEnvironment.getApplication().getSharedPreferences("prefs", Context.MODE_PRIVATE)
  private val store = AccountCacheStore(prefs)

  @Test fun cachedAccountRoundTrips() {
    assertNull(store.read())
    val account = CachedAccount(42, "env", "+86 138****8000", "岩羊27", "av1")
    store.write(account)
    assertEquals(account, store.read())
    store.write(null)
    assertNull(store.read())
  }

  @Test fun currentAccountCacheSurvivesStartsWithNoLegacyCredential() {
    val account = CachedAccount(42, "env", "+86 138****8000", "岩羊27", "av1")
    store.write(account)
    prefs.edit().putString(PREF_NICKNAME, "旧键").apply()
    assertFalse(store.clearLegacy())
    assertEquals(account, store.read())
    assertFalse(prefs.contains(PREF_NICKNAME))
  }

  // Upgrade from the old encrypted phone + token: clear the token and profile cache, keep local ownership facts.
  @Test fun legacyCredentialIsClearedWithoutTouchingTracksOrSyncFact() {
    prefs.edit()
      .putString("account", "old-encrypted-secret")
      .putString(PREF_NICKNAME, "旧昵称")
      .putString(PREF_AVATAR, "old-avatar")
      .putBoolean(PREF_SYNC, true)
      .putString(PREF_SYNC_ACCOUNT, "13800138000")
      .putLong(PREF_SYNC_CURSOR, 77)
      .putString("account_cache", "stale")
      .commit()
    assertTrue(store.clearLegacy())
    assertFalse(prefs.contains("account"))
    assertFalse(prefs.contains(PREF_NICKNAME))
    assertFalse(prefs.contains(PREF_AVATAR))
    assertFalse(prefs.contains("account_cache"))
    assertEquals("13800138000", prefs.getString(PREF_SYNC_ACCOUNT, null))
    assertEquals(77L, prefs.getLong(PREF_SYNC_CURSOR, 0))
    assertTrue(prefs.getBoolean(PREF_SYNC, true))
    // A second start does not keep reporting a legacy credential.
    assertFalse(store.clearLegacy())
  }
}
