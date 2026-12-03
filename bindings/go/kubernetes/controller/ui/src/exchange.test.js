import assert from 'node:assert/strict'
import { describe, it } from 'node:test'

import {
  EXPORT_FORMATS,
  exportFileName,
  exportNote,
  failureOf,
  fileNameOf,
  omittedFindings,
  resourceLabel,
  scopeWarning,
  VEX_DEFAULT_SCOPE,
  VEX_SCOPES,
  vexStatementRows,
  vexSummary,
} from './exchange.js'


// an error as `raiseIfNotOk` of api.js throws it
const refused = ({status, serviceMessage = null, retryAfter = null}) => {
  const error = Error(`${status}`)
  error.status = status
  error.serviceMessage = serviceMessage
  error.retryAfter = retryAfter
  return error
}


describe('EXPORT_FORMATS', () => {
  it('are the three formats of the service', () => {
    assert.deepEqual(EXPORT_FORMATS.map((format) => format.id), ['cyclonedx', 'openvex', 'sarif'])
    assert.deepEqual(EXPORT_FORMATS.map((format) => format.label), ['CycloneDX', 'OpenVEX', 'SARIF'])
  })
})


describe('fileNameOf', () => {
  it('reads the name the service gives a document', () => {
    assert.equal(fileNameOf('attachment; filename="kind.default.demo.cdx.json"'), 'kind.default.demo.cdx.json')
    assert.equal(fileNameOf('attachment; filename="demo.42.sarif"'), 'demo.42.sarif')
    assert.equal(fileNameOf('attachment; filename=demo.openvex.json'), 'demo.openvex.json')
  })

  it('prefers the extended form', () => {
    assert.equal(
      fileNameOf('attachment; filename="demo.cdx.json"; filename*=UTF-8\'\'d%C3%A9mo.cdx.json'),
      'démo.cdx.json',
    )
    // an extended form that is not what it claims is no name
    assert.equal(fileNameOf('attachment; filename="demo.cdx.json"; filename*=UTF-8\'\'%E0%A4%A'), 'demo.cdx.json')
  })

  it('never names a directory', () => {
    assert.equal(fileNameOf('attachment; filename="../../etc/demo.sarif"'), 'demo.sarif')
    assert.equal(fileNameOf('attachment; filename="C:\\temp\\demo.sarif"'), 'demo.sarif')
  })

  it('has no name without one', () => {
    assert.equal(fileNameOf(null), null)
    assert.equal(fileNameOf(''), null)
    assert.equal(fileNameOf('attachment'), null)
    assert.equal(fileNameOf('attachment; filename=""'), null)
  })
})


describe('exportFileName', () => {
  it('names a document as the service does, for an answer whose header cannot be read', () => {
    assert.equal(exportFileName({policyId: 'demo', format: 'cyclonedx'}), 'demo.cdx.json')
    assert.equal(exportFileName({policyId: 'demo', format: 'openvex'}), 'demo.openvex.json')
    assert.equal(exportFileName({policyId: 'kind.default.demo', resourceId: 42, format: 'sarif'}), 'kind.default.demo.42.sarif')
  })
})


describe('omittedFindings', () => {
  it('reads the number of findings a format could not carry', () => {
    assert.equal(omittedFindings('3'), 3)
    assert.equal(omittedFindings(' 12 '), 12)
    assert.equal(omittedFindings('0'), 0)
  })

  it('counts none if the header is absent or no number', () => {
    assert.equal(omittedFindings(null), 0)
    assert.equal(omittedFindings(''), 0)
    assert.equal(omittedFindings('many'), 0)
    assert.equal(omittedFindings('-1'), 0)
  })
})


describe('exportNote', () => {
  it('names the file', () => {
    assert.equal(exportNote({fileName: 'demo.sarif', omitted: 0, format: 'sarif'}), 'Exported demo.sarif')
  })

  it('says how many findings were left out, and why', () => {
    assert.equal(
      exportNote({fileName: 'demo.openvex.json', omitted: 3, format: 'openvex'}),
      'Exported demo.openvex.json. 3 findings were left out: OpenVEX carries vulnerabilities only',
    )
    assert.equal(
      exportNote({fileName: 'demo.cdx.json', omitted: 1, format: 'cyclonedx'}),
      'Exported demo.cdx.json. 1 finding was left out: CycloneDX carries vulnerabilities and licences only',
    )
  })
})


