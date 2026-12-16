package redact_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/http/redact"
)

func TestURL(t *testing.T) {
	tests := map[string]struct {
		raw  string
		want string
	}{
		"plain":                   {"https://example.com/charts/x-1.0.0.tgz", "https://example.com/charts/x-1.0.0.tgz"},
		"userinfo":                {"https://user:secret@example.com/file", "https://example.com/file"},
		"username only":           {"https://token@example.com/file", "https://example.com/file"},
		"query":                   {"https://example.com/file?X-Amz-Signature=secret&token=secret", "https://example.com/file"},
		"empty query":             {"https://example.com/file?", "https://example.com/file"},
		"fragment":                {"https://example.com/file#secret", "https://example.com/file"},
		"oci scheme":              {"oci://user:secret@example.com:5000/charts/x", "oci://example.com:5000/charts/x"},
		"no scheme":               {"example.com/org/repo?token=secret", "example.com/org/repo"},
		"no scheme with port":     {"example.com:8443/org/repo?token=secret", "example.com:8443/org/repo"},
		"password stripped by go": {"https://user:***@example.com/file?token=secret", "https://example.com/file"},
		"opaque userinfo":         {"user:secret@example.com/file", "<invalid url>"},
		"unparsable":              {"https://user:secret@exa mple.com/file", "<invalid url>"},
		"empty":                   {"", ""},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, redact.URL(tc.raw))
		})
	}
}

func TestError(t *testing.T) {
	const raw = "https://user:secret@example.com/file?token=secret"

	t.Run("nil", func(t *testing.T) {
		require.NoError(t, redact.Error(nil))
	})

	t.Run("without url error", func(t *testing.T) {
		err := errors.New("plain")
		assert.Same(t, err, redact.Error(err))
	})

	t.Run("nothing to redact", func(t *testing.T) {
		err := &url.Error{Op: "Get", URL: "https://example.com/file", Err: context.Canceled}
		assert.Same(t, err, redact.Error(err))
	})

	t.Run("wrapped url error keeps its cause", func(t *testing.T) {
		err := fmt.Errorf("outer: %w", &url.Error{Op: "Get", URL: raw, Err: context.Canceled})

		got := redact.Error(err)

		require.ErrorIs(t, got, context.Canceled)
		assert.NotContains(t, got.Error(), "secret")
		assert.Contains(t, got.Error(), "https://example.com/file")
	})

	t.Run("nested and joined url errors", func(t *testing.T) {
		inner := &url.Error{Op: "parse", URL: raw + "long", Err: errors.New("inner")}
		err := errors.Join(
			&url.Error{Op: "Get", URL: raw, Err: inner},
			fmt.Errorf("sibling: %w", &url.Error{Op: "Head", URL: raw, Err: errors.New("refused")}),
		)

		got := redact.Error(err).Error()

		assert.NotContains(t, got, "secret")
		assert.NotContains(t, got, "long")
	})

	t.Run("url parse error", func(t *testing.T) {
		// Joined at run time: staticcheck rejects an invalid URL literal.
		_, err := url.Parse(strings.Join([]string{"https://user:secret@exa", "mple.com/file"}, " "))
		require.Error(t, err)

		assert.NotContains(t, redact.Error(err).Error(), "secret")
	})

	t.Run("http client error", func(t *testing.T) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://user:secret@127.0.0.1:1/file?token=secret", nil)
		require.NoError(t, err)

		resp, err := http.DefaultClient.Do(req)
		if resp != nil {
			require.NoError(t, resp.Body.Close())
		}
		require.Error(t, err)

		assert.NotContains(t, redact.Error(err).Error(), "secret")
	})
}

func TestSecretURL(t *testing.T) {
	const raw = "https://user:secret@example.com/file?token=secret"
	const safe = "https://example.com/file"
	u := redact.SecretURL(raw)
	wrapped := struct{ URL redact.SecretURL }{u}

	t.Run("fmt verbs", func(t *testing.T) {
		for verb, want := range map[string]string{
			"%s":  safe,
			"%v":  safe,
			"%+v": safe,
			"%q":  strconv.Quote(safe),
			"%#v": strconv.Quote(safe),
		} {
			assert.Equal(t, want, fmt.Sprintf(verb, u), verb)
		}
		assert.Equal(t, safe, fmt.Sprint(u))
	})

	t.Run("inside a struct", func(t *testing.T) {
		for _, verb := range []string{"%v", "%+v", "%#v"} {
			assert.NotContains(t, fmt.Sprintf(verb, wrapped), "secret", verb)
			assert.NotContains(t, fmt.Sprintf(verb, &wrapped), "secret", verb)
		}
	})

	t.Run("slog handlers", func(t *testing.T) {
		for name, newHandler := range map[string]func(*bytes.Buffer) slog.Handler{
			"text": func(b *bytes.Buffer) slog.Handler { return slog.NewTextHandler(b, nil) },
			"json": func(b *bytes.Buffer) slog.Handler { return slog.NewJSONHandler(b, nil) },
		} {
			var logs bytes.Buffer
			slog.New(newHandler(&logs)).Info("msg", "url", u, "ptr", &u)

			assert.NotContains(t, logs.String(), "secret", name)
			assert.Contains(t, logs.String(), safe, name)
		}
	})

	// The JSON handler marshals a struct, and marshalling keeps the raw value.
	t.Run("slog json handler does not redact inside a struct", func(t *testing.T) {
		var logs bytes.Buffer
		slog.New(slog.NewJSONHandler(&logs, nil)).Info("msg", "nested", wrapped)

		assert.Contains(t, logs.String(), "secret")
	})

	t.Run("json keeps the raw value", func(t *testing.T) {
		data, err := json.Marshal(wrapped)
		require.NoError(t, err)
		assert.JSONEq(t, `{"URL":"`+raw+`"}`, string(data))

		var decoded struct{ URL redact.SecretURL }
		require.NoError(t, json.Unmarshal(data, &decoded))
		assert.Equal(t, raw, string(decoded.URL))
	})
}
