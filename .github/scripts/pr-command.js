// @ts-check

/**
 * Check whether a comment is the given command. Only the first line is read.
 *
 * @param {string} body - The comment body.
 * @param {string} command - The command, for example "/perf".
 * @returns {boolean} true for the command, false for any other comment.
 * @throws when the command has arguments: the commands run a fixed job.
 */
export function isCommand(body, command) {
  // trimEnd, not trim: the workflows only start for comments that begin with the command.
  const [first, ...args] = body.split("\n")[0].trimEnd().split(/\s+/);
  if (first !== command) {
    return false;
  }
  if (args.length > 0) {
    throw new Error(`${command} takes no arguments, got: ${args.join(" ")}`);
  }
  return true;
}

/**
 * @typedef {(content: "eyes" | "rocket" | "confused") => Promise<unknown>} React
 */

/**
 * Accept a pull request comment as the command when it is one and its author can merge the pull request.
 *
 * Sets the outputs run and pr_sha, and reacts to the comment: 👀 when accepted, 😕 when invalid or refused.
 *
 * @param {string} command - The command, for example "/perf".
 * @param {object} deps
 * @param {import("@actions/github-script").AsyncFunctionArguments["github"]} deps.github
 * @param {import("@actions/github-script").AsyncFunctionArguments["context"]} deps.context
 * @param {import("@actions/github-script").AsyncFunctionArguments["core"]} deps.core
 * @returns {Promise<{ pr: any, react: React } | undefined>} The pull request and a reaction helper; undefined when the command does not run.
 */
export async function acceptCommand(command, { github, context, core }) {
  const { owner, repo } = context.repo;
  const { comment, issue } = /** @type {{ comment: { id: number, body: string, user: { login: string } }, issue: { number: number } }} */ (context.payload);
  /** @type {React} */
  const react = (content) =>
    github.rest.reactions.createForIssueComment({ owner, repo, comment_id: comment.id, content });

  let run;
  try {
    run = isCommand(comment.body, command);
  } catch (err) {
    await react("confused");
    core.setFailed(String(err));
    return undefined;
  }
  if (!run) {
    core.setOutput("run", "false");
    return undefined;
  }
  // The only access check: the commands run the pull request's code, so they take the permission to merge it.
  // The API reports maintain as write.
  const author = comment.user.login;
  const { data: access } = await github.rest.repos.getCollaboratorPermissionLevel({ owner, repo, username: author });
  if (!["admin", "write"].includes(access.permission)) {
    await react("confused");
    core.setFailed(`${command} needs write access, ${author} has ${access.role_name}`);
    return undefined;
  }
  core.setOutput("run", "true");
  await react("eyes");

  const { data: pr } = await github.rest.pulls.get({ owner, repo, pull_number: issue.number });
  core.setOutput("pr_sha", pr.head.sha);
  return { pr, react };
}
