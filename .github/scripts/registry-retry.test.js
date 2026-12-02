// @ts-check
import assert from "assert";
import { test } from "node:test";
import { positiveInt, retry } from "./registry-retry.js";

/**
 * @param {number[]} codes - Exit code per attempt.
 */
function harness(codes) {
  const logs = [];
  const sleeps = [];
  let calls = 0;
  const code = retry({
    command: ["oras", "resolve", "ghcr.io/x/y:1"],
    run: () => codes[calls++],
    sleep: (seconds) => sleeps.push(seconds),
    log: (message) => logs.push(message),
    attempts: 3,
    delay: 10,
  });
  return { code, calls, logs, sleeps };
}

test("a command that succeeds immediately is run once and stays silent", () => {
  const { code, calls, logs, sleeps } = harness([0]);
  assert.strictEqual(code, 0);
  assert.strictEqual(calls, 1);
  assert.deepStrictEqual(logs, []);
  assert.deepStrictEqual(sleeps, []);
});

test("a recovered command returns success and backs off between attempts", () => {
  const { code, calls, logs, sleeps } = harness([1, 1, 0]);
  assert.strictEqual(code, 0);
  assert.strictEqual(calls, 3);
  assert.deepStrictEqual(sleeps, [10, 20]);
  assert.strictEqual(logs.length, 2);
  assert.match(logs[0], /^::warning::'oras resolve ghcr\.io\/x\/y:1' failed \(attempt 1\/3\)/);
});

test("a permanently failing command reports the last exit code once attempts run out", () => {
  const { code, calls, logs, sleeps } = harness([1, 1, 7]);
  assert.strictEqual(code, 7);
  assert.strictEqual(calls, 3);
  assert.deepStrictEqual(sleeps, [10, 20]);
  assert.strictEqual(logs.at(-1), "::error::'oras resolve ghcr.io/x/y:1' failed after 3 attempts");
});

test("overrides fall back when unset or unusable so a typo cannot disable retries", () => {
  assert.strictEqual(positiveInt("5", 3), 5);
  assert.strictEqual(positiveInt(undefined, 3), 3);
  assert.strictEqual(positiveInt("", 3), 3);
  assert.strictEqual(positiveInt("nope", 3), 3);
  assert.strictEqual(positiveInt("0", 3), 3);
  assert.strictEqual(positiveInt("-2", 3), 3);
  assert.strictEqual(positiveInt("1.5", 3), 3);
});
