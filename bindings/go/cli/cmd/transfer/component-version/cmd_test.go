package component_version_test

import (
	"bytes"
	"crypto"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob/filesystem"
	"ocm.software/open-component-model/bindings/go/blob/inmemory"
	"ocm.software/open-component-model/bindings/go/cli/cmd/internal/test"
	"ocm.software/open-component-model/bindings/go/ctf"
	"ocm.software/open-component-model/bindings/go/descriptor/normalisation/json/v4alpha1"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	v2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	"ocm.software/open-component-model/bindings/go/oci"
	"ocm.software/open-component-model/bindings/go/oci/compref"
	ocictf "ocm.software/open-component-model/bindings/go/oci/ctf"
	ociaccessv1 "ocm.software/open-component-model/bindings/go/oci/spec/access/v1"
	ctfv1 "ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/ctf"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/signing"
	wgetaccess "ocm.software/open-component-model/bindings/go/wget/spec/access"
	wgetv1 "ocm.software/open-component-model/bindings/go/wget/spec/access/v1"
)

// setupTestRepositoryWithDescriptorLibrary creates a test repository with the given component versions
func setupTestRepositoryWithDescriptorLibrary(t *testing.T, versions ...*descriptor.Descriptor) (string, error) {
	t.Helper()
	r := require.New(t)
	archivePath := t.TempDir()
	fs, err := filesystem.NewFS(archivePath, os.O_RDWR)
	r.NoError(err, "could not create test filesystem")
	archive := ctf.NewFileSystemCTF(fs)
	helperRepo, err := oci.NewRepository(ocictf.WithCTF(ocictf.NewFromCTF(archive)))
	r.NoError(err, "could not create helper test repository")

	ctx := t.Context()
	for _, desc := range versions {
		r.NoError(helperRepo.AddComponentVersion(ctx, desc), "could not add component version to test repository")
	}

	return archivePath, nil
}

// createTestDescriptor creates a test component descriptor with the given name and version
func createTestDescriptor(name, version string) *descriptor.Descriptor {
	return &descriptor.Descriptor{
		Meta: descriptor.Meta{
			Version: "v2",
		},
		Component: descriptor.Component{
			ComponentMeta: descriptor.ComponentMeta{
				ObjectMeta: descriptor.ObjectMeta{
					Name:    name,
					Version: version,
				},
			},
			Provider: descriptor.Provider{
				Name: "ocm.software",
			},
			Resources: []descriptor.Resource{},
		},
	}
}

// addReference adds a reference to another component to a descriptor
func addReference(t *testing.T, parent, child *descriptor.Descriptor, refName string) {
	t.Helper()
	dig, err := signing.GenerateDigest(t.Context(), child, slog.Default(), v4alpha1.Algorithm, crypto.SHA256.String())
	require.NoError(t, err)

	parent.Component.References = append(parent.Component.References, descriptor.Reference{
		ElementMeta: descriptor.ElementMeta{
			ObjectMeta: descriptor.ObjectMeta{
				Name:    refName,
				Version: child.Component.Version,
			},
		},
		Component: child.Component.Name,
		Digest:    *dig,
	})
}

// setupSourceRef creates a test CTF repository with a simple component and returns the source reference string.
func setupSourceRef(t *testing.T, componentName, componentVersion string) string {
	t.Helper()
	fromDesc := createTestDescriptor(componentName, componentVersion)
	fromPath, err := setupTestRepositoryWithDescriptorLibrary(t, fromDesc)
	require.NoError(t, err)
	ref := &compref.Ref{
		Repository: &ctfv1.Repository{FilePath: fromPath},
		Component:  componentName,
		Version:    componentVersion,
	}
	return ref.String()
}

// dryRunTransferSpec generates a transfer spec YAML via --dry-run.
func dryRunTransferSpec(t *testing.T, sourceRef, targetArg string) string {
	t.Helper()
	specOutput := new(bytes.Buffer)
	_, err := test.OCM(t,
		test.WithArgs("transfer", "component-version", sourceRef, targetArg, "--dry-run", "-o", "yaml"),
		test.WithOutput(specOutput),
		test.WithErrorOutput(test.NewJSONLogReader()),
	)
	require.NoError(t, err)
	require.NotEmpty(t, specOutput.Bytes(), "dry-run should produce output")
	return specOutput.String()
}

// writeSpecFile writes spec content to a temp file and returns the path.
func writeSpecFile(t *testing.T, spec string) string {
	t.Helper()
	specFile := t.TempDir() + "/spec.yaml"
	require.NoError(t, os.WriteFile(specFile, []byte(spec), 0o644))
	return specFile
}

// executeTransferSpec runs the transfer command with --transfer-spec.
func executeTransferSpec(t *testing.T, specFile string) {
	t.Helper()
	_, err := test.OCM(t,
		test.WithArgs("transfer", "component-version", "--transfer-spec", specFile),
		test.WithOutput(new(bytes.Buffer)),
		test.WithErrorOutput(test.NewJSONLogReader()),
	)
	require.NoError(t, err)
}

// completedOperationItems returns the IDs of items the given progress operation
// reported as completed via the non-terminal slog progress visualizer.
func completedOperationItems(entries []*test.JSONLogEntry, name string) []string {
	var items []string
	for _, e := range entries {
		if strings.HasPrefix(e.Msg, name) && strings.HasSuffix(e.Msg, ": item completed") {
			if item, ok := e.Extras["item"].(string); ok {
				items = append(items, item)
			}
		}
	}
	return items
}

