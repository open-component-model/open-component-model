#!/bin/bash
# Makes the Secret odg-ocmconfig-auth of the authentication variant of the Open Delivery
# Gear kind workflow (hack/odg/values-auth.yaml names it as odg.ocmConfigSecretRef),
# unless it is there already. Run through `task odg/kind/install AUTH=true`.
#
# The Secret has two keys:
#   .ocmconfig        the OCM configuration of the Secret odg-ocmconfig (the database login,
#                     hack/odg/postgres.yaml) plus the session key odg-session
#   kube-root-ca.crt  the CA certificate of the cluster, with which the service verifies the
#                     kube-apiserver when it reads the keys of the service-account issuer
#
# The session key is made here, for this cluster, and exists nowhere else: not in a file
# and not in this repository. A Secret that exists is kept, so that running the task again
# does not end the sessions the key signed.
#
# Usage: YQ=<yq binary> auth-secret.sh <cluster> <namespace>
set -euo pipefail

cluster="${1:?cluster name}"
namespace="${2:?namespace}"
: "${YQ:?YQ must name the yq binary}"

context="kind-${cluster}"
secret='odg-ocmconfig-auth'
keys_address='https://kubernetes.default.svc.cluster.local/openid/v1/jwks'

for cmd in kubectl openssl; do
  if ! command -v "$cmd" &> /dev/null; then
    echo "$cmd could not be found. Please install $cmd." >&2
    exit 1
  fi
done

# The service is told to trust the cluster CA for kubernetes.default.svc.cluster.local and
# for nothing else. A cluster whose issuer names its keys elsewhere (a kind cluster made
# without hack/odg/kind-cluster.yaml names the address of its node) would start fine and
# then refuse every token: say so now.
if ! kubectl --context "${context}" get --raw /.well-known/openid-configuration | grep -qF "\"jwks_uri\":\"${keys_address}\""; then
  echo "ERROR: the service-account issuer of cluster '${cluster}' does not publish its keys at ${keys_address}." >&2
  echo "The cluster was created without hack/odg/kind-cluster.yaml: run task odg/kind/down, then odg/kind/up AUTH=true." >&2
  exit 1
fi

if kubectl --context "${context}" get secret "${secret}" --namespace "${namespace}" > /dev/null 2>&1; then
  echo "Secret '${secret}' already exists."
  exit 0
fi

base="$(kubectl --context "${context}" get secret odg-ocmconfig --namespace "${namespace}" --output go-template='{{index .data ".ocmconfig" | base64decode}}')"
ca="$(kubectl --context "${context}" get configmap kube-root-ca.crt --namespace "${namespace}" --output go-template='{{index .data "ca.crt"}}')"

# PKCS #8, RSA with 3072 bits; the service refuses less than 2048.
SESSION_KEY="$(openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:3072 2> /dev/null)"
export SESSION_KEY
config="$(printf '%s\n' "${base}" | "${YQ}" '
  (.configurations[] | select(.type == "credentials.config.ocm.software*") | .consumers) += [{
    "identity": {"type": "RSA/v1", "algorithm": "RSASSA-PKCS1-V1_5", "signature": "odg-session"},
    "credentials": [{"type": "RSACredentials/v1", "privateKeyPEM": strenv(SESSION_KEY)}]
  }]')"
unset SESSION_KEY

kubectl --context "${context}" create secret generic "${secret}" --namespace "${namespace}" \
  --from-file=.ocmconfig=<(printf '%s\n' "${config}") \
  --from-file=kube-root-ca.crt=<(printf '%s\n' "${ca}")
