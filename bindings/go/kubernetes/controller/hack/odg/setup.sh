#!/bin/bash
# Creates the kind cluster and the OCI registry of the Open Delivery Gear workflow, unless
# they are there already.
# Run through `task odg/kind/up`, which pins the versions below.
set -euo pipefail

: "${KIND_NODE_IMAGE_VERSION:?KIND_NODE_IMAGE_VERSION must be set}"
: "${REGISTRY_IMAGE_VERSION:?REGISTRY_IMAGE_VERSION must be set}"

cluster_name='ocm-odg'
reg_name='ocm-odg-registry'
# 5000 is avoided on purpose: macOS AirPlay Receiver listens there. 5555 and 5556 belong
# to the performance benchmark.
reg_port='5557'

for cmd in docker kind kubectl helm; do
  if ! command -v "$cmd" &> /dev/null; then
    echo "$cmd could not be found. Please install $cmd."
    exit 1
  fi
done

if kind get clusters | grep -qx "${cluster_name}"; then
  echo "Kind cluster '${cluster_name}' already exists."
else
  kind create cluster --name "${cluster_name}" --image "kindest/node:v${KIND_NODE_IMAGE_VERSION}" \
    --config "$(dirname "$0")/kind-cluster.yaml"
fi

# The registry runs outside Kind, on the network of the cluster: the host publishes the
# demo component to it at localhost:${reg_port}, the pods read it as ${reg_name}:5000.
reg_running="$(docker inspect -f '{{.State.Running}}' "${reg_name}" 2>/dev/null || true)"
# A stopped container from an interrupted run still owns the name. Recreate it so the pinned version applies.
if [ "${reg_running}" = 'false' ]; then
  docker rm "${reg_name}"
fi
if [ "${reg_running}" != 'true' ]; then
  docker run -d --restart=always --name "${reg_name}" \
    -p "127.0.0.1:${reg_port}:5000" \
    "registry:${REGISTRY_IMAGE_VERSION}"
fi

if [ "$(docker inspect -f='{{json .NetworkSettings.Networks.kind}}' "${reg_name}")" = 'null' ]; then
  docker network connect "kind" "${reg_name}"
fi

echo "Cluster '${cluster_name}' and registry '${reg_name}' are ready."
