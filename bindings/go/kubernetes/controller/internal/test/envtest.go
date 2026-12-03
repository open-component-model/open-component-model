package test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// openReportsModule is the module the controller takes the types of the OpenReports API
// (openreports.io) from. It ships the custom resource definitions of the same version.
const openReportsModule = "github.com/openreports/reports-api"

// OpenReportsCRDDirectory returns the directory with the custom resource definitions of
// the OpenReports API, in the module cache: the ones of exactly the module version the
// controller is built with. A test environment that is to serve the API adds it to its
// CRDDirectoryPaths, or installs and uninstalls it with envtest.InstallCRDs and
// envtest.UninstallCRDs.
func OpenReportsCRDDirectory(ctx context.Context) (string, error) {
	command := exec.CommandContext(ctx, "go", "list", "-m", "-f", "{{.Dir}}", openReportsModule)
	// The module is the one of this file, whatever directory the test runs in.
	command.Dir = ControllerRoot()
	output, err := command.Output()
	if err != nil {
		return "", fmt.Errorf("failed to find the module %s: %w", openReportsModule, err)
	}
	directory := filepath.Join(strings.TrimSpace(string(output)), "config", "crd")
	if _, err := os.Stat(directory); err != nil {
		return "", fmt.Errorf("the module %s has no custom resource definitions: %w", openReportsModule, err)
	}
	return directory, nil
}

// DefaultEnvTestVersion is the Kubernetes version used by envtest when
// ENVTEST_K8S_VERSION is not set, so plain `go test ./...` sweeps work without
// task-provided environment. Should be in sync with ENVTEST_K8S_VERSION
// in kubernetes/controller/.env (both share the envtest datasource).
// renovate: datasource=custom.envtest depName=envtest
const DefaultEnvTestVersion = "1.36.0"

// ControllerRoot returns the absolute path of the controller tree, resolved
// from this file so it is independent of the test package working directory.
func ControllerRoot() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

// NewEnvTest returns an envtest.Environment that self-provisions its control
// plane binaries (kube-apiserver and etcd). The binaries are downloaded into
// <controller>/bin/k8s/<version>-<os>-<arch> on first use and reused after,
// which is the same location setup-envtest uses when invoked via task.
// No task-level KUBEBUILDER_ASSETS setup is required. Callers may add fields
// (for example CRDs) before Start.
func NewEnvTest() *envtest.Environment {
	version := os.Getenv("ENVTEST_K8S_VERSION")
	if version == "" {
		version = DefaultEnvTestVersion
	}
	return &envtest.Environment{
		CRDDirectoryPaths:           []string{filepath.Join(ControllerRoot(), "config", "crd", "bases")},
		ErrorIfCRDPathMissing:       true,
		BinaryAssetsDirectory:       filepath.Join(ControllerRoot(), "bin", "k8s", fmt.Sprintf("%s-%s-%s", version, runtime.GOOS, runtime.GOARCH)),
		DownloadBinaryAssets:        true,
		DownloadBinaryAssetsVersion: version,
	}
}
