import assert from 'node:assert/strict'
import { describe, it } from 'node:test'

import { isSessionEnded } from './session.js'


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
