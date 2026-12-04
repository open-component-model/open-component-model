import assert from 'node:assert/strict'
import { describe, it } from 'node:test'

import {
  inventoryNote,
  inventorySize,
  scheduledMessage,
  triggerLabel,
  triggerRequest,
} from './scanTrigger.js'


describe('triggerRequest', () => {
  const resource = {component_name: 'example.org/app', name: 'img', type: 'ociImage'}

  it('names usages by selector or by id, whichever the caller has', () => {
    assert.deepEqual(triggerRequest({resources: [resource], scanners: ['trivy'], priority: 'critical'}), {
      resources: [resource],
      scanners: ['trivy'],
      priority: 'critical',
    })
    assert.deepEqual(triggerRequest({resourceIds: [40, 41], scanners: ['trivy'], priority: 'low'}), {
      resource_ids: [40, 41],
      scanners: ['trivy'],
      priority: 'low',
    })
    assert.deepEqual(triggerRequest({resources: [], resourceIds: [], scanners: ['trivy'], priority: 'low'}), {
      scanners: ['trivy'],
      priority: 'low',
    })
  })

  it('asks for the content only when it is asked to', () => {
    const request = {resources: [resource], scanners: ['trivy'], priority: 'critical'}

    assert.equal(triggerRequest({...request, content: true}).content, true)
    for (const content of [false, undefined, null, 'true', 1]) {
      assert.equal('content' in triggerRequest({...request, content}), false, `content: ${content}`)
    }
  })
})


describe('triggerLabel', () => {
  it('tells the scan of the content from the scan the service asks for by itself', () => {
    assert.equal(triggerLabel({scanner: 'Trivy'}), 'Trigger Trivy Scan')
    assert.equal(triggerLabel({scanner: 'Trivy', content: false}), 'Trigger Trivy Scan')
    assert.equal(triggerLabel({scanner: 'Trivy', content: true}), 'Scan Content Again (Trivy)')
  })
})


describe('scheduledMessage', () => {
  it('says what was scheduled for which scanner', () => {
    assert.equal(scheduledMessage({artefacts: 'cli:0.26.0', scanner: 'Trivy'}), 'Successfully scheduled cli:0.26.0 for trivy')
    assert.equal(
      scheduledMessage({artefacts: '3 artefacts', scanner: 'Trivy', content: true}),
      'Successfully scheduled the content of 3 artefacts for trivy',
    )
  })
})


describe('inventorySize', () => {
  it('is the number of components the details of a scan say', () => {
    assert.equal(inventorySize({components: '134'}), 134)
    assert.equal(inventorySize({components: '0'}), 0)
    assert.equal(inventorySize({components: 7}), 7)
    assert.equal(inventorySize({components: '134', unrated_vulnerabilities: '2'}), 134)
  })

  it('is unknown for a scan that does not say, which is not zero', () => {
    for (const details of [undefined, null, {}, {fetch: 'reference'}, {components: ''}, {components: 'many'},
      {components: '-1'}, {components: '1.5'}, {components: -1}, {components: 1.5}, {components: null}, {components: []}]) {
      assert.equal(inventorySize(details), null, JSON.stringify(details))
    }
  })
})


describe('inventoryNote', () => {
  it('shows the size of an inventory', () => {
    assert.deepEqual(inventoryNote({components: '134'}), {isEmpty: false, text: 'Inventory: 134 components'})
    assert.deepEqual(inventoryNote({components: '1'}), {isEmpty: false, text: 'Inventory: 1 component'})
  })

  it('marks a scan whose inventory holds no component: nothing inspected', () => {
    const note = inventoryNote({components: '0'})

    assert.equal(note.isEmpty, true)
    assert.match(note.text, /^Nothing inspected/)
  })

  it('says nothing for a scan that did not count', () => {
    assert.equal(inventoryNote({}), null)
    assert.equal(inventoryNote(undefined), null)
  })
})
