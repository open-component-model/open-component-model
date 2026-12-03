import assert from 'node:assert/strict'
import { describe, it } from 'node:test'

import {
  acceptsJustification,
  decidingJustification,
  JUSTIFICATIONS,
  justificationExplanation,
  justificationLabel,
  keptJustification,
  originLabel,
  triageDetailsOf,
  withTriageDetails,
} from './justification.js'


// categorisations as the feature `finding-configurations` has them, reduced to what is read
const none = {id: 'NONE', display_name: 'None', value: 0}
const falsePositive = {id: 'FALSE_POSITIVE', display_name: 'False Positive', value: 0}
const medium = {id: 'MEDIUM', display_name: 'Medium', value: 2}


describe('JUSTIFICATIONS', () => {
  it('are the five status justifications of VEX, each with a label and one line of explanation', () => {
    assert.deepEqual(JUSTIFICATIONS.map((justification) => justification.id), [
      'component_not_present',
      'vulnerable_code_not_present',
      'vulnerable_code_not_in_execute_path',
      'vulnerable_code_cannot_be_controlled_by_adversary',
      'inline_mitigations_already_exist',
    ])

    for (const justification of JUSTIFICATIONS) {
      assert.ok(justification.label)
      assert.notEqual(justification.label, justification.id)
      assert.ok(justification.explanation)
      assert.equal(justification.explanation.includes('\n'), false)
    }
  })
})


describe('justificationLabel', () => {
  it('names a justification for people', () => {
    assert.equal(justificationLabel('vulnerable_code_not_in_execute_path'), 'Vulnerable Code Not in Execute Path')
    assert.equal(
      justificationExplanation('vulnerable_code_not_in_execute_path'),
      'The vulnerable code is there and never runs.',
    )
  })

  it('shows a justification it does not know as the service names it', () => {
    assert.equal(justificationLabel('not_exploitable_on_tuesdays'), 'not_exploitable_on_tuesdays')
    assert.equal(justificationExplanation('not_exploitable_on_tuesdays'), null)
  })

  it('has no label without a justification', () => {
    assert.equal(justificationLabel(null), null)
    assert.equal(justificationLabel(undefined), null)
    assert.equal(justificationLabel(''), null)
  })
})


describe('acceptsJustification', () => {
  it('accepts one for every categorisation of the value 0 and for no other', () => {
    assert.equal(acceptsJustification(none), true)
    assert.equal(acceptsJustification(falsePositive), true)
    assert.equal(acceptsJustification(medium), false)
    // the summary categorisation of a finding that could not be categorised
    assert.equal(acceptsJustification({id: 'UNKNOWN', value: -1}), false)
    assert.equal(acceptsJustification(undefined), false)
  })
})


describe('keptJustification', () => {
  it('keeps the justification while the categorisation accepts one', () => {
    assert.equal(
      keptJustification({justification: 'component_not_present', categorisation: none}),
      'component_not_present',
    )
    assert.equal(
      keptJustification({justification: 'component_not_present', categorisation: falsePositive}),
      'component_not_present',
    )
  })

  it('clears it when another categorisation is chosen', () => {
    assert.equal(keptJustification({justification: 'component_not_present', categorisation: medium}), null)
  })

  it('has none to keep without one', () => {
    assert.equal(keptJustification({justification: null, categorisation: none}), null)
    assert.equal(keptJustification({justification: undefined, categorisation: none}), null)
  })
})


describe('originLabel', () => {
  it('says that a rescoring was imported from VEX, and nothing about one that was made as one', () => {
    assert.equal(originLabel('vex'), 'imported from VEX')
    assert.equal(originLabel('manual'), null)
    assert.equal(originLabel(undefined), null)
  })
})


// rescorings as `GET rescore` lists them: entries of odg-core with the id of the rescoring
const legacy = (id) => {
  return {
    id: id,
    tenant: 'team',
    data: {severity: 'NONE', comment: 'not reachable'},
  }
}

// proposals as `POST api/v2/rescorings/proposals` answers, reduced to what is read
const v2Proposals = [
  {
    resource_id: 7,
    finding_type: 'finding/vulnerability',
    applicable_rescorings: [
      {id: 'r-1', severity: 'NONE', justification: 'vulnerable_code_not_present', origin: 'vex'},
      {id: 'r-2', severity: 'NONE', origin: 'manual'},
    ],
  },
  {
    resource_id: 7,
    finding_type: 'finding/vulnerability',
    applicable_rescorings: [],
  },
]


describe('triage details', () => {
  it('reads justification and origin by the id of the rescoring', () => {
    const details = triageDetailsOf(v2Proposals)

    assert.deepEqual([...details.keys()], ['r-1', 'r-2'])
    assert.deepEqual(details.get('r-1'), {justification: 'vulnerable_code_not_present', origin: 'vex'})
    // a rescoring without justification has none, not an absent one
    assert.deepEqual(details.get('r-2'), {justification: null, origin: 'manual'})
  })

  it('joins them to the rescorings of the proposals of odg-core', () => {
    const proposals = [
      {finding: {cve: 'CVE-2024-0001'}, applicable_rescorings: [legacy('r-1'), legacy('r-2')]},
      {finding: {cve: 'CVE-2024-0002'}, applicable_rescorings: []},
    ]

    const joined = withTriageDetails(proposals, triageDetailsOf(v2Proposals))

    assert.deepEqual(joined[0].applicable_rescorings, [
      {...legacy('r-1'), justification: 'vulnerable_code_not_present', origin: 'vex'},
      {...legacy('r-2'), justification: null, origin: 'manual'},
    ])
    assert.deepEqual(joined[1], proposals[1])
    // the proposals that came in are left as they are
    assert.deepEqual(proposals[0].applicable_rescorings[0], legacy('r-1'))
  })

  it('leaves a rescoring api/v2 did not list as it is', () => {
    const proposals = [{applicable_rescorings: [legacy('r-9')]}]

    assert.deepEqual(withTriageDetails(proposals, triageDetailsOf(v2Proposals)), proposals)
    assert.deepEqual(withTriageDetails(proposals, new Map()), proposals)
  })
})


describe('decidingJustification', () => {
  it('is the justification of the rescoring that decides, which is listed first', () => {
    assert.equal(decidingJustification({
      applicable_rescorings: [
        {...legacy('r-1'), justification: 'vulnerable_code_not_present'},
        {...legacy('r-2'), justification: 'component_not_present'},
      ],
    }), 'vulnerable_code_not_present')
  })

  it('is none if the rescoring that decides gives none, or no rescoring applies', () => {
    assert.equal(decidingJustification({
      applicable_rescorings: [
        {...legacy('r-2'), justification: null},
        {...legacy('r-1'), justification: 'vulnerable_code_not_present'},
      ],
    }), null)
    assert.equal(decidingJustification({applicable_rescorings: [legacy('r-9')]}), null)
    assert.equal(decidingJustification({applicable_rescorings: []}), null)
  })
})
