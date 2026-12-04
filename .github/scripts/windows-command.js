// @ts-check
import { acceptCommand } from "./pr-command.js";

/**
 * github-script entry point: turn a /windows comment into the commit to test on Windows.
 *
 * Sets the outputs run and pr_sha, and reacts to the comment:
 * 👀 when seen, 🚀 when launched, 😕 when invalid or the author cannot merge.
 *
 * @param {object} deps
 * @param {import("@actions/github-script").AsyncFunctionArguments["github"]} deps.github
 * @param {import("@actions/github-script").AsyncFunctionArguments["context"]} deps.context
 * @param {import("@actions/github-script").AsyncFunctionArguments["core"]} deps.core
 */
export default async function windowsCommand({ github, context, core }) {
  const accepted = await acceptCommand("/windows", { github, context, core });
  await accepted?.react("rocket");
}

/**
 * The pull request comment for a finished /windows run.
 *
 * @param {string} result - The result of the test job.
 * @param {string} sha - The tested commit.
 * @param {string} runUrl
 * @returns {string}
 */
export function reportBody(result, sha, runUrl) {
  const status = result === "success" ? "✅ Windows unit tests passed" : `🛑 Windows unit tests ${result === "failure" ? "failed" : result}`;
  return `${status}: PR ${sha.slice(0, 7)}\n\n[Run](${runUrl})`;
}

/**
 * github-script entry point: comment the result of a /windows run on its pull request.
 * Reads PR_SHA, RESULT and RUN_URL from the environment.
 *
 * @param {object} deps
 * @param {import("@actions/github-script").AsyncFunctionArguments["github"]} deps.github
 * @param {import("@actions/github-script").AsyncFunctionArguments["context"]} deps.context
 */
export async function windowsReport({ github, context }) {
  const env = /** @type {Record<string, string>} */ (process.env);
  await github.rest.issues.createComment({
    ...context.repo,
    issue_number: context.issue.number,
    body: reportBody(env.RESULT, env.PR_SHA, env.RUN_URL),
  });
}