// openCTFRepo opens a CTF repository at the given path for verification.
func openCTFRepo(t *testing.T, path string) *oci.Repository {
	t.Helper()
	fs, err := filesystem.NewFS(path, os.O_RDWR)
	require.NoError(t, err)
	archive := ctf.NewFileSystemCTF(fs)
	repo, err := oci.NewRepository(ocictf.WithCTF(ocictf.NewFromCTF(archive)))
	require.NoError(t, err)
	return repo
}

func TestTransferComponentVersionWithTransferSpec(t *testing.T) {
	componentName := "ocm.software/spec-test-component"
	componentVersion := "0.0.1"
	toPath := t.TempDir()

	sourceRef := setupSourceRef(t, componentName, componentVersion)
	spec := dryRunTransferSpec(t, sourceRef, fmt.Sprintf("ctf::%s", toPath))
	executeTransferSpec(t, writeSpecFile(t, spec))

	repo := openCTFRepo(t, toPath)
	desc, err := repo.GetComponentVersion(t.Context(), componentName, componentVersion)
	require.NoError(t, err)
	require.Equal(t, componentName, desc.Component.Name)
	require.Equal(t, componentVersion, desc.Component.Version)
}

func TestTransferComponentVersionWithTransferSpecDryRun(t *testing.T) {
	sourceRef := setupSourceRef(t, "ocm.software/dryrun-spec-test", "0.0.1")
	originalSpec := dryRunTransferSpec(t, sourceRef, fmt.Sprintf("ctf::%s", t.TempDir()))

	// Re-render via --transfer-spec --dry-run — should produce identical output
	reRendered := new(bytes.Buffer)
	_, err := test.OCM(t,
		test.WithArgs("transfer", "component-version", "--transfer-spec", writeSpecFile(t, originalSpec), "--dry-run", "-o", "yaml"),
		test.WithOutput(reRendered),
		test.WithErrorOutput(test.NewJSONLogReader()),
	)
	require.NoError(t, err)
	require.Equal(t, originalSpec, reRendered.String(), "re-rendered spec should match original")
}

func TestTransferComponentVersionWithTransferSpecRejectsArgs(t *testing.T) {
	_, err := test.OCM(t,
		test.WithArgs("transfer", "component-version", "--transfer-spec", writeSpecFile(t, "{}"), "some-arg", "another-arg"),
		test.WithOutput(new(bytes.Buffer)),
		test.WithErrorOutput(test.NewJSONLogReader()),
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "positional arguments are not allowed")
}

func TestTransferComponentVersionWithTransferSpecModifiedTarget(t *testing.T) {
	componentName := "ocm.software/modified-target-test"
	componentVersion := "0.0.1"
	originalTarget := t.TempDir()
	modifiedTarget := t.TempDir()

	sourceRef := setupSourceRef(t, componentName, componentVersion)
	spec := dryRunTransferSpec(t, sourceRef, fmt.Sprintf("ctf::%s", originalTarget))

	// Replace the target path in the spec
	modifiedSpec := strings.ReplaceAll(spec, originalTarget, modifiedTarget)
	require.NotEqual(t, spec, modifiedSpec, "spec should have been modified")

	executeTransferSpec(t, writeSpecFile(t, modifiedSpec))

	// Verify the component landed in the modified target
	repo := openCTFRepo(t, modifiedTarget)
	desc, err := repo.GetComponentVersion(t.Context(), componentName, componentVersion)
	require.NoError(t, err)
	require.Equal(t, componentName, desc.Component.Name)

	// Verify the original target is empty
	_, err = openCTFRepo(t, originalTarget).GetComponentVersion(t.Context(), componentName, componentVersion)
	require.Error(t, err, "original target should not contain the component")
}

func TestTransferComponentVersionWithTransferSpecStdin(t *testing.T) {
	componentName := "ocm.software/stdin-spec-test"
	componentVersion := "0.0.1"
	toPath := t.TempDir()

	sourceRef := setupSourceRef(t, componentName, componentVersion)
	spec := dryRunTransferSpec(t, sourceRef, fmt.Sprintf("ctf::%s", toPath))

	// Execute via stdin using --transfer-spec -
	_, err := test.OCM(t,
		test.WithArgs("transfer", "component-version", "--transfer-spec", "-"),
		test.WithInput(bytes.NewBufferString(spec)),
		test.WithOutput(new(bytes.Buffer)),
		test.WithErrorOutput(test.NewJSONLogReader()),
	)
	require.NoError(t, err)

	repo := openCTFRepo(t, toPath)
	desc, err := repo.GetComponentVersion(t.Context(), componentName, componentVersion)
	require.NoError(t, err)
	require.Equal(t, componentName, desc.Component.Name)
	require.Equal(t, componentVersion, desc.Component.Version)
}

func TestTransferComponentVersionWithTransferSpecStdinInvalid(t *testing.T) {
	_, err := test.OCM(t,
		test.WithArgs("transfer", "component-version", "--transfer-spec", "-"),
		test.WithInput(bytes.NewBufferString("not: [valid: yaml: {")),
		test.WithOutput(new(bytes.Buffer)),
		test.WithErrorOutput(test.NewJSONLogReader()),
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "parsing transfer spec")
}

