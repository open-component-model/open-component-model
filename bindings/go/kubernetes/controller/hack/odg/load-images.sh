#!/bin/bash
# Loads locally built images into the kind cluster of the Open Delivery Gear workflow and
# restarts what runs an image that changed.
# Run through `task odg/kind/up`.
#
# The images carry a fixed tag (latest), so a Deployment does not notice a rebuilt image:
# its pods would keep running the old one. An image whose content differs from what the
# node already has under the same name is therefore followed by a restart of the
# Deployments that use it. A first load restarts nothing: nothing runs yet. An image the
# node has with the same content is not loaded again, so a run without a change loads
# and restarts nothing.
#
# Usage: load-images.sh <cluster> <namespace> <image>...
set -euo pipefail

cluster="${1:?cluster name}"
namespace="${2:?namespace}"
shift 2
[ "$#" -gt 0 ] || { echo "no image given" >&2; exit 1; }

node="${cluster}-control-plane"
context="kind-${cluster}"

# The layers of an image say whether its content is the same. Image ids do not: the
# daemon and the node name one image differently, depending on the image store.
local_layers() {
  docker image inspect --format '{{range .RootFS.Layers}}{{.}} {{end}}' "$1"
}
node_layers() {
  docker exec "${node}" crictl inspecti --output go-template \
    --template '{{range .info.imageSpec.rootfs.diff_ids}}{{.}} {{end}}' "$1" 2>/dev/null || true
}

# load: the images the node does not have with this content. changed: those of them it
# has with another content, which something may be running.
load=()
changed=()
for image in "$@"; do
  have="$(node_layers "${image}")"
  if [ "${have}" = "$(local_layers "${image}")" ]; then
    continue
  fi
  load+=("${image}")
  if [ -n "${have}" ]; then
    changed+=("${image}")
  fi
done

if [ "${#load[@]}" -eq 0 ]; then
  echo "The node has all $# images with their current content: nothing to load."
  exit 0
fi
kind load docker-image "${load[@]}" --name "${cluster}"

[ "${#changed[@]}" -gt 0 ] || exit 0

# name and images of every Deployment of the namespace, one per line
deployments="$(kubectl --context "${context}" get deployments --namespace "${namespace}" --ignore-not-found \
  --output jsonpath='{range .items[*]}{.metadata.name}{" "}{.spec.template.spec.containers[*].image}{"\n"}{end}')"
while read -r name images; do
  [ -n "${name}" ] || continue
  for image in "${changed[@]}"; do
    case " ${images} " in
      *" ${image} "*)
        echo "image ${image} changed: restarting deployment/${name}"
        kubectl --context "${context}" rollout restart "deployment/${name}" --namespace "${namespace}"
        break
        ;;
    esac
  done
done <<< "${deployments}"
