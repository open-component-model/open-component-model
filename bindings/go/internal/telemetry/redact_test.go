package telemetry_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"ocm.software/open-component-model/bindings/go/internal/telemetry"
)

const signed = "https://user:pass@bucket.s3.amazonaws.com/blobs/sha256?X-Amz-Security-Token=secret-token&X-Amz-Signature=secret-sig#frag"

func TestRedactURL(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "signed", in: signed, want: "https://bucket.s3.amazonaws.com/blobs/sha256"},
		{name: "plain", in: "https://registry.example/v2/repo/blobs/sha256:abc", want: "https://registry.example/v2/repo/blobs/sha256:abc"},
		{name: "unparsable", in: "https://user:pass@host/%zz?token=secret-token", want: "https://host/%zz"},
		{name: "unparsable without scheme", in: "host/%zz?token=secret-token#frag", want: "host/%zz"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			r.Equal(tt.want, telemetry.RedactURL(tt.in))
		})
	}
}

func TestRedactText(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "quoted URL and URL at the end of a sentence",
			in:   fmt.Sprintf("fetch blob: Get %q: dial tcp: refused; see %s.", signed, signed),
			want: `fetch blob: Get "https://bucket.s3.amazonaws.com/blobs/sha256": dial tcp: refused; see https://bucket.s3.amazonaws.com/blobs/sha256.`,
		},
		{name: "no URL", in: "no url here", want: "no url here"},
		{name: "apostrophe in path", in: "https://example.com/a'b?token=secret", want: "https://example.com/a'b"},
		{name: "apostrophe in path of a quoted URL", in: `Get "https://example.com/a'b?token=secret": EOF`, want: `Get "https://example.com/a'b": EOF`},
		{name: "URL in single quotes", in: "get 'https://example.com/a?token=secret': EOF", want: "get 'https://example.com/a': EOF"},
		{name: "URL without query in single quotes", in: "get 'https://example.com/a': EOF", want: "get 'https://example.com/a': EOF"},
		{
			name: "URLs in single quotes joined by a comma",
			in:   "'https://a.example/x','https://user:pass@b.example/y?token=secret'",
			want: "'https://a.example/x','https://b.example/y'",
		},
		{
			name: "URLs without path in single quotes joined by a comma",
			in:   "'https://a.example','https://user:pass@b.example','https://user:pass@c.example'",
			want: "'https://a.example','https://b.example','https://c.example'",
		},
		{name: "at sign in path", in: "get https://example.com/a@v1/b: EOF", want: "get https://example.com/a@v1/b: EOF"},
		{
			name: "relative Location header that does not parse",
			in:   `Get "https://example.com/v2/x": failed to parse Location header "/v2/blobs/%zz?X-Amz-Signature=secret": parse "/v2/blobs/%zz?X-Amz-Signature=secret": invalid URL escape "%zz"`,
			want: `Get "https://example.com/v2/x": failed to parse Location header "/v2/blobs/%zz": parse "/v2/blobs/%zz": invalid URL escape "%zz"`,
		},
		{name: "relative URL without absolute URL", in: "get /a?x=1&token=secret: EOF", want: "get /a: EOF"},
		{name: "relative URL without leading slash", in: `parse "blobs/a?token=secret"`, want: `parse "blobs/a"`},
		{name: "relative URL in single quotes", in: "get '/a?token=secret': EOF", want: "get '/a': EOF"},
		{name: "relative URL with fragment", in: "get /a#token=secret: EOF", want: "get /a: EOF"},
		{name: "question and issue number", in: "is it up? see owner/repo#12, a=b", want: "is it up? see owner/repo#12, a=b"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			r.Equal(tt.want, telemetry.RedactText(tt.in))
		})
	}
}

