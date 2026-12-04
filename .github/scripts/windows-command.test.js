// @ts-check
import assert from "assert";
import { test } from "node:test";
import windowsCommand, { reportBody, windowsReport } from "./windows-command.js";

/**
 * Fake the dependencies of windowsCommand for a comment with the given body and permission.
 *
 * @param {string} body
 * @param {string} permission
 */
function fakeWindows(body, permission) {
  const calls = { outputs: /** @type {Record<string, string>} */ ({}), reactions: /** @type {string[]} */ ([]), failed: "" };
  const github = {
    rest: {
      repos: { getCollaboratorPermissionLevel: async () => ({ data: { permission, role_name: permission } }) },
      pulls: { get: async () => ({ data: { head: { sha: "head" } } }) },
      reactions: { createForIssueComment: async (/** @type {{ content: string }} */ { content }) => calls.reactions.push(content) },
    },
  };
  const context = {
    repo: { owner: "o", repo: "r" },
    payload: { comment: { id: 1, body, user: { login: "someone" } }, issue: { number: 2 } },
  };
  const core = {
    setOutput: (/** @type {string} */ name, /** @type {string} */ value) => { calls.outputs[name] = value; },
    setFailed: (/** @type {string} */ message) => { calls.failed = message; },
  };
  // @ts-ignore: only the parts windowsCommand uses.
  return { calls, run: () => windowsCommand({ github, context, core }) };
}

test("/windows runs for authors who can merge", async () => {
  for (const permission of ["admin", "write"]) {
    const { calls, run } = fakeWindows("/windows", permission);
    await run();
    assert.deepStrictEqual(calls.outputs, { run: "true", pr_sha: "head" }, permission);
    assert.deepStrictEqual(calls.reactions, ["eyes", "rocket"], permission);
    assert.strictEqual(calls.failed, "", permission);
  }
});

test("/windows is refused for authors who cannot merge", async () => {
  for (const permission of ["read", "triage", "none"]) {
    const { calls, run } = fakeWindows("/windows", permission);
    await run();
    assert.notStrictEqual(calls.outputs.run, "true", permission);
    assert.deepStrictEqual(calls.reactions, ["confused"], permission);
  }
});

test("/perf does not start /windows", async () => {
  const { calls, run } = fakeWindows("/perf", "admin");
  await run();
  assert.deepStrictEqual(calls.outputs, { run: "false" });
  assert.deepStrictEqual(calls.reactions, []);
});

test("the report names the result, the tested commit and the run", () => {
  assert.strictEqual(reportBody("success", "0123456789abcdef", "https://run"), "✅ Windows unit tests passed: PR 0123456\n\n[Run](https://run)");
  assert.strictEqual(reportBody("failure", "0123456789abcdef", "https://run"), "🛑 Windows unit tests failed: PR 0123456\n\n[Run](https://run)");
  assert.match(reportBody("skipped", "0123456789abcdef", "https://run"), /^🛑 Windows unit tests skipped/);
});

test("the report is commented on the pull request", async () => {
  Object.assign(process.env, { RESULT: "success", PR_SHA: "0123456789abcdef", RUN_URL: "https://run" });
  /** @type {object[]} */
  const comments = [];
  const github = { rest: { issues: { createComment: async (/** @type {object} */ params) => comments.push(params) } } };
  const context = { repo: { owner: "o", repo: "r" }, issue: { number: 2 } };
  // @ts-ignore: only the parts windowsReport uses.
  await windowsReport({ github, context });
  assert.deepStrictEqual(comments, [{ owner: "o", repo: "r", issue_number: 2, body: reportBody("success", "0123456789abcdef", "https://run") }]);
});
