---
title: "From Scanner Output to Signed Verdict"
description: "Sign scan results with in-toto attestations, attach them as OCI referrers to OCM components, and surface the evidence as machine-readable OSCAL compliance input."
date: 2026-12-02T00:00:00+01:00
contributors: []
tags: ["supply-chain", "security", "attestation", "compliance", "oscal"]
draft: false
---

Scanner output lives in DevOps tooling. Policy verdicts live in security reviews. Every consumer downstream decides independently whether to trust the result — unless you sign the verdict and ship it with the component.

This post shows how to take scan findings, run them through automated Rego policies, and write the result into a signed attestation that travels with the OCM component. The team that built the component runs the checks, signs the results, and ships them alongside the software. Any downstream consumer, another team, a deployment pipeline, an auditor, can read and verify the verdict. This evidence also helps a compliance team: by mapping it to [OSCAL](https://pages.nist.gov/OSCAL/) (Open Security Controls Assessment Language) controls (see [*From signed verdict to compliance evidence*](#from-signed-verdict-to-compliance-evidence) below), every pipeline run produces machine-processable audit input and reduces manual work.

---

## Record which checks passed with in-toto SVR

The [in-toto Simple Verification Result (SVR)](https://github.com/in-toto/attestation/blob/main/spec/predicates/svr.md) is a standardised document for exactly this: who ran the checks, which policy was applied, when it ran, and which checks passed. It is a list of named tokens, e.g. `OCM_SCAN_NO_CRITICAL_OPEN` and cryptographically signed, so any consumer can verify it hasn't been tampered with. An absent token means the check did not pass — either it was not run or it failed.

SVR records the verdict — which checks passed. The in-toto ecosystem also defines predicates for the raw scanner output: the [Vulnerability attestation](https://github.com/in-toto/attestation/blob/main/spec/predicates/vulns_02.md) captures CVE findings per scanner run, and the [Test Result](https://github.com/in-toto/attestation/blob/main/spec/predicates/test-result.md) predicate captures individual test outcomes. These sit a layer below SVR and provide the underlying evidence if you need to audit the raw data rather than just the verdict.

If you already use [SLSA](https://slsa.dev/) tooling, the SLSA Verification Summary Attestation (VSA) is a complement: its `verificationResult: PASSED/FAILED` field is more explicit, and SVR property tokens can map into VSA's `verifiedLevels`. The tradeoff is that VSA is primarily designed around SLSA build-level claims rather than arbitrary scan policies.

---

## From scanner output to signed attestation

An OCM component can [carry SBOMs listing every dependency]({{< relref "2026-07-28-shipping-sboms-with-your-components" >}}) and VEX documents stating whether a specific software product is actually affected by a known vulnerability. The pipeline gathers those attestations, runs scanners, applies Rego policies, and attests the verdict back into the component.

> **Note:** The commands and scripts below are illustrative. They omit error handling, exit-code checks, scanner failure modes, and edge cases such as missing reports or partial scans silently producing a passing token. The [example repository](https://github.com/ChrisSchneider/ocm-svr-example) is a proof-of-concept; production use requires additional robustness.

```mermaid
flowchart LR
    OCM_IN["OCM Component\nnginx, kubectl, Helm chart\n+ SBOM & VEX"]
    Gather["Gather\nattestations"]
    Scan["Scan:\ntrivy\nkubescape"]
    Norm["Normalise:\nNormalizedFinding JSON"]
    Policy["Conftest with\nRego policies"]
    Sign["Build SVR predicate\ncosign sign → verdict.dsse.json"]
    OCM_OUT["OCM Component\n+ verdict attestation (intoto)"]

    OCM_IN --> Gather --> Scan --> Norm --> Policy --> Sign --> OCM_OUT
```

### 1. Download the SBOMs and VEX documents from the component

Gathering SBOMs and VEX documents from the component before scanning is covered in a companion post. OCM stores SBOMs and VEX as `intoto` resources; download them as typed resources. The `ocm download attestation` command shown below is a prototype:

```bash
# Download component resources (Helm charts, images, binaries)
ocm download resource localhost:5001//hackathon.ocm.software/example:1.0.0 podinfo-chart

# Prototype: ocm download attestation is not yet implemented, flag names and behaviour may change:
ocm download attestation localhost:5001//hackathon.ocm.software/example:1.0.0 --all-resources --type sbom
ocm download attestation localhost:5001//hackathon.ocm.software/example:1.0.0 --all-resources --type vex
```

### 2. Run Trivy and Kubescape, suppress VEX-triaged findings

Trivy scans each SBOM for CVEs:

```bash
trivy sbom \
  --format sarif \
  --no-progress \
  --output kubectl.sarif.json \
  attestations/kubectl-sbom.cdx.json
```

Kubescape scans Helm charts against its policy framework:

```bash
kubescape scan podinfo-chart/ \
  --format sarif \
  --output podinfo-chart.sarif
```

All scanner output is normalised to a shared `NormalizedFinding` JSON schema before the policy step. The downloaded VEX files are used by the normaliser to annotate findings with their triage status.

### 3. Rego policy gates on `triage == null` and `triage == "affected"`

The normalised findings run through [conftest](https://www.conftest.dev/) against Rego policies. Each finding is a `NormalizedFinding` JSON object with fields like `category` (`vuln`, `config`, `secret`), `severity`, `id`, `resource`, and `triage` — the VEX status applied to this finding: `not_affected`, `fixed`, `affected`, or `null` if no VEX statement exists.

`deny` rules are blocking: any match fails the policy. `warn` rules are advisory and don't block a pass verdict on their own.

A CVE policy that blocks on open critical vulnerabilities — including VEX-confirmed `affected` ones:

```rego
# policies/no-critical-open.rego
package scan.build
import rego.v1

_open(f) if f.triage == null       # no VEX statement at all
_open(f) if f.triage == "affected" # VEX confirms exploitable

deny contains msg if {
    input.category == "vuln"
    input.severity == "CRITICAL"
    _open(input)
    msg := sprintf("no-critical-open: CRITICAL vuln %v in %v (triage: %v)", [input.id, input.resource, input.triage])
}

warn contains msg if {
    input.category == "vuln"
    input.severity == "HIGH"
    _open(input)
    msg := sprintf("no-high-open: HIGH vuln %v in %v (triage: %v)", [input.id, input.resource, input.triage])
}
```

`_open` matches both untriaged findings (`triage == null`) and VEX-confirmed `affected` ones — a finding where VEX explicitly states the component is affected is at least as urgent as one with no triage at all. Findings with `triage == "not_affected"` or `"fixed"` are suppressed and never reach the deny rules.

Running against the sample component (nginx 1.14.2, kubectl, podinfo 6.7.0 Helm chart):

```text
PASS - podinfo-chart
PASS - kubectl

FAIL - nginx-image
  no-critical-open: CRITICAL vuln CVE-2019-1551 in nginx-image (triage: null)
  no-critical-open: CRITICAL vuln CVE-2019-11478 in nginx-image (triage: null)
  ... (341 CRITICAL, 112 with adjusted CVSS ≥ 9.0)
```

The podinfo Helm chart and kubectl pass cleanly. nginx 1.14.2 is an old version included deliberately to show what a failing verdict looks like.

### 4. Build the SVR predicate and attach it as an OCI referrer

The pipeline reads the conftest results and builds the SVR predicate. `properties` lists the check tokens that passed; all checks pass on a clean component:

```json
{
  "verifier": {
    "id": "https://ocm.software/example-policies/v1",
    "policies": [
      {
        "uri": "policies/",
        "digest": {"sha256": "37ed2s..."}
      }
    ]
  },
  "timeCreated": "2026-11-26T10:14:00Z",
  "properties": ["OCM_SCAN_NO_CRITICAL_OPEN", "OCM_SCAN_HELM_NO_PRIVILEGED"]
}
```

The artifact is identified via the `subject` field of the in-toto statement envelope (name + digest), not inside the SVR predicate itself.

The predicate is signed and attached as an OCI referrer directly on the OCM component descriptor image in one step:

```bash
cosign attest \
    --predicate verdict.json \
    --type "https://in-toto.io/attestation/svr/v0.2" \
    --key cosign.key \
    localhost:5001/component-descriptors/hackathon.ocm.software/example:1.0.0
```

If you're integrating with SLSA tooling, attach a VSA alongside the SVR. The VSA's `verifiedLevels` field is designed for exactly this combination: SLSA build levels and custom verification tokens sit side by side in the same array:

```json
{
  "verifier": {
    "id": "https://ocm.software/example-policies/v1"
  },
  "timeVerified": "2026-11-26T10:14:00Z",
  "resourceUri": "localhost:5001/component-descriptors/hackathon.ocm.software/example@sha256:3a2b1c...",
  "policy": {
    "uri": "policies/",
    "digest": {"sha256": "37e...h18"}
  },
  "verificationResult": "PASSED",
  "verifiedLevels": ["SLSA_BUILD_LEVEL_...", "OCM_SCAN_NO_CRITICAL_OPEN", "OCM_SCAN_HELM_NO_PRIVILEGED"]
}
```

```bash
cosign attest \
    --predicate vsa.json \
    --type "https://slsa.dev/verification_summary/v1" \
    --key cosign.key \
    localhost:5001/component-descriptors/hackathon.ocm.software/example:1.0.0
```

---

## Verifying and gating on the verdict

Because the attestation is an OCI referrer on the component descriptor, any tool that speaks OCI referrers can query it. A deployment pipeline or a Kubernetes admission controller can gate on the verdict before allowing a component:

```bash
cosign verify-attestation \
    --key cosign.pub \
    --type "https://in-toto.io/attestation/svr/v0.2" \
    localhost:5001/component-descriptors/hackathon.ocm.software/example:1.0.0 \
  | jq '.payload | @base64d | fromjson | .predicate.properties'
```

The signed attestation closes the loop for deployment gates. The same artifact does double duty for compliance teams: the `properties` tokens that gate a deployment are also machine-readable evidence that specific security controls were checked. The next section shows how to surface that evidence in a format auditors can consume.

---

## From signed verdict to compliance evidence

Deployments into regulated environments raise the question: can you prove it's compliant? When the evidence has to be produced or validated, it usually comes down to prose, screenshots, manual walkthroughs and scripts assembled for one audit.

OSCAL (Open Security Controls Assessment Language), published by NIST, makes regulations machine-readable: it describes controls, how they are implemented, and what an assessment found in a format machines can read. Compliance frameworks including NIST 800-53, BSI IT-Grundschutz, and ISO 27001 have published or are publishing their catalogs in OSCAL. Projects like [OpenKRITIS](https://www.openkritis.de/oscal/) and initiatives around [BSI Stand der Technik](https://www.bsi.bund.de/) are using OSCAL to make sector-specific requirements testable. NIST's own [reference implementation](https://github.com/usnistgov/OSCAL) and tooling such as [compliance-trestle](https://github.com/oscal-compass/compliance-trestle) are actively maintained.

OSCAL has three layers:

| Layer | Models | Answers | Typically owned by |
| --- | --- | --- | --- |
| Control | Catalog, Profile, Mapping | What is required? | Authority (NIST, BSI, …) |
| Implementation | Component Definition, SSP | How is it met? | Vendor, integrator |
| Assessment | Assessment Plan, Assessment Results, POA&M | Did it work? What's still open? | Whoever runs the checks |

The two checks from the scan pipeline map directly to OSCAL controls. Each control has a `statement` (the requirement) and an `assessment-objective` (what to verify):

```yaml
catalog:
  ...
  controls:
    - id: scan-1
      title: No open critical vulnerabilities
      parts:
        - id: scan-1_stmt
          name: statement
          prose: No CRITICAL CVEs may remain untriaged in any image or binary.
        - id: scan-1_obj
          name: assessment-objective
          prose: Determine whether all images and binaries are free of unaddressed CRITICAL CVEs.
    - id: scan-2
      title: Helm charts must not define privileged containers
      parts:
        - id: scan-2_stmt
          name: statement
          prose: No container spec may set securityContext.privileged: true.
        - id: scan-2_obj
          name: assessment-objective
          prose: Determine whether all Helm chart workloads operate without elevated privileges.
```

The catalog defines what must hold. The assessment layer records whether it did. In OSCAL, that happens in two steps: an assessment plan authored by the assessor (which controls to check, which method), followed by assessment results that capture what was actually observed.

The signed SVR attestation from the scan pipeline is the observation evidence. Its `properties` list is a machine-readable record of which checks passed: signed, attached to the component, and verifiable by anyone with the public key. An absent token means the check did not pass — either it failed or the verifier did not run it.

What stays with the human is the judgment: an assessor authors the rule — `if this token is present, this objective is satisfied` — in the assessment plan. The pipeline then applies it on every run and non-compliance surfaces automatically.

The following shows what a machine-generated assessment results document looks like for the sample component. The structure follows three levels: an **observation** records the raw evidence (the cosign-verified SVR attestation), a **finding** records the assessor's conclusion about a specific control objective (satisfied or not), and `related-observations` links the finding back to its evidence.

```yaml
assessment-results:
  ...
  results:
    - title: Scan pipeline run 2026-11-26
      start: "2026-11-26T10:14:00Z"
      end:   "2026-11-26T10:14:42Z"

      observations:
        - uuid: c3d4e5f6-...
          title: SVR attestation verified
          description: Properties present — OCM_SCAN_HELM_NO_PRIVILEGED. Absent — OCM_SCAN_NO_CRITICAL_OPEN.
          methods: [TEST]
          relevant-evidence:
            - href: "oci://localhost:5001/component-descriptors/hackathon.ocm.software/example@sha256:3a2b1c..."
              description: Cosign-verified SVR attestation (https://in-toto.io/attestation/svr/v0.2)
          collected: "2026-11-26T10:14:42Z"

      findings:
        - title: "scan-2: Helm no-privileged-containers — SATISFIED"
          target:
            type: objective-id
            target-id: scan-2_obj
            status: { state: satisfied, reason: pass }
          related-observations:
            - observation-uuid: c3d4e5f6-...   # → observation above

        - title: "scan-1: No open critical CVEs — NOT SATISFIED"
          target:
            type: objective-id
            target-id: scan-1_obj
            status: { state: not-satisfied, reason: fail }
          related-observations:
            - observation-uuid: c3d4e5f6-...   # → observation above
```

The observation is evidence; the finding is judgment. A compliance auditor querying this document can verify: which objectives were assessed, what evidence was collected, and whether each objective was satisfied — all traceable back to a cosign-signed attestation on the component.

The sample component, Rego policies, pipeline scripts, and generated OSCAL documents from this post are available at [github.com/ChrisSchneider/ocm-svr-example](https://github.com/ChrisSchneider/ocm-svr-example).
