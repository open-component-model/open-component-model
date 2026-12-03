#!/bin/bash
# Installs what serves the OpenReports API (openreports.io/v1alpha1) in the kind cluster of
# the Open Delivery Gear workflow: the OpenReports custom resource definitions and
# reports-server, an aggregated API server that stores reports in a database of its own.
# Run through `task odg/kind/up` (or `task odg/kind/reports-server`), which pins the version.
#
# The chart of this repository ships neither: both are cluster-wide, and a cluster may have
# them for another producer of reports already. The controller manager publishes into
# whatever serves the API. Here it is reports-server, so that no report is stored in etcd:
# the kube-apiserver hands every request for the group openreports.io to it (the APIService
# v1alpha1.openreports.io, which reports-server registers itself), and the custom resource
# definitions are only what tools look for that ask whether the API is installed.
#
# Usage: reports-server.sh <cluster>
set -euo pipefail

: "${REPORTS_SERVER_VERSION:?REPORTS_SERVER_VERSION must be set}"
cluster="${1:?cluster name}"
context="kind-${cluster}"
namespace='reports-server'
here="$(dirname "$0")"

# The chart has the version of the release without its "v". It is installed from its
# archive, not by its name in the chart repository: that would depend on the Helm
# repositories of whoever runs this, whose indexes Helm then wants to have cached.
version="${REPORTS_SERVER_VERSION#v}"
helm upgrade --install reports-server \
  "https://kyverno.github.io/reports-server/reports-server-${version}.tgz" \
  --kube-context "${context}" \
  --namespace "${namespace}" --create-namespace \
  --values "${here}/reports-server-values.yaml"

# No --wait above: Helm would wait in silence. The rollouts name what is not ready yet;
# the images are pulled on the first run.
kubectl --context "${context}" --namespace "${namespace}" rollout status statefulset --timeout 10m
kubectl --context "${context}" --namespace "${namespace}" rollout status deployment --timeout 10m
# reports-server registers the APIService once it runs; the kube-apiserver then has to
# reach it.
for _ in $(seq 60); do
  if kubectl --context "${context}" get apiservice v1alpha1.openreports.io > /dev/null 2>&1; then
    break
  fi
  sleep 2
done
kubectl --context "${context}" wait --for=condition=Available apiservice/v1alpha1.openreports.io --timeout 5m

echo "reports-server ${REPORTS_SERVER_VERSION} serves openreports.io/v1alpha1 in cluster '${cluster}'."
