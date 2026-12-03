import assert from 'node:assert/strict'
import { describe, it } from 'node:test'

import {
  applyOutcome,
  newRescoring,
} from './rescoringRequest.js'


// categorisations as the feature `finding-configurations` has them (the allowed processing time
// in seconds, `input`, or none)
const none = {id: 'NONE', display_name: 'None', value: 0, allowed_processing_time: null}
const medium = {id: 'MEDIUM', display_name: 'Medium', value: 2, allowed_processing_time: 90 * 24 * 60 * 60}
const postpone = {id: 'postpone', display_name: 'Postpone', value: 1, allowed_processing_time: 'input'}

// the node of a usage as the rescoring dialog holds it, reduced to what is read
const node = (overwrites = {}) => {
  return {
    component: {name: 'ocm.software/odg/demo', version: '1.0.0'},
    artefact: {name: 'podinfo', version: '6.5.0', type: 'ociImage', extraIdentity: {}},
    artefactKind: 'resource',
    tenant: 'kind/default',
    ...overwrites,
  }
}

const subject = {package_name: 'openssl', cve: 'CVE-2024-0001'}

// a proposal of the dialog as the user edited it
const edited = (overwrites = {}) => {
  return {
    ocmNode: node(),
    finding_type: 'finding/vulnerability',
    severity: 'NONE',
    comment: 'the code is not linked',
    matching_rules: ['custom-rescoring'],
    ...overwrites,
  }
}


describe('newRescoring', () => {
  it('is a rescoring as api/v2 takes it, for the tenant and the usage of the finding', () => {
    const request = newRescoring({
      rescoring: edited(),
      subject: subject,
      scope: 'artefact',
      categorisation: none,
    })

    assert.deepEqual(request, {
      tenant: 'kind/default',
      finding_type: 'finding/vulnerability',
      subject: {package_name: 'openssl', cve: 'CVE-2024-0001'},
      scope: 'artefact',
      resource: {
        component_name: 'ocm.software/odg/demo',
        component_version: '1.0.0',
        name: 'podinfo',
        version: '6.5.0',
        type: 'ociImage',
        extra_identity: {},
        kind: 'resource',
      },
      severity: 'NONE',
      comment: 'the code is not linked',
      matching_rules: ['custom-rescoring'],
    })
  })

  it('sends the justification with a categorisation of the value 0', () => {
    const request = newRescoring({
      rescoring: edited({justification: 'vulnerable_code_not_present'}),
      subject: subject,
      scope: 'single',
      categorisation: none,
    })

    assert.equal(request.justification, 'vulnerable_code_not_present')
  })

  it('sends none without one, and none with any other categorisation', () => {
    const without = newRescoring({
      rescoring: edited({justification: null}),
      subject: subject,
      scope: 'single',
      categorisation: none,
    })
    assert.equal('justification' in without, false)

    // the dialog clears the justification when another severity is chosen; this is the second lock
    const stale = newRescoring({
      rescoring: edited({severity: 'MEDIUM', justification: 'vulnerable_code_not_present'}),
      subject: subject,
      scope: 'single',
      categorisation: medium,
    })
    assert.equal('justification' in stale, false)
  })

  it('gives the allowed processing time of the categorisation in seconds', () => {
    const request = newRescoring({
      rescoring: edited({severity: 'MEDIUM'}),
      subject: subject,
      scope: 'single',
      categorisation: medium,
    })

    assert.equal(request.allowed_processing_time_seconds, 7776000)
    assert.equal('due_date' in request, false)
  })

  it('gives the due date for a categorisation that asks for one, as a day', () => {
    const picked = newRescoring({
      rescoring: edited({severity: 'postpone', due_date: '2027-01-31'}),
      subject: subject,
      scope: 'single',
      categorisation: postpone,
    })
    assert.equal(picked.due_date, '2027-01-31')
    assert.equal('allowed_processing_time_seconds' in picked, false)

    const instant = newRescoring({
      rescoring: edited({severity: 'postpone', due_date: '2027-01-31T00:00:00Z'}),
      subject: subject,
      scope: 'single',
      categorisation: postpone,
    })
    assert.equal(instant.due_date, '2027-01-31')

    // a due date of a categorisation that has its own time is not sent
    const unused = newRescoring({
      rescoring: edited({severity: 'MEDIUM', due_date: '2027-01-31'}),
      subject: subject,
      scope: 'single',
      categorisation: medium,
    })
    assert.equal('due_date' in unused, false)
  })

  it('names the kind of sources and runtime artefacts, and no kind it does not know', () => {
    const kindOf = (artefactKind) => newRescoring({
      rescoring: edited({ocmNode: node({artefactKind})}),
      subject: subject,
      scope: 'single',
      categorisation: none,
    }).resource.kind

    assert.equal(kindOf('source'), 'source')
    assert.equal(kindOf('runtime'), 'runtime')
    assert.equal(kindOf('artefact'), undefined)
  })

  it('keeps the extra identity and leaves out a component version the service resolves', () => {
    const request = newRescoring({
      rescoring: edited({
        ocmNode: node({
          component: {name: 'ocm.software/odg/demo', version: 'greatest'},
          artefact: {name: 'podinfo', version: '6.5.0', type: 'ociImage', extraIdentity: {architecture: 'arm64'}},
        }),
      }),
      subject: subject,
      scope: 'component',
      categorisation: none,
    })

    assert.equal('component_version' in request.resource, false)
    assert.deepEqual(request.resource.extra_identity, {architecture: 'arm64'})
  })

  it('names a tenant only if the usage names one; the empty tenant is one', () => {
    const tenantOf = (tenant) => newRescoring({
      rescoring: edited({ocmNode: node({tenant})}),
      subject: subject,
      scope: 'global',
      categorisation: none,
    }).tenant

    assert.equal(tenantOf(''), '')
    assert.equal(tenantOf(null), undefined)
  })
})


