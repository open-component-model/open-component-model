// @ts-check
import assert from "assert";
import { test } from "node:test";
import verifyPrTitle, { isValidTitle } from "./verify-pr-title.js";

// Mirrors ALLOWED_TYPES in .github/workflows/pull-request.yaml.
const allowedTypes = ["feat", "fix", "chore", "refactor", "docs", "test", "perf", "revert"];

test("type-only title is valid", () => {
  assert.strictEqual(isValidTitle("feat: add feature", allowedTypes), true);
});

test("title with scope is valid", () => {
  assert.strictEqual(isValidTitle("chore(deps): bump x", allowedTypes), true);
});

test("breaking change marker is valid", () => {
  assert.strictEqual(isValidTitle("feat(deps)!: drop old API", allowedTypes), true);
  assert.strictEqual(isValidTitle("fix!: change default", allowedTypes), true);
});

test("every allowed type is accepted", () => {
  for (const type of allowedTypes) {
    assert.strictEqual(isValidTitle(`${type}: change`, allowedTypes), true, type);
  }
});

test("revert title as recommended in AGENTS.md is valid", () => {
  assert.strictEqual(isValidTitle("revert: feat(cli): add foo", allowedTypes), true);
});

test("special 'Initial commit' title is valid", () => {
  assert.strictEqual(isValidTitle("Initial commit", allowedTypes), true);
});

test("'Merge' title is valid", () => {
  assert.strictEqual(isValidTitle("Merge branch 'main' into feature", allowedTypes), true);
});

test("title without a type is invalid", () => {
  assert.strictEqual(isValidTitle("no conventional prefix here", allowedTypes), false);
});

test("unknown type is invalid", () => {
  assert.strictEqual(isValidTitle("wip: something", allowedTypes), false);
  assert.strictEqual(isValidTitle("ci: fix workflow", allowedTypes), false);
});

test("GitHub's default revert title is invalid", () => {
  assert.strictEqual(isValidTitle('Revert "feat(cli): add foo"', allowedTypes), false);
});

test("missing space after the colon is invalid", () => {
  assert.strictEqual(isValidTitle("feat:add feature", allowedTypes), false);
});

/**
 * @param {string} title
 * @returns {Promise<string[]>} the failure messages reported to core.setFailed
 */
async function runEntryPoint(title) {
  /** @type {string[]} */
  const failures = [];
  const core = { info: () => {}, setFailed: (/** @type {string} */ msg) => failures.push(msg) };
  const context = { payload: { pull_request: { title } } };
  const previous = process.env.ALLOWED_TYPES;
  process.env.ALLOWED_TYPES = "feat, fix,chore";
  try {
    // @ts-expect-error minimal stubs for the github-script arguments
    await verifyPrTitle({ context, core });
  } finally {
    if (previous === undefined) delete process.env.ALLOWED_TYPES;
    else process.env.ALLOWED_TYPES = previous;
  }
  return failures;
}

test("entry point passes a valid title", async () => {
  assert.deepStrictEqual(await runEntryPoint("fix(cli): handle nil"), []);
});

test("entry point fails an invalid title and names the allowed types", async () => {
  const failures = await runEntryPoint("docs: not in this allowlist");
  assert.strictEqual(failures.length, 1);
  assert.match(failures[0], /Allowed types: feat, fix, chore\./);
});
