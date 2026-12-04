// @ts-check
import assert from "assert";
import { test } from "node:test";
import { acceptCommand, isCommand } from "./pr-command.js";

test("the command is matched as a whole first word", () => {
  assert.strictEqual(isCommand("/windows", "/windows"), true);
  assert.strictEqual(isCommand("/windows\r\nplease", "/windows"), true);
  assert.strictEqual(isCommand("/windows10", "/windows"), false);
  assert.strictEqual(isCommand("/perf", "/windows"), false);
  assert.strictEqual(isCommand("/windows", "/perf"), false);
});

test("arguments are rejected with the command name", () => {
  assert.throws(() => isCommand("/windows now", "/windows"), /^Error: \/windows takes no arguments, got: now$/);
});

/**
 * Fake the dependencies of acceptCommand for a comment with the given body and permission.
 *
 * @param {string} body
 * @param {string} permission
 */
function fake(body, permission) {
  const calls = { outputs: /** @type {Record<string, string>} */ ({}), reactions: /** @type {string[]} */ ([]), failed: "", pullsGet: 0 };
  const github = {
    rest: {
      repos: {
        getCollaboratorPermissionLevel: async (/** @type {object} */ params) => {
          assert.deepStrictEqual(params, { owner: "o", repo: "r", username: "someone" });
          return { data: { permission, role_name: permission } };
        },
      },
      pulls: {
        get: async (/** @type {object} */ params) => {
          assert.deepStrictEqual(params, { owner: "o", repo: "r", pull_number: 2 });
          calls.pullsGet++;
          return { data: { head: { sha: "head" } } };
        },
      },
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
  // @ts-ignore: only the parts acceptCommand uses.
  return { calls, accept: () => acceptCommand("/windows", { github, context, core }) };
}

test("an accepted command outputs the pull request head", async () => {
  const { calls, accept } = fake("/windows", "write");
  const accepted = await accept();
  assert.strictEqual(accepted?.pr.head.sha, "head");
  assert.deepStrictEqual(calls.outputs, { run: "true", pr_sha: "head" });
  assert.deepStrictEqual(calls.reactions, ["eyes"]);
});

test("another command does not run and is not reacted to", async () => {
  const { calls, accept } = fake("/perf", "write");
  assert.strictEqual(await accept(), undefined);
  assert.deepStrictEqual(calls.outputs, { run: "false" });
  assert.deepStrictEqual(calls.reactions, []);
  assert.strictEqual(calls.failed, "");
});

test("a command with arguments fails before the access check", async () => {
  const { calls, accept } = fake("/windows now", "admin");
  assert.strictEqual(await accept(), undefined);
  assert.deepStrictEqual(calls.reactions, ["confused"]);
  assert.match(calls.failed, /takes no arguments/);
  assert.strictEqual(calls.pullsGet, 0);
});

test("a command is refused for authors who cannot merge", async () => {
  const { calls, accept } = fake("/windows", "read");
  assert.strictEqual(await accept(), undefined);
  assert.notStrictEqual(calls.outputs.run, "true");
  assert.deepStrictEqual(calls.reactions, ["confused"]);
  assert.strictEqual(calls.failed, "/windows needs write access, someone has read");
  assert.strictEqual(calls.pullsGet, 0);
});
