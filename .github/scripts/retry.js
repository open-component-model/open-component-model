// @ts-check

/**
 * Run a command with retries and linear backoff (`attempt * delayMs`).
 *
 * Used by release/publish workflows to recover from transient registry errors
 * (e.g. GHCR returning "not found" immediately after uploading a child layer
 * or manifest) when running idempotent push commands like `oras cp` or
 * `helm push`.
 *
 * Run:
 *   node .github/scripts/retry.js [--attempts 5] [--delay-ms 5000] -- <command> [args...]
 *
 * Exits 0 on success, 2 on invalid CLI arguments, or the last attempt's exit
 * code after exhausting retries.
 */

import { spawn } from "node:child_process";
import { realpathSync } from "node:fs";
import { setTimeout as delay } from "node:timers/promises";
import { pathToFileURL } from "node:url";
import { parseArgs } from "node:util";

export const DEFAULT_ATTEMPTS = 5;
export const DEFAULT_DELAY_MS = 5000;

/**
 * Parse a non-negative or positive integer option value.
 *
 * @param {string} raw
 * @param {string} name
 * @param {number} min
 * @returns {number}
 */
function parseIntOption(raw, name, min) {
  if (!/^\d+$/.test(raw)) {
    throw new Error(`Invalid ${name}: "${raw}" (expected an integer >= ${min})`);
  }
  const value = Number.parseInt(raw, 10);
  if (value < min) {
    throw new Error(`Invalid ${name}: "${raw}" (expected an integer >= ${min})`);
  }
  return value;
}

/**
 * Parse CLI arguments of the form:
 *   [--attempts N] [--delay-ms MS] -- <command> [args...]
 *
 * Everything after `--` is passed verbatim to the wrapped command.
 *
 * @param {string[]} argv
 * @returns {{ attempts: number, delayMs: number, command: string, args: string[] }}
 */
export function parseCliArgs(argv) {
  const separatorIndex = argv.indexOf("--");
  if (separatorIndex === -1) {
    throw new Error("Missing '--' separator before command");
  }

  const ownArgs = argv.slice(0, separatorIndex);
  const cmdArgs = argv.slice(separatorIndex + 1);
  if (cmdArgs.length === 0) {
    throw new Error("Missing command after '--'");
  }

  const { values, positionals } = parseArgs({
    args: ownArgs,
    options: {
      attempts: { type: "string" },
      "delay-ms": { type: "string" },
    },
    allowPositionals: false,
  });
  if (positionals.length > 0) {
    throw new Error(`Unexpected positional arguments before '--': ${positionals.join(" ")}`);
  }

  const attempts =
    values.attempts === undefined
      ? DEFAULT_ATTEMPTS
      : parseIntOption(values.attempts, "--attempts", 1);
  const delayMs =
    values["delay-ms"] === undefined
      ? DEFAULT_DELAY_MS
      : parseIntOption(values["delay-ms"], "--delay-ms", 0);

  return {
    attempts,
    delayMs,
    command: cmdArgs[0],
    args: cmdArgs.slice(1),
  };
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
 * Run a command with retries and linear backoff (`attempt * delayMs`).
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
export async function retryCommand({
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
    const parsed = parseCliArgs(process.argv.slice(2));
    process.exitCode = await retryCommand(parsed);
  } catch (err) {
    console.error(err instanceof Error ? err.message : String(err));
    process.exitCode = 2;
  }
}
