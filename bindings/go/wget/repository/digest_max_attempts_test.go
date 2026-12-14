package repository_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"

	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/wget/repository"
)

func TestDigestMaxAttempts(t *testing.T) {
	t.Parallel()
	global := func(n int) *httpv1alpha1.Config {
		return &httpv1alpha1.Config{Retry: &httpv1alpha1.RetryConfig{MaxRetries: new(n)}}
	}
	withHost := func(key string, n int) *httpv1alpha1.Config {
		cfg := global(5)
		cfg.Hosts = map[string]*httpv1alpha1.HostConfig{key: {Retry: &httpv1alpha1.RetryConfig{MaxRetries: new(n)}}}
		return cfg
	}

	tests := []struct {
		name string
		cfg  *httpv1alpha1.Config
		url  string
		want int
	}{
		{"no HTTP configuration", nil, "https://repo.example.com/a.tgz", repository.DefaultDigestMaxAttempts},
		{"configuration without retry", &httpv1alpha1.Config{}, "https://repo.example.com/a.tgz", repository.DefaultDigestMaxAttempts},
		{"retry without maxRetries", &httpv1alpha1.Config{Retry: &httpv1alpha1.RetryConfig{}}, "https://repo.example.com/a.tgz", repository.DefaultDigestMaxAttempts},
		{"maxRetries -1 disables the retry", global(-1), "https://repo.example.com/a.tgz", 1},
		{"maxRetries 0 retries until the context ends", global(0), "https://repo.example.com/a.tgz", math.MaxInt},
		{"maxRetries n allows n downloads after the first", global(4), "https://repo.example.com/a.tgz", 5},
		{"host entry wins for its host", withHost("repo.example.com", 1), "https://repo.example.com/a.tgz", 2},
		{"host entry with port wins for that port", withHost("repo.example.com:8443", 1), "https://repo.example.com:8443/a.tgz", 2},
		{"host entry does not apply to other hosts", withHost("repo.example.com", 1), "https://other.example.com/a.tgz", 6},
		{"unparsable URL uses the global value", global(2), "://bad", 3},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := repository.NewResourceRepository(repository.WithHTTPConfig(tc.cfg))
			assert.Equal(t, tc.want, repository.DigestMaxAttempts(repo, tc.url))
		})
	}
}