describe('failureOf', () => {
  const fallback = 'The findings could not be exported'

  it('shows what the service says about an export of too many findings, without a retry', () => {
    const failure = failureOf(refused({
      status: 400,
      serviceMessage: 'scan policy "demo" has 61234 findings; an export holds at most 50000: export its resources one by one',
    }), fallback)

    assert.deepEqual(failure, {
      message: 'scan policy "demo" has 61234 findings; an export holds at most 50000: export its resources one by one',
      canRetry: false,
    })
  })

  it('says when to try again if the service is writing as many exports as it writes at a time', () => {
    const failure = failureOf(refused({
      status: 429,
      serviceMessage: '2 exports are being written, which is as many as the service writes at a time; ask again later',
      retryAfter: 30,
    }), fallback)

    assert.deepEqual(failure, {
      message: '2 exports are being written, which is as many as the service writes at a time; ask again later, '
        + 'try again in 30 seconds',
      canRetry: true,
    })
  })

  it('is readable for a 429 that says nothing', () => {
    assert.deepEqual(failureOf(refused({status: 429}), fallback), {
      message: 'The service is busy, try again later',
      canRetry: true,
    })
  })

  it('shows what the service says about a policy or resource that is gone, or not the user\'s', () => {
    assert.deepEqual(failureOf(refused({status: 404, serviceMessage: 'scan policy "demo" not found'}), fallback), {
      message: 'scan policy "demo" not found',
      canRetry: false,
    })
    assert.deepEqual(failureOf(refused({status: 403, serviceMessage: 'permission denied'}), fallback), {
      message: 'permission denied',
      canRetry: false,
    })
  })

  it('falls back for a refusal without a message, and for everything else, which may pass', () => {
    assert.deepEqual(failureOf(refused({status: 400}), fallback), {message: fallback, canRetry: false})
    assert.deepEqual(failureOf(refused({status: 500, serviceMessage: 'internal'}), fallback), {
      message: fallback,
      canRetry: true,
    })
    // no answer at all
    assert.deepEqual(failureOf(TypeError('Failed to fetch'), fallback), {message: fallback, canRetry: true})
  })

  it('shows what the service says about a document that is no VEX document', () => {
    const failure = failureOf(refused({
      status: 400,
      serviceMessage: 'the request body is not what the operation takes: neither an OpenVEX nor a CycloneDX document',
    }), 'The VEX document could not be imported')

    assert.equal(failure.canRetry, false)
    assert.match(failure.message, /neither an OpenVEX nor a CycloneDX document/)
  })
})


describe('scopes of an import', () => {
  it('default to one version of a resource, the narrowest', () => {
    assert.equal(VEX_DEFAULT_SCOPE, 'single')
    assert.deepEqual(VEX_SCOPES, ['single', 'artefact', 'component', 'global'])
    assert.equal(scopeWarning(VEX_DEFAULT_SCOPE), null)
  })

  it('warn in one line about every wider scope', () => {
    for (const scope of VEX_SCOPES.filter((scope) => scope !== VEX_DEFAULT_SCOPE)) {
      const warning = scopeWarning(scope)

      assert.ok(warning, scope)
      assert.equal(warning.includes('\n'), false)
    }
    assert.match(scopeWarning('artefact'), /all versions of that resource/)
    assert.match(scopeWarning('component'), /all resources of that component/)
    assert.match(scopeWarning('global'), /all resources of the tenant/)
  })
})


// the resources of a policy as `GET api/v2/resources` lists them, reduced to what is read
const resources = [
  {id: 7, resource: {name: 'podinfo', version: '6.5.0', type: 'ociImage'}},
  {id: 8, resource: {name: 'podinfo', version: '6.6.0', type: 'ociImage'}},
  {id: 9, resource: {name: 'chart', type: 'helmChart'}},
]

