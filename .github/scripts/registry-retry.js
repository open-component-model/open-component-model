// @ts-check

/**
 * Runs a registry command, retrying when it fails.
 *
 * Usage: node registry-retry.js <command> [args...]
 *
 * ghcr.io is eventually consistent: it accepts a manifest and can still answer
 * a GET for that digest with 404 for a short while. `oras cp` reads every
 * manifest it just pushed back from the destination to print its successors,
 * `oras tag` and `oras resolve` read right after a push too, and oras-go's
 * retry transport covers only 429/5xx — so a lagging replica fails the command
 * even though the write landed. Retrying is safe: content already in the
 * registry is skipped.
 */

import { spawnSync } from "node:child_process";
import process from "node:process";

/**
 * Retry a command until it succeeds or the attempts are exhausted.
 *
 * Diagnostics go to `log` (stderr for the CLI): callers capture the wrapped
 * command's stdout, as in `digest="$(... oras resolve ...)"`.
 *
 * @param {object} options
 * @param {string[]} options.command - Command and its arguments.
 * @param {() => number} options.run - Runs the command, returns its exit code.
 * @param {(seconds: number) => void} options.sleep - Waits between attempts.
 * @param {(message: string) => void} options.log - Receives the diagnostics.
 * @param {number} [options.attempts] - Maximum number of attempts.
 * @param {number} [options.delay] - Base backoff in seconds, scaled per attempt.
 * @returns {number} The exit code of the last attempt.
 */
export function retry({ command, run, sleep, log, attempts = 3, delay = 10 }) {
  const printable = command.join(" ");
  for (let attempt = 1; ; attempt++) {
    const code = run();
    if (code === 0) {
      return 0;
    }
    if (attempt >= attempts) {
      log(`::error::'${printable}' failed after ${attempts} attempts`);
      return code;
    }
    const backoff = attempt * delay;
    log(
      `::warning::'${printable}' failed (attempt ${attempt}/${attempts}); retrying in ${backoff}s`,
    );
    sleep(backoff);
  }
}

/**
 * Parse a positive integer environment override, falling back when unset or
 * unusable — a typo must not silently disable the retries.
 *
 * @param {string|undefined} value
 * @param {number} fallback
 * @returns {number}
 */
export function positiveInt(value, fallback) {
  if (value === undefined || value === "") {
    return fallback;
  }
  const parsed = Number(value);
  return Number.isInteger(parsed) && parsed > 0 ? parsed : fallback;
}

/* c8 ignore start */
if (import.meta.filename === process.argv[1]) {
  const command = process.argv.slice(2);
  if (command.length === 0) {
    console.error("usage: registry-retry.js <command> [args...]");
    process.exit(2);
  }
  const code = retry({
    command,
    attempts: positiveInt(process.env.REGISTRY_RETRY_ATTEMPTS, 3),
    delay: positiveInt(process.env.REGISTRY_RETRY_DELAY, 10),
    // stdio inherit: the wrapped command writes straight to the job's stdout,
    // so command substitution around this wrapper still captures only it.
    run: () => {
      const result = spawnSync(command[0], command.slice(1), {
        stdio: "inherit",
      });
      if (result.error) {
        // A missing or unexecutable binary never recovers; retrying it only
        // delays the failure.
        console.error(`::error::${command[0]}: ${result.error.message}`);
        process.exit(127);
      }
      return result.status ?? 1;
    },
    sleep: (seconds) => {
      // Blocking sleep: the retry loop is sequential by nature.
      Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, seconds * 1000);
    },
    log: (message) => console.error(message),
  });
  process.exit(code);
}
/* c8 ignore stop */
