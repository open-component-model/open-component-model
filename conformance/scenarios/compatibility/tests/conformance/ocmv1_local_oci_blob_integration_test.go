package conformance

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	ocmv1LocalOciBlobComponentName = "ocm.software/ocmv1-compat-local-oci-blob"
	ocmv1LocalOciBlobResourceName  = "text"
	ocmv1LocalOciBlobPayload       = "OCM v1 localOciBlob fixture\n"
)

// Test_Integration_OCMv1LocalOciBlobResource covers the localOciBlob access type older OCM v1
// repositories carry: v1 reads it, and v2 must read, download and transfer it by value.
//
// The pinned v1 CLI no longer writes localOciBlob, so the fixture is a CTF that v1 builds and
// the test rewrites in place, exactly as the storage of an older v1 release looks. v1 reads
// the result back at the end, which keeps the rewritten fixture honest.
func Test_Integration_OCMv1LocalOciBlobResource(t *testing.T) {
	r := require.New(t)

	configPath := newCompatibilityConfig(t)
	sourcePath := prepareOCMv1LocalOciBlobCTF(t, configPath)
	sourceReference := "ctf::" + sourcePath + "//" + ocmv1LocalOciBlobComponentName + ":" + ocmv1Version

	// v2 reads the legacy access as stored.
	sourceDescriptor := readCompatDescriptor(t, configPath, sourceReference)
	r.Len(sourceDescriptor.Component.Resources, 1)
	resource := sourceDescriptor.Component.Resources[0]
	r.Equal(ocmv1LocalOciBlobResourceName, resource.Name)
	r.Equal("localOciBlob", resource.Access["type"])
	r.NotEmpty(resource.Access["digest"])

	// v2 downloads the blob the legacy access points at.
	r.Equal(ocmv1LocalOciBlobPayload, downloadCompatResource(t, configPath, sourceReference))

	// v2 transfers the component version, which must copy the blob into the target.
	targetPath := filepath.Join(t.TempDir(), "target")
	targetReference := "ctf::" + targetPath
	runOCMv2Command(t, configPath, "transfer", "cv", sourceReference, targetReference)

	transferredReference := targetReference + "//" + ocmv1LocalOciBlobComponentName + ":" + ocmv1Version
	transferredDescriptor := readCompatDescriptor(t, configPath, transferredReference)
	r.Len(transferredDescriptor.Component.Resources, 1)
	// The target records the canonical access: localOciBlob declares digest, not
	// localReference, so writing that type here would leave an access no reader resolves.
	transferredAccess := transferredDescriptor.Component.Resources[0].Access
	r.Equal("LocalBlob/v1", transferredAccess["type"])
	r.NotEmpty(transferredAccess["localReference"])
	// Downloading from the target proves the blob was copied and not just referenced.
	r.Equal(ocmv1LocalOciBlobPayload, downloadCompatResource(t, configPath, transferredReference))
}

func downloadCompatResource(t *testing.T, configPath, reference string) string {
	t.Helper()
	r := require.New(t)

	path := filepath.Join(t.TempDir(), "download")
	runOCMv2Command(t, configPath, "download", "resource", reference,
		"--identity", "name="+ocmv1LocalOciBlobResourceName, "--output", path, "--extraction-policy", "disable")
	data, err := os.ReadFile(path)
	r.NoError(err)

	return string(data)
}

// prepareOCMv1LocalOciBlobCTF has v1 build a CTF with one local resource and rewrites the
// stored access to the localOciBlob shape, which carries the local reference in digest.
func prepareOCMv1LocalOciBlobCTF(t *testing.T, v1Config string) string {
	t.Helper()
	r := require.New(t)

	workingDirectory := t.TempDir()
	payloadPath := filepath.Join(workingDirectory, "payload.txt")
	r.NoError(os.WriteFile(payloadPath, []byte(ocmv1LocalOciBlobPayload), 0o600))

	constructor := fmt.Sprintf(`name: %s
version: %s
provider:
  name: ocm.software
resources:
  - name: %s
    version: %s
    type: plainText
    input:
      type: file
      path: %q
      mediaType: text/plain
`, ocmv1LocalOciBlobComponentName, ocmv1Version, ocmv1LocalOciBlobResourceName, ocmv1Version, payloadPath)
	constructorPath := filepath.Join(workingDirectory, "constructor.yaml")
	r.NoError(os.WriteFile(constructorPath, []byte(constructor), 0o600))

	ctfPath := filepath.Join(workingDirectory, "v1-local-oci-blob-ctf")
	runCompatibilityTool(t, os.Getenv("OCM_V1_BIN"), "--config", v1Config,
		"add", "cv", "--create", "--file", ctfPath, constructorPath)
	rewriteAccessToLegacyLocalOciBlob(t, ctfPath)

	return ctfPath
}

// rewriteAccessToLegacyLocalOciBlob replaces the localBlob access of the single resource with
// the localOciBlob shape and republishes the descriptor layer, the manifest and the index entry,
// leaving the resource blob itself untouched.
func rewriteAccessToLegacyLocalOciBlob(t *testing.T, ctfPath string) {
	t.Helper()
	r := require.New(t)
	rewriteCompatDescriptor(t, ctfPath, ocmv1Version, func(document map[string]any, rawYAML []byte) {
		component, ok := document["component"].(map[string]any)
		r.True(ok, "descriptor has no component: %s", rawYAML)
		resources, ok := component["resources"].([]any)
		r.True(ok, "component has no resources: %s", rawYAML)
		r.Len(resources, 1)
		resource, ok := resources[0].(map[string]any)
		r.True(ok, "resource is not an object: %s", rawYAML)
		access, ok := resource["access"].(map[string]any)
		r.True(ok, "resource has no access: %s", rawYAML)
		localReference, ok := access["localReference"].(string)
		r.True(ok, "access has no localReference: %v", access)

		resource["access"] = map[string]any{"type": "localOciBlob", "digest": localReference}
	})
}
