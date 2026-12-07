---
title: "EU Cyber Resilience Act"
description: "How OCM relates to the EU Cyber Resilience Act (CRA): open-source stewardship, essential requirements, vulnerability handling, and remaining gaps."
weight: 3
toc: true
---

This page describes how the Open Component Model (OCM) project relates to
[Regulation (EU) 2024/2847](https://eur-lex.europa.eu/eli/reg/2024/2847/oj/eng),
the EU Cyber Resilience Act (CRA). It covers the project's role under the CRA,
maps the regulation's essential requirements and vulnerability-handling
obligations to what OCM has today, and lists gaps.

This page is not legal advice. Whether the CRA applies to your product, and
which obligations fall on you as a manufacturer, importer, or distributor,
depends on your specific circumstances. Consult legal counsel for your situation.

## What the CRA Is

The CRA is a horizontal EU regulation that sets cybersecurity requirements for
hardware and software products ("products with digital elements") placed on the
EU market. It entered into force on 10 December 2024. Key dates:

| Milestone | Date |
| --- | --- |
| Entry into force | 10 December 2024 |
| Conformity assessment body notification (Chapter IV) | 11 June 2026 |
| Vulnerability and incident reporting obligations (Article 14) | 11 September 2026 |
| Full application of all obligations | 11 December 2027 |

Source:
[European Commission CRA policy page](https://digital-strategy.ec.europa.eu/en/policies/cyber-resilience-act),
[EUR-Lex legislative summary](https://eur-lex.europa.eu/legal-content/EN/LSU?uri=CELEX%3A32024R2847).

## OCM's Role under the CRA

The CRA distinguishes between **manufacturers** (who place products on the EU
market) and **open-source software stewards** (legal persons that systematically
support the development of free and open-source software intended for commercial
activities). Stewards have lighter obligations focused on cybersecurity policy,
vulnerability handling, and reporting (Article 24, Recital 25). Article 64(10)
exempts them from administrative fines, which is narrower than an exemption from
enforcement: market surveillance authorities can still require corrective
action under Article 52.

OCM is an open standard and its reference implementation. The project is
governed by the
[NeoNephos Foundation](https://neonephos.org/), a project community under the
[Linux Foundation](https://www.linuxfoundation.org/). The Linux Foundation acts
as CRA steward for its hosted projects and is registered on the single
reporting platform of ENISA for regulatory notifications
([NeoNephos Security Guidelines §11](https://github.com/neonephos/guidelines-development/blob/main/security-guidelines/security-guidelines.md#11-eu-cyber-resilience-act-cra-compliance)).
The steward contact is `steward@linuxfoundation.org`.

**If you integrate OCM into a product you place on the EU market, you are
likely the manufacturer under the CRA.** The manufacturer obligations (Annex I,
Article 13, Article 14) are yours. OCM as an open-source project supports your
compliance through the security practices described below, but does not give
compliance guarantees.

For background on how the Linux Foundation approaches CRA stewardship for open
source, see
[LF Guidance: CRA Introduction](https://bestpractices.linuxfoundation.org/regulatory/cra/introduction.html).

## Essential Requirements (Annex I, Part I)

Annex I, Part I lists security properties that manufacturers must ensure in
their products. The table below maps selected requirements to what OCM provides
today and where gaps remain. Requirements are paraphrased; the
[full text is on EUR-Lex](https://eur-lex.europa.eu/legal-content/EN/TXT/HTML/?uri=OJ:L_202402847#anx_I).

| Requirement (paraphrased) | OCM today | Gap |
| --- | --- | --- |
| Products designed, developed, produced with appropriate cybersecurity | Security design documented in [`docs/security/secure-design.md`](https://github.com/open-component-model/open-component-model/blob/main/docs/security/secure-design.md); structured threat model and assurance case in [`docs/security/assurance-case.md`](https://github.com/open-component-model/open-component-model/blob/main/docs/security/assurance-case.md). | These are contributor/auditor documents, not formal CRA technical documentation. |
| Delivered without known exploitable vulnerabilities | CodeQL SAST runs daily on the default branch with `security-extended` queries (`.github/workflows/codeql.yml`). golangci-lint with gosec runs per PR. [deps](https://github.com/open-component-model/deps) updates dependencies daily and reads Dependabot vulnerability alerts to prioritize security updates (`.github/workflows/deps.yml`). `govulncheck` runs in source mode on every Go code change (`.github/workflows/ci.yml`); the version is pinned in `.env`. Every container image is scanned with Trivy (`aquasecurity/trivy-action`, all severities) using an OpenVEX document generated from `govulncheck`, so the scan reports the findings that document does not rule out — the advisories `govulncheck` found reachable, plus any the document does not cover — and suppresses those it marks `not_affected` (`.github/workflows/image-scan.yml`). The RC release summary lists the image scan's findings before the release environment gate. | Both scans report findings as a failed step in a passing job and in the job summary; they do not block pull requests or releases, so a dependency without a fix cannot hold back a security-fix release. Whether a finding is exploitable in a product is the manufacturer's assessment. |
| Secure by default configuration | FIPS 140-3 mode is on by default (`fips140=on`). Controller pod spec meets the Kubernetes restricted Pod Security Standard. All images run as non-root user 65532 with no shell and no package manager; the controller chart drops all capabilities. See [FIPS 140-3]({{< relref "docs/reference/standards-and-regulations/fips.md" >}}) and [DISA STIG]({{< relref "docs/reference/standards-and-regulations/disa-stig.md" >}}). | — |
| Protection against unauthorized access; access control | The controller chart enforces `readOnlyRootFilesystem`, `runAsNonRoot`, `seccompProfile: RuntimeDefault`, and drops all capabilities. Credential resolution is separated from signing configuration ([ADR-0002](https://github.com/open-component-model/open-component-model/blob/main/docs/adr/0002_credentials.md)). | Access control for multi-tenant use is the platform operator's responsibility. |
| Protect confidentiality and integrity of data | Cryptography in OCM runs through the Go Cryptographic Module ([CMVP #5581](https://csrc.nist.gov/projects/cryptographic-module-validation-program/certificate/5581)), except for the GPG operations that run outside the module in the default mode (logged at debug level) and are rejected in strict mode. TLS restricted to FIPS-approved cipher suites in FIPS mode. Component versions can be signed (RSA, Sigstore) and verified. See [FIPS 140-3]({{< relref "docs/reference/standards-and-regulations/fips.md" >}}). | — |
| Minimize attack surface | All images are built `FROM scratch` with only static binaries and a CA bundle. The default CLI image and the controller image add only `cosign`. No image has a shell, package manager, or setuid/setgid binaries. The DISA GPOS SRG scan enforces this at release time and fails on any executable not declared for the image. See [DISA STIG]({{< relref "docs/reference/standards-and-regulations/disa-stig.md" >}}). | — |
| Software bill of materials (SBOM) | The release pipeline generates SPDX JSON SBOMs with [Syft](https://github.com/anchore/syft) for every CLI binary (`.github/workflows/cli.yml`) and for the CLI and controller OCI images per platform (`.github/workflows/pipeline.yml`). They are attested to each artifact, published as release assets, and shipped as resources of the OCM component versions. See [SBOMs and VEX Documents](#sboms-and-vex-documents). | The Helm chart has no SBOM because it contains no software beyond Kubernetes manifests. |

## Vulnerability Handling (Annex I, Part II)

Annex I, Part II requires manufacturers to handle vulnerabilities effectively
for the product's support period. As an open-source steward project, OCM
provides the upstream vulnerability handling that manufacturers can build on.

| Obligation (paraphrased) | OCM today | Gap |
| --- | --- | --- |
| Identify and document vulnerabilities, including in third-party components | [deps](https://github.com/open-component-model/deps) monitors all direct and transitive Go module, GitHub Actions, and npm dependencies for known vulnerabilities (`.github/workflows/deps.yml`). CodeQL (`security-extended`) runs daily. golangci-lint with gosec runs per PR. `govulncheck` runs in source mode on every Go code change (`.github/workflows/ci.yml`), providing reachability-aware Go vulnerability analysis. Every container image is scanned with Trivy using an OpenVEX document from `govulncheck` (`.github/workflows/image-scan.yml`). Both report findings without blocking. GitHub Advanced Security Dependabot alerts and Dependabot security updates are enabled on the repository. | — |
| Receive and process vulnerability reports | Organization-level [security policy](https://github.com/open-component-model/.github/blob/main/SECURITY.md) provides GitHub private vulnerability reporting (preferred) and an email fallback (`open-component-model-tsc@lists.neonephos.org`). The TSC serves as security contact. Initial response within 14 calendar days per the [NeoNephos Security Guidelines §6.1](https://github.com/neonephos/guidelines-development/blob/main/security-guidelines/security-guidelines.md#61-initial-response). | — |
| Apply fixes, provide security updates without delay | Three latest minor releases receive security fixes. Severity-based fix targets from critical (≤ 14 days) to low (best effort). Security fixes are released as patch versions for all supported branches. See the [security policy](https://github.com/open-component-model/.github/blob/main/SECURITY.md). | — |
| Disclose vulnerabilities, CVE identifiers, corrective measures | Coordinated disclosure with 90-day embargo ceiling. Advisories are published via GitHub Security Advisories; for CVSS ≥ 4.0 a CVE identifier is requested and included in the advisory once assigned, so an advisory may carry none yet. Advisories are referenced in release notes of patched versions. | — |
| Ensure security updates are distributed free of charge; inform users | Releases are published on GitHub (source, binaries) and GHCR (container images, Helm chart). All artifacts are free. | No structured notification mechanism beyond release notes and GitHub advisories. |
| Establish a coordinated vulnerability disclosure policy | The security policy describes the full process: private reporting, triage, severity classification (CVSS v3.1+), fix, advisory. Follows [NeoNephos Security Guidelines](https://github.com/neonephos/guidelines-development/blob/main/security-guidelines/security-guidelines.md). | — |

## Reporting under Article 14

From 11 September 2026, manufacturers must report actively exploited
vulnerabilities and severe incidents to the CSIRT of their Member State and to
ENISA without undue delay once they become aware of one. The 24 hours (early
warning) and 72 hours (main notification) are maximum periods counted from that
awareness, not a window to wait out. The
final report is due 14 days after a corrective or mitigating measure is
available for an actively exploited vulnerability, and one month after the
incident notification for a severe incident (Article 14). These reports go
through the
[ENISA CRA Single Reporting Platform](https://www.enisa.europa.eu/tools/cra-single-reporting-platform).

OCM's steward, the Linux Foundation, handles regulatory reporting for
NeoNephos projects. Projects that become aware of an actively exploited
vulnerability or a severe incident (e.g., CI/CD compromise) must notify
`steward@linuxfoundation.org` immediately, and in any case within 24 hours, so
that the steward has time to coordinate. The steward then coordinates the
regulatory notification on behalf of the project
([NeoNephos Security Guidelines §11.2](https://github.com/neonephos/guidelines-development/blob/main/security-guidelines/security-guidelines.md#112-escalation-for-actively-exploited-vulnerabilities-and-severe-incidents)).

**If you are a manufacturer**, the Article 14 reporting obligations are yours.
OCM's upstream vulnerability handling (security policy, advisories, fix
releases) gives you the information you need, but the regulatory reports are
your responsibility.

## Supply Chain Security Measures

These measures are not CRA requirements on stewards, but they support
manufacturers building on OCM.

| Measure | OCM today | Gap |
| --- | --- | --- |
| Build provenance / SLSA attestation | `actions/attest-build-provenance` (SLSA) attests CLI binaries (`.github/workflows/cli.yml`), OCI images and Helm charts (`.github/workflows/pipeline.yml`, `.github/workflows/release.yml`). Attestations are published alongside artifacts. | — |
| Component version signing | Release component versions are signed keyless with Sigstore (Fulcio + Rekor) in the publish-components workflow (`.github/workflows/publish-components.yml`). Git tags are GPG-signed (`.github/workflows/release.yml`). | — |
| SBOM generation | The release pipeline generates SPDX JSON SBOMs with Syft for every CLI binary (`cli.yml`, `assemble` job) and for the default CLI image and the controller image per platform (`pipeline.yml`, `publish_cli` / `publish_controller`); the slim CLI image is attested with OpenVEX but has no SBOM. See [SBOMs and VEX Documents](#sboms-and-vex-documents) for where to get them. | The Helm chart has no SBOM (it contains no software beyond Kubernetes manifests). |
| CSAF / VEX advisories | An [OpenVEX](https://openvex.dev/) document is generated from `govulncheck` reachability analysis in source mode (`.github/workflows/image-scan.yml`). Advisories whose code is not called receive `not_affected` (justification `vulnerable_code_not_present` or `vulnerable_code_not_in_execute_path`); called ones receive `affected`. Each statement names the advisory's aliases (CVE IDs, as image scanners report them), and its product is the OCM Go module with the vulnerable modules as subcomponents, so it applies only to OCM's own binaries (`ocm`, `manager`). For `cosign`, which the images copy from the OCM cosign image, the document carries the statements of the OpenVEX attestation of that exact image digest, verified as signed by the cosign release workflow and scoped to the `cosign` binary the same way. The image scan uses the same document, and it is attached to the Linux CLI binaries (`ocm-linux-amd64`, `ocm-linux-arm64`) and to all images, one per platform manifest plus a merged one for the index. See [SBOMs and VEX Documents](#sboms-and-vex-documents). | OCM does not publish machine-readable CSAF advisories. BSI [TR-03183 Part 3](https://www.bsi.bund.de/EN/Themen/Unternehmen-und-Organisationen/Standards-und-Zertifizierung/Technische-Richtlinien/TR-nach-Thema-sortiert/tr03183/tr-03183.html) describes vulnerability report and notification formats. |
| OpenSSF Scorecard | Runs weekly and on push to `main` via `ossf/scorecard-action` (`.github/workflows/openssf-scorecard.yml`). Results are published to the OpenSSF API and uploaded to GitHub code scanning. | — |
| Cryptographic hardening | FIPS 140-3 mode on by default. See [FIPS 140-3]({{< relref "docs/reference/standards-and-regulations/fips.md" >}}). | — |
| Container and chart hardening | Minimal `scratch` images, DISA GPOS SRG scan, restricted pod security. See [DISA STIG]({{< relref "docs/reference/standards-and-regulations/disa-stig.md" >}}). | — |

### SBOMs and VEX Documents

Every release built with this pipeline publishes the SBOMs and the OpenVEX
documents through three channels; releases from before it carry neither, so
check the asset list of the release you use.
The OpenVEX documents cover the scanned build configurations,
`linux/amd64` and `linux/arm64`: there is one per architecture, and a merged one
for the multi-platform image index. The Darwin and Windows binaries have SBOMs
but no OpenVEX document, because their build paths are not scanned.

| Channel | CLI binaries | CLI image | Controller image | Use when |
| --- | --- | --- | --- | --- |
| GitHub artifact attestation | SBOM per binary, OpenVEX for `ocm-linux-amd64` and `ocm-linux-arm64` | SBOM per platform for the default image only, OpenVEX per platform manifest and index for the default and the slim image | SBOM per platform, OpenVEX per platform manifest and index | You need proof the document was produced by the OCM release workflows, or scan images with `trivy image --vex oci` |
| GitHub release assets | `ocm-<os>-<arch>.spdx.json`, `ocm-linux-amd64.openvex.json`, `ocm-linux-arm64.openvex.json` | `ocm-cli-image-linux-<arch>.spdx.json`, same two OpenVEX assets | `ocm-controller-image-linux-<arch>.spdx.json`, same two OpenVEX assets | You download OCM from GitHub |
| OCM component version resources | `cli-sbom` (per os/architecture), `openvex` (per architecture) in `ocm.software/cli` | `image-sbom` (per architecture), `openvex` (per architecture) in `ocm.software/cli` | `image-sbom` (per architecture), `openvex` (per architecture) in `ocm.software/kubernetes/controller` | You consume OCM as a component, including after `ocm transfer` into another registry or an air-gapped environment |

In the component versions, the SBOMs and the OpenVEX document are local blobs,
so they are covered by the component's Sigstore signature and travel with it.
Each one carries the `ocm.software/artifact-references` label naming the
resources it describes, following the
[artifact-linking convention](https://github.com/open-component-model/ocm-spec/blob/main/doc/01-model/06-conventions.md#artifact-linking-label)
(see [Add SBOMs]({{< relref "docs/guides/pack/add-sboms.md" >}})).
SBOMs have type `sbom` and media type `application/spdx+json`. The OpenVEX
document has type `vex` and media type `application/json`, because OpenVEX
defines no media type of its own.

```shell
# Set VERSION to a release whose asset list shows the SBOM and OpenVEX files.
: "${VERSION:?set VERSION to such a release, for example 0.27.0-rc.1}"
CV="ghcr.io/open-component-model//ocm.software/cli:${VERSION}"

# SBOM of one CLI binary, found through its artifact-references label
ocm download resource "$CV" --identity name=cli,os=linux,architecture=amd64 --sbom --output sboms

# The binary itself and the OpenVEX document for its build configuration. Both
# `openvex` resources carry os and architecture in their identity, so select one.
# Trivy only inspects executable files, so make the binary executable first.
ocm download resource "$CV" --identity name=cli,os=linux,architecture=amd64 --output ocm-linux-amd64
ocm download resource "$CV" --identity name=openvex,os=linux,architecture=amd64 --output ocm.openvex.json
chmod +x ocm-linux-amd64
trivy rootfs --vex ocm.openvex.json ocm-linux-amd64
```

The OpenVEX attestations of the images are stored as OCI referrers next to the
images, so Trivy 0.73 or later finds and applies them when scanning a published
image:

```shell
trivy image --vex oci --show-suppressed "ghcr.io/open-component-model/cli:${VERSION}"
```

`--vex oci` applies whatever OpenVEX referrer the registry serves, without
checking who signed it: anyone with write access to the image repository can
attach a document that suppresses findings. To scan with a document you have
verified, write the verified predicate to a file and pass that file instead:

```shell
gh attestation verify "oci://ghcr.io/open-component-model/cli:${VERSION}" \
  --owner open-component-model \
  --predicate-type https://openvex.dev/ns/v0.2.0 \
  --signer-workflow open-component-model/open-component-model/.github/workflows/pipeline.yml \
  --source-ref "refs/heads/releases/v$(echo "${VERSION}" | cut -d. -f1-2)" \
  --format json --jq '.[0].verificationResult.statement.predicate' > ocm.openvex.json

trivy image --vex ocm.openvex.json --show-suppressed "ghcr.io/open-component-model/cli:${VERSION}"
```

See the
[SLSA]({{< relref "docs/reference/standards-and-regulations/slsa.md#sbom-and-openvex-attestations" >}})
page for the attestation verification options.

A component version cannot change after it is signed, so its OpenVEX document
reflects what `govulncheck` reported at release time. Advisories published
later appear in new patch releases, not in the existing component version.

## Summary of Gaps

| Gap | Impact |
| --- | --- |
| No CSAF advisories | OpenVEX documents ship with every release (attestations, release assets, component resources), but OCM does not publish machine-readable CSAF advisories. Vulnerability information beyond VEX is human-readable (GitHub Advisories). |
| Security design documents are not formal CRA technical documentation | The documents exist and are thorough, but they are not structured as CRA Annex VII technical documentation. This is primarily a manufacturer obligation. |

## Further Reading

- [Regulation (EU) 2024/2847 full text](https://eur-lex.europa.eu/eli/reg/2024/2847/oj/eng) (EUR-Lex)
- [European Commission CRA summary](https://digital-strategy.ec.europa.eu/en/policies/cra-summary)
- [LF Guidance: CRA Introduction](https://bestpractices.linuxfoundation.org/regulatory/cra/introduction.html)
- [NeoNephos Security Guidelines](https://github.com/neonephos/guidelines-development/blob/main/security-guidelines/security-guidelines.md)
- [OCM Security Policy](https://github.com/open-component-model/.github/blob/main/SECURITY.md)
- [BSI TR-03183: Cyber Resilience Requirements for Manufacturers and Products](https://www.bsi.bund.de/EN/Themen/Unternehmen-und-Organisationen/Standards-und-Zertifizierung/Technische-Richtlinien/TR-nach-Thema-sortiert/tr03183/tr-03183.html)
