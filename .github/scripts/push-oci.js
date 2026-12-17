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

/**
 * @param {{ source?: string, target?: string, chartVersion?: string, registry?: string }} opts
 * @param {{
 *   attempts?: number,
 *   delayMs?: number,
 *   run?: (command: string, args: string[]) => Promise<number>,
 *   sleep?: (ms: number) => Promise<void>,
 *   warn?: (message: string) => void,
 * }} [deps]
 * @returns {Promise<number>}
 */
export async function pushOci(
  { source, target, chartVersion, registry },
  {
    attempts = 5,
    delayMs = 5000,
    run = spawnInherited,
    sleep = (ms) => delay(ms),
    warn = (message) => console.log(`::warning::${message}`),
  } = {},
) {
  let command;
  let args;
  if (source && target && !chartVersion && !registry) {
    command = "oras";
    args = ["cp", "--from-oci-layout", source, target];
  } else if (chartVersion && registry && !source && !target) {
    command = "task";
    args = ["helm/push", `VERSION=${chartVersion}`, `REGISTRY=${registry}`];
  } else {
    throw new Error("Pass either --source and --target, or --chart-version and --registry");
  }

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
    process.exitCode = await pushOci({
      source: values.source,
      target: values.target,
      chartVersion: values["chart-version"],
      registry: values.registry,
    });
  } catch (err) {
    console.error(err instanceof Error ? err.message : String(err));
    process.exitCode = 2;
  }
}
