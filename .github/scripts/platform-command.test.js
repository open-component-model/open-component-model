// @ts-check
import assert from "assert";
import { test } from "node:test";
import platformCommand, { PLATFORMS, platformReport, reportBody } from "./platform-command.js";

/**
 * Fake the dependencies of platformCommand for a comment with the given body and permission.
 *
 * @param {string} body
 * @param {string} permission
 */
function fakePlatform(body, permission) {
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
  // @ts-ignore: only the parts platformCommand uses.
  return { calls, run: () => platformCommand({ github, context, core }) };
}

for (const [command, platform] of Object.entries(PLATFORMS)) {
  test(`${command} runs for authors who can merge`, async () => {
    for (const permission of ["admin", "write"]) {
      const { calls, run } = fakePlatform(command, permission);
      await run();
      assert.deepStrictEqual(calls.outputs, { run: "true", pr_sha: "head", ...platform }, permission);
      assert.deepStrictEqual(calls.reactions, ["eyes", "rocket"], permission);
      assert.strictEqual(calls.failed, "", permission);
    }
  });

  test(`${command} is refused for authors who cannot merge`, async () => {
    for (const permission of ["read", "triage", "none"]) {
      const { calls, run } = fakePlatform(command, permission);
      await run();
      assert.notStrictEqual(calls.outputs.run, "true", permission);
      assert.deepStrictEqual(calls.reactions, ["confused"], permission);
    }
  });

  test(`${command} takes no arguments`, async () => {
    const { calls, run } = fakePlatform(`${command} now`, "admin");
    await run();
    assert.notStrictEqual(calls.outputs.run, "true");
    assert.deepStrictEqual(calls.reactions, ["confused"]);
    assert.strictEqual(calls.failed, `Error: ${command} takes no arguments, got: now`);
  });
}

test("other comments do not start a run", async () => {
  for (const body of ["/perf", "/windows10", "/macosx"]) {
    const { calls, run } = fakePlatform(body, "admin");
    await run();
    assert.deepStrictEqual(calls.outputs, { run: "false" }, body);
    assert.deepStrictEqual(calls.reactions, [], body);
  }
});

test("the report names the platform, the result, the tested commit and the run", () => {
  assert.strictEqual(reportBody("Windows", "success", "0123456789abcdef", "https://run"), "✅ Windows unit tests passed: PR 0123456\n\n[Run](https://run)");
  assert.strictEqual(reportBody("macOS", "failure", "0123456789abcdef", "https://run"), "🛑 macOS unit tests failed: PR 0123456\n\n[Run](https://run)");
  assert.match(reportBody("macOS", "skipped", "0123456789abcdef", "https://run"), /^🛑 macOS unit tests skipped/);
});

test("the report is commented on the pull request", async (t) => {
  const vars = { NAME: "macOS", RESULT: "success", PR_SHA: "0123456789abcdef", RUN_URL: "https://run" };
  const saved = Object.fromEntries(Object.keys(vars).map((k) => [k, process.env[k]]));
  t.after(() => {
    for (const [k, v] of Object.entries(saved)) {
      if (v === undefined) delete process.env[k];
      else process.env[k] = v;
    }
  });
  Object.assign(process.env, vars);
  /** @type {object[]} */
  const comments = [];
  const github = { rest: { issues: { createComment: async (/** @type {object} */ params) => comments.push(params) } } };
  const context = { repo: { owner: "o", repo: "r" }, issue: { number: 2 } };
  // @ts-ignore: only the parts platformReport uses.
  await platformReport({ github, context });
  assert.deepStrictEqual(comments, [{ owner: "o", repo: "r", issue_number: 2, body: reportBody("macOS", "success", "0123456789abcdef", "https://run") }]);
});
