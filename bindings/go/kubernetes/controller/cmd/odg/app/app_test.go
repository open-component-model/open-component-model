package app_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/cmd/odg/app"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
)

// run runs the binary with the given command line and returns what it wrote to its
// output.
func run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	root := app.New()
	root.SetArgs(args)
	root.SetOut(&out)
	root.SetErr(&out)
	err := root.ExecuteContext(t.Context())
	return out.String(), err
}

// configFile writes a configuration file with the given entries and returns its path.
func configFile(t *testing.T, entries ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	document := "type: generic.config.ocm.software/v1\nconfigurations:\n" + strings.Join(entries, "")
	require.NoError(t, os.WriteFile(path, []byte(document), 0o600))
	return path
}

// commandNames returns the names of the commands below a command.
func commandNames(command *cobra.Command) []string {
	var names []string
	for _, sub := range command.Commands() {
		names = append(names, sub.Name())
	}
	slices.Sort(names)
	return names
}

func TestCommandTree(t *testing.T) {
	root := app.New()
	require.Equal(t, "odg", root.Name())
	require.Subset(t, commandNames(root), []string{"migrate", "serve", "triage-policy"})

	flag := root.PersistentFlags().Lookup(app.FlagOCMConfig)
	require.NotNil(t, flag, "the configuration files are the one input of every command")
	require.Equal(t, "stringArray", flag.Value.Type(), "the flag can be given several times")
	root.PersistentFlags().VisitAll(func(f *pflag.Flag) {
		require.Contains(t, []string{app.FlagOCMConfig}, f.Name, "the binary has no other flag")
	})

	triagePolicy, _, err := root.Find([]string{"triage-policy"})
	require.NoError(t, err)
	require.Equal(t, []string{"activate", "list"}, commandNames(triagePolicy))
}

func TestCommandsNeedConfiguration(t *testing.T) {
	for _, command := range [][]string{{"serve"}, {"migrate"}, {"triage-policy", "list"}, {"triage-policy", "activate", "abc"}} {
		t.Run(strings.Join(command, " "), func(t *testing.T) {
			_, err := run(t, command...)
			require.ErrorContains(t, err, "--ocm-config <file> is required: odg is configured by OCM configuration only")

			_, err = run(t, append([]string{"--ocm-config", ""}, command...)...)
			require.ErrorContains(t, err, "the path is empty")

			_, err = run(t, append([]string{"--ocm-config", filepath.Join(t.TempDir(), "missing.yaml")}, command...)...)
			require.ErrorContains(t, err, "failed to open ocm config")

			unknown := configFile(t, "  - type: unknown.config.ocm.software/v1\n")
			_, err = run(t, append([]string{"--ocm-config", unknown}, command...)...)
			require.ErrorContains(t, err, "unknown.config.ocm.software/v1")
			require.ErrorContains(t, err, "not supported")

			empty := configFile(t, "  - type: http.config.ocm.software/v1alpha1\n")
			_, err = run(t, append([]string{"--ocm-config", empty}, command...)...)
			require.ErrorIs(t, err, odgv1alpha1.ErrNotConfigured)
		})
	}
}

func TestCommandArguments(t *testing.T) {
	_, err := run(t, "triage-policy", "activate")
	require.ErrorContains(t, err, "accepts 1 arg(s), received 0")
	_, err = run(t, "serve", "now")
	require.ErrorContains(t, err, "unknown command")
	_, err = run(t, "launch")
	require.ErrorContains(t, err, "unknown command")

	help, err := run(t, "--help")
	require.NoError(t, err)
	require.Contains(t, help, "--ocm-config")
	require.Contains(t, help, "triage-policy")
}

// TestServeRefusesARoleItCannotRun pins that a process never runs less than its
// configuration asks for: a role the binary has no component for fails the start, before
// anything is opened.
func TestServeRefusesARoleItCannotRun(t *testing.T) {
	implemented := make(map[odgv1alpha1.Role]bool)
	for _, component := range app.Components() {
		implemented[component.Role] = true
	}
	for _, role := range odgv1alpha1.Roles() {
		if implemented[role] {
			continue
		}
		t.Run(string(role), func(t *testing.T) {
			config := configFile(t,
				"  - type: odg.config.ocm.software/v1alpha1\n"+
					"    roles: ["+string(role)+"]\n"+
					"    server: {bindAddress: \"127.0.0.1:0\", baseURL: \"http://localhost:8082\"}\n"+
					"    database: {host: database.invalid, name: odg}\n"+
					"    auth: {disabled: true}\n")
			_, err := run(t, "--ocm-config", config, "serve")
			require.EqualError(t, err, `role "`+string(role)+`" is configured in odg.config.ocm.software (roles) but this binary has no implementation of it`)
		})
	}
}

func TestLaterConfigurationFilesWin(t *testing.T) {
	first := configFile(t, "  - type: odg.config.ocm.software/v1alpha1\n    roles: [scheduler]\n    database: {host: database.invalid, name: odg}\n")
	second := configFile(t, "  - type: odg.config.ocm.software/v1alpha1\n    roles: [worker]\n")
	_, err := run(t, "--ocm-config", first, "--ocm-config", second, "migrate")
	require.ErrorContains(t, err, `unknown role "worker"`)
}

// kubernetesModules is the import path prefix of the Kubernetes modules. It is put
// together here so that a search of the sources for imports of them finds none.
const kubernetesModules = "k8s" + ".io/"

// TestKubernetesFree pins that the odg binary (the main package one directory up, with
// every part of the service this package registers) links no Kubernetes package: the
// service uses no Kubernetes API, and a package of the controller imported on its way
// would add several hundred packages and tens of megabytes to it.
func TestKubernetesFree(t *testing.T) {
	output, err := exec.CommandContext(t.Context(), "go", "list", "-deps", "..").Output()
	require.NoError(t, err)
	for dependency := range strings.Lines(string(output)) {
		dependency = strings.TrimSpace(dependency)
		// sigs.k8s.io/yaml, the YAML decoder of the configuration scheme, is no part of Kubernetes.
		require.False(t, strings.HasPrefix(dependency, kubernetesModules), "the odg binary links %s", dependency)
		require.NotContains(t, dependency, "controller-runtime", "the odg binary links %s", dependency)
	}
}
