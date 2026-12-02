import assert from 'node:assert/strict'
import { describe, it } from 'node:test'

import {
  retryAfterSeconds,
  retryHint,
  serviceMessage,
} from './serviceError.js'


describe('serviceMessage', () => {
  it('reads the message of an api/v2 error', () => {
    const body = JSON.stringify({error: {code: 'invalid_argument', message: 'resources[0] exists in the tenants "a/x", "b/y"'}})

    assert.equal(serviceMessage(body), 'resources[0] exists in the tenants "a/x", "b/y"')
  })

  it('takes plain text as it is', () => {
    assert.equal(serviceMessage('the parameter tenant is required\n'), 'the parameter tenant is required')
  })

  it('takes JSON that is no api/v2 error as text', () => {
    assert.equal(serviceMessage('{"detail": "x"}'), '{"detail": "x"}')
    assert.equal(serviceMessage('{"error": {"code": "internal", "message": ""}}'), '{"error": {"code": "internal", "message": ""}}')
    assert.equal(serviceMessage('null'), 'null')
  })

  it('is null without a body', () => {
    for (const body of ['', '  \n', null, undefined]) {
      assert.equal(serviceMessage(body), null)
    }
  })
})


describe('retryAfterSeconds', () => {
  const now = Date.parse('2026-12-02T10:00:00Z')

  it('reads seconds', () => {
    assert.equal(retryAfterSeconds('30', now), 30)
    assert.equal(retryAfterSeconds(' 0 ', now), 0)
  })

  it('reads a date', () => {
    assert.equal(retryAfterSeconds('Wed, 02 Dec 2026 10:00:45 GMT', now), 45)
    assert.equal(retryAfterSeconds('Wed, 02 Dec 2026 09:59:00 GMT', now), 0)
  })

  it('is null for a header that is absent or cannot be read', () => {
    for (const header of [null, undefined, '', 'soon', '-5', '1.5']) {
      assert.equal(retryAfterSeconds(header, now), null)
    }
  })
})


describe('retryHint', () => {
  it('says when to try again', () => {
    assert.equal(retryHint(30), 'try again in 30 seconds')
    assert.equal(retryHint(1), 'try again in 1 second')
    assert.equal(retryHint(0), 'try again now')
    assert.equal(retryHint(null), 'try again later')
  })
})