// a `VEXImportResult` with a statement of every outcome
const result = {
  policy_id: 'kind.default.demo',
  tenant: 'kind/default',
  scope: 'single',
  document_id: 'https://example.org/vex/2026-001',
  created: 2,
  existing: 1,
  statements: [
    {
      index: 0,
      vulnerability: 'CVE-2024-0001',
      status: 'not_affected',
      outcome: 'applied',
      rescorings: [
        {id: 'r-1', created: true, resource_ids: [7, 8]},
        {id: 'r-2', created: true, resource_ids: [8]},
        {id: 'r-3', created: false, resource_ids: [9]},
      ],
    },
    {
      index: 1,
      vulnerability: 'CVE-2024-0002',
      status: 'fixed',
      outcome: 'unmatched',
      reason: 'no open finding of the resources is about CVE-2024-0002 in pkg:golang/example.org/lib',
      rescorings: [],
    },
    {
      index: 2,
      vulnerability: 'CVE-2024-0003',
      status: 'under_investigation',
      outcome: 'skipped',
      reason: 'the status under_investigation decides nothing',
      rescorings: [],
    },
  ],
}


describe('resourceLabel', () => {
  it('names a resource by name and version', () => {
    assert.equal(resourceLabel(resources[0]), 'podinfo:6.5.0')
    assert.equal(resourceLabel(resources[2]), 'chart')
  })
})


describe('vexStatementRows', () => {
  it('has a row per statement, in the order of the document', () => {
    const rows = vexStatementRows(result, resources)

    assert.deepEqual(rows.map((row) => row.index), [0, 1, 2])
    assert.deepEqual(rows.map((row) => row.vulnerability), ['CVE-2024-0001', 'CVE-2024-0002', 'CVE-2024-0003'])
    assert.deepEqual(rows.map((row) => row.outcome), ['applied', 'unmatched', 'skipped'])
  })

  it('counts created and existing rescorings of an applied statement and names its resources once', () => {
    const [applied] = vexStatementRows(result, resources)

    assert.deepEqual(applied, {
      index: 0,
      vulnerability: 'CVE-2024-0001',
      status: 'not_affected',
      outcome: 'applied',
      reason: null,
      created: 2,
      existing: 1,
      resources: ['podinfo:6.5.0', 'podinfo:6.6.0', 'chart'],
    })
  })

  it('gives the reason of a statement that matched nothing or was skipped', () => {
    const [, unmatched, skipped] = vexStatementRows(result, resources)

    assert.deepEqual(unmatched, {
      index: 1,
      vulnerability: 'CVE-2024-0002',
      status: 'fixed',
      outcome: 'unmatched',
      reason: 'no open finding of the resources is about CVE-2024-0002 in pkg:golang/example.org/lib',
      created: 0,
      existing: 0,
      resources: [],
    })
    assert.equal(skipped.reason, 'the status under_investigation decides nothing')
    assert.equal(skipped.created + skipped.existing, 0)
  })

  it('names a resource the list of the policy does not know by its id', () => {
    const [applied] = vexStatementRows(result, [resources[0]])

    assert.deepEqual(applied.resources, ['podinfo:6.5.0', 'resource 8', 'resource 9'])
    assert.deepEqual(vexStatementRows(result)[0].resources, ['resource 7', 'resource 8', 'resource 9'])
  })

  it('has no rows for a document without statements', () => {
    assert.deepEqual(vexStatementRows({...result, statements: []}, resources), [])
  })
})


describe('vexSummary', () => {
  it('sums up an import in one line', () => {
    assert.equal(
      vexSummary(result),
      '2 rescorings created, 1 in force already. 3 statements: 1 applied, 1 unmatched, 1 skipped.',
    )
  })

  it('reads well for one, and for an import that changed nothing', () => {
    assert.equal(
      vexSummary({created: 1, existing: 0, statements: [result.statements[0]]}),
      '1 rescoring created, 0 in force already. 1 statement: 1 applied, 0 unmatched, 0 skipped.',
    )
    assert.equal(
      vexSummary({created: 0, existing: 0, statements: []}),
      '0 rescorings created, 0 in force already. 0 statements: 0 applied, 0 unmatched, 0 skipped.',
    )
  })
})
