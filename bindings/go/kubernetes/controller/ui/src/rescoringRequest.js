/**
 * A rescoring of the rescoring dialog as `POST api/v2/rescorings` takes it (`NewRescoring`).
 *
 * This module depends on constants alone so it runs under `node --test`.
 */

import {
  ARTEFACT_KIND,
  META_ALLOWED_PROCESSING_TIME,
} from './consts.js'
import { keptJustification } from './justification.js'


// the service resolves this version of a component itself and binds nothing to it
const GREATEST_VERSION = 'greatest'


/**
 * The usage a rescoring was decided for. The service keeps of it what the scope of the rescoring
 * binds, so the same usage is given whatever the scope.
 */
const usageOf = (ocmNode) => {
  const kind = ocmNode.artefactKind

  return {
    component_name: ocmNode.component.name,
    ...(ocmNode.component.version !== GREATEST_VERSION && {component_version: ocmNode.component.version}),
    name: ocmNode.artefact.name,
    version: ocmNode.artefact.version,
    type: ocmNode.artefact.type,
    extra_identity: {...ocmNode.artefact.extraIdentity},
    // absent means `resource`
    ...([ARTEFACT_KIND.RESOURCE, ARTEFACT_KIND.SOURCE, ARTEFACT_KIND.RUNTIME].includes(kind) && {kind: kind}),
  }
}


/**
 * `rescoring` is a proposal of the dialog as the user edited it (`severity`, `comment`,
 * `justification`, `due_date`, `matching_rules`, `finding_type` and the `ocmNode` of the usage),
 * `subject` the reduced finding it is about, `scope` how far it reaches, and `categorisation`
 * the categorisation its severity names.
 *
 * - The rescoring is made for the tenant whose usage the finding was shown for.
 * - A justification is sent only with a categorisation that accepts one.
 * - The allowed processing time is that of the categorisation; one the user has to give
 *   (`input`) is given as the due date.
 */
export const newRescoring = ({
  rescoring,
  subject,
  scope,
  categorisation,
}) => {
  const ocmNode = rescoring.ocmNode
  const allowedProcessingTime = categorisation.allowed_processing_time
  const justification = keptJustification({
    justification: rescoring.justification,
    categorisation: categorisation,
  })

  return {
    ...(typeof ocmNode.tenant === 'string' && {tenant: ocmNode.tenant}),
    finding_type: rescoring.finding_type,
    subject: subject,
    scope: scope,
    resource: usageOf(ocmNode),
    severity: rescoring.severity,
    comment: rescoring.comment,
    ...(justification && {justification: justification}),
    ...(typeof allowedProcessingTime === 'number' && {allowed_processing_time_seconds: allowedProcessingTime}),
    ...(allowedProcessingTime === META_ALLOWED_PROCESSING_TIME.INPUT && rescoring.due_date && {
      // a day, whatever the form the date was kept in
      due_date: String(rescoring.due_date).slice(0, 10),
    }),
    matching_rules: rescoring.matching_rules,
  }
}


const rescoringsPhrase = (count) => `${count} ${count === 1 ? 'rescoring' : 'rescorings'}`


/**
 * What became of the rescorings the dialog sent, read from the answer of
 * `POST api/v2/rescorings` (`RescoringBatch`): `rescorings` has one entry per rescoring that was
 * sent, and `existing` one id per entry that was not created, because a rescoring that says the
 * same was in force already.
 *
 *   {created, existing, message, variant}
 *
 * - `created`, `existing`: how many rescorings the request created, and how many were in force
 *   already.
 * - `message`, `variant`: what the user is told. A rescoring that was in force already is not
 *   reported as applied; if nothing was created, nothing is reported as a success.
 */
export const applyOutcome = (batch) => {
  const existing = (batch.existing ?? []).length
  const created = batch.rescorings.length - existing
  const inForce = `${rescoringsPhrase(existing)} ${existing === 1 ? 'was' : 'were'} already in force`

  if (created === 0) {
    return {
      created: created,
      existing: existing,
      message: `${inForce}: nothing was changed`,
      variant: 'info',
    }
  }

  return {
    created: created,
    existing: existing,
    message: `Successfully applied ${rescoringsPhrase(created)}${existing > 0 ? `; ${inForce}` : ''}`,
    variant: 'success',
  }
}
