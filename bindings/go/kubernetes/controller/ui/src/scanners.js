/**
 * What the dashboard offers for the scanners of the service.
 *
 * The scanners are those the service is configured with (`GET api/v2/scanners`). Each says which
 * finding types it reports and which resource types it scans, and its name is the datasource of
 * what it finds. Nothing here knows a scanner by its name: one that is configured tomorrow gets
 * its chips and its entry in the compliance tools without a change, and one that is not
 * configured is not offered.
 *
 * This module has no dependency so it runs under `node --test`.
 */


// scan policies select the resources of component versions: nothing else is ever scanned
const SCANNED_ARTEFACT_KIND = 'resource'


/**
 * The names of the scanners, sorted.
 */
export const scannerNames = (scanners) => {
  return scanners.map((scanner) => scanner.name).sort()
}


// what is known of a scanner, see `scannerState`
export const SCANNER_STATES = {
  HEALTHY: 'healthy',
  UNHEALTHY: 'unhealthy',
  PUSH_ONLY: 'push_only',
}
Object.freeze(SCANNER_STATES)


/**
 * Whether the scanner only pushes its reports (an entry of the service configuration without
 * endpoint). The service never asks such a scanner for a scan or for what it can do: it has no
 * endpoint, no tasks, and no health that was observed. It declares no finding types either: its
 * `finding_types` are those the service has findings of from it.
 */
export const isPushOnly = (scanner) => {
  return scanner.push_only === true
}


/**
 * What is shown as the state of a scanner. For one that only pushes, `healthy` of the service
 * says no more than that the entry exists, so it is neither healthy nor unhealthy.
 */
export const scannerState = (scanner) => {
  if (isPushOnly(scanner)) return SCANNER_STATES.PUSH_ONLY

  return scanner.healthy ? SCANNER_STATES.HEALTHY : SCANNER_STATES.UNHEALTHY
}


/**
 * The entry of a scanner as its details show it. Of a scanner that only pushes nothing is known
 * but its name and, once it reported, the finding types the service has findings of from it: its
 * endpoint and everything a scanner declares or answers are left out.
 */
export const scannerDetails = (scanner) => {
  if (!isPushOnly(scanner)) return scanner

  const findingTypes = scanner.finding_types ?? []

  return {
    name: scanner.name,
    push_only: true,
    ...(findingTypes.length > 0 && {finding_types: findingTypes}),
  }
}


const DESCRIPTIONS = {
  [SCANNER_STATES.HEALTHY]: 'Scanner is healthy',
  [SCANNER_STATES.UNHEALTHY]: 'Scanner is unhealthy',
  [SCANNER_STATES.PUSH_ONLY]: 'Push only',
}


/**
 * A scanner as a list of scanners shows it: its state, that state in words, and its details.
 */
export const scannerSummary = (scanner) => {
  const state = scannerState(scanner)

  return {
    state: state,
    description: DESCRIPTIONS[state],
    details: scannerDetails(scanner),
  }
}


/**
 * The scanners the service asks for scans: all but those that only push their reports.
 */
export const askedScanners = (scanners) => {
  return scanners.filter((scanner) => !isPushOnly(scanner))
}


// the target kind of a scanner that is given SBOMs
const SBOM_TARGET_KIND = 'sbom'


/**
 * Whether the scanner is given the content of an artefact, so that scanning the content again
 * can be asked of it. A scanner that reads SBOMs only is not: its configuration names the scanner
 * whose stored SBOMs it is given (`sbom_from`), or SBOMs are the only target it declares
 * (`target_kinds`; a scanner that declares none takes every kind). One that only pushes its
 * reports is never asked to scan anything.
 */
export const takesContent = (scanner) => {
  if (isPushOnly(scanner)) return false
  if (scanner.sbom_from) return false

  const targetKinds = scanner.target_kinds ?? []

  return targetKinds.length === 0 || targetKinds.some((targetKind) => targetKind !== SBOM_TARGET_KIND)
}


/**
 * The name of the scanner the monitoring page is about: the one its address names (`requested`),
 * whether or not there is such a scanner. An address that names none shows the first scanner
 * the service asks for scans, by name, since those have tasks to monitor; a service that only
 * has scanners that push shows the first of them. `undefined` while there is nothing to show:
 * the scanners are not known (yet), or there is none.
 */
export const monitoredScanner = ({
  requested,
  scanners,
}) => {
  if (requested) return requested
  if (!scanners) return undefined

  return scannerNames(askedScanners(scanners))[0] ?? scannerNames(scanners)[0]
}


/**
 * Whether the scanner scans the artefact. A scanner that declares no resource types scans every
 * type; one that only pushes its reports is never asked to scan anything.
 */
export const scannerAccepts = (scanner, {
  artefactKind,
  artefactType,
}) => {
  if (isPushOnly(scanner)) return false
  if (artefactKind !== SCANNED_ARTEFACT_KIND) return false

  const resourceTypes = scanner.resource_types ?? []

  return resourceTypes.length === 0 || resourceTypes.includes(artefactType)
}


/**
 * Whether the scanner may have findings of the artefact: what it scans, for a scanner the service
 * asks. One that only pushes its reports says nothing of what it reports about, and reports are
 * accepted for every resource.
 */
const scannerReportsAbout = (scanner, {
  artefactKind,
  artefactType,
}) => {
  if (isPushOnly(scanner)) return artefactKind === SCANNED_ARTEFACT_KIND

  return scannerAccepts(scanner, {artefactKind, artefactType})
}


/**
 * The chips of an artefact: one per scanner that may have findings of it and finding type of
 * that scanner, sorted by finding type and scanner. `isSharedType` says that several of these
 * scanners report the finding type, so that only the name of the scanner tells their chips apart.
 * `isPushOnly` says that the chip is of a scanner that only pushes its reports: there is nothing
 * to trigger for it. `takesContent` says that the scanner is given the content of the artefact:
 * scanning the content again can be asked of it.
 *
 * The finding types of a scanner the service asks are those it declared: one that never answered
 * the service has no chip until it did. Those of a scanner that only pushes are the types the
 * service has findings of from it: it has no chip before its first report.
 */
export const scannerChips = ({
  scanners,
  artefactKind,
  artefactType,
}) => {
  const chips = scanners.filter((scanner) => {
    return scannerReportsAbout(scanner, {artefactKind, artefactType})
  }).flatMap((scanner) => [...new Set(scanner.finding_types ?? [])].map((findingType) => {
    return {
      scanner: scanner.name,
      findingType: findingType,
      isPushOnly: isPushOnly(scanner),
      takesContent: takesContent(scanner),
    }
  }))

  return chips.map((chip) => {
    return {
      ...chip,
      isSharedType: chips.some((other) => {
        return other.findingType === chip.findingType && other.scanner !== chip.scanner
      }),
    }
  }).sort((left, right) => {
    return left.findingType.localeCompare(right.findingType) || left.scanner.localeCompare(right.scanner)
  })
}
