---
title: "Verify Component Signatures on Deployment"
description: "Configure the OCM controller to verify component version signatures on reconciliation, ensuring only trusted components are deployed."
weight: 70
toc: true
aliases:
  - /docs/how-to/verify-component-version-controller/
  - /docs/how-to/verify-component-versions-in-the-controller/
---

## Goal

Configure the OCM Kubernetes controller to automatically verify component version signatures before reconciling resources.

## You'll end up with

- A Secret holding an OCM configuration that requests signature verification
- A `Component` resource that reconciles only if the signature verifies

**Estimated time:** ~5 minutes

## Prerequisites

- [Controller environment]({{< relref "setup-controller-environment.md" >}}) set up
- A [signed component version]({{< relref "docs/guides/sign/sign-with-plain-rsa.md" >}}) in a local CTF
  archive
- The public key file at `/tmp/keys/public-key.pem`
  (from [Generate Signing Keys]({{< relref "generate-signing-keys.md" >}}))
- Access to an OCI registry
  (e.g., [ghcr.io](https://docs.github.com/en/packages/learn-github-packages/introduction-to-github-packages))

## Steps

{{< steps >}}
{{< step >}}

### Transfer the signed component version to the registry

Push your signed component version from the local CTF archive to a remote OCI registry:

```bash
ocm transfer cv /tmp/helloworld/transport-archive//github.com/acme.org/helloworld:1.0.0 ghcr.io/<your-namespace>
```

Verify the upload:

```bash
ocm get cv ghcr.io/<your-namespace>//github.com/acme.org/helloworld:1.0.0
```

<details>
<summary>Expected output</summary>

```text
 NESTING  COMPONENT                       VERSION  PROVIDER  IDENTITY
 └─       github.com/acme.org/helloworld  1.0.0    acme.org  name=github.com/acme.org/helloworld,version=1.0.0
```
</details>

{{< /step >}}

{{< step >}}

### Prepare the verification configuration

The controller takes verification from the central OCM configuration, the same
`signing.config.ocm.software` and `credentials.config.ocm.software` entries the CLI uses. Two
entries are needed: one naming the signature to verify, and one supplying the public key to
verify it with.

```bash
cat > ocmconfig.yaml <<EOF
type: generic.config.ocm.software/v1
configurations:
- type: signing.config.ocm.software/v1alpha1
  signature: default
  verifier:
    type: RSASigningConfiguration/v1alpha1
- type: credentials.config.ocm.software
  consumers:
  - identity:
      type: RSA/v1alpha1
      algorithm: RSASSA-PSS
      signature: default
    credentials:
    - type: Credentials/v1
      properties:
        publicKeyPEM: |
$(sed 's/^/          /' /tmp/keys/public-key.pem)
EOF
```

The public key is embedded as PEM, indented under `publicKeyPEM`. No base64 encoding is needed.

{{< callout context="note" title="Note" icon="outline/info-circle" >}}
Only an entry that names a `signature` requests verification of that signature. An entry without
one merely supplies the verifier that named entries fall back to, so it does not turn verification
on by itself.

The `verifier` field is optional and defaults to RSASSA-PSS. Set it to select a different
verification handler; the controller ships with `RSASigningConfiguration/v1alpha1`,
`GPGSigningConfiguration/v1alpha1`, and `SigstoreVerificationConfiguration/v1alpha1` handlers
registered.
{{< /callout >}}

Store the configuration in a Secret. The controller reads it from the `.ocmconfig` key:

```bash
kubectl create secret generic signing-verification-secret --from-file=.ocmconfig=ocmconfig.yaml
```

{{< /step >}}

{{< step >}}

### Create the `Repository` resource

Create and apply a `Repository` that points to your OCI registry:

```bash
cat <<EOF > repository.yaml
apiVersion: delivery.ocm.software/v1alpha1
kind: Repository
metadata:
  name: helloworld-repository
spec:
  repositorySpec:
    baseUrl: ghcr.io/<your-namespace>
    type: OCIRegistry
  interval: 10m
EOF
```

```bash
kubectl apply -f repository.yaml
```

{{< /step >}}

{{< step >}}

### Create the `Component` resource with verification

Create and apply a `Component` that references the repository and the configuration Secret:

```bash
cat <<EOF > component.yaml
apiVersion: delivery.ocm.software/v1alpha1
kind: Component
metadata:
  name: helloworld-component
spec:
  component: github.com/acme.org/helloworld
  repositoryRef:
    name: helloworld-repository
  semver: ">=1.0.0"
  interval: 10m
  ocmConfig:
    - apiVersion: v1
      kind: Secret
      name: signing-verification-secret
EOF
```

```bash
kubectl apply -f component.yaml
```

{{< callout context="note" title="Note" icon="outline/info-circle" >}}
The Secret is looked up in the `Component`'s own namespace unless the reference sets a
`namespace` field. The configuration also propagates: a `Resource` or `NamespacedDeployer` that references
this `Component` inherits it and verifies the same signature.
{{< /callout >}}

{{< callout context="caution" title="Ensure component version verification" icon="outline/alert-triangle" >}}
Specifying a different `ocmConfig` in an object referencing the `Component` (e.g. a `Resource`) drops the inherited config including the verifier configuration. As a result, the component version won't be verified again! To keep the verifier configuration and enforce component version verification, reference the parent objects, too.
{{< /callout >}}

{{< /step >}}

{{< step >}}

### Verify the `Component` is ready

Check that the `Component` resource reconciles successfully with verification:

```bash
kubectl get component helloworld-component
```

<details>
<summary>Expected output</summary>

```text
NAME                   COMPONENT                        VERSION   READY   AGE   STATUS
helloworld-component   github.com/acme.org/helloworld   1.0.0     True    98s   Applied version 1.0.0
```
</details>

To confirm the signature was actually verified (and not served from the resolver cache without
re-running verification), check the controller logs for the per-signature `verified signature`
entry:

```bash
kubectl logs -n ocm-k8s-toolkit-system deploy/ocm-k8s-toolkit-controller-manager | grep "verified signature"
```

<details>
<summary>Expected output</summary>

```text
{"level":"info","ts":"2026-04-28T15:58:14Z","msg":"verified signature","signature":"default","verifier":"RSASigningConfiguration/v1alpha1"}
```
</details>

If verification fails, the `Component` will not become ready and an error condition will be set.

<details>
<summary>Check for failure</summary>

```bash
kubectl get component helloworld-component
```

```text
NAME                   COMPONENT                        VERSION   READY   AGE   STATUS
helloworld-component   github.com/acme.org/helloworld             False   7s    signature verification failed for signature default: missing public key, required for plain RSA signatures
```
</details>

{{< /step >}}
{{< /steps >}}

## How verification protects component references

A component reference records the digest of the component version it points to. When a `Resource`
selects its resource through a `referencePath`, the controller computes a fresh digest of each
referenced component version and compares it against the recorded value. The signature on the root
covers the recorded digests, so this extends its protection to every component version on the path.

The `verificationPolicy` of the `Resource` controls this check together with the check of the
resource content:

- `Always` (the default): every reference on the path must record a complete digest (hash algorithm,
  normalisation algorithm and value), and the digest must match. Otherwise the `Resource` fails. This
  applies with and without signature verification.
- `Never`: the controller resolves the path without looking at the reference digests, even if they
  are recorded, and emits a `Warning` event. The referenced component versions are then not
  authenticated, even if the root is signed.

A `Deployer` or `NamespacedDeployer` resolves the path again and applies the policy of its
`Resource`.

When signature verification is configured, the `Component` reports missing and incomplete reference
digests as the "not safely digestible" warning described below, but only for the references of its
own component version. References further down the path are only checked when a `Resource`,
`Deployer` or `NamespacedDeployer` resolves them.

Reference digests are computed and added automatically by `ocm add cv`. The `ocm sign cv`
command checks that the component version is safely digestible and warns if any reference or
resource digests are missing.

## Troubleshooting

When verification fails, the Ready condition of the object that ran it is set to `False` with the
error message:

- Signature errors normally appear on the `Component`, and reference digest errors on the `Resource`
  with reason `GetOCMResourceFailed`. Objects that depend on it then report `ResourceIsNotAvailable`
  with "object is not ready".
- If the object it depends on is still Ready, a `Resource`, `Deployer` or `NamespacedDeployer`
  reports the error itself with reason `GetComponentVersionFailed`. This happens, for example, if a
  component version was re-published after the `Component` or `Resource` became Ready, or if the
  `ocmConfig` of the dependent object adds a verification.

Check the condition with:

```bash
kubectl get component <name> -o jsonpath='{.status.conditions[?(@.type=="Ready")].message}'
kubectl get resource <name> -o jsonpath='{.status.conditions[?(@.type=="Ready")].message}'
kubectl get deployer <name> -o jsonpath='{.status.conditions[?(@.type=="Ready")].message}'
```

### Symptom: "signature verification failed for signature ..."

**Cause:** The verification credential (public key or certificate) does not match the private
key used to sign the component version.

**Fix:** Ensure you are using the correct verification credential that corresponds to the
private key used during signing. Verify the signature name matches by inspecting the component
version:

```bash
ocm get cv ghcr.io/<your-namespace>//github.com/acme.org/helloworld:1.0.0 -o yaml | grep -A 5 "signatures:"
```

### Symptom: "signature ... not found in component"

**Cause:** The component version does not contain a signature with the name given in the
`signing.config.ocm.software` entry.

**Fix:** Check which signatures exist on the component version and ensure the `signature` field
of your signing configuration entry matches:

```bash
ocm get cv ghcr.io/<your-namespace>//github.com/acme.org/helloworld:1.0.0 -o yaml | grep -A 5 "signatures:"
```

### Symptom: "verifying digest ... of component version ... failed: digest mismatch"

**Cause:** A parent component version includes a reference to another component version with a
recorded digest. When the controller resolves that reference, the actual content does not match
the recorded digest. This typically means the referenced component was modified or re-published
after the parent recorded its digest.

**Fix:** Inspect the parent component version's references to identify the digest mismatch:

```bash
ocm get cv ghcr.io/<your-namespace>//github.com/acme.org/parent-component:1.0.0 -o yaml
```

Look at the `componentReferences:` section and their `digest` fields. If the referenced component
version was replaced on purpose, build a new version of the parent as described under the next
symptom.

### Symptom: "component reference ... has no complete digest to verify"

A `Resource` is not Ready with reason `GetOCMResourceFailed` and this message.

**Cause:** With `verificationPolicy: Always` (the default), every component reference on the
reference path must record a hash algorithm, a normalisation algorithm and a value. The message
shows which of them are empty. References without any digest typically come from component versions
that were built with OCM v1 and never signed.

**Fix:** Build a new version of the component that holds the reference with `ocm add cv`, which
computes the digest of every reference that has none in the constructor. If the constructor contains
an incomplete or outdated reference digest, remove it first, because `ocm add cv` fails on it.

The parent of that component must then reference the new version, so continue with a new version of
each component above it on the path, up to the root. Build from the bottom up: `ocm add cv` has to
find the referenced component version in the same constructor, in the target repository or through a
[resolver]({{< relref "docs/guides/pack/add-component-references.md" >}}). Sign the new versions if
the old ones were signed. Publish them to the repository the controller uses, and update `semver` in
the `Component` and any `version` in the `referencePath` if they pin the old versions.

If you rebuild existing versions instead, the order matters even more: a parent that is built before
its child is replaced records the digest of the old child, and later fails with "digest mismatch".

You can instead set `verificationPolicy: Never` on the `Resource`. That switches off the checks of
all reference digests on the path, and the `Resource` no longer checks the content. A `Deployer`
still checks a recorded resource digest when it downloads the content.

### Symptom: "has no digest to verify" or "has an invalid digest"

A `Resource`, `Deployer` or `NamespacedDeployer` is not Ready with reason `GetOCMResourceFailed`
and one of these messages.

**Cause:** With `verificationPolicy: Always` (the default), the resource that a `Resource` selects
must record a digest in the component version: a hash algorithm and a value. The controller
checks the content against that digest and does not compute a missing one from the content it is
about to use.

- `has no digest to verify`: the resource records no digest, or one that keeps it out of the
  signature (`NO-DIGEST`, `EXCLUDE-FROM-SIGNATURE`).
- `has an invalid digest`: the hash algorithm or the value is missing, the value is malformed, or
  the hash algorithm is not SHA-256 or SHA-512.

**Fix:** Rebuild the component version so that the resource records its digest, re-sign it, and
then publish it. `ocm add cv` records the digest for the access types it supports, unless
`--skip-reference-digest-processing` is set. For an access type it does not support, it warns and
adds the resource without a digest. The controller cannot verify such a resource under `Always`
either.

For `has no digest to verify`, you can instead set `verificationPolicy: Never` on the `Resource`
to use the resource without checking its content. An invalid digest has to be corrected in the
component version: `Never` lets the `Resource` become Ready, but a `Deployer` can still fail on
the recorded digest when it downloads the content.

`verificationPolicy` does not affect signature verification: the signatures of the component version
that the `Component` selects are verified under both policies.

### Symptom: "verificationPolicy is Never" event

A `Resource` is Ready, but emits a `Warning` event that the resource and, with a `referencePath`, the
component references on the path to it are not verified. A `Deployer` or `NamespacedDeployer` that
uses a `Resource` with a `referencePath` emits a similar event for the references.

**Cause:** The `Resource` sets `verificationPolicy: Never`, so the controller does not compare them
against the recorded digests.

**Fix:** Remove `verificationPolicy` or set it to `Always`. If you need `Never`, for example for a
resource whose access type the controller cannot verify, make sure that a later step verifies the
content.

### Symptom: "not safely digestible" event

The `Component` becomes Ready, but a Kubernetes event of type `Warning` is emitted containing
"not safely digestible". A `Resource`, `Deployer` or `NamespacedDeployer` that verifies the same
component version emits the same event.

**Cause:** The component version does not satisfy OCM's digest consistency rules:

- Component references must have complete digests (hash algorithm, normalisation algorithm, value)
- Resources with access must have complete digests
- Resources without access must not carry a digest

The configured signatures are still verified, and the `Component` only becomes Ready if they are
valid. The signature does not cover content behind a missing digest, so that content is not
authenticated. A `Resource` that selects a resource without a digest, or whose `referencePath` uses a
reference without a complete digest, fails under `verificationPolicy: Always`.

**Fix:** Rebuild the component version with consistent digests, re-sign it, and then publish it.
The `ocm sign cv` command warns when a component version is not safely digestible.

### Symptom: "failed to get Secret" or "secret does not contain supported keys"

**Cause:** The Secret named in `ocmConfig` does not exist in the `Component`'s namespace, or it
does not carry the configuration under the `.ocmconfig` key.

**Fix:** Check that the Secret exists and holds an `.ocmconfig` entry:

```bash
kubectl get secret signing-verification-secret -n <component-namespace> -o jsonpath='{.data.\.ocmconfig}' | base64 -d
```

### Symptom: "missing public key, required for plain RSA signatures"

**Cause:** No credentials entry matched the consumer identity the verifier asked for, so
verification ran without a key. Consumer identities are matched exactly, and the identity is built
from the signature being verified: its name and its algorithm. An entry for `signature: default`
therefore does not serve a signature named `prod`, and an `RSASSA-PSS` entry does not serve an
`RSASSA-PKCS1-V1_5` signature.

**Fix:** Check the signature's name and algorithm on the component version, then make the consumer
identity match exactly:

```bash
ocm get cv ghcr.io/<your-namespace>//github.com/acme.org/helloworld:1.0.0 -o yaml | grep -A 8 "signatures:"
```

```yaml
- type: credentials.config.ocm.software
  consumers:
  - identity:
      type: RSA/v1alpha1
      algorithm: RSASSA-PSS
      signature: default
```

### Symptom: the `Component` becomes ready without verifying anything

**Cause:** The signing configuration contains no entry naming a signature. An entry without a
`signature` field only supplies the verifier, so nothing is requested.

**Fix:** Add the signature name to the entry:

```yaml
- type: signing.config.ocm.software/v1alpha1
  signature: default
```

## Next Steps

- [Getting Started: Deploy Helm Charts]({{< relref "deploy-helm-chart.md" >}}) -
  Deploy resources from verified component versions

## Related Documentation

- [Concept: Signing and Verification]({{< relref "docs/concepts/signing-and-verification-concept.md" >}}) -
  Understand how OCM signing works
- [Guides: Verify Component Versions (CLI)]({{< relref "docs/guides/sign/_index.md" >}}) -
  Verify signatures using the CLI
- [Guides: Configure Credentials for OCM Controllers]({{< relref "docs/guides/deploy/configure-controller-credentials.md" >}}) -
  Set up registry credentials for the controller
