import assert from 'node:assert/strict'
import { describe, it } from 'node:test'

import { withDueDate } from './dueDate.js'


describe('withDueDate', () => {
  // as the service answers `GET /rescore`: the day a finding is due, and never a sprint
  const proposal = {
    finding_type: 'finding/vulnerability',
    severity: 'CRITICAL',
    discovery_date: '2026-12-02',
    due_date: '2027-01-01',
    sprint: null,
  }

  it('gives a proposal the day it is due as its sprint', () => {
    const shown = withDueDate(proposal)

    assert.equal(shown.sprint.name, '2027-01-01')
    assert.equal(shown.sprint.isDueDate, true)
    assert.equal(shown.due_date, '2027-01-01')
  })

  it('lets the day end where the reader is', () => {
    const end = new Date(withDueDate(proposal).sprint.end_date)

    assert.equal(end.getFullYear(), 2027)
    assert.equal(end.getMonth(), 0)
    assert.equal(end.getDate(), 1)
    assert.equal(end.getHours(), 0)
  })

  it('leaves a proposal without a due date without a sprint', () => {
    // a finding nobody has to act on has no due date
    const accepted = {...proposal, severity: 'NONE', due_date: null}

    assert.equal(withDueDate(accepted).sprint, null)
    assert.equal(withDueDate(accepted), accepted)
  })

  it('keeps the sprint a service answers', () => {
    const sprint = {name: '2612a', end_date: '2026-12-14T00:00:00+00:00'}

    assert.deepEqual(withDueDate({...proposal, sprint}).sprint, sprint)
  })

  it('does not change what it is given', () => {
    withDueDate(proposal)

    assert.equal(proposal.sprint, null)
    assert.equal(withDueDate(undefined), undefined)
  })
})
