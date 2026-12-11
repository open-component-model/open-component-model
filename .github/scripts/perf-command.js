// @ts-check
import { acceptCommand, isCommand } from "./pr-command.js";

/**
 * Check whether a comment is the "/perf" command. Only the first line is read.
 *
 * @param {string} body - The comment body.
 * @returns {boolean} true for "/perf", false for any other comment.
 * @throws when "/perf" has arguments: the suite is fixed so every run is comparable.
 */
export function isPerfCommand(body) {
  return isCommand(body, "/perf");
}

/**
 * github-script entry point: turn a /perf comment into the two commits to benchmark.
 *
 * Sets the outputs run, base_ref, base_sha and pr_sha, and reacts to the comment:
 * 👀 when seen, 🚀 when launched, 😕 when invalid or the author cannot merge.
 *
 * @param {object} deps
 * @param {import("@actions/github-script").AsyncFunctionArguments["github"]} deps.github
 * @param {import("@actions/github-script").AsyncFunctionArguments["context"]} deps.context
 * @param {import("@actions/github-script").AsyncFunctionArguments["core"]} deps.core
 */
export default async function perfCommand({ github, context, core }) {
  const accepted = await acceptCommand("/perf", { github, context, core });
  if (!accepted) {
    return;
  }
  const { pr, react } = accepted;
  // The merge base, not the base branch tip: the tip moves between runs, the fork point does not.
  const { data: cmp } = await github.rest.repos.compareCommitsWithBasehead({
    ...context.repo, basehead: `${pr.base.sha}...${pr.head.sha}`,
  });
  core.setOutput("base_ref", pr.base.ref);
  core.setOutput("base_sha", cmp.merge_base_commit.sha);
  await react("rocket");
}
