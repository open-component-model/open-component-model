import assert from 'node:assert/strict'
import { describe, it } from 'node:test'

import {
  compareVersions,
  trackedComponents,
} from './trackedComponents.js'


// as `GET api/v2/scan-policies` answers
const policy = ({
  id,
  tenant = '',
  component,
  spec = {},
  summary,
  ...more
}) => {
  return {
    id: id,
    tenant: tenant,
    origin: {},
    spec: {
      repository: {type: 'OCIRepository/v1', baseUrl: 'registry.example.org', subPath: 'ocm'},
      component: component,
      ...spec,
    },
    generation: 1,
    expanded_generation: 1,
    last_expanded_at: '2026-12-01T10:00:00Z',
    summary_revision: 7,
    created_at: '2026-12-01T09:00:00Z',
    updated_at: '2026-12-01T09:00:00Z',
    deleted_at: null,
    ...(summary && {summary}),
    ...more,
  }
}

const summary = (more) => {
  return {
    resources: 4,
    artifacts: 3,
    scanned: 3,
    pending: 1,
    failed: 0,
    findings: [],
    versions: [],
    ...more,
  }
}


describe('compareVersions', () => {
  it('orders numbers as numbers', () => {
    const versions = ['1.9.0', '1.10.0', '1.2.0', '2.0.0', '0.30.1']

    assert.deepEqual(versions.sort(compareVersions), ['0.30.1', '1.2.0', '1.9.0', '1.10.0', '2.0.0'])
  })

  it('ignores a leading v and puts a version with a suffix before the one without', () => {
    assert.equal(compareVersions('v1.2.0', '1.2.0'), 0)
    assert.ok(compareVersions('1.2.0-rc.1', '1.2.0') < 0)
    assert.ok(compareVersions('1.2.0', '1.2.0-rc.1') > 0)
    assert.ok(compareVersions('1.2.0-rc.1', '1.2.0-rc.2') < 0)
    assert.ok(compareVersions('1.2.0-rc.1', '1.1.9') > 0)
  })

  it('orders versions that are no numbers at all', () => {
    assert.ok(compareVersions('1.2', '1.2.0') < 0)
    assert.ok(compareVersions('latest', 'stable') < 0)
    assert.equal(compareVersions('main', 'main'), 0)
  })
})


describe('trackedComponents', () => {
  it('has one entry per policy with what its summary says', () => {
    const entries = trackedComponents([policy({
      id: 'team.app',
      tenant: 'team',
      component: 'example.org/app',
      summary: summary({
        findings: [
          {type: 'finding/license', severity: 'CLEAN', open: 0},
          {type: 'finding/vulnerability', severity: 'CRITICAL', open: 4},
        ],
        versions: [
          // a recursive policy lists the versions of what the component refers to as well
          {component: 'example.org/app', version: '1.9.0', resources: 2, worst: []},
          {component: 'example.org/app', version: '1.10.0', resources: 2, worst: []},
          {component: 'example.org/lib', version: '3.0.0', resources: 1, worst: []},
        ],
        last_scan_at: '2026-12-02T08:00:00Z',
      }),
    })])

    assert.deepEqual(entries, [{
      id: 'team.app',
      name: 'example.org/app',
      tenant: 'team',
      versions: ['1.10.0', '1.9.0'],
      resources: 4,
      scanned: 3,
      pending: 1,
      failed: 0,
      findings: [{type: 'finding/vulnerability', severity: 'CRITICAL', open: 4}],
      lastScanAt: '2026-12-02T08:00:00Z',
      error: null,
      isSuspended: false,
    }])
  })

  it('knows no counts before the first summary, and the versions only if the policy names them', () => {
    const [named, open] = trackedComponents([
      policy({id: 'a', component: 'example.org/a', spec: {versions: {exact: ['1.0.0', '1.1.0', '1.0.0']}}}),
      policy({id: 'b', component: 'example.org/b', spec: {versions: {latest: 2}}}),
    ])

    assert.deepEqual(named.versions, ['1.1.0', '1.0.0'])
    assert.deepEqual(open.versions, [])
    for (const entry of [named, open]) {
      assert.equal(entry.resources, null)
      assert.equal(entry.scanned, null)
      assert.equal(entry.pending, null)
      assert.equal(entry.failed, null)
      assert.deepEqual(entry.findings, [])
      assert.equal(entry.lastScanAt, null)
    }
  })

  it('does not take the versions a policy names for those it covers once there is a summary', () => {
    const [entry] = trackedComponents([policy({
      id: 'a',
      component: 'example.org/a',
      spec: {versions: {exact: ['1.0.0', '9.9.9']}},
      summary: summary({versions: [{component: 'example.org/a', version: '1.0.0', resources: 1, worst: []}]}),
    })])

    assert.deepEqual(entry.versions, ['1.0.0'])
  })

  it('says why a policy could not be expanded and whether it is suspended', () => {
    const [failed, suspended] = trackedComponents([
      policy({id: 'a', component: 'example.org/a', last_error: 'component not found'}),
      policy({id: 'b', component: 'example.org/b', spec: {suspend: true}}),
    ])

    assert.equal(failed.error, 'component not found')
    assert.equal(failed.isSuspended, false)
    assert.equal(suspended.error, null)
    assert.equal(suspended.isSuspended, true)
  })

  it('sorts by component, tenant and id and leaves out deleted policies', () => {
    const entries = trackedComponents([
      policy({id: 'b.y.app', tenant: 'b/y', component: 'example.org/app'}),
      policy({id: 'lib', component: 'example.org/lib'}),
      policy({id: 'a.x.app2', tenant: 'a/x', component: 'example.org/app'}),
      policy({id: 'a.x.app', tenant: 'a/x', component: 'example.org/app'}),
      policy({id: 'gone', component: 'example.org/a', deleted_at: '2026-12-01T12:00:00Z'}),
    ])

    assert.deepEqual(entries.map((entry) => entry.id), ['a.x.app', 'a.x.app2', 'b.y.app', 'lib'])
    assert.deepEqual(trackedComponents([]), [])
  })
})