// rescorings as `POST api/v2/rescorings` answers them, reduced to what is read
const answered = (...ids) => ids.map((id) => {
  return {id: id, severity: 'NONE'}
})


describe('applyOutcome', () => {
  it('reports rescorings the request created as applied', () => {
    assert.deepEqual(applyOutcome({rescorings: answered('r-1'), existing: []}), {
      created: 1,
      existing: 0,
      message: 'Successfully applied 1 rescoring',
      variant: 'success',
    })
    assert.equal(
      applyOutcome({rescorings: answered('r-1', 'r-2', 'r-3'), existing: []}).message,
      'Successfully applied 3 rescorings',
    )
  })

  it('says "already in force" for a rescoring that was not created, and reports no success', () => {
    assert.deepEqual(applyOutcome({rescorings: answered('r-1'), existing: ['r-1']}), {
      created: 0,
      existing: 1,
      message: '1 rescoring was already in force: nothing was changed',
      variant: 'info',
    })
    assert.equal(
      applyOutcome({rescorings: answered('r-1', 'r-2'), existing: ['r-2', 'r-1']}).message,
      '2 rescorings were already in force: nothing was changed',
    )
  })

  it('tells created rescorings from those in force already', () => {
    assert.deepEqual(applyOutcome({rescorings: answered('r-1', 'r-2', 'r-3'), existing: ['r-2']}), {
      created: 2,
      existing: 1,
      message: 'Successfully applied 2 rescorings; 1 rescoring was already in force',
      variant: 'success',
    })
    assert.equal(
      applyOutcome({rescorings: answered('r-1', 'r-2', 'r-3'), existing: ['r-1', 'r-3']}).message,
      'Successfully applied 1 rescoring; 2 rescorings were already in force',
    )
  })

  it('counts the entries of the request: one id in `existing` per entry that was not created', () => {
    // two entries that say the same: the first was created, the second is the first
    const twice = applyOutcome({rescorings: answered('r-1', 'r-1'), existing: ['r-1']})
    assert.equal(twice.created, 1)
    assert.equal(twice.existing, 1)

    // both were in force already
    const both = applyOutcome({rescorings: answered('r-1', 'r-1'), existing: ['r-1', 'r-1']})
    assert.equal(both.created, 0)
    assert.equal(both.existing, 2)
  })

  it('takes every rescoring as created if the service does not say which existed', () => {
    assert.equal(applyOutcome({rescorings: answered('r-1', 'r-2')}).message, 'Successfully applied 2 rescorings')
  })
})