func TestTransferComponentVersionWithTransferSpecAndConfigStdin(t *testing.T) {
	const config = `type: generic.config.ocm.software/v1
configurations:
- type: attributes.config.ocm.software
  attributes:
    source: stdin
`
	componentName := "ocm.software/stdin-both-test"
	componentVersion := "0.0.1"
	sourceRef := setupSourceRef(t, componentName, componentVersion)

	configBeforeSpec := func(spec string) string { return config + "---\n" + spec }
	specBeforeConfig := func(spec string) string { return spec + "---\n" + config }
	tests := []struct {
		name  string
		stdin func(spec string) string
	}{
		{name: "config before spec", stdin: configBeforeSpec},
		{name: "spec before config", stdin: specBeforeConfig},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			toPath := t.TempDir()
			spec := dryRunTransferSpec(t, sourceRef, fmt.Sprintf("ctf::%s", toPath))

			_, err := test.OCM(t,
				test.WithArgs("transfer", "component-version", "--transfer-spec", "-", "--config", "-"),
				test.WithInput(bytes.NewBufferString(tt.stdin(spec))),
				test.WithOutput(new(bytes.Buffer)),
				test.WithErrorOutput(test.NewJSONLogReader()),
			)
			require.NoError(t, err)

			desc, err := openCTFRepo(t, toPath).GetComponentVersion(t.Context(), componentName, componentVersion)
			require.NoError(t, err)
			require.Equal(t, componentName, desc.Component.Name)
		})
	}
}

// TestTransferComponentVersionWithTransferSpecStdinAppliesConfig proves that configuration in
// stdin is loaded with --config -: a broken configuration document fails the command.
func TestTransferComponentVersionWithTransferSpecStdinAppliesConfig(t *testing.T) {
	_, err := test.OCM(t,
		test.WithArgs("transfer", "component-version", "--transfer-spec", "-", "--config", "-"),
		test.WithInput(bytes.NewBufferString("type: generic.config.ocm.software/v1\nconfigurations: notalist\n")),
		test.WithOutput(new(bytes.Buffer)),
		test.WithErrorOutput(test.NewJSONLogReader()),
	)
	require.ErrorContains(t, err, "could not load configuration: stdin:")
}

// TestTransferComponentVersionWithTransferSpecStdinRejectsConfigWithoutFlag proves that
// configuration in stdin is not applied silently: without --config - it is an error.
func TestTransferComponentVersionWithTransferSpecStdinRejectsConfigWithoutFlag(t *testing.T) {
	_, err := test.OCM(t,
		test.WithArgs("transfer", "component-version", "--transfer-spec", "-"),
		test.WithInput(bytes.NewBufferString("type: generic.config.ocm.software/v1\nconfigurations: []\n---\nenvironment: {}\ntransformations: []\n")),
		test.WithOutput(new(bytes.Buffer)),
		test.WithErrorOutput(test.NewJSONLogReader()),
	)
	require.ErrorContains(t, err, "configuration is not allowed in a transfer spec")
}

func TestTransferComponentVersionWithTransferSpecFileNotFound(t *testing.T) {
	_, err := test.OCM(t,
		test.WithArgs("transfer", "component-version", "--transfer-spec", "/nonexistent/path/spec.yaml"),
		test.WithOutput(new(bytes.Buffer)),
		test.WithErrorOutput(test.NewJSONLogReader()),
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "reading transfer spec file")
}

func TestTransferComponentVersion(t *testing.T) {
	fromDesc := createTestDescriptor("ocm.software/test-component", "0.0.1")
	fromPath, err := setupTestRepositoryWithDescriptorLibrary(t, fromDesc)
	require.NoError(t, err)

	toPath := t.TempDir()

	fromRef := compref.Ref{
		Repository: &ctfv1.Repository{
			FilePath: fromPath,
		},
		Component: fromDesc.Component.Name,
		Version:   fromDesc.Component.Version,
	}

	// First transfer
	logs := test.NewJSONLogReader()
	result := new(bytes.Buffer)

	// We need to format the target correctly as a repository spec json/yaml or use the ctf:: prefix if supported by the cli parser for just a path
	// Looking at compref.ParseRepository, it supports ctf::<path>
	targetArg := fmt.Sprintf("ctf::%s", toPath)

	_, err = test.OCM(t, test.WithArgs("transfer", "component-version", fromRef.String(), targetArg), test.WithOutput(result), test.WithErrorOutput(logs))
	require.NoError(t, err)

	// Verify existence in target
	fs, err := filesystem.NewFS(toPath, os.O_RDWR)
	require.NoError(t, err)
	archive := ctf.NewFileSystemCTF(fs)
	targetRepo, err := oci.NewRepository(ocictf.WithCTF(ocictf.NewFromCTF(archive)))
	require.NoError(t, err)

	ctx := t.Context()
	desc, err := targetRepo.GetComponentVersion(ctx, fromDesc.Component.Name, fromDesc.Component.Version)
	require.NoError(t, err)
	require.NotNil(t, desc)
	require.Equal(t, fromDesc.Component.Name, desc.Component.Name)
	require.Equal(t, fromDesc.Component.Version, desc.Component.Version)

	logEntries, err := logs.List()
	require.NoError(t, err)

	// Check for specific log message "transfer completed successfully"
	found := false
	for _, e := range logEntries {
		if strings.Contains(fmt.Sprint(e), "transfer completed successfully") {
			found = true
			break
		}
	}
	require.True(t, found, "expected success log message")
}

