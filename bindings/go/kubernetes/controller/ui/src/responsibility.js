/**
 * Whose responsibility an artefact is ("My Action Items").
 *
 * The filter compares the GitHub identity of the user with the responsibles of an artefact. It
 * can only say something if there are both: a user the service knows by an identifier of type
 * `github`, and artefacts that name responsibles. A service that logs users in with OpenID
 * Connect and knows no responsibles has neither, and the filter would hide every artefact.
 *
 * This module has no dependency so it runs under `node --test`.
 */


/**
 * The GitHub identity of the user (`identifiers` of `auth/user`), `undefined` if it has none or
 * the user is not known (yet).
 */
export const githubIdentifierOf = (user) => {
  return user?.identifiers?.find((userIdentifier) => userIdentifier.type === 'github')?.identifier
}


/**
 * Whether the filter has what it compares: `artefacts` are the artefacts on the page, each with
 * its `responsibles` once they are known (`undefined` before).
 */
export const canFilterByResponsibility = ({
  user,
  artefacts,
}) => {
  if (!githubIdentifierOf(user)) return false

  return artefacts.some((artefact) => artefact.responsibles?.length > 0)
}
