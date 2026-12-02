/**
 * Whether the session has reached the age at which it ends: `session_exp` of the answer of a login
 * or a refresh (seconds since the epoch). It cannot be renewed any more then, the user logs in
 * again. A service without authentication reports no end: its session never ends.
 *
 * This module has no dependency so it runs under `node --test`.
 */
export const isSessionEnded = (sessionMeta, now = Date.now()) => {
  const end = sessionMeta?.session_exp

  if (typeof end !== 'number' || end <= 0) return false

  // compare milliseconds
  return now >= end * 1000
}
