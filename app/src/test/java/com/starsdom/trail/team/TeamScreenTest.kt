package com.starsdom.trail.team

import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Test

// 06: a pending 建队 or 加入 resumes once after sign-in; cancelling the login does nothing.
class TeamScreenTest {
  @Test fun pendingJoinResumesOnceAfterSignIn() {
    val pending = PendingSignIn()
    var cleared = 0
    assertNull(pending.claim("4827", loggedIn = false) { cleared++ })
    assertEquals(0, cleared)
    assertEquals("4827", pending.claim("4827", loggedIn = true) { cleared++ })
    assertEquals(1, cleared)
    // Still pending while the caller's state catches up: not carried out a second time.
    assertNull(pending.claim("4827", loggedIn = true) { cleared++ })
    assertEquals(1, cleared)
    // Cleared, the same code can be asked for again later.
    assertNull(pending.claim(null, loggedIn = true) { cleared++ })
    assertEquals("4827", pending.claim("4827", loggedIn = true) { cleared++ })
    assertEquals(2, cleared)
  }

  @Test fun pendingCreateResumesOnce() {
    val pending = PendingSignIn()
    var cleared = 0
    assertEquals("", pending.claim("", loggedIn = true) { cleared++ })
    assertNull(pending.claim("", loggedIn = true) { cleared++ })
    assertEquals(1, cleared)
  }

  @Test fun cancelledLoginDoesNothing() {
    val pending = PendingSignIn()
    var cleared = 0
    assertNull(pending.claim("4827", loggedIn = false) { cleared++ })
    // Login closed: the pending action is gone, and even a later sign-in from elsewhere runs nothing.
    assertNull(pending.claim(null, loggedIn = false) { cleared++ })
    assertNull(pending.claim(null, loggedIn = true) { cleared++ })
    assertEquals(0, cleared)
  }
}