func TestTransferComponentVersionRecursive(t *testing.T) {
	childDesc := createTestDescriptor("ocm.software/child-component", "0.0.1")
	parentDesc := createTestDescriptor("ocm.software/parent-component", "1.0.0")
	addReference(t, parentDesc, childDesc, "child")

	fromPath, err := setupTestRepositoryWithDescriptorLibrary(t, childDesc, parentDesc)
	require.NoError(t, err)

	toPath := t.TempDir()

	fromRef := compref.Ref{
		Repository: &ctfv1.Repository{
			FilePath: fromPath,
		},
		Component: parentDesc.Component.Name,
		Version:   parentDesc.Component.Version,
	}

	logs := test.NewJSONLogReader()
	result := new(bytes.Buffer)

	targetArg := fmt.Sprintf("ctf::%s", toPath)

	_, err = test.OCM(t, test.WithArgs("transfer", "component-version", fromRef.String(), targetArg, "--recursive"), test.WithOutput(result), test.WithErrorOutput(logs))
	require.NoError(t, err)

	// Verify existence of BOTH in target
	fs, err := filesystem.NewFS(toPath, os.O_RDWR)
	require.NoError(t, err)
	archive := ctf.NewFileSystemCTF(fs)
	targetRepo, err := oci.NewRepository(ocictf.WithCTF(ocictf.NewFromCTF(archive)))
	require.NoError(t, err)

	ctx := t.Context()

	// Check parent
	pDesc, err := targetRepo.GetComponentVersion(ctx, parentDesc.Component.Name, parentDesc.Component.Version)
	require.NoError(t, err)
	require.NotNil(t, pDesc)

	// Check child
	cDesc, err := targetRepo.GetComponentVersion(ctx, childDesc.Component.Name, childDesc.Component.Version)
	require.NoError(t, err)
	require.NotNil(t, cDesc)

	logEntries, err := logs.List()
	require.NoError(t, err)

	// Check for success log
	found := false
	for _, e := range logEntries {
		if strings.Contains(fmt.Sprint(e), "transfer completed successfully") {
			found = true
			break
		}
	}
	require.True(t, found, "expected success log message")

	// the resolution phase must report one completed item per resolved component version
	for _, id := range []string{"ocm.software/parent-component:1.0.0", "ocm.software/child-component:0.0.1"} {
		require.Contains(t, completedOperationItems(logEntries, "Resolving component versions"), id, "expected resolution progress for %s", id)
	}

	// the graph construction phase must report one completed item per
	// transformation node of the graph (the upload of parent and child)
	for _, label := range []string{"parent-component@1.0.0 [Upload to CTF " + toPath + "]", "child-component@0.0.1 [Upload to CTF " + toPath + "]"} {
		require.Contains(t, completedOperationItems(logEntries, "Building transformation graph"), label,
			"expected build progress for %s", label)
	}
}

// TestTransferComponentVersionPreservesSignatures verifies that signatures on a component
// descriptor are preserved when transferring a component version that has local blob resources.
func TestTransferComponentVersionPreservesSignatures(t *testing.T) {
	r := require.New(t)

	// Create a descriptor with a local blob resource
	fromDesc := createTestDescriptor("ocm.software/signed-component", "1.0.0")
	fromDesc.Component.Resources = []descriptor.Resource{
		{
			ElementMeta: descriptor.ElementMeta{
				ObjectMeta: descriptor.ObjectMeta{
					Name:    "test-blob",
					Version: "1.0.0",
				},
			},
			Type:     "plainText",
			Relation: descriptor.LocalRelation,
			Access: &v2.LocalBlob{
				MediaType: "text/plain",
			},
		},
	}

	// Sign the descriptor to add signatures
	dig, err := signing.GenerateDigest(t.Context(), fromDesc, slog.Default(), v4alpha1.Algorithm, crypto.SHA256.String())
	r.NoError(err, "should be able to generate digest")
	fromDesc.Signatures = []descriptor.Signature{
		{
			Name:   "test-signature",
			Digest: *dig,
			Signature: descriptor.SignatureInfo{
				Algorithm: "RSASSA-PSS",
				Value:     "dGVzdC1zaWduYXR1cmUtdmFsdWU=",
				MediaType: "application/vnd.ocm.signature.rsa",
			},
		},
	}

	// Setup source CTF with the signed component
	archivePath := t.TempDir()
	fs, err := filesystem.NewFS(archivePath, os.O_RDWR)
	r.NoError(err)
	archive := ctf.NewFileSystemCTF(fs)
	sourceRepo, err := oci.NewRepository(ocictf.WithCTF(ocictf.NewFromCTF(archive)))
	r.NoError(err)

	ctx := t.Context()

	// Add the local blob resource data to the repository
	blobData := []byte("Hello, signed world!")
	updatedRes, err := sourceRepo.AddLocalResource(
		ctx,
		fromDesc.Component.Name,
		fromDesc.Component.Version,
		&fromDesc.Component.Resources[0],
		inmemory.New(bytes.NewReader(blobData)),
	)
	r.NoError(err, "should be able to add local resource")
	fromDesc.Component.Resources[0] = *updatedRes

	// Add the component version to the source CTF
	r.NoError(sourceRepo.AddComponentVersion(ctx, fromDesc), "should be able to add signed component version")

	// Verify source has signatures
	srcDesc, err := sourceRepo.GetComponentVersion(ctx, fromDesc.Component.Name, fromDesc.Component.Version)
	r.NoError(err)
	r.NotEmpty(srcDesc.Signatures, "source descriptor should have signatures")

	// Transfer to target CTF with --copy-resources
	toPath := t.TempDir()
	fromRef := compref.Ref{
		Repository: &ctfv1.Repository{
			FilePath: archivePath,
		},
		Component: fromDesc.Component.Name,
		Version:   fromDesc.Component.Version,
	}
	targetArg := fmt.Sprintf("ctf::%s", toPath)

	logs := test.NewJSONLogReader()
	result := new(bytes.Buffer)
	_, err = test.OCM(t,
		test.WithArgs("transfer", "component-version", fromRef.String(), targetArg, "--copy-resources"),
		test.WithOutput(result),
		test.WithErrorOutput(logs),
	)
	r.NoError(err, "transfer should succeed")

	// Verify target has signatures
	targetFS, err := filesystem.NewFS(toPath, os.O_RDWR)
	r.NoError(err)
	targetArchive := ctf.NewFileSystemCTF(targetFS)
	targetRepo, err := oci.NewRepository(ocictf.WithCTF(ocictf.NewFromCTF(targetArchive)))
	r.NoError(err)

	targetDesc, err := targetRepo.GetComponentVersion(ctx, fromDesc.Component.Name, fromDesc.Component.Version)
	r.NoError(err, "should be able to retrieve transferred component")
	r.Equal(fromDesc.Component.Name, targetDesc.Component.Name)
	r.Equal(fromDesc.Component.Version, targetDesc.Component.Version)

	// Verify signatures were preserved
	r.Len(targetDesc.Signatures, 1, "transferred descriptor should have 1 signature")
	r.Equal("test-signature", targetDesc.Signatures[0].Name)
	r.Equal(fromDesc.Signatures[0].Digest.HashAlgorithm, targetDesc.Signatures[0].Digest.HashAlgorithm)
	r.Equal(fromDesc.Signatures[0].Digest.Value, targetDesc.Signatures[0].Digest.Value)
	r.Equal("RSASSA-PSS", targetDesc.Signatures[0].Signature.Algorithm)
	r.Equal("dGVzdC1zaWduYXR1cmUtdmFsdWU=", targetDesc.Signatures[0].Signature.Value)

	// Verify resource was also transferred
	r.Len(targetDesc.Component.Resources, 1, "transferred descriptor should have 1 resource")
	r.Equal("test-blob", targetDesc.Component.Resources[0].Name)
}

