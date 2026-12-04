import assert from 'node:assert/strict'
import { describe, it } from 'node:test'

import {
  askedScanners,
  isPushOnly,
  monitoredScanner,
  scannerAccepts,
  scannerChips,
  scannerNames,
  scannerState,
  SCANNER_STATES,
  scannerSummary,
  takesContent,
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
// reads the SBOMs trivy stores, and declares that SBOMs are all it takes
const license = {
  name: 'license',
  finding_types: ['finding/license'],
  target_kinds: ['sbom'],
  sbom_from: 'trivy',
}
// reads the SBOMs trivy stores by configuration
const blackduck = {
  name: 'blackduck',
  finding_types: ['finding/vulnerability'],
  resource_types: [],
  sbom_from: 'trivy',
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
      {scanner: 'license', findingType: 'finding/license', isPushOnly: false, takesContent: false, isSharedType: false},
      {scanner: 'blackduck', findingType: 'finding/vulnerability', isPushOnly: false, takesContent: false, isSharedType: true},
      {scanner: 'grype', findingType: 'finding/vulnerability', isPushOnly: false, takesContent: true, isSharedType: true},
      {scanner: 'trivy', findingType: 'finding/vulnerability', isPushOnly: false, takesContent: true, isSharedType: true},
    ])
  })

  it('knows no scanner by its name', () => {
    const chips = scannerChips({
      scanners: [{name: 'acme', finding_types: ['finding/acme', 'finding/vulnerability', 'finding/acme']}],
      ...image,
    })

    assert.deepEqual(chips, [
      {scanner: 'acme', findingType: 'finding/acme', isPushOnly: false, takesContent: true, isSharedType: false},
      {scanner: 'acme', findingType: 'finding/vulnerability', isPushOnly: false, takesContent: true, isSharedType: false},
    ])
  })

  it('leaves out scanners that do not scan the artefact', () => {
    const scanners = [trivy, grype, license]

    assert.deepEqual(scannerChips({scanners, artefactKind: 'resource', artefactType: 'blob'}), [
      {scanner: 'license', findingType: 'finding/license', isPushOnly: false, takesContent: false, isSharedType: false},
      // grype does not scan blobs: the type is not shared here
      {scanner: 'trivy', findingType: 'finding/vulnerability', isPushOnly: false, takesContent: true, isSharedType: false},
    ])
    assert.deepEqual(scannerChips({scanners, artefactKind: 'source', artefactType: 'git'}), [])
  })

  it('has no chip for a scanner that has declared no finding types, and none without scanners', () => {
    assert.deepEqual(scannerChips({scanners: [silent, {name: 'bare'}], ...image}), [])
    assert.deepEqual(scannerChips({scanners: [], ...image}), [])
  })
})


describe('takesContent', () => {
  it('is true for a scanner that is given content: scanning the content again can be asked of it', () => {
    assert.equal(takesContent(trivy), true)
    assert.equal(takesContent({...trivy, target_kinds: []}), true, 'a scanner that declares no target kinds takes every kind')
    assert.equal(takesContent({...trivy, target_kinds: ['sbom', 'oci_layout', 'file']}), true)
    assert.equal(takesContent({...trivy, target_kinds: ['reference']}), true)
    assert.equal(takesContent({...trivy, sbom_from: ''}), true)
    // nothing is known of what it takes before it answered: it is asked, and says so itself
    assert.equal(takesContent(silent), true)
  })

  it('is false for a scanner that reads SBOMs only', () => {
    assert.equal(takesContent(license), false)
    assert.equal(takesContent(blackduck), false, 'its configuration names the scanner whose SBOMs it is given')
    assert.equal(takesContent({name: 'sbom-reader', target_kinds: ['sbom']}), false, 'it declares no other target')
  })

  it('is false for a scanner that only pushes its reports: nothing is asked of it', () => {
    assert.equal(takesContent({name: 'ci-sarif', push_only: true}), false)
  })
})


// as `GET api/v2/scanners` lists a scanner that only pushes its reports: nothing was asked of it
const pushed = {
  name: 'ci-sarif',
  endpoint: '',
  push_only: true,
  healthy: true,
  version: '',
  db_updated_at: null,
  finding_types: [],
  change_feed: false,
  writeback: false,
  change_feed_checked_at: null,
  checked_at: null,
  succeeded_at: null,
  pending: 0,
  running: 0,
  waiting: 0,
  failed: 0,
}


