package e2e

import (
	"crypto/rsa"
	"crypto/x509"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/digitorus/timestamp"
	"sigs.k8s.io/yaml"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/test"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/test/utils"
)

const (
	tsaComponentName    = "ocm.software/ocm-k8s-toolkit/tsa-expired-cert"
	tsaComponentVersion = "1.0.0"
	tsaSignature        = "default"
)

var _ = Describe("TSA E2E Tests", func() {
	AfterEach(func() {
		if !CurrentSpecReport().Failed() {
			return
		}
		for _, ns := range []string{"tsa-trusted", "tsa-no-roots", "tsa-root-file"} {
			utils.DumpLogs(ns, "component")
		}
		utils.DumpLogs("ocm-k8s-toolkit-system", "component")
	})

	It("verifies an expired RSA/PEM signature only with inline TSA roots of the Component's own namespace", func(ctx SpecContext) {
		now := time.Now()
		dir := GinkgoT().TempDir()

		By("starting a TSA that attests a time when the signing certificate was still valid")
		tsaKey, tsaCert, err := test.NewCertificate("e2e TSA", now.Add(-96*time.Hour), now.Add(time.Hour), true)
		Expect(err).NotTo(HaveOccurred())
		tsaServer := httptest.NewServer(tsaHandler(tsaCert, tsaKey, now.Add(-48*time.Hour).UTC().Truncate(time.Second)))
		DeferCleanup(tsaServer.Close)

		By("signing a component version with an expired certificate and the TSA")
		signerKey, signerCert, err := test.NewCertificate("e2e expired signer", now.Add(-72*time.Hour), now.Add(-24*time.Hour), false)
		Expect(err).NotTo(HaveOccurred())
		publishTimestampedComponent(ctx, dir, signerKey, signerCert, tsaServer.URL)

		By("deploying one Component per namespace with different TSA root configuration")
		signerAnchor := map[string]any{"type": "RSACredentials/v1", "publicKeyPEM": test.CertificatePEM(signerCert)}
		manifests := filepath.Join(dir, "manifests.yaml")
		Expect(os.WriteFile(manifests, []byte(strings.Join([]string{
			tsaNamespaceManifests("tsa-trusted", signerAnchor,
				map[string]any{"type": "TSACredentials/v1alpha1", "rootCertsPEM": test.CertificatePEM(tsaCert)}),
			tsaNamespaceManifests("tsa-no-roots", signerAnchor, nil),
			tsaNamespaceManifests("tsa-root-file", signerAnchor,
				map[string]any{"type": "TSACredentials/v1alpha1", "rootCertsPEMFile": "/etc/ssl/certs/ca-certificates.crt"}),
		}, "---\n")), 0o600)).To(Succeed())
		Expect(utils.DeployResource(ctx, manifests)).To(Succeed())

		By("the Component with inline TSA roots verifies the expired certificate as of the signing time")
		Expect(utils.WaitForResource(ctx, "condition=Ready=true", timeout,
			"component.delivery.ocm.software/tsa-component", "-n", "tsa-trusted")).To(Succeed())

		By("the Component in a namespace without TSA roots rejects the expired certificate")
		expectReadyMessage(ctx, "tsa-no-roots", "certificate has expired")

		By("the Component naming a file on the controller pod is rejected without reading it")
		expectReadyMessage(ctx, "tsa-root-file", "rootCertsPEMFile is not supported by the controller")
	})
})

// tsaHandler answers RFC 3161 requests with tokens attesting genTime.
func tsaHandler(cert *x509.Certificate, key *rsa.PrivateKey, genTime time.Time) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read body", http.StatusBadRequest)
			return
		}
		req, err := timestamp.ParseRequest(body)
		if err != nil {
			http.Error(w, "parse request", http.StatusBadRequest)
			return
		}
		resp, err := test.NewTimestampResponse(cert, key, timestamp.Timestamp{
			HashAlgorithm:     req.HashAlgorithm,
			HashedMessage:     req.HashedMessage,
			Nonce:             req.Nonce,
			Time:              genTime,
			AddTSACertificate: req.Certificates,
		})
		if err != nil {
			http.Error(w, "create response", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/timestamp-reply")
		_, _ = w.Write(resp)
	})
}