// setupMultiVersionSourceRef builds a CTF with multiple versions of the same component and returns
// a reference without a version (for multi-version transfer).
func setupMultiVersionSourceRef(t *testing.T, componentName string, versions ...string) (string, string) {
	t.Helper()
	descs := make([]*descriptor.Descriptor, len(versions))
	for i, v := range versions {
		descs[i] = createTestDescriptor(componentName, v)
	}
	fromPath, err := setupTestRepositoryWithDescriptorLibrary(t, descs...)
	require.NoError(t, err)
	// Reference without version triggers multi-version discovery.
	ref := &compref.Ref{
		Repository: &ctfv1.Repository{FilePath: fromPath},
		Component:  componentName,
	}
	return ref.String(), fromPath
}

func TestTransferComponentVersion_AllVersions(t *testing.T) {
	componentName := "ocm.software/multi-version-component"
	versions := []string{"1.0.0", "1.1.0", "2.0.0"}
	sourceRef, _ := setupMultiVersionSourceRef(t, componentName, versions...)
	toPath := t.TempDir()
	targetArg := fmt.Sprintf("ctf::%s", toPath)

	_, err := test.OCM(t,
		test.WithArgs("transfer", "component-version", sourceRef, targetArg),
		test.WithOutput(new(bytes.Buffer)),
		test.WithErrorOutput(test.NewJSONLogReader()),
	)
	require.NoError(t, err)

	targetRepo := openCTFRepo(t, toPath)
	ctx := t.Context()
	for _, v := range versions {
		desc, err := targetRepo.GetComponentVersion(ctx, componentName, v)
		require.NoError(t, err, "version %s should be in target", v)
		require.Equal(t, v, desc.Component.Version)
	}
}

func TestTransferComponentVersion_SemverConstraint(t *testing.T) {
	componentName := "ocm.software/semver-filter-component"
	sourceRef, _ := setupMultiVersionSourceRef(t, componentName, "1.0.0", "1.1.0", "2.0.0")
	toPath := t.TempDir()
	targetArg := fmt.Sprintf("ctf::%s", toPath)

	_, err := test.OCM(t,
		test.WithArgs("transfer", "component-version", sourceRef, targetArg, "--constraint", "< 2.0.0"),
		test.WithOutput(new(bytes.Buffer)),
		test.WithErrorOutput(test.NewJSONLogReader()),
	)
	require.NoError(t, err)

	targetRepo := openCTFRepo(t, toPath)
	ctx := t.Context()

	for _, v := range []string{"1.0.0", "1.1.0"} {
		desc, err := targetRepo.GetComponentVersion(ctx, componentName, v)
		require.NoError(t, err, "version %s should be in target", v)
		require.Equal(t, v, desc.Component.Version)
	}

	_, err = targetRepo.GetComponentVersion(ctx, componentName, "2.0.0")
	require.Error(t, err, "version 2.0.0 should NOT be in target")
}

