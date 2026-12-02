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


/**
 * Whether the scanner scans the artefact. A scanner that declares no resource types scans every
 * type.
 */
export const scannerAccepts = (scanner, {
  artefactKind,
  artefactType,
}) => {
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
