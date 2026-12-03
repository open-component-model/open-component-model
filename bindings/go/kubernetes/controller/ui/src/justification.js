/**
 * Why a finding does not affect a resource, and how a rescoring came in.
 *
 * A rescoring to a categorisation of the value 0 can say why the finding does not affect the
 * resource, in the status justifications of VEX (`Justification` of api/v2). The service takes
 * one with such a rescoring alone (400 otherwise): a finding that is still to be dealt with has
 * no justification for not being affected. A rescoring also says how it came in (`origin`): made
 * as a rescoring, or read from a VEX document.
 *
 * The rescoring dialog reads its proposals from `GET rescore`. The rescorings that apply to a
 * finding are entries in the form of odg-core there, to whose `data` the service adds both
 * (`data.justification`, `null` for none, and `data.origin`).
 *
 * This module has no dependency so it runs under `node --test`.
 */


// in the order of the VEX specifications
export const JUSTIFICATIONS = [
  {
    id: 'component_not_present',
    label: 'Component Not Present',
    explanation: 'The component the finding names is not part of the artefact.',
  },
  {
    id: 'vulnerable_code_not_present',
    label: 'Vulnerable Code Not Present',
    explanation: 'The component is part of the artefact, the vulnerable code is not.',
  },
  {
    id: 'vulnerable_code_not_in_execute_path',
    label: 'Vulnerable Code Not in Execute Path',
    explanation: 'The vulnerable code is there and never runs.',
  },
  {
    id: 'vulnerable_code_cannot_be_controlled_by_adversary',
    label: 'Vulnerable Code Cannot Be Controlled by Adversary',
    explanation: 'The vulnerable code runs, and an attacker cannot make it do what the vulnerability needs.',
  },
  {
    id: 'inline_mitigations_already_exist',
    label: 'Inline Mitigations Already Exist',
    explanation: 'Built-in protections keep the vulnerability from being exploited.',
  },
]
Object.freeze(JUSTIFICATIONS)

export const RESCORING_ORIGINS = {
  MANUAL: 'manual',
  VEX: 'vex',
}
Object.freeze(RESCORING_ORIGINS)


/**
 * The label of a justification; one this dashboard does not know (yet) is shown as the service
 * names it. `null` without a justification.
 */
export const justificationLabel = (id) => {
  if (!id) return null

  return JUSTIFICATIONS.find((justification) => justification.id === id)?.label ?? id
}


/**
 * What a justification says in one line, `null` if this dashboard does not know it.
 */
export const justificationExplanation = (id) => {
  return JUSTIFICATIONS.find((justification) => justification.id === id)?.explanation ?? null
}


/**
 * Whether a rescoring to the categorisation can carry a justification: only one that says the
 * finding needs no dealing with (the value 0).
 */
export const acceptsJustification = (categorisation) => {
  return categorisation?.value === 0
}


/**
 * The justification a rescoring keeps when its categorisation becomes `categorisation`: none
 * unless that categorisation accepts one.
 */
export const keptJustification = ({
  justification,
  categorisation,
}) => {
  return acceptsJustification(categorisation) && justification ? justification : null
}


/**
 * What is said about a rescoring that was not made as one, `null` for one that was.
 */
export const originLabel = (origin) => {
  return origin === RESCORING_ORIGINS.VEX ? 'imported from VEX' : null
}


/**
 * The justification of a rescoring as `GET rescore` lists it, `null` if it gives none.
 */
export const rescoringJustification = (rescoring) => {
  return rescoring.data?.justification ?? null
}


/**
 * How a rescoring as `GET rescore` lists it came in (`RESCORING_ORIGINS`), `null` if the entry
 * does not say.
 */
export const rescoringOrigin = (rescoring) => {
  return rescoring.data?.origin ?? null
}


/**
 * The justification of the assessment of a finding: that of the rescoring that decides, which
 * the service lists first. `null` if no rescoring applies or the one that decides gives none.
 */
export const decidingJustification = (proposal) => {
  const deciding = proposal.applicable_rescorings[0]

  return deciding ? rescoringJustification(deciding) : null
}
