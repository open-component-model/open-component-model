/**
 * Asking the service for scans, and what a scan says it had to look at.
 *
 * A scanner scans the content of an artefact once and takes an inventory of it (an SBOM); every
 * later scan matches that inventory again. A scan says how many components its inventory holds
 * (`components` of its details), when the scanner counts them: an inventory without components is
 * one of a scan that had nothing to inspect. Scanning the content again renews the inventory.
 *
 * This module has no dependency so it runs under `node --test`.
 */


/**
 * The body of `POST api/v2/scan-tasks`. Usages are named by id (`resourceIds`) where the caller
 * knows it, else by selector. `content` asks for the content to be scanned again, also by a
 * scanner that has an inventory of the artefact; it is only sent when it is asked for, so that a
 * request without it is the one the service has always been sent.
 */
export const triggerRequest = ({
  resources,
  resourceIds,
  scanners,
  priority,
  content,
}) => {
  return {
    ...(resources?.length > 0 && {resources}),
    ...(resourceIds?.length > 0 && {resource_ids: resourceIds}),
    scanners,
    priority,
    ...(content === true && {content: true}),
  }
}


/**
 * What the action that asks a scanner for a scan is called: the scan the service would ask for by
 * itself, or, with `content`, a scan of the content although the scanner has scanned it before.
 * `scanner` is the name of the scanner as it is displayed.
 */
export const triggerLabel = ({
  scanner,
  content,
}) => {
  return content ? `Scan Content Again (${scanner})` : `Trigger ${scanner} Scan`
}


/**
 * What is said when scans were asked for. `artefacts` names what is scanned, `scanner` the scanner
 * as it is displayed.
 */
export const scheduledMessage = ({
  artefacts,
  scanner,
  content,
}) => {
  const what = content ? `the content of ${artefacts}` : artefacts

  return `Successfully scheduled ${what} for ${scanner.toLowerCase()}`
}


/**
 * The number of components of the inventory a scan was about, as the details of the scan say it
 * (`components`, a decimal number): `null` for a scan that does not say, because its scanner does
 * not count or the scan is from before scans said it. That is not zero.
 */
export const inventorySize = (details) => {
  const components = details?.components
  if (typeof components === 'number') return Number.isInteger(components) && components >= 0 ? components : null
  if (typeof components !== 'string' || !/^[0-9]+$/.test(components)) return null

  return parseInt(components, 10)
}


/**
 * What is shown about the inventory of a scan: its size, or, for an inventory without components,
 * that the scan inspected nothing (`isEmpty`). `null` for a scan that does not say.
 */
export const inventoryNote = (details) => {
  const components = inventorySize(details)
  if (components === null) return null

  if (components === 0) return {
    isEmpty: true,
    text: 'Nothing inspected: the inventory of the scan holds no component',
  }

  return {
    isEmpty: false,
    text: `Inventory: ${components} ${components === 1 ? 'component' : 'components'}`,
  }
}
