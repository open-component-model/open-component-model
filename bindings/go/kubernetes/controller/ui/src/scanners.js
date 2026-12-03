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
 * endpoint, no declared finding types, no tasks, and no health that was observed.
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
 * but its name: its endpoint and everything a scanner declares or answers are left out.
 */
export const scannerDetails = (scanner) => {
  if (!isPushOnly(scanner)) return scanner

  return {
    name: scanner.name,
    push_only: true,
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
 * The chips of an artefact: one per scanner that scans it and finding type that scanner reports,
 * sorted by finding type and scanner. `isSharedType` says that several of these scanners report
 * the finding type, so that only the name of the scanner tells their chips apart.
 *
 * A scanner that never answered the service has declared no finding types: it has no chip until
 * it did.
 */
export const scannerChips = ({
  scanners,
  artefactKind,
  artefactType,
}) => {
  const chips = scanners.filter((scanner) => {
    return scannerAccepts(scanner, {artefactKind, artefactType})
  }).flatMap((scanner) => [...new Set(scanner.finding_types ?? [])].map((findingType) => {
    return {
      scanner: scanner.name,
      findingType: findingType,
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
