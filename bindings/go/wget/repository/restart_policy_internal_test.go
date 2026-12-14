package repository

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	typesv1 "ocm.software/open-component-model/bindings/go/configuration/types/v1"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
)

func TestRestartPolicyWait(t *testing.T) {
	t.Parallel()
	waits := func(p restartPolicy, n int) []time.Duration {
		out := make([]time.Duration, n)
		for i := range out {
			out[i] = p.wait(i + 1)
		}
		return out
	}

	t.Run("defaults double from 1s and stop at 3s", func(t *testing.T) {
		t.Parallel()
		p := (&ResourceRepository{}).restartPolicy("https://repo.example.com/a.tgz")
		assert.Equal(t, []time.Duration{time.Second, 2 * time.Second, 3 * time.Second, 3 * time.Second}, waits(p, 4))
	})

	t.Run("maxWait of the host caps the wait", func(t *testing.T) {
		t.Parallel()
		maxWait := typesv1.Duration(10 * time.Second)
		cfg := &httpv1alpha1.Config{Hosts: map[string]*httpv1alpha1.HostConfig{
			"repo.example.com": {Retry: &httpv1alpha1.RetryConfig{MaxWait: &maxWait}},
		}}
		p := (&ResourceRepository{httpConfig: cfg}).restartPolicy("https://repo.example.com/a.tgz")
		assert.Equal(t, []time.Duration{1, 2, 4, 8, 10, 10}, scale(waits(p, 6), time.Second))
	})

	t.Run("minWait raises the first wait", func(t *testing.T) {
		t.Parallel()
		minWait, maxWait := typesv1.Duration(2*time.Second), typesv1.Duration(5*time.Second)
		cfg := &httpv1alpha1.Config{Retry: &httpv1alpha1.RetryConfig{MinWait: &minWait, MaxWait: &maxWait}}
		p := (&ResourceRepository{httpConfig: cfg}).restartPolicy("https://repo.example.com/a.tgz")
		assert.Equal(t, []time.Duration{2, 2, 4, 5}, scale(waits(p, 4), time.Second))
	})

	t.Run("maxWait wins over a larger minWait", func(t *testing.T) {
		t.Parallel()
		p := restartPolicy{minWait: 5 * time.Second, maxWait: 3 * time.Second}
		assert.Equal(t, 3*time.Second, p.wait(1))
	})

	t.Run("unlimited restarts never wait longer than maxWait", func(t *testing.T) {
		t.Parallel()
		p := restartPolicy{attempts: math.MaxInt, minWait: defaultRestartMinWait, maxWait: defaultRestartMaxWait}
		assert.Equal(t, defaultRestartMaxWait, p.wait(1_000_000))
		assert.Equal(t, "unlimited", p.attemptsString())
	})
}

// scale divides every duration by unit, so expectations read as plain numbers.
func scale(ds []time.Duration, unit time.Duration) []time.Duration {
	out := make([]time.Duration, len(ds))
	for i, d := range ds {
		out[i] = d / unit
	}
	return out
}
