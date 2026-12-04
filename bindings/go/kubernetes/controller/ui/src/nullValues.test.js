import assert from 'node:assert/strict'
import { describe, it } from 'node:test'

import { removeNullValues } from './nullValues.js'
import { scannerSummary } from './scanners.js'


describe('removeNullValues', () => {
  it('drops members that are null, at every depth, and what is left empty by it', () => {
    assert.deepEqual(removeNullValues({
      name: 'trivy',
      version: null,
      last_error: '',
      pending: 0,
      healthy: false,
      nested: {kept: 1, dropped: null},
      emptied: {dropped: null},
      empty: {},
    }), {
      name: 'trivy',
      last_error: '',
      pending: 0,
      healthy: false,
      nested: {kept: 1},
    })
  })

  it('keeps a list a list', () => {
    const cleaned = removeNullValues({
      finding_types: ['finding/sarif'],
      resource_types: ['blob', null, 'ociImage'],
      none: [],
      entries: [{name: 'a', version: null}, {version: null}, null],
    })

    assert.deepEqual(cleaned, {
      finding_types: ['finding/sarif'],
      resource_types: ['blob', 'ociImage'],
      entries: [{name: 'a'}],
    })
    assert.ok(Array.isArray(cleaned.finding_types), 'not an object with the members 0, 1, …')
  })

  it('takes a list itself', () => {
    assert.deepEqual(removeNullValues([1, null, {a: null}, [null], 'x']), [1, 'x'])
  })

  it('leaves the details of a scanner readable: its finding types are listed', () => {
    // as the services page shows them, before they are written as YAML
    const pushing = scannerSummary({name: 'ci-sarif', push_only: true, healthy: true, finding_types: ['finding/sarif']})
    assert.deepEqual(removeNullValues(pushing.details), {
      name: 'ci-sarif',
      push_only: true,
      finding_types: ['finding/sarif'],
    })

    const asked = scannerSummary({
      name: 'trivy',
      healthy: true,
      db_updated_at: null,
      finding_types: ['finding/vulnerability'],
      resource_types: ['blob', 'ociImage'],
    })
    assert.deepEqual(removeNullValues(asked.details), {
      name: 'trivy',
      healthy: true,
      finding_types: ['finding/vulnerability'],
      resource_types: ['blob', 'ociImage'],
    })
  })
})
