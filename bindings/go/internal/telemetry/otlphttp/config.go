package otlphttp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/http/httpguts"
)

const (
	envPrefix       = "OTEL_EXPORTER_OTLP_"
	envTracesPrefix = envPrefix + "TRACES_"

	// defaultTimeout is the default of the OTLP exporter specification.
	defaultTimeout = 10 * time.Second

	protocolHTTPProtobuf = "http/protobuf"
)

// Config says where and how [Client] sends spans.
type Config struct {
	// Endpoint is the full URL that receives the spans, path included.
	Endpoint *url.URL
	// Headers are sent with every request. They may hold credentials.
	Headers http.Header
	// CAFile is a PEM file with CAs to trust in addition to the system ones.
	CAFile string
	// ClientCertFile and ClientKeyFile are the PEM files for mTLS.
	ClientCertFile string
	ClientKeyFile  string
	// Timeout limits one upload including its retries. Zero means no limit.
	Timeout time.Duration
	// Gzip compresses the request body.
	Gzip bool
}

// ConfigFromEnv reads the OTEL_EXPORTER_OTLP_* variables, see the package
// documentation. All invalid variables are reported in one error.
func ConfigFromEnv(ctx context.Context) (Config, error) {
	var cfg Config
	var errs []error
	var err error

	if cfg.Endpoint, err = endpointFromEnv(); err != nil {
		errs = append(errs, err)
	}

	name, value := lookup("HEADERS")
	if cfg.Headers, err = parseHeaders(name, value); err != nil {
		errs = append(errs, err)
	}

	_, cfg.CAFile = lookup("CERTIFICATE")
	_, cfg.ClientCertFile = lookup("CLIENT_CERTIFICATE")
	_, cfg.ClientKeyFile = lookup("CLIENT_KEY")

	cfg.Timeout = defaultTimeout
	if name, value := lookup("TIMEOUT"); value != "" {
		ms, err := strconv.ParseUint(value, 10, 31)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s must be a number of milliseconds", name))
		}
		cfg.Timeout = time.Duration(ms) * time.Millisecond
	}

	switch name, value := lookup("COMPRESSION"); strings.ToLower(value) {
	case "", "none":
	case "gzip":
		cfg.Gzip = true
	default:
		errs = append(errs, fmt.Errorf(`%s must be "gzip" or "none"`, name))
	}

	// Many environments set the protocol for other programs, and most
	// collectors accept protobuf over HTTP as well, so try it anyway.
	if name, value := lookup("PROTOCOL"); value != "" && value != protocolHTTPProtobuf {
		slog.WarnContext(ctx, "unsupported OTLP protocol, using "+protocolHTTPProtobuf,
			slog.String("variable", name), slog.String("value", value))
	}

	if err := errors.Join(errs...); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// lookup returns the traces variable for key when it is set, else the general
// one, together with its name for messages. The specification treats an empty
// variable as unset.
func lookup(key string) (name, value string) {
	for _, prefix := range []string{envTracesPrefix, envPrefix} {
		if v := strings.TrimSpace(os.Getenv(prefix + key)); v != "" {
			return prefix + key, v
		}
	}
	return envPrefix + key, ""
}

// endpointFromEnv returns the URL to send to. The traces endpoint is used as it
// is, the general one is a base URL that gets the path of the traces signal.
func endpointFromEnv() (*url.URL, error) {
	name, value := lookup("ENDPOINT")
	u, err := url.Parse(value)
	// The parse error quotes the URL, which may hold a credential.
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("%s must be a URL such as https://collector.example.com:4318", name)
	}
	u.User, u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = nil, "", false, "", ""

	if name == envPrefix+"ENDPOINT" {
		return u.JoinPath("v1", "traces"), nil
	}
	if u.Path == "" {
		u.Path = "/"
	}
	return u, nil
}

// parseHeaders parses comma-separated name=value pairs with URL-encoded values.
// Errors name an entry by its position, because the entry may be a credential.
func parseHeaders(variable, value string) (http.Header, error) {
	headers := http.Header{}
	if value == "" {
		return headers, nil
	}
	var errs []error
	for i, entry := range strings.Split(value, ",") {
		if strings.TrimSpace(entry) == "" {
			continue
		}
		name, raw, found := strings.Cut(entry, "=")
		name = strings.TrimSpace(name)
		decoded, err := url.PathUnescape(strings.TrimSpace(raw))
		if !found || err != nil || !httpguts.ValidHeaderFieldName(name) || !httpguts.ValidHeaderFieldValue(decoded) {
			errs = append(errs, fmt.Errorf("%s: entry %d is not a valid name=value pair with a URL-encoded value", variable, i+1))
			continue
		}
		headers.Set(name, decoded)
	}
	return headers, errors.Join(errs...)
}
