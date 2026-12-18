// @ts-check

import assert from "node:assert/strict";
import { test } from "node:test";
import { pushChart, pushImage } from "./push-oci.js";

test("pushImage pushes an OCI image layout via oras cp", async () => {
  const calls = [];
  await pushImage({
    source: "tmp/oci-dir:0.0.0-main",
    target: "ghcr.io/org/controller:0.0.0-main",
    cwd: "bindings/go/kubernetes/controller",
    run: async (command, args, cwd) => {
      calls.push({ command, args, cwd });
      return 0;
    },
  });

  assert.deepStrictEqual(calls, [
    {
      command: "oras",
      args: ["cp", "--from-oci-layout", "tmp/oci-dir:0.0.0-main", "ghcr.io/org/controller:0.0.0-main"],
      cwd: "bindings/go/kubernetes/controller",
    },
  ]);
});

test("pushChart pushes a Helm chart via task helm/push", async () => {
  const calls = [];
  await pushChart({
    version: "0.0.0-main",
    registry: "ghcr.io/org/controller",
    cwd: "bindings/go/kubernetes/controller",
    run: async (command, args, cwd) => {
      calls.push({ command, args, cwd });
      return 0;
    },
  });

  assert.deepStrictEqual(calls, [
    {
      command: "task",
      args: ["helm/push", "VERSION=0.0.0-main", "REGISTRY=ghcr.io/org/controller"],
      cwd: "bindings/go/kubernetes/controller",
    },
  ]);
});

test("retries with linear backoff and succeeds on later attempt", async () => {
  const results = [1, 201, 0];
  const sleeps = [];
  const warnings = [];

  await pushImage({
    source: "src:1.0.0",
    target: "dst:1.0.0",
    attempts: 5,
    delayMs: 5000,
    core: { warning: (msg) => warnings.push(msg) },
    run: async () => results.shift() ?? 0,
    sleep: async (ms) => {
      sleeps.push(ms);
    },
  });

  assert.deepStrictEqual(sleeps, [5000, 10000]);
  assert.strictEqual(warnings.length, 2);
});

test("throws after exhausting attempts", async () => {
  const results = [1, 2, 42];
  const sleeps = [];

  await assert.rejects(
    () =>
      pushChart({
        version: "0.0.0-main",
        registry: "ghcr.io/org/controller",
        attempts: 3,
        delayMs: 1000,
        core: { warning: () => {} },
        run: async () => results.shift() ?? 99,
        sleep: async (ms) => {
          sleeps.push(ms);
        },
      }),
    /task failed after 3 attempts with exit code 42/,
  );

  assert.deepStrictEqual(sleeps, [1000, 2000]);
});
