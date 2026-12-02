#!/usr/bin/env bash
# Runs a registry command, retrying when it fails.
#
# Usage: registry-retry.sh <command> [args...]
#
# ghcr.io is eventually consistent: it accepts a manifest and can still answer a
# GET for that digest with 404 for a short while. `oras cp` reads every manifest
# it just pushed back from the destination to print its successors, `oras tag`
# and `oras resolve` read right after a push too, and oras-go's retry transport
# covers only 429/5xx — so a lagging replica fails the command even though the
# write landed. Retrying is safe: content already in the registry is skipped.
set -euo pipefail

attempts=${REGISTRY_RETRY_ATTEMPTS:-3}
delay=${REGISTRY_RETRY_DELAY:-10}

for ((attempt = 1; attempt <= attempts; attempt++)); do
  if "$@"; then
    exit 0
  fi
  if ((attempt == attempts)); then
    break
  fi
  # stderr: callers capture the wrapped command's stdout (`digest="$(… oras resolve …)"`).
  echo "::warning::'$*' failed (attempt ${attempt}/${attempts}); retrying in $((attempt * delay))s" >&2
  sleep $((attempt * delay))
done

echo "::error::'$*' failed after ${attempts} attempts" >&2
exit 1