func TestRedactReference(t *testing.T) {
	const digest = "@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "userinfo", in: "user:secret@registry.example/repo//example.org/app:1.0.0", want: "registry.example/repo//example.org/app:1.0.0"},
		{name: "userinfo with type", in: "oci::user:secret@registry.example/repo//example.org/app:1.0.0", want: "oci::registry.example/repo//example.org/app:1.0.0"},
		{name: "userinfo with versioned type", in: "OCIRepository/v1::user:secret@registry.example/repo", want: "OCIRepository/v1::registry.example/repo"},
		{name: "userinfo with scheme", in: "https://user:secret@registry.example/repo//example.org/app:1.0.0", want: "https://registry.example/repo//example.org/app:1.0.0"},
		{name: "userinfo with type and scheme", in: "oci::https://user:secret@registry.example/repo", want: "oci::https://registry.example/repo"},
		{name: "userinfo without path", in: "user:secret@registry.example:5000", want: "registry.example:5000"},
		{name: "userinfo and digest", in: "user:secret@registry.example/repo//example.org/app" + digest, want: "registry.example/repo//example.org/app" + digest},
		{name: "userinfo and IPv6 host", in: "user:secret@[::1]:5000/repo", want: "[::1]:5000/repo"},
		{name: "separators in password", in: "user:se::cr@e?t#@registry.example/repo", want: "registry.example/repo"},
		{name: "query and fragment", in: "registry.example/repo?token=secret#secret", want: "registry.example/repo"},
		{name: "query and fragment with type and scheme", in: "oci::https://registry.example/repo?token=secret#secret", want: "oci::https://registry.example/repo"},
		{name: "plain", in: "registry.example:5000/repo//example.org/app:1.0.0", want: "registry.example:5000/repo//example.org/app:1.0.0"},
		{name: "plain with digest", in: "oci::https://registry.example/repo//example.org/app:1.0.0" + digest, want: "oci::https://registry.example/repo//example.org/app:1.0.0" + digest},
		{name: "plain IPv6 host", in: "[::1]:5000/repo", want: "[::1]:5000/repo"},
		{name: "path with at sign", in: "ctf::./dir@v1/archive//example.org/app:1.0.0", want: "ctf::./dir@v1/archive//example.org/app:1.0.0"},
		{name: "file URL", in: "file:///tmp/dir@v1/archive", want: "file:///tmp/dir@v1/archive"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			r.Equal(tt.want, telemetry.RedactReference(tt.in))
		})
	}
}

func newRecorder(t *testing.T) (*sdktrace.TracerProvider, *tracetest.SpanRecorder) {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()), sdktrace.WithSpanProcessor(rec))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	return tp, rec
}

func requireNoSecret(t *testing.T, s sdktrace.ReadOnlySpan) {
	t.Helper()
	r := require.New(t)
	r.NotContains(s.Status().Description, "secret-")
	for _, kv := range s.Attributes() {
		r.NotContains(kv.Value.String(), "secret-", "attribute %s", kv.Key)
	}
	for _, ev := range s.Events() {
		for _, kv := range ev.Attributes {
			r.NotContains(kv.Value.String(), "secret-", "attribute %s of event %s", kv.Key, ev.Name)
		}
	}
}

func TestFailSpan(t *testing.T) {
	r := require.New(t)
	tp, rec := newRecorder(t)
	_, span := tp.Tracer("test").Start(t.Context(), "op")
	err := fmt.Errorf("fetch: %w", &url.Error{Op: "Get", URL: signed, Err: errors.New("refused")})
	telemetry.FailSpan(span, err)
	telemetry.FailSpan(span, nil)
	span.End()

	ended := rec.Ended()
	r.Len(ended, 1)
	requireNoSecret(t, ended[0])
	r.Equal(codes.Error, ended[0].Status().Code)
	r.Equal(`fetch: Get "https://bucket.s3.amazonaws.com/blobs/sha256": refused`, ended[0].Status().Description)
	r.Len(ended[0].Events(), 1)
	r.Contains(ended[0].Events()[0].Attributes, attribute.String("exception.type", "*fmt.wrapError"))
}

func TestFailSpan_References(t *testing.T) {
	tests := []struct {
		name string
		ref  string
		err  error
		want string
	}{
		{
			name: "whole reference and reference without type",
			ref:  "oci::user:secret-pw@registry.example/repo",
			err:  errors.New(`invalid "oci::user:secret-pw@registry.example/repo": parse "user:secret-pw@registry.example/repo"`),
			want: `invalid "oci::registry.example/repo": parse "registry.example/repo"`,
		},
		{
			name: "password escaped by quoting",
			ref:  `user:secret-"\pw@registry.example/repo`,
			err:  fmt.Errorf("invalid %q", `user:secret-"\pw@registry.example/repo`),
			want: `invalid "registry.example/repo"`,
		},
		{
			name: "digest stays",
			ref:  "@registry.example/repo",
			err:  errors.New("no app:1.0.0@sha256:abc in registry.example/repo"),
			want: "no app:1.0.0@sha256:abc in registry.example/repo",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			tp, rec := newRecorder(t)
			_, span := tp.Tracer("test").Start(t.Context(), "op")
			telemetry.FailSpan(span, tt.err, "registry.example/other", tt.ref)
			span.End()

			ended := rec.Ended()
			r.Len(ended, 1)
			requireNoSecret(t, ended[0])
			r.Equal(tt.want, ended[0].Status().Description)
		})
	}
}