describe('scanners that only push', () => {
  it('are neither healthy nor unhealthy', () => {
    assert.equal(isPushOnly(pushed), true)
    assert.equal(scannerState(pushed), SCANNER_STATES.PUSH_ONLY)
    // `healthy` of the service says nothing about such a scanner, whatever it is
    assert.equal(scannerState({...pushed, healthy: false}), SCANNER_STATES.PUSH_ONLY)

    assert.equal(scannerSummary(pushed).description, 'Push only')
  })

  it('are shown without endpoint and without what a scanner declares', () => {
    assert.deepEqual(scannerSummary(pushed).details, {name: 'ci-sarif', push_only: true})
  })

  it('are shown with the finding types the service has findings of from them', () => {
    assert.deepEqual(scannerSummary({...pushed, finding_types: ['finding/sarif']}).details, {
      name: 'ci-sarif',
      push_only: true,
      finding_types: ['finding/sarif'],
    })
  })

  it('leave the other scanners as they are', () => {
    const healthy = {...trivy, endpoint: 'http://trivy:8080', push_only: false, healthy: true}
    const unhealthy = {...healthy, healthy: false, last_error: 'connection refused'}

    assert.equal(isPushOnly(healthy), false)
    // a service that does not say `push_only` (yet) has no such scanner
    assert.equal(isPushOnly(trivy), false)

    assert.deepEqual(scannerSummary(healthy), {
      state: SCANNER_STATES.HEALTHY,
      description: 'Scanner is healthy',
      details: healthy,
    })
    assert.deepEqual(scannerSummary(unhealthy), {
      state: SCANNER_STATES.UNHEALTHY,
      description: 'Scanner is unhealthy',
      details: unhealthy,
    })
  })

  it('are never asked to scan: no trigger', () => {
    assert.deepEqual(scannerNames(askedScanners([trivy, pushed, license])), ['license', 'trivy'])
    assert.equal(scannerAccepts(pushed, image), false)
    // also not one the service has findings of
    assert.equal(scannerAccepts({...pushed, finding_types: ['finding/sarif']}, image), false)
  })

  it('have no chip before the service has findings of them', () => {
    assert.deepEqual(scannerChips({scanners: [pushed], ...image}), [])
  })

  it('have a chip per finding type the service has findings of from them', () => {
    const reporting = {...pushed, finding_types: ['finding/sarif', 'finding/vulnerability']}

    assert.deepEqual(scannerChips({scanners: [trivy, reporting], ...image}), [
      {scanner: 'ci-sarif', findingType: 'finding/sarif', isPushOnly: true, takesContent: false, isSharedType: false},
      {scanner: 'ci-sarif', findingType: 'finding/vulnerability', isPushOnly: true, takesContent: false, isSharedType: true},
      {scanner: 'trivy', findingType: 'finding/vulnerability', isPushOnly: false, takesContent: true, isSharedType: true},
    ])
  })

  it('have their chips on every resource, whatever its type, and on nothing else', () => {
    const reporting = {...pushed, finding_types: ['finding/sarif']}
    const chip = {scanner: 'ci-sarif', findingType: 'finding/sarif', isPushOnly: true, takesContent: false, isSharedType: false}

    // trivy does not scan helm charts; a report may be pushed for one all the same
    assert.deepEqual(scannerChips({
      scanners: [trivy, reporting],
      artefactKind: 'resource',
      artefactType: 'helmChart',
    }), [chip])
    for (const artefactKind of ['source', 'runtime', undefined]) {
      assert.deepEqual(scannerChips({scanners: [reporting], artefactKind, artefactType: 'git'}), [])
    }
  })
})


describe('monitoredScanner', () => {
  it('is the scanner the address names, whether or not the service has it', () => {
    assert.equal(monitoredScanner({requested: 'trivy', scanners: [grype, trivy]}), 'trivy')
    assert.equal(monitoredScanner({requested: 'gone', scanners: [grype, trivy]}), 'gone')
    // also before the scanners are known
    assert.equal(monitoredScanner({requested: 'trivy', scanners: undefined}), 'trivy')
  })

  it('is the first scanner that is asked for scans when the address names none', () => {
    // `#/monitoring` without `?service=`: the address gives null
    assert.equal(monitoredScanner({requested: null, scanners: [trivy, pushed, grype, license]}), 'grype')
    assert.equal(monitoredScanner({requested: '', scanners: [trivy]}), 'trivy')
    assert.equal(monitoredScanner({scanners: [pushed, trivy]}), 'trivy', 'a scanner that only pushes has no tasks to show')
  })

  it('is a scanner that only pushes when the service has no other', () => {
    assert.equal(monitoredScanner({requested: null, scanners: [pushed]}), 'ci-sarif')
  })

  it('is none while the scanners are not known, and when there is none', () => {
    assert.equal(monitoredScanner({requested: null, scanners: undefined}), undefined)
    assert.equal(monitoredScanner({requested: null, scanners: null}), undefined)
    assert.equal(monitoredScanner({requested: null, scanners: []}), undefined)
  })
})