func TestTransferComponentVersion_LatestOnly(t *testing.T) {
	componentName := "ocm.software/latest-only-component"
	sourceRef, _ := setupMultiVersionSourceRef(t, componentName, "1.0.0", "1.1.0", "2.0.0")
	toPath := t.TempDir()
	targetArg := fmt.Sprintf("ctf::%s", toPath)

	_, err := test.OCM(t,
		test.WithArgs("transfer", "component-version", sourceRef, targetArg, "--latest"),
		test.WithOutput(new(bytes.Buffer)),
		test.WithErrorOutput(test.NewJSONLogReader()),
	)
	require.NoError(t, err)

	targetRepo := openCTFRepo(t, toPath)
	ctx := t.Context()

	desc, err := targetRepo.GetComponentVersion(ctx, componentName, "2.0.0")
	require.NoError(t, err, "latest version 2.0.0 should be in target")
	require.Equal(t, "2.0.0", desc.Component.Version)

	for _, v := range []string{"1.0.0", "1.1.0"} {
		_, err = targetRepo.GetComponentVersion(ctx, componentName, v)
		require.Error(t, err, "version %s should NOT be in target when --latest is set", v)
	}
}

func TestTransferComponentVersion_ExactVersionIgnoresConstraintFlags(t *testing.T) {
	componentName := "ocm.software/exact-version-component"
	versions := []string{"1.0.0", "1.1.0", "2.0.0"}
	sourceRef, _ := setupMultiVersionSourceRef(t, componentName, versions...)

	// Build a ref with an exact version — semver-constraint and --latest should be warned/ignored.
	exactRef := &compref.Ref{
		Repository: &ctfv1.Repository{FilePath: strings.TrimPrefix(strings.Split(sourceRef, "//")[0], "ctf::")},
		Component:  componentName,
		Version:    "1.0.0",
	}
	toPath := t.TempDir()
	targetArg := fmt.Sprintf("ctf::%s", toPath)

	_, err := test.OCM(t,
		test.WithArgs("transfer", "component-version", exactRef.String(), targetArg, "--constraint", "< 2.0.0", "--latest"),
		test.WithOutput(new(bytes.Buffer)),
		test.WithErrorOutput(test.NewJSONLogReader()),
	)
	require.NoError(t, err, "command should succeed even when both flags are set with exact version")

	targetRepo := openCTFRepo(t, toPath)
	ctx := t.Context()

	// Only the exact version should have been transferred.
	desc, err := targetRepo.GetComponentVersion(ctx, componentName, "1.0.0")
	require.NoError(t, err, "exact version 1.0.0 should be in target")
	require.Equal(t, "1.0.0", desc.Component.Version)

	for _, v := range []string{"1.1.0", "2.0.0"} {
		_, err = targetRepo.GetComponentVersion(ctx, componentName, v)
		require.Error(t, err, "version %s should NOT be in target", v)
	}
}

// TestTransferComponentVersion_RepositoryReference verifies that a bare repository
// reference as source transfers every component version the repository contains.
func TestTransferComponentVersion_RepositoryReference(t *testing.T) {
	r := require.New(t)

	fromPath, err := setupTestRepositoryWithDescriptorLibrary(t,
		createTestDescriptor("github.com/acme/first", "v1.0.0"),
		createTestDescriptor("github.com/acme/first", "v1.1.0"),
		createTestDescriptor("github.com/acme/second", "v2.0.0"),
	)
	r.NoError(err)

	toPath := t.TempDir()
	targetArg := fmt.Sprintf("ctf::%s", toPath)

	// A bare path (no "//<component>") is a repository reference.
	_, err = test.OCM(t,
		test.WithArgs("transfer", "component-version", fromPath, targetArg),
		test.WithOutput(new(bytes.Buffer)),
		test.WithErrorOutput(test.NewJSONLogReader()),
	)
	r.NoError(err)

	targetRepo := openCTFRepo(t, toPath)
	ctx := t.Context()
	for _, cv := range []struct{ name, version string }{
		{"github.com/acme/first", "v1.0.0"},
		{"github.com/acme/first", "v1.1.0"},
		{"github.com/acme/second", "v2.0.0"},
	} {
		desc, err := targetRepo.GetComponentVersion(ctx, cv.name, cv.version)
		r.NoError(err, "component %s:%s should be in target", cv.name, cv.version)
		r.Equal(cv.version, desc.Component.Version)
	}
}

// TestTransferComponentVersion_RepositoryReferenceWithCTFPrefix verifies that the
// ctf:: prefixed repository form is also accepted as a source.
func TestTransferComponentVersion_RepositoryReferenceWithCTFPrefix(t *testing.T) {
	r := require.New(t)

	fromPath, err := setupTestRepositoryWithDescriptorLibrary(t,
		createTestDescriptor("github.com/acme/only", "v0.0.1"),
	)
	r.NoError(err)

	toPath := t.TempDir()

	_, err = test.OCM(t,
		test.WithArgs("transfer", "component-version", fmt.Sprintf("ctf::%s", fromPath), fmt.Sprintf("ctf::%s", toPath)),
		test.WithOutput(new(bytes.Buffer)),
		test.WithErrorOutput(test.NewJSONLogReader()),
	)
	r.NoError(err)

	targetRepo := openCTFRepo(t, toPath)
	desc, err := targetRepo.GetComponentVersion(t.Context(), "github.com/acme/only", "v0.0.1")
	r.NoError(err)
	r.Equal("v0.0.1", desc.Component.Version)
}

