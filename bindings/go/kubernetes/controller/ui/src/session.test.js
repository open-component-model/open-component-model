import assert from 'node:assert/strict'
import { describe, it } from 'node:test'

import {
  FORCED_REFRESH_PAUSE_MS,
  isSessionEnded,
  mayForceRefresh,
} from './session.js'


describe('isSessionEnded', () => {
  const end = 1_800_000_000 // seconds
  const meta = {version: 'v2', exp: end - 3600, session_exp: end}

  it('is false before the end and true from the end on', () => {
    assert.equal(isSessionEnded(meta, end * 1000 - 1), false)
    assert.equal(isSessionEnded(meta, end * 1000), true)
    assert.equal(isSessionEnded(meta, end * 1000 + 1), true)
  })

  it('does not depend on the expiry of the session token', () => {
    assert.equal(isSessionEnded({...meta, exp: end - 7200}, (end - 3600) * 1000), false)
  })

  it('is false when the service reports no end', () => {
    for (const unknown of [{version: 'v2', exp: 1}, {session_exp: 0}, {session_exp: null}, {session_exp: 'soon'}, null, undefined]) {
      assert.equal(isSessionEnded(unknown, end * 1000), false)
    }
  })
})


describe('mayForceRefresh', () => {
  const now = 1_800_000_000_000
  const session = JSON.stringify({version: 'v2', exp: 1_800_000_300, session_exp: 1_800_086_400})
  const renewed = JSON.stringify({version: 'v2', exp: 1_800_000_600, session_exp: 1_800_086_400})

  it('is true when the service refused a request sent with the session that is still stored', () => {
    assert.equal(mayForceRefresh({refusedWith: session, stored: session, now}), true)
  })

  it('is false when another request has renewed the session since the request was sent', () => {
    assert.equal(mayForceRefresh({refusedWith: session, stored: renewed, now}), false)
  })

  it('is false for a request that was sent without a session, or when none is stored any more', () => {
    assert.equal(mayForceRefresh({refusedWith: null, stored: session, now}), false)
    assert.equal(mayForceRefresh({refusedWith: undefined, stored: session, now}), false)
    assert.equal(mayForceRefresh({refusedWith: null, stored: null, now}), false)
    assert.equal(mayForceRefresh({refusedWith: session, stored: null, now}), false)
  })

  it('is attempted once, not in a loop: no second one until the pause has passed', () => {
    assert.equal(mayForceRefresh({refusedWith: session, stored: session, lastForcedAt: now - 1, now}), false)
    assert.equal(mayForceRefresh({
      refusedWith: session,
      stored: session,
      lastForcedAt: now - FORCED_REFRESH_PAUSE_MS + 1,
      now,
    }), false)
    assert.equal(mayForceRefresh({
      refusedWith: session,
      stored: session,
      lastForcedAt: now - FORCED_REFRESH_PAUSE_MS,
      now,
    }), true)
  })
})
