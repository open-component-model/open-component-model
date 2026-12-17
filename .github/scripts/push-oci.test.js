// @ts-check

import assert from "node:assert/strict";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { buildPushCommand, pushWithRetry, runSpawn } from "./push-oci.js";

test("buildPushCommand builds oras cp for OCI image layouts", () => {
  const cmd = buildPushCommand([
    "image",
    "tmp/oci-dir:0.0.0-main",
    "ghcr.io/open-component-model/kubernetes/controller:0.0.0-main",
  ]);
  assert.deepStrictEqual(cmd, {
    command: "oras",
    args: [
      "cp",
      "--from-oci-layout",
      "tmp/oci-dir:0.0.0-main",
      "ghcr.io/open-component-model/kubernetes/controller:0.0.0-main",
    ],
  });
});

test("buildPushCommand builds task helm/push for charts", () => {
  const cmd = buildPushCommand([
    "chart",
    "0.0.0-main",
    "ghcr.io/open-component-model/kubernetes/controller",
  ]);
  assert.deepStrictEqual(cmd, {
    command: "task",
    args: [
      "helm/push",
      "VERSION=0.0.0-main",
      "REGISTRY=ghcr.io/open-component-model/kubernetes/controller",
    ],
  });
});

test("buildPushCommand rejects unknown subcommands and wrong argument counts", () => {
  assert.throws(() => buildPushCommand([]), /Unknown push target/);
  assert.throws(() => buildPushCommand(["blob", "a", "b"]), /Unknown push target/);
  assert.throws(() => buildPushCommand(["image", "only-src"]), /Usage: push-oci\.js image/);
  assert.throws(() => buildPushCommand(["image", "", "dst"]), /Usage: push-oci\.js image/);
  assert.throws(() => buildPushCommand(["chart", "0.0.0-main"]), /Usage: push-oci\.js chart/);
  assert.throws(() => buildPushCommand(["chart", "0.0.0-main", ""]), /Usage: push-oci\.js chart/);
});

test("pushWithRetry returns 0 immediately on first-attempt success", async () => {
  const calls = [];
  const sleeps = [];
  const warnings = [];

  const code = await pushWithRetry({
    command: "oras",
    args: ["cp", "--from-oci-layout", "src", "dst"],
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

test("pushWithRetry retries with linear backoff and succeeds on later attempt", async () => {
  const results = [1, 201, 0];
  const sleeps = [];
  const warnings = [];

  const code = await pushWithRetry({
    command: "oras",
    args: ["cp", "--from-oci-layout", "src", "dst"],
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

test("pushWithRetry returns last non-zero exit code after exhausting attempts", async () => {
  const results = [1, 2, 42];
  const sleeps = [];
  const warnings = [];

  const code = await pushWithRetry({
    command: "task",
    args: ["helm/push", "VERSION=0.0.0-main", "REGISTRY=ghcr.io/org/repo"],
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

test("pushWithRetry works end-to-end with real child process", async () => {
  const dir = mkdtempSync(join(tmpdir(), "push-oci-test-"));
  const marker = join(dir, "attempt");
  try {
    // Fails on first run (creates marker), succeeds on second run (marker exists).
    const script = [
      "const fs = require('node:fs');",
      `const marker = ${JSON.stringify(marker)};`,
      "if (!fs.existsSync(marker)) { fs.writeFileSync(marker, '1'); process.exit(1); }",
    ].join(" ");

    const warnings = [];
    const code = await pushWithRetry({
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