func TestFailSpan_RelativeLocationHeader(t *testing.T) {
	r := require.New(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "/v2/blobs/%zz?X-Amz-Signature=secret-sig")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	t.Cleanup(srv.Close)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, nil)
	r.NoError(err)
	resp, err := srv.Client().Do(req)
	if resp != nil {
		r.NoError(resp.Body.Close())
	}
	r.ErrorContains(err, "secret-sig", "net/http quotes the Location header")

	tp, rec := newRecorder(t)
	_, span := tp.Tracer("test").Start(t.Context(), "op")
	telemetry.FailSpan(span, err)
	span.End()

	ended := rec.Ended()
	r.Len(ended, 1)
	requireNoSecret(t, ended[0])
	r.Contains(ended[0].Status().Description, `"/v2/blobs/%zz"`)
}

func TestRedactingTracerProvider(t *testing.T) {
	r := require.New(t)
	tp, rec := newRecorder(t)
	tracer := telemetry.RedactingTracerProvider(tp).Tracer("test")
	ctx, span := tracer.Start(t.Context(), "op",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attribute.String("url.full", signed), attribute.Int("n", 1)))
	r.Equal(span, trace.SpanFromContext(ctx), "context holds the wrapped span")
	span.SetAttributes(attribute.String("url.full", signed), attribute.String("note", "see "+signed))
	span.AddEvent("ev", trace.WithAttributes(attribute.String("url", signed)))
	span.RecordError(&url.Error{Op: "Get", URL: signed, Err: errors.New("refused")})
	span.SetStatus(codes.Error, "Get "+signed)
	span.End()

	ended := rec.Ended()
	r.Len(ended, 1)
	s := ended[0]
	requireNoSecret(t, s)
	r.Equal(trace.SpanKindClient, s.SpanKind())
	r.Contains(s.Attributes(), attribute.String("url.full", "https://bucket.s3.amazonaws.com/blobs/sha256"))
	r.Contains(s.Attributes(), attribute.Int("n", 1))
	r.Len(s.Events(), 2)
	r.Contains(s.Events()[1].Attributes, attribute.String("exception.type", "*url.Error"))
}

func TestRedactingTracerProvider_KeepsOptions(t *testing.T) {
	r := require.New(t)
	tp, rec := newRecorder(t)
	tracer := telemetry.RedactingTracerProvider(tp).Tracer("test")
	ctx, parent := tracer.Start(t.Context(), "parent")
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	evAt := start.Add(time.Second)
	_, span := tracer.Start(ctx, "op",
		trace.WithNewRoot(),
		trace.WithTimestamp(start),
		trace.WithAttributes(attribute.String("url.full", signed)))
	span.RecordError(&url.Error{Op: "Get", URL: signed, Err: errors.New("refused")}, trace.WithStackTrace(true))
	span.AddEvent("bare", trace.WithTimestamp(evAt))
	span.RecordError(nil)
	span.End()
	parent.End()

	ended := rec.Ended()
	r.Len(ended, 2)
	s := ended[0]
	r.Equal("op", s.Name())
	requireNoSecret(t, s)
	r.False(s.Parent().IsValid(), "span is a new root")
	r.Equal(start, s.StartTime())
	r.Len(s.Events(), 2, "RecordError(nil) adds no event")
	keys := make([]attribute.Key, 0, len(s.Events()[0].Attributes))
	for _, kv := range s.Events()[0].Attributes {
		keys = append(keys, kv.Key)
	}
	r.Contains(keys, attribute.Key("exception.stacktrace"))
	r.Equal(evAt, s.Events()[1].Time)
}