// TestTransferComponentVersion_RepositoryReferenceLatestOnly verifies that --latest
// applies per component when a repository reference is used as source.
func TestTransferComponentVersion_RepositoryReferenceLatestOnly(t *testing.T) {
	r := require.New(t)

	fromPath, err := setupTestRepositoryWithDescriptorLibrary(t,
		createTestDescriptor("github.com/acme/first", "v1.0.0"),
		createTestDescriptor("github.com/acme/first", "v1.1.0"),
		createTestDescriptor("github.com/acme/second", "v2.0.0"),
	)
	r.NoError(err)

	toPath := t.TempDir()

	_, err = test.OCM(t,
		test.WithArgs("transfer", "component-version", fromPath, fmt.Sprintf("ctf::%s", toPath), "--latest"),
		test.WithOutput(new(bytes.Buffer)),
		test.WithErrorOutput(test.NewJSONLogReader()),
	)
	r.NoError(err)

	targetRepo := openCTFRepo(t, toPath)
	ctx := t.Context()

	// Only the latest version of each component must be present.
	desc, err := targetRepo.GetComponentVersion(ctx, "github.com/acme/first", "v1.1.0")
	r.NoError(err, "latest of first should be in target")
	r.Equal("v1.1.0", desc.Component.Version)
	desc, err = targetRepo.GetComponentVersion(ctx, "github.com/acme/second", "v2.0.0")
	r.NoError(err, "latest of second should be in target")
	r.Equal("v2.0.0", desc.Component.Version)

	_, err = targetRepo.GetComponentVersion(ctx, "github.com/acme/first", "v1.0.0")
	r.Error(err, "non-latest version should NOT be in target")
}

// setupOCIImageTransferFixture creates a CTF source holding a component with one external
// OCIImage resource named "image" and returns its reference and a CTF target argument.
func setupOCIImageTransferFixture(t *testing.T) (fromRef string, targetArg string) {
	t.Helper()
	r := require.New(t)

	fromDesc := createTestDescriptor("ocm.software/uploader-flag-test", "1.0.0")
	fromDesc.Component.Resources = []descriptor.Resource{
		{
			ElementMeta: descriptor.ElementMeta{
				ObjectMeta: descriptor.ObjectMeta{
					Name:    "image",
					Version: "1.0.0",
				},
			},
			Type:     "ociImage",
			Relation: descriptor.ExternalRelation,
			Access: &ociaccessv1.OCIImage{
				Type:           runtime.NewVersionedType(ociaccessv1.OCIImageType, "v1"),
				ImageReference: "ghcr.io/org/image:v1",
			},
		},
	}

	archivePath := t.TempDir()
	fs, err := filesystem.NewFS(archivePath, os.O_RDWR)
	r.NoError(err)
	archive := ctf.NewFileSystemCTF(fs)
	sourceRepo, err := oci.NewRepository(ocictf.WithCTF(ocictf.NewFromCTF(archive)))
	r.NoError(err)
	r.NoError(sourceRepo.AddComponentVersion(t.Context(), fromDesc))

	ref := compref.Ref{
		Repository: &ctfv1.Repository{FilePath: archivePath},
		Component:  fromDesc.Component.Name,
		Version:    fromDesc.Component.Version,
	}
	return ref.String(), fmt.Sprintf("ctf::%s", t.TempDir())
}

// TestTransferUploaderConfig verifies that uploader entries of the OCM configuration
// select resources, and that the deprecated --copy-resources/--upload-as flags are
// translated into uploader entries appended after them.
func TestTransferUploaderConfig(t *testing.T) {
	fromRef, targetArg := setupOCIImageTransferFixture(t)

	writeConfig := func(t *testing.T, entries string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "config.yaml")
		require.NoError(t, os.WriteFile(path, []byte("type: generic.config.ocm.software/v1\nconfigurations:\n"+entries), 0o644))
		return path
	}
	ociConfig := writeConfig(t, "  - type: oci.uploader.transfer.config.ocm.software/v1alpha1\n")
	referenceConfig := writeConfig(t, "  - type: reference.uploader.transfer.config.ocm.software/v1alpha1\n    match: resource.name == \"image\"\n")
	ociAndLocalBlobConfig := writeConfig(t, "  - type: oci.uploader.transfer.config.ocm.software/v1alpha1\n  - type: localblob.uploader.transfer.config.ocm.software/v1alpha1\n")
	httpWithoutMatchConfig := writeConfig(t, "  - type: http.uploader.transfer.config.ocm.software/v1alpha1\n    targetURL: https://example.com\n")

	for _, tc := range []struct {
		name string
		args []string
		// target overrides the CTF target argument.
		target      string
		contains    []string
		notContains []string
		wantErr     string
	}{
		{
			name:        "oci config alone does not select an image for a CTF target",
			args:        []string{"--config", ociConfig},
			notContains: []string{"TransferOCIArtifactToCTFLocalBlob"},
		},
		{
			name:     "oci and localblob config copies the image to a CTF target",
			args:     []string{"--config", ociAndLocalBlobConfig},
			contains: []string{"TransferOCIArtifactToCTFLocalBlob", "CTFAddComponentVersion"},
		},
		{
			name:    "http without match fails validation",
			args:    []string{"--config", httpWithoutMatchConfig},
			wantErr: "match is required",
		},
		// TODO(legacy-flags): deprecated flag cases; remove together with legacy_flags.go.
		{
			name:     "deprecated --copy-resources copies the image like a local blob uploader",
			args:     []string{"--copy-resources"},
			contains: []string{"TransferOCIArtifactToCTFLocalBlob", "CTFAddComponentVersion"},
		},
		{
			name:        "deprecated --copy-resources comes after configured uploaders",
			args:        []string{"--config", referenceConfig, "--copy-resources"},
			notContains: []string{"TransferOCIArtifactToCTFLocalBlob"},
		},
		{
			name:        "deprecated --upload-as ociArtifact alone keeps an OCI image by reference",
			args:        []string{"--upload-as", "ociArtifact"},
			target:      "ghcr.io/target-org/ocm",
			notContains: []string{"TransferOCIArtifact"},
		},
		{
			name:        "deprecated --copy-resources --upload-as ociArtifact uploads an OCI image as an artifact",
			args:        []string{"--copy-resources", "--upload-as", "ociArtifact"},
			target:      "ghcr.io/target-org/ocm",
			contains:    []string{"TransferOCIArtifact/v1alpha1"},
			notContains: []string{"TransferOCIArtifactToOCILocalBlob"},
		},
		{
			name:    "deprecated --upload-as rejects unknown values",
			args:    []string{"--upload-as", "bogus"},
			wantErr: "expected one of",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			result := new(bytes.Buffer)
			target := targetArg
			if tc.target != "" {
				target = tc.target
			}
			args := append([]string{"transfer", "component-version", fromRef, target, "--dry-run", "-o", "yaml"}, tc.args...)
			_, err := test.OCM(t,
				test.WithArgs(args...),
				test.WithOutput(result),
				test.WithErrorOutput(test.NewJSONLogReader()),
			)
			if tc.wantErr != "" {
				r.ErrorContains(err, tc.wantErr)
				return
			}
			r.NoError(err, "dry-run should succeed")
			out := result.String()
			for _, s := range tc.contains {
				r.Contains(out, s)
			}
			for _, s := range tc.notContains {
				r.NotContains(out, s)
			}
		})
	}
}

