// Package helm provides Helm chart handling for OCM, including chart repositories,
// constructor input, and resource access.
//
// # Digest of a chart by reference
//
// A transfer with --copy-resources stores a chart as an OCI artifact. So the digest of a
// chart in an HTTP(S) repository is the digest that artifact will have
// (ociArtifactDigest/v1): the digest of the OCI manifest built from the chart, its .prov
// file and a creation date. The date is kept in the resource label
// helm.ocm.software/oci-created
// ([ocm.software/open-component-model/bindings/go/helm/spec/access/v1.LabelOCICreated]),
// so every later conversion builds the same manifest. The label is written with
// signing: true, so a signature covers the date together with the digest. Without the
// label the digest cannot be checked, and download, conversion and transfer fail with an
// error that names the label.
//
// A resource created this way looks like this:
//
//	resources:
//	  - name: mychart
//	    type: helmChart
//	    access:
//	      type: Helm/v1
//	      helmRepository: https://charts.example.com
//	      helmChart: mychart:0.1.0
//	    digest:
//	      hashAlgorithm: SHA-256
//	      normalisationAlgorithm: ociArtifactDigest/v1
//	      value: 3f1a...
//	    labels:
//	      - name: helm.ocm.software/oci-created
//	        value: "2026-11-30T22:15:04Z"
//	        signing: true
//
// A recorded genericBlobDigest/v1 (the hash of the .tgz) is still verified, but a copy to
// OCI cannot keep it. The conversion to OCI fails when the component version is signed or a
// signed component version references it with a digest, so a transfer with --copy-resources
// fails there; otherwise it warns and records the digest of the new OCI artifact.
// A chart from an oci:// repository keeps its manifest digest: a transfer copies the
// manifest unchanged and adds no label.
package helm