// publishTimestampedComponent builds, signs and transfers the component version with the ocm CLI.
func publishTimestampedComponent(ctx SpecContext, dir string, signerKey *rsa.PrivateKey, signerCert *x509.Certificate, tsaURL string) {
	GinkgoHelper()
	ocm := utils.OCMBinary()

	keyPath := filepath.Join(dir, "signer.key")
	certPath := filepath.Join(dir, "signer.pem")
	Expect(os.WriteFile(keyPath, []byte(test.PrivateKeyPEM(signerKey)), 0o600)).To(Succeed())
	Expect(os.WriteFile(certPath, []byte(test.CertificatePEM(signerCert)), 0o600)).To(Succeed())

	signConfig := writeYAML(dir, "sign.ocmconfig", map[string]any{
		"type": "generic.config.ocm.software/v1",
		"configurations": []any{
			map[string]any{
				"type":   "signing.config.ocm.software/v1alpha1",
				"signer": map[string]any{"type": "RSASigningConfiguration/v1alpha1", "signatureEncodingPolicy": "PEM"},
			},
			map[string]any{
				"type": "credentials.config.ocm.software",
				"consumers": []any{map[string]any{
					"identity":    rsaIdentity(),
					"credentials": []any{map[string]any{"type": "RSACredentials/v1", "publicKeyPEMFile": certPath, "privateKeyPEMFile": keyPath}},
				}},
			},
		},
	})
	constructor := writeYAML(dir, "component-constructor.yaml", map[string]any{
		"components": []any{map[string]any{
			"name":     tsaComponentName,
			"version":  tsaComponentVersion,
			"provider": map[string]any{"name": "ocm.software"},
		}},
	})

	ctfDir := filepath.Join(dir, "ctf")
	_, err := utils.Run(exec.CommandContext(ctx, ocm, "add", "cv", "--repository", ctfDir, "--constructor", constructor))
	Expect(err).NotTo(HaveOccurred())

	plainHTTPConfig, err := utils.PlainHTTPConfig(dir)
	Expect(err).NotTo(HaveOccurred())
	_, err = utils.Run(exec.CommandContext(ctx, ocm, "transfer", "cv",
		fmt.Sprintf("ctf::%s//%s", ctfDir, tsaComponentName), imageRegistry, "--config", plainHTTPConfig))
	Expect(err).NotTo(HaveOccurred())

	// Signed in the registry: transferring a version signed with --tsa-url fails on its TSA URL label.
	ref := fmt.Sprintf("%s//%s:%s", imageRegistry, tsaComponentName, tsaComponentVersion)
	_, err = utils.Run(exec.CommandContext(ctx, ocm, "sign", "cv", ref,
		"--signature", tsaSignature, "--tsa-url", tsaURL, "--config", signConfig, "--config", plainHTTPConfig))
	Expect(err).NotTo(HaveOccurred())
}

// tsaNamespaceManifests renders a namespace with the verification config Secret, a Repository and the
// Component. tsaCreds, when set, adds a TSA/v1alpha1 entry with these credentials.
func tsaNamespaceManifests(namespace string, signerAnchor, tsaCreds map[string]any) string {
	GinkgoHelper()

	consumers := []any{map[string]any{"identity": rsaIdentity(), "credentials": []any{signerAnchor}}}
	if tsaCreds != nil {
		consumers = append(consumers, map[string]any{
			"identity":    map[string]any{"type": "TSA/v1alpha1"},
			"credentials": []any{tsaCreds},
		})
	}
	ocmConfig, err := yaml.Marshal(map[string]any{
		"type": "generic.config.ocm.software/v1",
		"configurations": []any{
			map[string]any{
				"type":      "signing.config.ocm.software/v1alpha1",
				"signature": tsaSignature,
				"verifier":  map[string]any{"type": "RSASigningConfiguration/v1alpha1"},
			},
			map[string]any{"type": "credentials.config.ocm.software", "consumers": consumers},
			// Same as hacks/ocm-plain-http.yaml, which lives in the default namespace and cannot be referenced here.
			map[string]any{
				"type":      "http.config.ocm.software/v1alpha1",
				"plainHTTP": true,
				"hosts":     map[string]any{"ghcr.io": map[string]any{"plainHTTP": false}},
			},
		},
	})
	Expect(err).NotTo(HaveOccurred())

	docs := []map[string]any{
		{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": namespace}},
		{
			"apiVersion": "v1", "kind": "Secret",
			"metadata":   map[string]any{"name": "tsa-ocmconfig", "namespace": namespace},
			"stringData": map[string]any{".ocmconfig": string(ocmConfig)},
		},
		{
			"apiVersion": "delivery.ocm.software/v1alpha1", "kind": "Repository",
			"metadata": map[string]any{"name": "tsa-repository", "namespace": namespace},
			"spec": map[string]any{
				"repositorySpec": map[string]any{"type": "OCIRegistry", "baseUrl": imageRegistry},
				"interval":       "10m",
				"ocmConfig":      []any{map[string]any{"apiVersion": "v1", "kind": "Secret", "name": "tsa-ocmconfig"}},
			},
		},
		{
			"apiVersion": "delivery.ocm.software/v1alpha1", "kind": "Component",
			"metadata": map[string]any{"name": "tsa-component", "namespace": namespace},
			"spec": map[string]any{
				"component":     tsaComponentName,
				"semver":        tsaComponentVersion,
				"interval":      "10m",
				"repositoryRef": map[string]any{"name": "tsa-repository"},
				"ocmConfig":     []any{map[string]any{"apiVersion": "v1", "kind": "Secret", "name": "tsa-ocmconfig"}},
			},
		},
	}
	rendered := make([]string, 0, len(docs))
	for _, doc := range docs {
		out, err := yaml.Marshal(doc)
		Expect(err).NotTo(HaveOccurred())
		rendered = append(rendered, string(out))
	}
	return strings.Join(rendered, "---\n")
}

// expectReadyMessage waits until the namespace's Component reports a Ready condition message containing want.
func expectReadyMessage(ctx SpecContext, namespace, want string) {
	GinkgoHelper()

	Eventually(func() (string, error) {
		return utils.GetResourceField(ctx, "component.delivery.ocm.software/tsa-component -n "+namespace,
			`{.status.conditions[?(@.type=="Ready")].message}`)
	}, timeout).Should(ContainSubstring(want))
}

func rsaIdentity() map[string]any {
	return map[string]any{"type": "RSA/v1alpha1", "algorithm": "RSASSA-PSS", "signature": tsaSignature}
}

func writeYAML(dir, name string, content map[string]any) string {
	GinkgoHelper()

	out, err := yaml.Marshal(content)
	Expect(err).NotTo(HaveOccurred())
	path := filepath.Join(dir, name)
	Expect(os.WriteFile(path, out, 0o600)).To(Succeed())
	return path
}
