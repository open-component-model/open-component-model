import assert from 'node:assert/strict'
import { describe, it } from 'node:test'

import {
  bindingsCover,
  distinctTenants,
  knownTenants,
  literalTenant,
  severalTenants,
  tenantLabel,
  tenantOf,
  usageKey,
} from './tenant.js'


describe('tenantOf', () => {
  it('reads the tenant of an entry, the empty tenant included', () => {
    assert.equal(tenantOf({tenant: 'a/x'}), 'a/x')
    assert.equal(tenantOf({tenant: ''}), '')
  })

  it('is null for what names no tenant', () => {
    for (const entry of [{}, {tenant: null}, {tenant: undefined}, {tenant: 1}, null, undefined]) {
      assert.equal(tenantOf(entry), null)
    }
  })
})


describe('distinctTenants and severalTenants', () => {
  it('lists every tenant once, sorted, and skips entries without one', () => {
    const entries = [{tenant: 'b/y'}, {tenant: ''}, {tenant: 'a/x'}, {tenant: null}, {tenant: 'b/y'}, {}]

    assert.deepEqual(distinctTenants(entries), ['', 'a/x', 'b/y'])
    assert.equal(severalTenants(entries), true)
  })

  it('does not count one tenant, or none, as several', () => {
    assert.equal(severalTenants([]), false)
    assert.equal(severalTenants([{tenant: 'a/x'}, {tenant: 'a/x'}]), false)
    assert.equal(severalTenants([{tenant: 'a/x'}, {tenant: null}]), false)
    assert.equal(severalTenants([{tenant: ''}, {tenant: 'a/x'}]), true)
  })
})


describe('usageKey', () => {
  const identity = 'example.org/app:1.0.0_img:1.0.0:_resource'

  it('tells the usages of two tenants apart', () => {
    assert.notEqual(usageKey(identity, 'a/x'), usageKey(identity, 'b/y'))
  })

  it('gives the empty tenant a key of its own', () => {
    assert.notEqual(usageKey(identity, ''), usageKey(identity, null))
    assert.notEqual(usageKey(identity, ''), usageKey(identity, 'a/x'))
  })

  it('is the identity alone without a tenant', () => {
    assert.equal(usageKey(identity, null), identity)
    assert.equal(usageKey(identity, undefined), identity)
  })

  it('is stable', () => {
    assert.equal(usageKey(identity, 'a/x'), usageKey(identity, 'a/x'))
  })
})


describe('tenantLabel', () => {
  it('names the empty tenant', () => {
    assert.equal(tenantLabel(''), 'no tenant')
    assert.equal(tenantLabel('a/x'), 'a/x')
  })
})


describe('literalTenant', () => {
  const cases = [
    {pattern: '', want: ''},
    {pattern: 'team', want: 'team'},
    {pattern: 'prod/team-a', want: 'prod/team-a'},
    {pattern: 'prod/team\\-a', want: 'prod/team-a'},
    {pattern: 'prod\\/team', want: 'prod/team'},
    {pattern: '.*', want: null},
    {pattern: 'prod/.*', want: null},
    {pattern: 'a|b', want: null},
    {pattern: 'a.b', want: null},
    {pattern: 'a\\.b', want: null}, // no tenant has a dot in its name
    {pattern: 'a\\d', want: null},
    {pattern: 'a/b/c', want: null},
    {pattern: 'Team', want: null},
    {pattern: '(a/x)', want: null},
  ]

  for (const {pattern, want} of cases) {
    it(`${JSON.stringify(pattern)} names ${JSON.stringify(want)}`, () => {
      assert.equal(literalTenant(pattern), want)
    })
  }
})


describe('bindingsCover', () => {
  const bindings = [
    {role: 'reader', tenants: ['a/.*']},
    {role: 'writer', tenants: ['b/y', '']},
  ]

  it('matches the whole name', () => {
    assert.equal(bindingsCover(bindings, 'a/x'), true)
    assert.equal(bindingsCover(bindings, 'b/y'), true)
    assert.equal(bindingsCover(bindings, ''), true)
    assert.equal(bindingsCover(bindings, 'b/yy'), false)
    assert.equal(bindingsCover(bindings, 'c/a/x'), false)
    assert.equal(bindingsCover([{role: 'reader', tenants: ['a/x|b']}], 'b/y'), false)
  })

  it('covers nothing without bindings', () => {
    assert.equal(bindingsCover([], 'a/x'), false)
    assert.equal(bindingsCover([{role: 'reader'}], 'a/x'), false)
  })

  it('leaves a pattern it cannot evaluate to the service', () => {
    assert.equal(bindingsCover([{role: 'reader', tenants: ['(?P<n>a)']}], 'zzz'), true)
  })
})


describe('knownTenants', () => {
  it('joins the tenants the bindings name with the visible ones that were seen', () => {
    const bindings = [
      {role: 'reader', tenants: ['a/x', 'b/.*']},
      {role: 'writer', tenants: ['a/x']},
    ]

    assert.deepEqual(knownTenants({bindings, seen: ['b/y', 'c/z', 'a/x']}), ['a/x', 'b/y'])
  })

  it('knows nothing of an administrator of every tenant until tenants were seen', () => {
    const bindings = [{role: 'admin', tenants: ['.*']}]

    assert.deepEqual(knownTenants({bindings, seen: []}), [])
    assert.deepEqual(knownTenants({bindings, seen: ['kind/default', '']}), ['', 'kind/default'])
  })

  it('takes what was seen when the service reports no bindings', () => {
    assert.deepEqual(knownTenants({bindings: undefined, seen: ['b/y', 'a/x']}), ['a/x', 'b/y'])
  })
})
