import assert from 'node:assert/strict'
import { describe, it } from 'node:test'

import { withDescriptorDefaults } from './descriptor.js'


describe('withDescriptorDefaults', () => {
  // as the service answers `GET /ocm/component`: what is empty is left out
  const component = {
    name: 'example.org/app',
    version: '1.1.0',
    provider: 'example.org',
    repositoryContexts: [],
    resources: [
      {name: 'img', version: '1.1.0', type: 'ociImage', relation: 'external', access: {type: 'OCIImage/v1'}},
      {name: 'img', version: '1.1.0', type: 'ociImage', extraIdentity: {architecture: 'arm64'}, labels: [{name: 'l', value: 1}]},
    ],
    sources: [{name: 'src', version: '1.1.0', type: 'git'}],
    componentReferences: [{name: 'lib', version: '2.0.0', componentName: 'example.org/lib'}],
  }

  it('adds the labels and the extra identity a descriptor leaves out', () => {
    const filled = withDescriptorDefaults(component)

    assert.deepEqual(filled.labels, [])
    assert.deepEqual(filled.resources[0].labels, [])
    assert.deepEqual(filled.resources[0].extraIdentity, {})
    assert.deepEqual(filled.sources[0].labels, [])
    assert.deepEqual(filled.sources[0].extraIdentity, {})
    assert.deepEqual(filled.componentReferences[0].labels, [])
    assert.deepEqual(filled.componentReferences[0].extraIdentity, {})
  })

  it('keeps what a descriptor has', () => {
    const filled = withDescriptorDefaults({...component, labels: [{name: 'c', value: true}]})

    assert.deepEqual(filled.labels, [{name: 'c', value: true}])
    assert.deepEqual(filled.resources[1].extraIdentity, {architecture: 'arm64'})
    assert.deepEqual(filled.resources[1].labels, [{name: 'l', value: 1}])
    assert.equal(filled.resources[0].access.type, 'OCIImage/v1')
    assert.equal(filled.name, 'example.org/app')
    assert.equal(filled.componentReferences[0].componentName, 'example.org/lib')
  })

  it('does not change what it was given', () => {
    withDescriptorDefaults(component)

    assert.equal('labels' in component, false)
    assert.equal('extraIdentity' in component.resources[0], false)
  })

  it('adds no lists to an entry that only references a component', () => {
    const reference = {name: 'example.org/lib', version: '2.0.0', repositoryContexts: [], comp_ref: []}
    const filled = withDescriptorDefaults(reference)

    assert.equal('resources' in filled, false)
    assert.equal('sources' in filled, false)
    assert.equal('componentReferences' in filled, false)
    assert.deepEqual(filled.comp_ref, [])
  })

  it('passes on what is no component', () => {
    assert.equal(withDescriptorDefaults(null), null)
    assert.equal(withDescriptorDefaults(undefined), undefined)
  })
})
