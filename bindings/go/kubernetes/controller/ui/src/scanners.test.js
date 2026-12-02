import assert from 'node:assert/strict'
import { describe, it } from 'node:test'

import {
  scannerAccepts,
  scannerChips,
  scannerNames,
} from './scanners.js'


// as `GET api/v2/scanners` answers, reduced to what is read
const trivy = {
  name: 'trivy',
  finding_types: ['finding/vulnerability'],
  resource_types: ['blob', 'ociImage'],
}
const grype = {
  name: 'grype',
  finding_types: ['finding/vulnerability'],
  resource_types: ['ociImage'],
}
const license = {
  name: 'license',
  finding_types: ['finding/license'],
}
const blackduck = {
  name: 'blackduck',
  finding_types: ['finding/vulnerability'],
  resource_types: [],
}
// configured, but it has not answered the service yet
const silent = {
  name: 'acme-scanner',
  finding_types: [],
}

const image = {artefactKind: 'resource', artefactType: 'ociImage'}


describe('scannerNames', () => {
  it('lists the names sorted', () => {
    assert.deepEqual(scannerNames([trivy, license, grype]), ['grype', 'license', 'trivy'])
    assert.deepEqual(scannerNames([]), [])
  })
})


describe('scannerAccepts', () => {
  it('accepts the resource types a scanner declares', () => {
    assert.equal(scannerAccepts(trivy, image), true)
    assert.equal(scannerAccepts(trivy, {artefactKind: 'resource', artefactType: 'blob'}), true)
    assert.equal(scannerAccepts(trivy, {artefactKind: 'resource', artefactType: 'helmChart'}), false)
  })

  it('accepts every resource type for a scanner that declares none', () => {
    assert.equal(scannerAccepts(license, {artefactKind: 'resource', artefactType: 'helmChart'}), true)
    assert.equal(scannerAccepts(blackduck, {artefactKind: 'resource', artefactType: 'helmChart'}), true)
  })

  it('accepts resources only', () => {
    for (const artefactKind of ['source', 'runtime', 'artefact', undefined]) {
      assert.equal(scannerAccepts(license, {artefactKind, artefactType: 'ociImage'}), false)
      assert.equal(scannerAccepts(trivy, {artefactKind, artefactType: 'ociImage'}), false)
    }
  })
})


describe('scannerChips', () => {
  it('has a chip for every scanner and finding type, sorted by type and scanner', () => {
    const chips = scannerChips({scanners: [trivy, license, blackduck, grype], ...image})

    assert.deepEqual(chips, [
      {scanner: 'license', findingType: 'finding/license', isSharedType: false},
      {scanner: 'blackduck', findingType: 'finding/vulnerability', isSharedType: true},
      {scanner: 'grype', findingType: 'finding/vulnerability', isSharedType: true},
      {scanner: 'trivy', findingType: 'finding/vulnerability', isSharedType: true},
    ])
  })

  it('knows no scanner by its name', () => {
    const chips = scannerChips({
      scanners: [{name: 'acme', finding_types: ['finding/acme', 'finding/vulnerability', 'finding/acme']}],
      ...image,
    })

    assert.deepEqual(chips, [
      {scanner: 'acme', findingType: 'finding/acme', isSharedType: false},
      {scanner: 'acme', findingType: 'finding/vulnerability', isSharedType: false},
    ])
  })

  it('leaves out scanners that do not scan the artefact', () => {
    const scanners = [trivy, grype, license]

    assert.deepEqual(scannerChips({scanners, artefactKind: 'resource', artefactType: 'blob'}), [
      {scanner: 'license', findingType: 'finding/license', isSharedType: false},
      // grype does not scan blobs: the type is not shared here
      {scanner: 'trivy', findingType: 'finding/vulnerability', isSharedType: false},
    ])
    assert.deepEqual(scannerChips({scanners, artefactKind: 'source', artefactType: 'git'}), [])
  })

  it('has no chip for a scanner that has declared no finding types, and none without scanners', () => {
    assert.deepEqual(scannerChips({scanners: [silent, {name: 'bare'}], ...image}), [])
    assert.deepEqual(scannerChips({scanners: [], ...image}), [])
  })
})
