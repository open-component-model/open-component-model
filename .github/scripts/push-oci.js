// @ts-check

/**
 * Push OCI images (via `oras cp --from-oci-layout`) and Helm charts (via
 * `task helm/push`) to GHCR with retries and linear backoff.
 *
 * GHCR occasionally returns a transient "not found" error when pushing a
 * manifest, image index, or chart tag immediately after uploading a child
 * layer/manifest, even though the write persists on GHCR. Both `oras cp` and
 * `helm push` are idempotent and skip already-existing descriptors, so
 * retrying recovers cleanly.
 *
 * Run:
 *   node .github/scripts/push-oci.js image <oci-layout-ref> <target-ref>
 *   node .github/scripts/push-oci.js chart <version> <registry>
 *
 * Exits 0 on success, 2 on invalid CLI arguments, or the last attempt's exit
 * code after exhausting retries.
 */

import { spawn } from "node:child_process";
import { realpathSync } from "node:fs";
import { setTimeout as delay } from "node:timers/promises";
import { pathToFileURL } from "node:url";

export const DEFAULT_ATTEMPTS = 5;
export const DEFAULT_DELAY_MS = 5000;

/**
 * Translate CLI arguments into the underlying OCI push command.
 *
 * @param {string[]} argv
 * @returns {{ command: string, args: string[] }}
 */
export function buildPushCommand(argv) {
  const [kind, ...rest] = argv;
  switch (kind) {
    case "image": {
      if (rest.length !== 2 || !rest[0] || !rest[1]) {
        throw new Error("Usage: push-oci.js image <oci-layout-ref> <target-ref>");
      }
      const [sourceRef, targetRef] = rest;
      return {
        command: "oras",
        args: ["cp", "--from-oci-layout", sourceRef, targetRef],
      };
    }
    case "chart": {
      if (rest.length !== 2 || !rest[0] || !rest[1]) {
        throw new Error("Usage: push-oci.js chart <version> <registry>");
      }
      const [version, registry] = rest;
      return {
        command: "task",
        args: ["helm/push", `VERSION=${version}`, `REGISTRY=${registry}`],
      };
    }
    default:
      throw new Error(
        `Unknown push target "${kind ?? ""}" (expected "image" or "chart")`,
      );
  }
}

/**
 * Spawn a command with inherited stdio and resolve to its exit code.
 *
 * @param {string} command
 * @param {string[]} args
 * @returns {Promise<number>}
 */
export function runSpawn(command, args) {
  return new Promise((resolve) => {
    const child = spawn(command, args, { stdio: "inherit" });
    child.on("error", (err) => {
      console.error(`Failed to start "${command}": ${err.message}`);
      resolve(1);
    });
    child.on("close", (code, signal) => {
      if (code !== null) {
        resolve(code);
        return;
      }
      console.error(`Command "${command}" terminated by signal ${signal}`);
      resolve(1);
    });
  });
}

/**
 * Push an OCI artifact with retries and linear backoff (`attempt * delayMs`).
 *
 * @param {{
 *   command: string,
 *   args: string[],
 *   attempts?: number,
 *   delayMs?: number,
 *   run?: (command: string, args: string[]) => Promise<number>,
 *   sleep?: (ms: number) => Promise<void>,
 *   warn?: (message: string) => void,
 * }} opts
 * @returns {Promise<number>} Exit code of the final attempt.
 */
export async function pushWithRetry({
  command,
  args,
  attempts = DEFAULT_ATTEMPTS,
  delayMs = DEFAULT_DELAY_MS,
  run = runSpawn,
  sleep = (ms) => delay(ms),
  warn = (message) => console.log(`::warning::${message}`),
}) {
  let exitCode = 1;
  for (let attempt = 1; attempt <= attempts; attempt++) {
    exitCode = await run(command, args);
    if (exitCode === 0) {
      return 0;
    }
    if (attempt < attempts) {
      const waitMs = attempt * delayMs;
      warn(
        `${command} failed with exit code ${exitCode} (attempt ${attempt}/${attempts}), retrying in ${waitMs / 1000}s...`,
      );
      await sleep(waitMs);
    }
  }
  return exitCode;
}

if (process.argv[1] && import.meta.url === pathToFileURL(realpathSync(process.argv[1])).href) {
  try {
    const cmd = buildPushCommand(process.argv.slice(2));
    process.exitCode = await pushWithRetry(cmd);
  } catch (err) {
    console.error(err instanceof Error ? err.message : String(err));
    process.exitCode = 2;
  }
}
