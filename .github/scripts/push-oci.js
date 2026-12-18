// @ts-check

import { spawn } from "node:child_process";
import { setTimeout as delay } from "node:timers/promises";

function spawnInherited(command, args, cwd) {
  return new Promise((resolve) => {
    const child = spawn(command, args, { stdio: "inherit", cwd });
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

async function runWithRetry(
  command,
  args,
  {
    cwd,
    core,
    attempts = 5,
    delayMs = 5000,
    run = spawnInherited,
    sleep = (ms) => delay(ms),
  } = {},
) {
  let exitCode = 1;
  for (let attempt = 1; attempt <= attempts; attempt++) {
    exitCode = await run(command, args, cwd);
    if (exitCode === 0) {
      return;
    }
    if (attempt < attempts) {
      const waitMs = attempt * delayMs;
      const msg = `${command} failed with exit code ${exitCode} (attempt ${attempt}/${attempts}), retrying in ${waitMs / 1000}s...`;
      if (core) {
        core.warning(msg);
      } else {
        console.warn(msg);
      }
      await sleep(waitMs);
    }
  }
  throw new Error(`${command} failed after ${attempts} attempts with exit code ${exitCode}`);
}

/**
 * Push an OCI image from a local OCI layout via `oras cp --from-oci-layout`,
 * retrying on transient GHCR errors with linear backoff.
 *
 * @param {{
 *   source: string,
 *   target: string,
 *   cwd?: string,
 *   core?: { warning: (msg: string) => void },
 *   attempts?: number,
 *   delayMs?: number,
 *   run?: (command: string, args: string[], cwd?: string) => Promise<number>,
 *   sleep?: (ms: number) => Promise<void>,
 * }} opts
 */
export async function pushImage({ source, target, ...deps }) {
  await runWithRetry("oras", ["cp", "--from-oci-layout", source, target], deps);
}

/**
 * Push a packaged Helm chart via `task helm/push`, retrying on transient GHCR
 * errors with linear backoff.
 *
 * @param {{
 *   version: string,
 *   registry: string,
 *   cwd?: string,
 *   core?: { warning: (msg: string) => void },
 *   attempts?: number,
 *   delayMs?: number,
 *   run?: (command: string, args: string[], cwd?: string) => Promise<number>,
 *   sleep?: (ms: number) => Promise<void>,
 * }} opts
 */
export async function pushChart({ version, registry, ...deps }) {
  await runWithRetry("task", ["helm/push", `VERSION=${version}`, `REGISTRY=${registry}`], deps);
}
