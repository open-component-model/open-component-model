package scanners

import (
	"net/http"
	"slices"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	typesv1 "ocm.software/open-component-model/bindings/go/configuration/types/v1"
	httpclient "ocm.software/open-component-model/bindings/go/http"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/telemetry"
)

// UserAgent is the User-Agent of the requests to scanner services.
const UserAgent = "ocm-odg"

// NewHTTPClient returns the HTTP client every connection to a scanner service uses.
//
//   - TLS trust and the timeouts of connecting (dial, TLS handshake) per scanner host
//     come from the http.config.ocm.software entries of cfg.
//   - Every request gets a connection of its own (no keep-alive), so that a Kubernetes
//     Service in front of several scanner replicas spreads the scans over them.
//   - It speaks HTTP/1.1 only. Under HTTP/2 a connection per request holds only for
//     requests that do not overlap; overlapping uploads, which are streamed and cannot
//     be replayed, fail sporadically with "cannot rewind body after connection loss".
//   - It does not retry: an upload cannot be repeated by the transport, and whether a
//     scan is repeated is the decision of the dispatcher.
//   - Two timeouts of http.config do not apply to it, the overall timeout and
//     responseHeaderTimeout: a scanner answers a scan when it is done, minutes after
//     the request was written, and a request cut off by the transport looks like a
//     scanner that did not answer, which the dispatcher repeats without end. What
//     bounds a scan is the context of its request: the timeout of the scanner in
//     scan.config.ocm.software.
//   - Its requests are traced.
func NewHTTPClient(cfg *genericv1.Config) (*http.Client, error) {
	resolved, err := httpv1alpha1.ResolveHTTPConfig(cfg)
	if err != nil {
		return nil, err
	}
	httpConfig := resolved.DeepCopy()
	httpConfig.Timeout = typesv1.NewDuration(0)
	for _, host := range httpConfig.Hosts {
		if host != nil {
			host.Timeout = nil
		}
	}

	// The transports are cloned before they are wrapped: CloneTransports only knows the
	// round trippers of the http binding.
	client, err := httpclient.CloneTransports(httpclient.NewClient(httpConfig), func(t *http.Transport) {
		t.DisableKeepAlives = true
		t.ResponseHeaderTimeout = 0
		protocols := new(http.Protocols)
		protocols.SetHTTP1(true)
		t.Protocols = protocols
		t.TLSClientConfig.NextProtos = slices.DeleteFunc(slices.Clone(t.TLSClientConfig.NextProtos), func(p string) bool { return p == "h2" })
	})
	if err != nil {
		return nil, err
	}
	client.Transport = telemetry.Transport(client.Transport)
	return client, nil
}
