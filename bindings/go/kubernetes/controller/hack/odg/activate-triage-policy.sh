#!/bin/bash
# Puts the triage policy in force that the configuration of the Open Delivery Gear service
# in the kind cluster proposes, unless it is in force already.
# Run through `task odg/kind/install` (and so through `task odg/kind/up`).
#
# A service never changes the policy in force by itself: the triage configuration it is
# started with is a proposal, which the first start on an empty database activates and
# every later one only records. In this workflow the values files are what is meant, so a
# change of their triage configuration (CLAMAV=true adds one for malware) is activated
# here, with the command of the service for it: `odg triage-policy activate`, run in the
# service's own container, with its configuration and its database login.
#
# Usage: activate-triage-policy.sh <cluster> <namespace>
set -euo pipefail

cluster="${1:?cluster name}"
namespace="${2:?namespace}"
context="kind-${cluster}"
# The pods of the service, as the chart labels them for the release of the workflow.
selector='app.kubernetes.io/instance=ocm-k8s-toolkit,app.kubernetes.io/component=odg'

kube() { kubectl --context "${context}" --namespace "${namespace}" "$@"; }

# The newest pod of the service: after a rollout the pods of the release before may still
# be ending, and they propose what was proposed before.
pod="$(kube get pods --selector "${selector}" --field-selector status.phase=Running \
  --sort-by .metadata.creationTimestamp --output name | tail -n 1)"
[ -n "${pod}" ] || { echo "ERROR: no running pod of the service (${selector}) in namespace '${namespace}'" >&2; exit 1; }

# The configuration files the service runs with: the --ocm-config arguments of its container.
config=()
while IFS= read -r argument; do
  case "${argument}" in
    --ocm-config=*) config+=("${argument}") ;;
  esac
done < <(kube get "${pod}" --output jsonpath='{range .spec.containers[0].args[*]}{@}{"\n"}{end}')
[ "${#config[@]}" -gt 0 ] || { echo "ERROR: ${pod} runs without --ocm-config" >&2; exit 1; }

# The list has the columns HASH, CREATED, ACTIVATED, ACTIVE, PROPOSED. A proposal that is
# not stored yet is named in a sentence below the table; the service stores what it
# proposes when it starts, so that there is none here.
policies="$(kube exec "${pod}" -- /odg triage-policy list "${config[@]}")"
proposed="$(awk 'NR > 1 && NF == 5 && $5 == "yes" && $4 == "no" { print $1 }' <<< "${policies}")"
if [ -z "${proposed}" ]; then
  echo "The triage policy the configuration proposes is in force."
  exit 0
fi

echo "The configuration proposes triage policy ${proposed}, which is not in force: activating it."
kube exec "${pod}" -- /odg triage-policy activate "${proposed}" "${config[@]}"
