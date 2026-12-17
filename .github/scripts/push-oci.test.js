// @ts-check

import assert from "node:assert/strict";
import { test } from "node:test";
import { pushChart, pushImage } from "./push-oci.js";

test("pushImage pushes an OCI image layout via oras cp", async () => {
  const calls = [];
  const code = await pushImage("tmp/oci-dir:0.0.0-main", "ghcr.io/org/controller:0.0.0-main", {
    run: async (command, args) => {
      calls.push({ command, args });
      return 0;
    },
  });

  assert.strictEqual(code, 0);
  assert.deepStrictEqual(calls, [
    {
      command: "oras",
      args: ["cp", "--from-oci-layout", "tmp/oci-dir:0.0.0-main", "ghcr.io/org/controller:0.0.0-main"],
    },
  ]);
});

test("pushChart pushes a Helm chart via task helm/push", async () => {
  const calls = [];
  const code = await pushChart("0.0.0-main", "ghcr.io/org/controller", {
    run: async (command, args) => {
      calls.push({ command, args });
      return 0;
    },
  });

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

  const code = await pushImage("src:1.0.0", "dst:1.0.0", {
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
});

test("returns the last exit code after exhausting attempts", async () => {
  const results = [1, 2, 42];
  const sleeps = [];

  const code = await pushChart("0.0.0-main", "ghcr.io/org/controller", {
    attempts: 3,
    delayMs: 1000,
    run: async () => results.shift() ?? 99,
    sleep: async (ms) => {
      sleeps.push(ms);
    },
    warn: () => {},
  });

  assert.strictEqual(code, 42);
  assert.deepStrictEqual(sleeps, [1000, 2000]);
});
