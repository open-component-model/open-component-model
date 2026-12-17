// @ts-check

import assert from "node:assert/strict";
import { test } from "node:test";
import { pushOci } from "./push-oci.js";

test("pushes an OCI image layout via oras cp", async () => {
  const calls = [];
  const code = await pushOci(
    { source: "tmp/oci-dir:0.0.0-main", target: "ghcr.io/org/controller:0.0.0-main" },
    {
      run: async (command, args) => {
        calls.push({ command, args });
        return 0;
      },
    },
  );

  assert.strictEqual(code, 0);
  assert.deepStrictEqual(calls, [
    {
      command: "oras",
      args: ["cp", "--from-oci-layout", "tmp/oci-dir:0.0.0-main", "ghcr.io/org/controller:0.0.0-main"],
    },
  ]);
});

test("pushes a Helm chart via task helm/push", async () => {
  const calls = [];
  const code = await pushOci(
    { chartVersion: "0.0.0-main", registry: "ghcr.io/org/controller" },
    {
      run: async (command, args) => {
        calls.push({ command, args });
        return 0;
      },
    },
  );

  assert.strictEqual(code, 0);
  assert.deepStrictEqual(calls, [
    {
      command: "task",
      args: ["helm/push", "VERSION=0.0.0-main", "REGISTRY=ghcr.io/org/controller"],
    },
  ]);
});

test("retries with linear backoff and succeeds on later attempt", async () => {
  const results = [1, 201, 0];
  const sleeps = [];
  const warnings = [];

  const code = await pushOci(
    { source: "src:1.0.0", target: "dst:1.0.0" },
    {
      attempts: 5,
      delayMs: 5000,
      run: async () => results.shift() ?? 0,
      sleep: async (ms) => {
        sleeps.push(ms);
      },
      warn: (msg) => warnings.push(msg),
    },
  );

  assert.strictEqual(code, 0);
  assert.deepStrictEqual(sleeps, [5000, 10000]);
  assert.strictEqual(warnings.length, 2);
});

test("returns the last exit code after exhausting attempts", async () => {
  const results = [1, 2, 42];
  const sleeps = [];

  const code = await pushOci(
    { chartVersion: "0.0.0-main", registry: "ghcr.io/org/controller" },
    {
      attempts: 3,
      delayMs: 1000,
      run: async () => results.shift() ?? 99,
      sleep: async (ms) => {
        sleeps.push(ms);
      },
      warn: () => {},
    },
  );

  assert.strictEqual(code, 42);
  assert.deepStrictEqual(sleeps, [1000, 2000]);
});

test("rejects missing or mixed options", async () => {
  await assert.rejects(() => pushOci({}), /Pass either --source and --target/);
  await assert.rejects(() => pushOci({ source: "a" }), /Pass either --source and --target/);
  await assert.rejects(
    () => pushOci({ source: "a", target: "b", chartVersion: "1.0.0" }),
    /Pass either --source and --target/,
  );
});
