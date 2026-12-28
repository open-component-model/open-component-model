package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/test/utils"
)

var _ = Describe("Versioning E2E Tests", func() {
	Context("when reconciling a component with custom versioning config", func() {
		AfterEach(func() {
			if !CurrentSpecReport().Failed() {
				return
			}

			utils.DumpLogs("default", "component")
		})

		It("reconciles a component with a custom pattern scheme through a propagated versioning ConfigMap", func(ctx SpecContext) {
			const (
				testName      = "e2e-custom-versioning"
				componentName = "ocm.software/ocm-k8s-toolkit/e2e/custom-versioning"
			)

			tmpDir := GinkgoT().TempDir()
			ctfDir := filepath.Join(tmpDir, "ctf")

			versioningCfgPath := filepath.Join(tmpDir, "versioning.ocmconfig")
			Expect(os.WriteFile(versioningCfgPath, []byte(`type: generic.config.ocm.software/v1
configurations:
  - type: versioning.config.ocm.software/v1alpha1
    schemes:
      - name: release
        pattern: '^r(?P<num>\d+)$'
        comparisonGroups: [num]
      - builtin: loose-semver
`), 0o600)).To(Succeed())

			constructorPath := filepath.Join(tmpDir, "component-constructor.yaml")
			Expect(os.WriteFile(constructorPath, []byte(`components:
  - name: `+componentName+`
    version: "r10"
    provider:
      name: ocm.software
  - name: `+componentName+`
    version: "r42"
    provider:
      name: ocm.software
  - name: `+componentName+`
    version: "r100"
    provider:
      name: ocm.software
`), 0o600)).To(Succeed())

			plainHTTPConfig, err := utils.PlainHTTPConfig(tmpDir)
			Expect(err).NotTo(HaveOccurred())

			ocmBin := utils.OCMBinary()

			By("creating custom-versioned component versions in a local CTF")
			cmd := exec.CommandContext(ctx, ocmBin,
				"--config", versioningCfgPath,
				"add", "cv",
				"--repository", ctfDir,
				"--constructor", constructorPath,
			)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("transferring custom-versioned component versions to the e2e registry")
			for _, version := range []string{"r10", "r42", "r100"} {
				cmd = exec.CommandContext(ctx, ocmBin,
					"--config", versioningCfgPath,
					"--config", plainHTTPConfig,
					"transfer", "cv",
					"ctf::"+ctfDir+"//"+componentName+":"+version,
					imageRegistry,
				)
				_, err = utils.Run(cmd)
				Expect(err).NotTo(HaveOccurred())
			}

			manifestsPath := filepath.Join(tmpDir, "manifests.yaml")
			Expect(os.WriteFile(manifestsPath, []byte(`apiVersion: v1
kind: ConfigMap
metadata:
  name: `+testName+`-config
  namespace: default
data:
  .ocmconfig: |
    type: generic.config.ocm.software/v1
    configurations:
      - type: versioning.config.ocm.software/v1alpha1
        schemes:
          - name: release
            pattern: '^r(?P<num>\d+)$'
            comparisonGroups: [num]
          - builtin: loose-semver
---
apiVersion: delivery.ocm.software/v1alpha1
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
    - kind: ConfigMap
      name: `+testName+`-config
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
    constraint: ">=r10 <r90"
    filter: "^r"
  interval: 10m
`), 0o600)).To(Succeed())

			DeferCleanup(func(ctx SpecContext) {
				del := exec.CommandContext(ctx, "kubectl", "delete", "-f", manifestsPath, "--ignore-not-found")
				_, _ = utils.Run(del)
			})

			By("applying the versioning ConfigMap, Repository, and Component")
			Expect(utils.DeployResource(ctx, manifestsPath)).To(Succeed())

			By("waiting for the Component to become Ready")
			componentRes := "component.delivery.ocm.software/" + testName + "-component"
			Expect(utils.WaitForResource(ctx, "condition=Ready=true", timeout, componentRes)).To(Succeed())

			By("verifying the Component resolved to r42")
			Eventually(func() string {
				get := exec.CommandContext(ctx, "kubectl", "get", componentRes, "-n", "default",
					"-o", "jsonpath={.status.component.version}")
				out, err := utils.Run(get)
				if err != nil {
					return ""
				}
				return strings.TrimSpace(string(out))
			}, timeout).Should(Equal("r42"))
		})
	})
})
