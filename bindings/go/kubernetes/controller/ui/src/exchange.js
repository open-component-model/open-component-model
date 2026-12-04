/**
 * Findings and their triage in standard formats: what the dashboard says about an export of a
 * scan policy (`GET api/v2/scan-policies/{id}/export`) and about the import of a VEX document
 * (`POST api/v2/scan-policies/{id}/vex`).
 *
 * This module has no dependency but `serviceError.js` so it runs under `node --test`.
 */

import { retryHint } from './serviceError.js'


/**
 * The formats of an export. `carries` says what a document of the format holds, `limits` why
 * findings can be missing from it (the service counts them in the header `ODG-Omitted-Findings`).
 */
export const EXPORT_FORMATS = [
  {
    id: 'cyclonedx',
    label: 'CycloneDX',
    extension: 'cdx.json',
    carries: 'Vulnerabilities and licences with their analysis',
    limits: 'CycloneDX carries vulnerabilities and licences only',
  },
  {
    id: 'openvex',
    label: 'OpenVEX',
    extension: 'openvex.json',
    carries: 'Vulnerabilities with their status, one statement per resource',
    limits: 'OpenVEX carries vulnerabilities only',
  },
  {
    id: 'sarif',
    label: 'SARIF',
    extension: 'sarif',
    carries: 'Findings of every type, one run per scanner',
    limits: 'SARIF has no place for them',
  },
]
Object.freeze(EXPORT_FORMATS)


const plural = (count, singular, pluralForm = `${singular}s`) => {
  return count === 1 ? singular : pluralForm
}


/**
 * The file name a `Content-Disposition` header gives, without any directory. `null` if the
 * header is absent or names no file.
 */
export const fileNameOf = (contentDisposition) => {
  const header = contentDisposition ?? ''

  // the extended form (RFC 5987) wins over the plain one
  const extended = /filename\*\s*=\s*UTF-8''([^;]+)/i.exec(header)
  const plain = /filename\s*=\s*(?:"([^"]*)"|([^;]+))/i.exec(header)

  let name = null
  if (extended) {
    try {
      name = decodeURIComponent(extended[1].trim())
    } catch {
      // not percent-encoded as it claims: the plain form, if any
    }
  }
  if (name === null && plain) name = (plain[1] ?? plain[2]).trim()
  if (name === null) return null

  return name.split(/[/\\]/).pop() || null
}


/**
 * The name of an export whose answer names none that can be read: a page of another origin reads
 * `Content-Disposition` only if the service exposes it. It is the name the service gives.
 */
export const exportFileName = ({
  policyId,
  resourceId,
  format,
}) => {
  const extension = EXPORT_FORMATS.find((f) => f.id === format)?.extension ?? 'json'

  return [policyId, resourceId, extension].filter((part) => part !== null && part !== undefined).join('.')
}


/**
 * The number of findings the header `ODG-Omitted-Findings` says a format could not carry, 0 if
 * the header is absent or no number.
 */
export const omittedFindings = (header) => {
  const value = (header ?? '').trim()

  return /^\d+$/.test(value) ? parseInt(value, 10) : 0
}


/**
 * What is said about a finished export: the file, and how many findings were left out if any.
 */
export const exportNote = ({
  fileName,
  omitted,
  format,
}) => {
  if (!omitted) return `Exported ${fileName}`

  const limits = EXPORT_FORMATS.find((f) => f.id === format)?.limits ?? 'the format has no place for them'

  return `Exported ${fileName}. ${omitted} ${plural(omitted, 'finding was', 'findings were')} left out: ${limits}`
}


/**
 * What is said about a request the service refused, and whether trying again can help.
 *
 * - 400, 403, 404: the service says why (an export of more findings than it holds, a document
 *   that is no VEX document, a policy that is gone); the same request is refused again.
 * - 429: the service does as much of this as it does at a time and says when to ask again.
 * - anything else: `fallback`.
 */
export const failureOf = (error, fallback) => {
  if ([400, 403, 404].includes(error.status)) return {
    message: error.serviceMessage ?? fallback,
    canRetry: false,
  }

  if (error.status === 429) return {
    message: `${error.serviceMessage ?? 'The service is busy'}, ${retryHint(error.retryAfter)}`,
    canRetry: true,
  }

  return {
    message: fallback,
    canRetry: true,
  }
}


// how far the rescorings of an imported VEX document reach, the narrowest first
export const VEX_SCOPES = ['single', 'artefact', 'component', 'global']
Object.freeze(VEX_SCOPES)

export const VEX_DEFAULT_SCOPE = 'single'


/**
 * What a user is told before a document is imported with a scope wider than one version of a
 * resource: the document says nothing of the kind. `null` for the default scope.
 */
export const scopeWarning = (scope) => {
  if (scope === 'artefact') return 'Every statement that matches a finding is applied to all versions of that resource.'
  if (scope === 'component') return 'Every statement that matches a finding is applied to all resources of that component, in all its versions.'
  if (scope === 'global') return 'Every statement that matches a finding is applied to all resources of the tenant.'

  return null
}


export const VEX_OUTCOMES = {
  APPLIED: 'applied',
  UNMATCHED: 'unmatched',
  SKIPPED: 'skipped',
}
Object.freeze(VEX_OUTCOMES)


/**
 * A tracked resource (`GET api/v2/resources`) as a row names it.
 */
export const resourceLabel = (tracked) => {
  return [tracked.resource.name, tracked.resource.version].filter(Boolean).join(':')
}


/**
 * One row per statement of an imported document, in its order:
 *
 *   {index, vulnerability, status, outcome, reason, created, existing, resources}
 *
 * - `created`, `existing`: how many rescorings the statement led to that the import created, and
 *   how many that were in force already. The service says `created` of a rescoring once, for the
 *   first statement that led to it: for a later statement that leads to the same rescoring it is
 *   in force. So the rows add up to what the result counts as created.
 * - `resources`: the resources the statement was matched in, by their label if `resources` (the
 *   resources of the policy) knows them, else by their id.
 */
export const vexStatementRows = (result, resources = []) => {
  const labels = new Map(resources.map((tracked) => [tracked.id, resourceLabel(tracked)]))

  return result.statements.map((statement) => {
    const rescorings = statement.rescorings ?? []
    const resourceIds = [...new Set(rescorings.flatMap((rescoring) => rescoring.resource_ids ?? []))]

    return {
      index: statement.index,
      vulnerability: statement.vulnerability,
      status: statement.status,
      outcome: statement.outcome,
      reason: statement.reason ?? null,
      created: rescorings.filter((rescoring) => rescoring.created).length,
      existing: rescorings.filter((rescoring) => !rescoring.created).length,
      resources: resourceIds.map((id) => labels.get(id) ?? `resource ${id}`),
    }
  })
}


/**
 * The result of an import in one line.
 */
export const vexSummary = (result) => {
  const count = (outcome) => result.statements.filter((statement) => statement.outcome === outcome).length
  const total = result.statements.length

  const rescorings = `${result.created} ${plural(result.created, 'rescoring')} created, `
    + `${result.existing} in force already`
  const statements = `${total} ${plural(total, 'statement')}: `
    + `${count(VEX_OUTCOMES.APPLIED)} applied, `
    + `${count(VEX_OUTCOMES.UNMATCHED)} unmatched, `
    + `${count(VEX_OUTCOMES.SKIPPED)} skipped`

  return `${rescorings}. ${statements}.`
}
