package download

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"

	helmcredsv1 "ocm.software/open-component-model/bindings/go/helm/spec/credentials/v1"
	ocmhttp "ocm.software/open-component-model/bindings/go/http"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
)

type tlsOptions struct {
	CaCertFile  string
	CaCert      string
	Credentials *helmcredsv1.HelmHTTPCredentials
}

type tlOptionsFn func(opt *tlsOptions) *tlsOptions

func withCACertFile(caCertFile string) tlOptionsFn {
	return func(opt *tlsOptions) *tlsOptions {
		opt.CaCertFile = caCertFile
		return opt
	}
}

func withCACert(caCert string) tlOptionsFn {
	return func(opt *tlsOptions) *tlsOptions {
		opt.CaCert = caCert
		return opt
	}
}

func withCredentials(credentials *helmcredsv1.HelmHTTPCredentials) tlOptionsFn {
	return func(opt *tlsOptions) *tlsOptions {
		opt.Credentials = credentials
		return opt
	}
}

// constructTLSOptions resolves the TLS files of the helm specification and returns the path
// of the CA certificate file, written to targetDir when the certificate is given inline.
// A client certificate or key file of the credentials must exist.
func constructTLSOptions(targetDir string, opts ...tlOptionsFn) (caFilePath string, err error) {
	if targetDir == "" {
		return "", errors.New("target directory for TLS files must be specified")
	}

	opt := &tlsOptions{}
	for _, o := range opts {
		o(opt)
	}

	if opt.Credentials == nil {
		opt.Credentials = &helmcredsv1.HelmHTTPCredentials{}
	}

	var caFile *os.File

	if opt.CaCertFile != "" {
		caFilePath = opt.CaCertFile
	} else if opt.CaCert != "" {
		caFile, err = os.CreateTemp(targetDir, "caCert-*.pem")
		if err != nil {
			return "", fmt.Errorf("error creating temporary CA certificate file: %w", err)
		}
		defer func() {
			if cerr := caFile.Close(); cerr != nil {
				err = errors.Join(err, cerr)
			}
		}()
		if _, err = caFile.WriteString(opt.CaCert); err != nil {
			return "", fmt.Errorf("error writing CA certificate to temp file: %w", err)
		}
		caFilePath = caFile.Name()
	}

	// set up certFile and keyFile if they are provided in the credentials
	if opt.Credentials.CertFile != "" {
		if _, err := os.Stat(opt.Credentials.CertFile); err != nil {
			if os.IsNotExist(err) {
				return "", fmt.Errorf("certFile %q does not exist", opt.Credentials.CertFile)
			}
			return "", fmt.Errorf("certFile %q is not accessible: %w", opt.Credentials.CertFile, err)
		}
	}
	if opt.Credentials.KeyFile != "" {
		if _, err := os.Stat(opt.Credentials.KeyFile); err != nil {
			if os.IsNotExist(err) {
				return "", fmt.Errorf("keyFile %q does not exist", opt.Credentials.KeyFile)
			}
			return "", fmt.Errorf("keyFile %q is not accessible: %w", opt.Credentials.KeyFile, err)
		}
	}

	return caFilePath, nil
}

// newClient returns the HTTP client for cfg. Without a configuration, every request is
// bounded by [DefaultHTTPTimeout].
func newClient(cfg *httpv1alpha1.Config, opts ...ocmhttp.Option) *http.Client {
	if cfg == nil {
		client := ocmhttp.New(opts...)
		client.Timeout = DefaultHTTPTimeout
		return client
	}
	return ocmhttp.New(append(opts, ocmhttp.WithConfig(cfg))...)
}

// newClients builds the client for chart downloads and OCI registry access and the client
// for index.yaml. One configuration (per-host routing, timeouts), with the TLS material of
// the input or credentials overriding its own, serves the OCI registry and HTTP/S alike.
func newClients(cfg *httpv1alpha1.Config, caFile, certFile, keyFile string) (client, indexClient *http.Client, err error) {
	if client, err = overlayInputTLS(newClient(cfg), caFile, certFile, keyFile); err != nil {
		return nil, nil, err
	}
	// index.yaml is parsed, never hashed, and compresses up to ~18x.
	if indexClient, err = overlayInputTLS(newClient(cfg, ocmhttp.WithCompression()), caFile, certFile, keyFile); err != nil {
		return nil, nil, err
	}
	return client, indexClient, nil
}

// overlayInputTLS returns client with the CA and client certificate of the chart's input or
// credentials in place of those of the HTTP configuration. They are specific to the chart's
// repository and so take precedence over the global configuration, like helm's own getters,
// which replace the system roots with a configured CA file as well.
func overlayInputTLS(client *http.Client, caFile, certFile, keyFile string) (*http.Client, error) {
	var roots *x509.CertPool
	if caFile != "" {
		pemData, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("error reading CA certificate file: %w", err)
		}
		roots = x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pemData) {
			return nil, fmt.Errorf("CA certificate file %q contains no valid PEM certificate", caFile)
		}
	}
	var certs []tls.Certificate
	if certFile != "" && keyFile != "" {
		pair, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, fmt.Errorf("error loading client certificate: %w", err)
		}
		certs = []tls.Certificate{pair}
	}
	if roots == nil && certs == nil {
		return client, nil
	}
	return ocmhttp.CloneTransports(client, func(tr *http.Transport) {
		if roots != nil {
			tr.TLSClientConfig.RootCAs = roots
		}
		if certs != nil {
			tr.TLSClientConfig.Certificates = certs
		}
	})
}
