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


// how long after a forced refresh no other one is attempted
export const FORCED_REFRESH_PAUSE_MS = 30 * 1000


/**
 * Whether a refresh is attempted although the stored session metadata says the session token has
 * not expired. The service answered 401 to a request that was sent with the session metadata
 * `refusedWith` (the raw stored value); `stored` is what is stored now.
 *
 * The browser and the service disagree then: the cookies are stale (another browser profile state,
 * a restored tab), or the clocks differ. Waiting for the local expiry would leave the page without
 * data for up to the lifetime of a session token, so the session is renewed once:
 *
 * - only if the metadata is still the one the refused request was sent with: otherwise another
 *   request has renewed the session in the meantime and the request is just sent again;
 * - only if no such attempt was made in the last `FORCED_REFRESH_PAUSE_MS`: a service that refuses
 *   what its own refresh hands out is not asked in a loop.
 *
 * A request that was sent without a session (`refusedWith` is nothing) forces nothing.
 */
export const mayForceRefresh = ({
  refusedWith,
  stored,
  lastForcedAt = 0,
  now = Date.now(),
}) => {
  if (!refusedWith || refusedWith !== stored) return false

  return now - lastForcedAt >= FORCED_REFRESH_PAUSE_MS
}
