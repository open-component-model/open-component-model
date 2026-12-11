// @ts-check
import { acceptCommand } from "./pr-command.js";

/**
 * The commands and the platform each one tests. A platform is set as the outputs of the same names.
 */
export const PLATFORMS = {
  "/windows": { name: "Windows", runner: "windows-latest", goos: "windows", goarch: "amd64", exe: ".exe" },
  "/macos": { name: "macOS", runner: "macos-latest", goos: "darwin", goarch: "arm64", exe: "" },
};

/**
 * github-script entry point: turn a /windows or /macos comment into the commit and the platform to test.
 *
 * Sets the outputs run, pr_sha and those of the platform, and reacts to the comment:
 * 👀 when seen, 🚀 when launched, 😕 when invalid or the author cannot merge.
 *
 * @param {object} deps
 * @param {import("@actions/github-script").AsyncFunctionArguments["github"]} deps.github
 * @param {import("@actions/github-script").AsyncFunctionArguments["context"]} deps.context
 * @param {import("@actions/github-script").AsyncFunctionArguments["core"]} deps.core
 */
export default async function platformCommand({ github, context, core }) {
  const { body } = /** @type {{ comment: { body: string } }} */ (context.payload).comment;
  const [command, platform] = Object.entries(PLATFORMS).find(([c]) => body.startsWith(c)) ?? [];
  if (!command || !platform) {
    core.setOutput("run", "false");
    return;
  }
  const accepted = await acceptCommand(command, { github, context, core });
  if (!accepted) {
    return;
  }
  for (const [name, value] of Object.entries(platform)) {
    core.setOutput(name, value);
  }
  await accepted.react("rocket");
}

/**
 * The pull request comment for a finished run.
 *
 * @param {string} name - The name of the tested platform.
 * @param {string} result - The result of the test job.
 * @param {string} sha - The tested commit.
 * @param {string} runUrl
 * @returns {string}
 */
export function reportBody(name, result, sha, runUrl) {
  const status = result === "success" ? `✅ ${name} unit tests passed` : `🛑 ${name} unit tests ${result === "failure" ? "failed" : result}`;
  return `${status}: PR ${sha.slice(0, 7)}\n\n[Run](${runUrl})`;
}

/**
 * github-script entry point: comment the result of a run on its pull request.
 * Reads NAME, PR_SHA, RESULT and RUN_URL from the environment.
 *
 * @param {object} deps
 * @param {import("@actions/github-script").AsyncFunctionArguments["github"]} deps.github
 * @param {import("@actions/github-script").AsyncFunctionArguments["context"]} deps.context
 */
export async function platformReport({ github, context }) {
  const env = /** @type {Record<string, string>} */ (process.env);
  await github.rest.issues.createComment({
    ...context.repo,
    issue_number: context.issue.number,
    body: reportBody(env.NAME, env.RESULT, env.PR_SHA, env.RUN_URL),
  });
}
