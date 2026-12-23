package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/oras-project/oras-go/v3/registry/remote/auth"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/test/utils"
	"ocm.software/open-component-model/bindings/go/oci"
	ocirepository "ocm.software/open-component-model/bindings/go/oci/repository"
	urlresolver "ocm.software/open-component-model/bindings/go/oci/resolver/url"
	ocirepospecv1 "ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/oci"
)

var _ = Describe("Alias E2E Tests", func() {
	Context("when reconciling a component via a mutable OCI alias", func() {
		AfterEach(func() {
			if !CurrentSpecReport().Failed() {
				return
			}

			utils.DumpLogs("default", "component")
		})

		It("resolves an alias, follows promotion, and enforces downgrade policy on rollback", func(ctx SpecContext) {
			const (
				testName      = "e2e-alias"
				componentName = "ocm.software/ocm-k8s-toolkit/e2e/alias"
				alias         = "prod"
			)

			tmpDir := GinkgoT().TempDir()
			ctfDir := filepath.Join(tmpDir, "ctf")

			constructorPath := filepath.Join(tmpDir, "component-constructor.yaml")
			Expect(os.WriteFile(constructorPath, []byte(`components:
  - name: `+componentName+`
    version: "1.0.0"
    provider:
      name: ocm.software
  - name: `+componentName+`
    version: "2.0.0"
    provider:
      name: ocm.software
`), 0o600)).To(Succeed())

			plainHTTPConfig, err := utils.PlainHTTPConfig(tmpDir)
			Expect(err).NotTo(HaveOccurred())

			ocmBin := utils.OCMBinary()

			By("creating component versions in a local CTF")
			cmd := exec.CommandContext(ctx, ocmBin,
				"add", "cv",
				"--repository", ctfDir,
				"--constructor", constructorPath,
			)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("transferring component versions to the e2e OCI registry")
			for _, version := range []string{"1.0.0", "2.0.0"} {
				cmd = exec.CommandContext(ctx, ocmBin,
					"--config", plainHTTPConfig,
					"transfer", "cv",
					"ctf::"+ctfDir+"//"+componentName+":"+version,
					imageRegistry,
				)
				_, err = utils.Run(cmd)
				Expect(err).NotTo(HaveOccurred())
			}

			ociResolver, err := ocirepository.NewResolver(ctx, &auth.Client{}, &ocirepospecv1.Repository{
				BaseUrl: imageRegistry,
			}, urlresolver.WithPlainHTTP(strings.HasPrefix(imageRegistry, "http://")))
			Expect(err).NotTo(HaveOccurred())
			ociRepo, err := oci.NewRepository(oci.WithResolver(ociResolver))
			Expect(err).NotTo(HaveOccurred())

			By("tagging 1.0.0 with alias prod")
			Expect(ociRepo.AddComponentVersionAlias(ctx, componentName, "1.0.0", alias)).To(Succeed())

			manifestsPath := filepath.Join(tmpDir, "manifests.yaml")
			Expect(os.WriteFile(manifestsPath, []byte(`apiVersion: delivery.ocm.software/v1alpha1
kind: Repository
metadata:
  name: `+testName+`-repo
  namespace: default
spec:
  repositorySpec:
    baseUrl: http://image-registry:5000
    type: OCIRegistry
  interval: 10m
  ocmConfig:
    - kind: ConfigMap
      name: ocm-plain-http
      policy: Propagate
---
apiVersion: delivery.ocm.software/v1alpha1
kind: Component
metadata:
  name: `+testName+`-component
  namespace: default
spec:
  repositoryRef:
    name: `+testName+`-repo
  component: `+componentName+`
  version:
    alias: `+alias+`
  interval: 5s
`), 0o600)).To(Succeed())

			DeferCleanup(func(ctx SpecContext) {
				del := exec.CommandContext(ctx, "kubectl", "delete", "-f", manifestsPath, "--ignore-not-found")
				_, _ = utils.Run(del)
			})

			By("applying the Repository and Component")
			Expect(utils.DeployResource(ctx, manifestsPath)).To(Succeed())

			componentRes := "component.delivery.ocm.software/" + testName + "-component"
			jsonPath := func(expr string) func() string {
				return func() string {
					get := exec.CommandContext(ctx, "kubectl", "get", componentRes, "-n", "default", "-o", "jsonpath="+expr)
					out, err := utils.Run(get)
					if err != nil {
						return ""
					}
					return strings.TrimSpace(string(out))
				}
			}

			By("verifying initial resolution of alias prod to 1.0.0")
			Expect(utils.WaitForResource(ctx, "condition=Ready=true", timeout, componentRes)).To(Succeed())
			Eventually(jsonPath("{.status.component.version}"), timeout).Should(Equal("1.0.0"))
			Eventually(jsonPath("{.status.component.alias}"), timeout).Should(Equal(alias))

			By("promoting alias prod to 2.0.0 and verifying the controller picks it up")
			Expect(ociRepo.AddComponentVersionAlias(ctx, componentName, "2.0.0", alias)).To(Succeed())
			Eventually(jsonPath("{.status.component.version}"), timeout).Should(Equal("2.0.0"))
			Eventually(jsonPath("{.status.component.alias}"), timeout).Should(Equal(alias))

			By("rolling alias prod back to 1.0.0 and verifying default Deny blocks it")
			Expect(ociRepo.AddComponentVersionAlias(ctx, componentName, "1.0.0", alias)).To(Succeed())
			Expect(utils.WaitForResource(ctx, "condition=Ready=false", timeout, componentRes)).To(Succeed())
			Eventually(jsonPath(`{.status.conditions[?(@.type=="Ready")].reason}`), timeout).Should(Equal("CheckVersionFailed"))
			Expect(jsonPath("{.status.component.version}")()).To(Equal("2.0.0"))

			By("setting downgradePolicy=Allow and verifying rollback to 1.0.0 succeeds")
			patch := exec.CommandContext(ctx, "kubectl", "patch", componentRes, "-n", "default",
				"--type=merge", "-p", `{"spec":{"downgradePolicy":"Allow"}}`)
			_, err = utils.Run(patch)
			Expect(err).NotTo(HaveOccurred())

			Expect(utils.WaitForResource(ctx, "condition=Ready=true", timeout, componentRes)).To(Succeed())
			Eventually(jsonPath("{.status.component.version}"), timeout).Should(Equal("1.0.0"))
			Eventually(jsonPath("{.status.component.alias}"), timeout).Should(Equal(alias))
		})
	})
})