// TestTransferComponentVersion_BuffersInConfiguredTempFolder verifies that the configured
// temporary folder reaches the transformations that buffer resource content to a file before
// it is uploaded, instead of the temporary directory of the operating system.
func TestTransferComponentVersion_BuffersInConfiguredTempFolder(t *testing.T) {
	r := require.New(t)

	const content = "wget resource content"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(content))
	}))
	t.Cleanup(srv.Close)

	// A GET download is streamed into the local blob; a request with another verb keeps the
	// buffered file path, which is what this test is about.
	wgetAccess := &runtime.Raw{}
	r.NoError(wgetaccess.Scheme.Convert(&wgetv1.Wget{
		Type:      runtime.NewVersionedType(wgetaccess.WgetConsumerType, wgetv1.Version),
		URL:       srv.URL + "/file.txt",
		MediaType: "text/plain",
		Verb:      http.MethodPost,
	}, wgetAccess))

	fromDesc := createTestDescriptor("ocm.software/temp-folder-test", "1.0.0")
	fromDesc.Component.Resources = []descriptor.Resource{
		{
			ElementMeta: descriptor.ElementMeta{
				ObjectMeta: descriptor.ObjectMeta{
					Name:    "file",
					Version: "1.0.0",
				},
			},
			Type:     "blob",
			Relation: descriptor.ExternalRelation,
			Access:   wgetAccess,
		},
	}
	fromPath, err := setupTestRepositoryWithDescriptorLibrary(t, fromDesc)
	r.NoError(err)

	// The folder does not exist yet: the transformation creates it.
	tempFolder := filepath.Join(t.TempDir(), "buffer")
	// The local blob uploader makes the wget resource a by-value transfer, which buffers the
	// content of a non-GET request to a file before it is embedded in the target.
	configFile := filepath.Join(t.TempDir(), "config.yaml")
	r.NoError(os.WriteFile(configFile, []byte(
		"type: generic.config.ocm.software/v1\nconfigurations:\n"+
			"  - type: localblob.uploader.transfer.config.ocm.software/v1alpha1\n"+
			"  - type: filesystem.config.ocm.software/v1alpha1\n    tempFolder: "+tempFolder+"\n"), 0o644))

	toPath := t.TempDir()
	fromRef := compref.Ref{
		Repository: &ctfv1.Repository{FilePath: fromPath},
		Component:  fromDesc.Component.Name,
		Version:    fromDesc.Component.Version,
	}

	logs := test.NewJSONLogReader()
	_, err = test.OCM(t,
		test.WithArgs("transfer", "component-version", fromRef.String(), fmt.Sprintf("ctf::%s", toPath),
			"--config", configFile),
		test.WithOutput(new(bytes.Buffer)),
		test.WithErrorOutput(logs),
	)
	r.NoError(err)

	desc, err := openCTFRepo(t, toPath).GetComponentVersion(t.Context(), fromDesc.Component.Name, fromDesc.Component.Version)
	r.NoError(err)
	r.Len(desc.Component.Resources, 1)
	r.Equal("LocalBlob", desc.Component.Resources[0].Access.GetType().Name, "the wget resource must have been transferred by value")

	entries, err := logs.List()
	r.NoError(err)
	var buffered []string
	for _, e := range entries {
		if e.Msg == "Going to use wget output path" {
			path, ok := e.Extras["path"].(string)
			r.True(ok, "wget output path log entry must carry the path")
			buffered = append(buffered, path)
		}
	}
	r.Len(buffered, 1, "the resource must be buffered exactly once")
	r.Equal(tempFolder, filepath.Dir(buffered[0]), "content must be buffered in the configured temporary folder")
}
