// @ts-check

/**
 * Build the Conventional Commit matching regex for the allowed types.
 *
 * The title is matched against several named groups:
 *   - type:     the change type (feat, fix, ...)
 *   - scope:    optional scope in parentheses
 *   - breaking: optional "!" marking a breaking change
 *   - subject:  the change subject
 * "Initial commit" and "Merge ..." titles are also accepted.
 *
 * @param {string[]} allowedTypes - Allowed Conventional Commit types.
 * @returns {RegExp}
 */
export function buildTitleRegex(allowedTypes) {
  const types = allowedTypes.join("|");
  return new RegExp(
    `^(((Initial commit)|(Merge [^\\r\\n]+(\\s)[^\\r\\n]+((\\s)((\\s)[^\\r\\n]+)+)*(\\s)?)|^((?<type>${types})(\\((?<scope>[\\w\\-]+)\\))?(?<breaking>!?): (?<subject>[^\\r\\n]+((\\s)((\\s)[^\\r\\n]+)+)*))(\\s)?)$)`,
  );
}

/**
 * Check whether a PR title follows the Conventional Commit format.
 *
 * @param {string} prTitle - The pull request title.
 * @param {string[]} allowedTypes - Allowed Conventional Commit types.
 * @returns {boolean}
 */
export function isValidTitle(prTitle, allowedTypes) {
  return buildTitleRegex(allowedTypes).test(prTitle);
}

/**
 * github-script entry point: verify the PR title.
 *
 * Reads the comma-separated ALLOWED_TYPES from the environment and fails the
 * job when the title does not follow the Conventional Commit format.
 *
 * @param {object} deps
 * @param {import("@actions/github-script").AsyncFunctionArguments["context"]} deps.context
 * @param {import("@actions/github-script").AsyncFunctionArguments["core"]} deps.core
 */
export default async function verifyPrTitle({ context, core }) {
  const allowedTypes = (process.env.ALLOWED_TYPES ?? "")
    .split(",")
    .map((t) => t.trim())
    .filter(Boolean);

  const prTitle = context.payload.pull_request.title;
  core.info(`PR Title: ${prTitle}`);

  if (!isValidTitle(prTitle, allowedTypes)) {
    core.setFailed(
      `Invalid PR title format. Allowed types: ${allowedTypes.join(", ")}. ` +
        "Name the PR after the Conventional Commit specification: " +
        "https://www.conventionalcommits.org/en/v1.0.0/#specification",
    );
  }
}
