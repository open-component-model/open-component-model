#!/bin/bash
# Pushes a SARIF log about a resource of a ScanPolicy to the Open Delivery Gear service in
# the kind cluster, the way a tool of a pipeline does (POST /api/v2/scan-reports/sarif),
# and waits until the report of the ScanPolicy names its results.
# Run through `task odg/kind/demo` (and so through `task odg/kind/up`).
#
# The findings are recorded under the name of a scanner the service is configured with but
# never asks: an entry of its scan configuration without endpoint (`ci-sarif` in
# hack/odg/values.yaml). They belong to the artifact, as every finding does: every tenant
# that uses the image sees them. A log that was pushed before changes nothing.
#
# The service is reached through a port-forward of its own, on a port the system picks,
# which ends with the script. With authentication on (odg/kind/install AUTH=true) the
# request carries a token of the service account odg-admin (hack/odg/auth.yaml), which
# hack/odg/values-auth.yaml binds to the role admin for every tenant: a pushed report
# needs the role scanner or admin for every tenant that uses the artifact.
#
# Usage: YQ=<yq binary> push-sarif.sh <cluster> <namespace of the service> \
#          <namespace of the ScanPolicy> <ScanPolicy> <resource> <scanner> <SARIF file>
set -euo pipefail

cluster="${1:?cluster name}"
namespace="${2:?namespace of the service}"
policy_namespace="${3:?namespace of the ScanPolicy}"
policy_name="${4:?name of the ScanPolicy}"
resource="${5:?name of the resource}"
scanner="${6:?name of the scanner the findings are recorded under}"
log="${7:?SARIF file}"
: "${YQ:?YQ must name the yq binary}"

context="kind-${cluster}"
# The id the controller gives the policy of a ScanPolicy: <clusterID>.<namespace>.<name>,
# with the clusterID of hack/odg/values.yaml.
policy="kind.${policy_namespace}.${policy_name}"

for cmd in kubectl curl; do
  if ! command -v "$cmd" &> /dev/null; then
    echo "$cmd could not be found. Please install $cmd." >&2
    exit 1
  fi
done
[ -r "${log}" ] || { echo "ERROR: cannot read ${log}" >&2; exit 1; }

kube() { kubectl --context "${context}" "$@"; }

# The port-forward and the scratch files end with the script, however it ends.
scratch="$(mktemp -d)"
forward=''
trap '[ -z "${forward}" ] || kill "${forward}" 2> /dev/null || true; rm -rf "${scratch}"' EXIT

# ":80" lets kubectl pick the local port; it says which one in its first line. Not through
# kube(): the process to end is kubectl, not a shell around it.
kubectl --context "${context}" --namespace "${namespace}" port-forward svc/ocm-k8s-toolkit-odg :80 > "${scratch}/forward" 2>&1 &
forward=$!
port=''
for _ in $(seq 100); do
  port="$(sed -n 's/^Forwarding from 127\.0\.0\.1:\([0-9][0-9]*\) .*/\1/p' "${scratch}/forward" | head -n 1)"
  if [ -n "${port}" ]; then
    break
  fi
  if ! kill -0 "${forward}" 2> /dev/null; then
    break
  fi
  sleep 0.2
done
if [ -z "${port}" ]; then
  echo "ERROR: could not forward a port to the service:" >&2
  cat "${scratch}/forward" >&2
  exit 1
fi
api="http://127.0.0.1:${port}/api/v2"

# call <output file> <curl arguments...> prints the status of the answer.
token=''
call() {
  local output="$1"
  shift
  if [ -n "${token}" ]; then
    curl --silent --show-error --output "${output}" --write-out '%{http_code}' \
      --header "Authorization: Bearer ${token}" "$@"
  else
    curl --silent --show-error --output "${output}" --write-out '%{http_code}' "$@"
  fi
}

# Without authentication every request is the administrator. A service that asks who is
# calling is given the token of odg-admin.
status="$(call "${scratch}/resources" "${api}/resources?policy_id=${policy}")"
if [ "${status}" = '401' ]; then
  token="$(kube --namespace "${namespace}" create token odg-admin --audience odg)"
  status="$(call "${scratch}/resources" "${api}/resources?policy_id=${policy}")"
fi
if [ "${status}" != '200' ]; then
  echo "ERROR: listing the resources of scan policy ${policy} answered ${status}:" >&2
  cat "${scratch}/resources" >&2
  exit 1
fi

# The log is about an artifact: the digest the service knows the resource by.
digest="$(RESOURCE="${resource}" "${YQ}" --input-format json --output-format yaml \
  '[.resources[].resource | select(.name == strenv(RESOURCE)) | .digest // ""] | .[0] // ""' "${scratch}/resources")"
if [ -z "${digest}" ]; then
  echo "ERROR: scan policy ${policy} has no resource '${resource}' with a digest yet." >&2
  exit 1
fi

status="$(call "${scratch}/answer" --request POST \
  --header 'Content-Type: application/sarif+json' --data-binary "@${log}" \
  "${api}/scan-reports/sarif?scanner=${scanner}&digest=${digest}")"
if [ "${status}" != '202' ]; then
  echo "ERROR: pushing ${log} as scanner '${scanner}' for ${digest} answered ${status}:" >&2
  cat "${scratch}/answer" >&2
  exit 1
fi
echo "Pushed ${log} as scanner '${scanner}' for resource '${resource}' (${digest})."

# The controller publishes the findings with its next poll after the summary of the
# policy changed (30 seconds). A result names the scanner as its source.
for _ in $(seq 60); do
  published="$(kube --namespace "${policy_namespace}" get reports \
    --selector "reports.delivery.ocm.software/policy=${policy_name}" \
    --output jsonpath="{.items[*].results[?(@.source==\"${scanner}\")].source}")"
  if [ -n "${published}" ]; then
    echo "The reports of ScanPolicy ${policy_namespace}/${policy_name} name the results of '${scanner}'."
    exit 0
  fi
  sleep 3
done
echo "ERROR: the reports of ScanPolicy ${policy_namespace}/${policy_name} do not name a result of '${scanner}' after 3 minutes." >&2
exit 1
