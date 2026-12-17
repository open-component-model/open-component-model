// @ts-check

import assert from "node:assert/strict";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import {
  DEFAULT_ATTEMPTS,
  DEFAULT_DELAY_MS,
  parseCliArgs,
  retryCommand,
  runSpawn,
} from "./retry.js";

test("parseCliArgs uses defaults and passes command flags verbatim", () => {
  const parsed = parseCliArgs([
    "--",
    "oras",
    "cp",
    "--from-oci-layout",
    "tmp/oci-dir:0.0.0-main",
    "ghcr.io/org/img:0.0.0-main",
  ]);
  assert.deepStrictEqual(parsed, {
    attempts: DEFAULT_ATTEMPTS,
    delayMs: DEFAULT_DELAY_MS,
    command: "oras",
    args: ["cp", "--from-oci-layout", "tmp/oci-dir:0.0.0-main", "ghcr.io/org/img:0.0.0-main"],
  });
});

test("parseCliArgs accepts custom --attempts and --delay-ms", () => {
  const parsed = parseCliArgs([
    "--attempts",
    "3",
    "--delay-ms",
    "250",
    "--",
    "task",
    "helm/push",
    "VERSION=0.0.0-main",
  ]);
  assert.deepStrictEqual(parsed, {
    attempts: 3,
    delayMs: 250,
    command: "task",
    args: ["helm/push", "VERSION=0.0.0-main"],
  });
});

test("parseCliArgs rejects missing separator or command", () => {
  assert.throws(() => parseCliArgs(["oras", "cp"]), /Missing '--' separator/);
  assert.throws(() => parseCliArgs(["--"]), /Missing command/);
});

test("parseCliArgs rejects invalid --attempts or --delay-ms", () => {
  assert.throws(() => parseCliArgs(["--attempts", "0", "--", "true"]), /Invalid --attempts/);
  assert.throws(() => parseCliArgs(["--attempts=-2", "--", "true"]), /Invalid --attempts/);
  assert.throws(() => parseCliArgs(["--attempts", "abc", "--", "true"]), /Invalid --attempts/);
  assert.throws(() => parseCliArgs(["--delay-ms=-1", "--", "true"]), /Invalid --delay-ms/);
  assert.throws(() => parseCliArgs(["--delay-ms", "1.5", "--", "true"]), /Invalid --delay-ms/);
});

test("retryCommand returns 0 immediately on first-attempt success", async () => {
  const calls = [];
  const sleeps = [];
  const warnings = [];

  const code = await retryCommand({
    command: "oras",
    args: ["cp", "src", "dst"],
    attempts: 5,
    delayMs: 5000,
    run: async (cmd, args) => {
      calls.push([cmd, args]);
      return 0;
    },
    sleep: async (ms) => {
      sleeps.push(ms);
    },
    warn: (msg) => warnings.push(msg),
  });

  assert.strictEqual(code, 0);
  assert.strictEqual(calls.length, 1);
  assert.deepStrictEqual(sleeps, []);
  assert.deepStrictEqual(warnings, []);
});

test("retryCommand retries with linear backoff and succeeds on later attempt", async () => {
  const results = [1, 201, 0];
  const sleeps = [];
  const warnings = [];

  const code = await retryCommand({
    command: "oras",
    args: ["cp", "src", "dst"],
    attempts: 5,
    delayMs: 5000,
    run: async () => results.shift() ?? 0,
    sleep: async (ms) => {
      sleeps.push(ms);
    },
    warn: (msg) => warnings.push(msg),
  });

  assert.strictEqual(code, 0);
  assert.deepStrictEqual(sleeps, [5000, 10000]);
  assert.strictEqual(warnings.length, 2);
  assert.match(warnings[0], /attempt 1\/5.*5s/);
  assert.match(warnings[1], /exit code 201.*attempt 2\/5.*10s/);
});

test("retryCommand returns last non-zero exit code after exhausting attempts", async () => {
  const results = [1, 2, 42];
  const sleeps = [];
  const warnings = [];

  const code = await retryCommand({
    command: "task",
    args: ["helm/push"],
    attempts: 3,
    delayMs: 1000,
    run: async () => results.shift() ?? 99,
    sleep: async (ms) => {
      sleeps.push(ms);
    },
    warn: (msg) => warnings.push(msg),
  });

  assert.strictEqual(code, 42);
  assert.deepStrictEqual(sleeps, [1000, 2000]);
  assert.strictEqual(warnings.length, 2);
});

test("retryCommand works end-to-end with real child process", async () => {
  const dir = mkdtempSync(join(tmpdir(), "retry-test-"));
  const marker = join(dir, "attempt");
  try {
    // Fails on first run (creates marker), succeeds on second run (marker exists).
    const script = [
      "const fs = require('node:fs');",
      `const marker = ${JSON.stringify(marker)};`,
      "if (!fs.existsSync(marker)) { fs.writeFileSync(marker, '1'); process.exit(1); }",
    ].join(" ");

    const warnings = [];
    const code = await retryCommand({
      command: process.execPath,
      args: ["-e", script],
      attempts: 3,
      delayMs: 10,
      run: runSpawn,
      warn: (msg) => warnings.push(msg),
    });

    assert.strictEqual(code, 0);
    assert.strictEqual(warnings.length, 1);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});
