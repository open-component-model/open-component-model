package conformance

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Test_Integration_OCMv1ComponentNameMapping checks CTFs that OCM v1 writes with a
// componentNameMapping. OCM v2 only reads the default urlPath layout: the ocm-spec OCI storage
// backend says deprecated mappings such as sha256-digest MUST NOT be written and MAY be read.
// The mapping only decides where a component version is stored, so its signature and digests
// must stay the same on every path that v2 can read.
func Test_Integration_OCMv1ComponentNameMapping(t *testing.T) {
	r := require.New(t)

	v1Config := newCompatibilityConfig(t)
	sourcePath, publicKey := prepareOCMv1SignedCTF(t, v1Config)
	configPath := newRSAVerificationConfig(t, publicKey)
	nameAndVersion := ocmv1ComponentName + ":" + ocmv1Version

	original := readCompatDescriptor(t, configPath, "ctf::"+sourcePath+"//"+nameAndVersion)
	r.Len(original.Signatures, 1)

	t.Run("urlPath", func(t *testing.T) {
		target := transferOCMv1WithNameMapping(t, v1Config, sourcePath+"//"+nameAndVersion, "urlPath")
		requireStableAcrossOCMv2Transfer(t, configPath, "ctf::"+target, original)
	})

	t.Run("sha256-digest", func(t *testing.T) {
		r := require.New(t)

		hashed := transferOCMv1WithNameMapping(t, v1Config, sourcePath+"//"+nameAndVersion, "sha256-digest")
		hash := sha256.Sum256([]byte(ocmv1ComponentName))
		r.Equal([]string{hex.EncodeToString(hash[:])}, ctfRepositories(t, hashed))

		output, err := runLegacyGitOCMv2Failing(t, configPath, "get", "cv", "ctf::"+hashed+"//"+nameAndVersion)
		r.Error(err, "%s", output)
		r.Contains(string(output), "not found")

		// v1 re-transfers the component version into the default layout, which v2 reads.
		recovered := filepath.Join(t.TempDir(), "recovered")
		runCompatibilityTool(t, os.Getenv("OCM_V1_BIN"), "--config", v1Config, "transfer", "cv",
			"--repo", ocmv1CTFSpec(hashed, "sha256-digest"), nameAndVersion, recovered)
		r.Equal([]string{"component-descriptors/" + ocmv1ComponentName}, ctfRepositories(t, recovered))
		requireStableAcrossOCMv2Transfer(t, configPath, "ctf::"+recovered, original)
	})
}

// requireStableAcrossOCMv2Transfer checks that v2 reads and verifies the component version in
// repository with the signature and digests of want, and that both survive a v2 transfer.
func requireStableAcrossOCMv2Transfer(t *testing.T, configPath, repository string, want ocmv1Descriptor) {
	t.Helper()
	r := require.New(t)
	nameAndVersion := "//" + ocmv1ComponentName + ":" + ocmv1Version

	got := readCompatDescriptor(t, configPath, repository+nameAndVersion)
	r.Equal(want.Component, got.Component)
	r.Equal(want.Signatures, got.Signatures)
	runOCMv2Command(t, configPath, "verify", "cv", repository+nameAndVersion)

	target := "ctf::" + filepath.Join(t.TempDir(), "transferred")
	runOCMv2Command(t, configPath, "transfer", "cv", repository+nameAndVersion, target)
	transferred := readCompatDescriptor(t, configPath, target+nameAndVersion)
	r.Equal(want.Component, transferred.Component)
	r.Equal(want.Signatures, transferred.Signatures)
	runOCMv2Command(t, configPath, "verify", "cv", target+nameAndVersion)
}

func transferOCMv1WithNameMapping(t *testing.T, v1Config, reference, mapping string) string {
	t.Helper()
	target := filepath.Join(t.TempDir(), "v1-"+mapping+"-ctf")
	runCompatibilityTool(t, os.Getenv("OCM_V1_BIN"), "--config", v1Config, "transfer", "cv", reference, ocmv1CTFSpec(target, mapping))
	return target
}

func ocmv1CTFSpec(path, mapping string) string {
	return fmt.Sprintf(`{"type":"CommonTransportFormat","filePath":%q,"fileFormat":"directory","accessMode":2,"componentNameMapping":%q}`, path, mapping)
}

// ctfRepositories returns the repository names that the artifact index of a CTF directory lists.
func ctfRepositories(t *testing.T, path string) []string {
	t.Helper()
	r := require.New(t)
	data, err := os.ReadFile(filepath.Join(path, "artifact-index.json"))
	r.NoError(err)
	var index struct {
		Artifacts []struct {
			Repository string `json:"repository"`
		} `json:"artifacts"`
	}
	r.NoError(json.Unmarshal(data, &index))
	repositories := make([]string, 0, len(index.Artifacts))
	for _, artifact := range index.Artifacts {
		repositories = append(repositories, artifact.Repository)
	}
	return repositories
}

func newRSAVerificationConfig(t *testing.T, publicKey string) string {
	t.Helper()
	config := fmt.Sprintf(`type: generic.config.ocm.software/v1
configurations:
- type: credentials.config.ocm.software
  consumers:
  - identity:
      type: RSA/v1alpha1
      algorithm: RSASSA-PKCS1-V1_5
      signature: default
    credentials:
    - type: Credentials/v1
      properties:
        public_key_pem_file: %q
`, publicKey)
	path := filepath.Join(t.TempDir(), "ocmconfig.yaml")
	require.NoError(t, os.WriteFile(path, []byte(config), 0o600))
	return path
}
