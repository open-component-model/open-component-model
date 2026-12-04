package scantest

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/blob/direct"
)

// The module Executable builds: one main package without dependencies.
const (
	executableModule = "module example.org/scantest/program\n\ngo 1.24\n"
	executableSource = "package main\n\nfunc main() { println(\"scantest\") }\n"
)

// Executable builds a small Go program for linux/amd64, whatever the host is, and
// returns it: the content of a resource of type executable, for [Fixtures.Executable].
// A tool that takes the inventory of Go programs finds the module of the program and
// the standard library in it. It needs the go command on PATH, which a test run by
// "go test" has, and takes about a second with a warm build cache.
func Executable(tb testing.TB) blob.ReadOnlyBlob {
	tb.Helper()
	dir := tb.TempDir()
	require.NoError(tb, os.WriteFile(filepath.Join(dir, "go.mod"), []byte(executableModule), 0o600))
	require.NoError(tb, os.WriteFile(filepath.Join(dir, "main.go"), []byte(executableSource), 0o600))

	build := exec.CommandContext(tb.Context(), "go", "build", "-o", "program", ".")
	build.Dir = dir
	// The module stands alone: no workspace, no vendoring, no flags of the caller.
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0", "GOWORK=off", "GOFLAGS=")
	output, err := build.CombinedOutput()
	require.NoError(tb, err, "go build: %s", output)

	program, err := os.ReadFile(filepath.Join(dir, "program"))
	require.NoError(tb, err)
	return direct.NewFromBytes(program)
}
