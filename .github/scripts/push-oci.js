// @ts-check

/**
 * Push OCI images (`oras cp --from-oci-layout`) and Helm charts
 * (`task helm/push`) to GHCR with retries and linear backoff to recover from
 * transient GHCR "not found" responses right after uploading child blobs or
 * manifests.
 *
 * Run:
 *   node .github/scripts/push-oci.js --source <oci-layout-ref> --target <target-ref>
 *   node .github/scripts/push-oci.js --chart-version <version> --registry <registry>
 */

import { spawn } from "node:child_process";
import { realpathSync } from "node:fs";
import { setTimeout as delay } from "node:timers/promises";
import { pathToFileURL } from "node:url";
import { parseArgs } from "node:util";

function spawnInherited(command, args) {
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

async function runWithRetry(
  command,
  args,
  {
    attempts = 5,
    delayMs = 5000,
    run = spawnInherited,
    sleep = (ms) => delay(ms),
    warn = (message) => console.log(`::warning::${message}`),
  } = {},
) {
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

/**
 * Push an OCI image from a local OCI layout via `oras cp --from-oci-layout`.
 *
 * @param {string} source
 * @param {string} target
 * @param {{
 *   attempts?: number,
 *   delayMs?: number,
 *   run?: (command: string, args: string[]) => Promise<number>,
 *   sleep?: (ms: number) => Promise<void>,
 *   warn?: (message: string) => void,
 * }} [deps]
 * @returns {Promise<number>}
 */
export function pushImage(source, target, deps) {
  return runWithRetry("oras", ["cp", "--from-oci-layout", source, target], deps);
}

/**
 * Push a packaged Helm chart via `task helm/push`.
 *
 * @param {string} version
 * @param {string} registry
 * @param {{
 *   attempts?: number,
 *   delayMs?: number,
 *   run?: (command: string, args: string[]) => Promise<number>,
 *   sleep?: (ms: number) => Promise<void>,
 *   warn?: (message: string) => void,
 * }} [deps]
 * @returns {Promise<number>}
 */
export function pushChart(version, registry, deps) {
  return runWithRetry("task", ["helm/push", `VERSION=${version}`, `REGISTRY=${registry}`], deps);
}

if (process.argv[1] && import.meta.url === pathToFileURL(realpathSync(process.argv[1])).href) {
  try {
    const { values } = parseArgs({
      options: {
        source: { type: "string" },
        target: { type: "string" },
        "chart-version": { type: "string" },
        registry: { type: "string" },
      },
      strict: true,
      allowPositionals: false,
    });
    if (values.source && values.target && !values["chart-version"] && !values.registry) {
      process.exitCode = await pushImage(values.source, values.target);
    } else if (values["chart-version"] && values.registry && !values.source && !values.target) {
      process.exitCode = await pushChart(values["chart-version"], values.registry);
    } else {
      throw new Error("Pass either --source and --target, or --chart-version and --registry");
    }
  } catch (err) {
    console.error(err instanceof Error ? err.message : String(err));
    process.exitCode = 2;
  }
}
