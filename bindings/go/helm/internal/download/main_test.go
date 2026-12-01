package download

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TestMain points the saved registry logins at empty configurations, so no test reads the
// logins, or the platform credential store, of the user running it.
func TestMain(m *testing.M) {
	os.Exit(runWithEmptyLogins(m))
}

func runWithEmptyLogins(m *testing.M) int {
	dir, err := os.MkdirTemp("", "helm-download-logins-*")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
	}()
	helmHome, dockerHome := filepath.Join(dir, "helm"), filepath.Join(dir, "docker")
	// An entry for an unrelated host keeps oras from switching to the platform credential
	// store, which it does for a configuration without any.
	placeholder := map[string]string{"saved-logins.invalid": "unused"}
	for _, file := range []string{filepath.Join(helmHome, "registry", "config.json"), filepath.Join(dockerHome, "config.json")} {
		if err := writeLogins(file, placeholder); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	for key, value := range map[string]string{"HELM_CONFIG_HOME": helmHome, "DOCKER_CONFIG": dockerHome} {
		if err := os.Setenv(key, value); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	return m.Run()
}

// writeLogins writes a docker-style configuration holding a basic-auth login per registry,
// with password as both username and password.
func writeLogins(file string, passwords map[string]string) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	auths := ""
	for registry, password := range passwords {
		if auths != "" {
			auths += ","
		}
		auths += fmt.Sprintf("%q:{%q:%q}", registry, "auth", base64.StdEncoding.EncodeToString([]byte(password+":"+password)))
	}
	return os.WriteFile(file, []byte(`{"auths":{`+auths+`}}`), 0o600)
}
