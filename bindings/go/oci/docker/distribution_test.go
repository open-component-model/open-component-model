package docker

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"testing"

	"github.com/oras-project/oras-go/v3/registry/remote/auth"
	"github.com/oras-project/oras-go/v3/registry/remote/credentials"
	"github.com/oras-project/oras-go/v3/registry/remote/errcode"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/runtime"
)

// sortedCatalogServer serves the Distribution catalog endpoint over a sorted
// repository list. It ignores n, serves pageSize entries after the last query
// parameter, and sets a Link header while more entries remain, so the test
// drives real cursor pagination.
func sortedCatalogServer(t *testing.T, repos []string, pageSize int) *httptest.Server {
	t.Helper()
	sorted := append([]string(nil), repos...)
	sort.Strings(sorted)

	mux := http.NewServeMux()
	mux.HandleFunc("/v2/_catalog", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		last := r.URL.Query().Get("last")
		start := sort.Search(len(sorted), func(i int) bool { return sorted[i] > last })
		end := min(start+pageSize, len(sorted))
		page := sorted[start:end]
		if end < len(sorted) && len(page) > 0 {
			next := fmt.Sprintf("/v2/_catalog?n=%d&last=%s", pageSize, url.QueryEscape(page[len(page)-1]))
			w.Header().Set("Link", fmt.Sprintf("<%s>; rel=\"next\"", next))
		}
		writeCatalogPage(w, page)
	})
	return httptest.NewServer(mux)
}

// writeCatalogPage runs in the HTTP handler goroutine, where FailNow is unsafe.
// It reports a marshaling failure as HTTP 500, which fails the client call in
// the test goroutine.
func writeCatalogPage(w http.ResponseWriter, repos []string) {
	body, err := json.Marshal(struct {
		Repositories []string `json:"repositories"`
	}{Repositories: repos}, runtime.JSONOptions)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_, _ = w.Write(body)
}

func TestDistributionCatalog_ListComponentsAcrossPages(t *testing.T) {
	// The server sorts these. With a small page size the matching block spans
	// several pages, so the test drives cursor pagination and the early stop
	// once the scan passes the block.
	repos := []string{
		"component-descriptors/componentB",
		"component-descriptors/componentA",
		"component-descriptors/componentD",
		"component-descriptors/componentC",
		"my/sub/component-descriptors/after-the-block",
		"not-a-component",
	}
	srv := sortedCatalogServer(t, repos, 2)
	defer srv.Close()

	catalog, err := NewDistributionCatalog(CatalogOptions{
		Host:      strings.TrimPrefix(srv.URL, "http://"),
		PlainHTTP: true,
	})
	require.NoError(t, err)

	lister := NewComponentLister(catalog, "")

	var result []string
	err = lister.ListComponents(t.Context(), "", func(names []string) error {
		result = append(result, names...)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"componentA", "componentB", "componentC", "componentD"}, result)
}

func TestDistributionCatalog_SubPathStripping(t *testing.T) {
	repos := []string{
		"component-descriptors/componentB",
		"my/sub/component-descriptors/componentA",
		"my/sub/component-descriptors/componentC",
		"other/component-descriptors/after-the-block",
	}
	srv := sortedCatalogServer(t, repos, 2)
	defer srv.Close()

	catalog, err := NewDistributionCatalog(CatalogOptions{
		Host:      strings.TrimPrefix(srv.URL, "http://"),
		PlainHTTP: true,
	})
	require.NoError(t, err)

	lister := NewComponentLister(catalog, "my/sub")

	var result []string
	err = lister.ListComponents(t.Context(), "", func(names []string) error {
		result = append(result, names...)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"componentA", "componentC"}, result)
}

func TestDistributionCatalog_NotFoundMapsToUnsupported(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer srv.Close()

	catalog, err := NewDistributionCatalog(CatalogOptions{
		Host:      strings.TrimPrefix(srv.URL, "http://"),
		PlainHTTP: true,
	})
	require.NoError(t, err)

	err = catalog.Repositories(t.Context(), "", func(repos []string) error { return nil })
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrCatalogUnsupported, "expected ErrCatalogUnsupported, got: %v", err)
}

func TestDistributionCatalog_CallbackErrorIsNotCatalogUnsupported(t *testing.T) {
	srv := sortedCatalogServer(t, []string{"component-descriptors/componentA"}, 100)
	defer srv.Close()

	catalog, err := NewDistributionCatalog(CatalogOptions{
		Host:      strings.TrimPrefix(srv.URL, "http://"),
		PlainHTTP: true,
	})
	require.NoError(t, err)

	// A callback that fails with a not-found error must surface as the
	// callback's own error, not as ErrCatalogUnsupported.
	sentinel := errors.New("callback failed")
	err = catalog.Repositories(t.Context(), "", func(repos []string) error {
		return errors.Join(sentinel, &errcode.ErrorResponse{StatusCode: http.StatusNotFound})
	})
	require.Error(t, err)
	require.ErrorIs(t, err, sentinel)
	assert.NotErrorIs(t, err, ErrCatalogUnsupported)
}

func TestDistributionCatalog_UsesHTTPClientWhenNoAuthClient(t *testing.T) {
	var count int
	srv := sortedCatalogServer(t, []string{"component-descriptors/componentA"}, 100)
	defer srv.Close()

	// A custom client with a counting transport proves the catalog uses the
	// provided HTTP client rather than the ORAS default when no auth client is
	// given.
	httpClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		count++
		return http.DefaultTransport.RoundTrip(req)
	})}

	catalog, err := NewDistributionCatalog(CatalogOptions{
		Host:       strings.TrimPrefix(srv.URL, "http://"),
		PlainHTTP:  true,
		HTTPClient: httpClient,
	})
	require.NoError(t, err)

	require.NoError(t, catalog.Repositories(t.Context(), "", func(repos []string) error { return nil }))
	assert.Positive(t, count, "the provided HTTP client must be used")
}

// roundTripFunc adapts a function to http.RoundTripper.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestDistributionCatalog_DoesNotMutateCallerAuthClient(t *testing.T) {
	srv := sortedCatalogServer(t, []string{"component-descriptors/componentA"}, 100)
	defer srv.Close()

	// The caller owns this auth client and leaves Client nil. The catalog must
	// use it as is and must not modify the caller's instance.
	authClient := &auth.Client{}
	httpClient := &http.Client{}

	catalog, err := NewDistributionCatalog(CatalogOptions{
		Host:       strings.TrimPrefix(srv.URL, "http://"),
		PlainHTTP:  true,
		AuthClient: authClient,
		HTTPClient: httpClient,
	})
	require.NoError(t, err)
	require.NotNil(t, catalog)

	assert.Nil(t, authClient.Client, "the caller's auth client must not be modified")
}

// TestDistributionCatalog_DoesNotSendPageSize verifies that the catalog request
// carries no "n" query parameter. A registry with a catalog.maxentries below a
// fixed page size answers 400 PAGINATION_NUMBER_INVALID when "n" exceeds it, so
// the client must let the registry pick the page size.
func TestDistributionCatalog_DoesNotSendPageSize(t *testing.T) {
	var sawN bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("n") {
			sawN = true
		}
		w.Header().Set("Content-Type", "application/json")
		writeCatalogPage(w, []string{"component-descriptors/componentA"})
	}))
	defer srv.Close()

	catalog, err := NewDistributionCatalog(CatalogOptions{
		Host:      strings.TrimPrefix(srv.URL, "http://"),
		PlainHTTP: true,
	})
	require.NoError(t, err)

	require.NoError(t, catalog.Repositories(t.Context(), "", func(repos []string) error { return nil }))
	assert.False(t, sawN, "the catalog request must not send an n query parameter")
}

// paginationRejectingServer answers 400 PAGINATION_NUMBER_INVALID whenever the
// request carries an "n" query parameter, like a registry whose
// catalog.maxentries is below the requested page size. Without "n" it serves a
// normal, cursor-paginated catalog.
func paginationRejectingServer(t *testing.T, repos []string, pageSize int) *httptest.Server {
	t.Helper()
	sorted := append([]string(nil), repos...)
	sort.Strings(sorted)
	mux := http.NewServeMux()
	mux.HandleFunc("/v2/_catalog", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("n") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"errors":[{"code":"PAGINATION_NUMBER_INVALID","message":"invalid page size"}]}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		last := r.URL.Query().Get("last")
		start := sort.Search(len(sorted), func(i int) bool { return sorted[i] > last })
		end := min(start+pageSize, len(sorted))
		page := sorted[start:end]
		if end < len(sorted) && len(page) > 0 {
			next := fmt.Sprintf("/v2/_catalog?last=%s", url.QueryEscape(page[len(page)-1]))
			w.Header().Set("Link", fmt.Sprintf("<%s>; rel=\"next\"", next))
		}
		writeCatalogPage(w, page)
	})
	return httptest.NewServer(mux)
}

// TestDistributionCatalog_WorksWhenRegistryRejectsPageSize proves that a
// registry which rejects a page size still lists successfully, because the
// client never sends one.
func TestDistributionCatalog_WorksWhenRegistryRejectsPageSize(t *testing.T) {
	repos := []string{
		"component-descriptors/componentA",
		"component-descriptors/componentB",
		"component-descriptors/componentC",
		"zzz/after-the-block",
	}
	srv := paginationRejectingServer(t, repos, 2)
	defer srv.Close()

	catalog, err := NewDistributionCatalog(CatalogOptions{
		Host:      strings.TrimPrefix(srv.URL, "http://"),
		PlainHTTP: true,
	})
	require.NoError(t, err)

	lister := NewComponentLister(catalog, "")
	var result []string
	require.NoError(t, lister.ListComponents(t.Context(), "", func(names []string) error {
		result = append(result, names...)
		return nil
	}))
	assert.Equal(t, []string{"componentA", "componentB", "componentC"}, result)
}

// TestDistributionCatalog_BadRequestWithoutCursorIsNotReportedAsCursor checks
// that a plain HTTP 400 (no "last" cursor on the failing request) is reported
// as a bad request, not as a rejected cursor.
func TestDistributionCatalog_BadRequestWithoutCursorIsNotReportedAsCursor(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"errors":[{"code":"PAGINATION_NUMBER_INVALID","message":"invalid page cursor"}]}`))
	}))
	defer srv.Close()

	catalog, err := NewDistributionCatalog(CatalogOptions{
		Host:      strings.TrimPrefix(srv.URL, "http://"),
		PlainHTTP: true,
	})
	require.NoError(t, err)

	err = catalog.Repositories(t.Context(), "", func(repos []string) error { return nil })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the registry rejected the catalog request (HTTP 400)")
	assert.NotContains(t, err.Error(), "rejected the catalog cursor")
}

// tokenFailingServer answers the catalog with a Bearer challenge whose realm is
// its own /token endpoint, and answers /token with tokenStatus and tokenBody.
// The catalog itself is never reached with a token.
func tokenFailingServer(t *testing.T, tokenStatus int, tokenBody string) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/v2/_catalog", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm=%q,service="test-registry"`, srv.URL+"/token"))
		w.WriteHeader(http.StatusUnauthorized)
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(tokenStatus)
		_, _ = w.Write([]byte(tokenBody))
	})
	srv = httptest.NewServer(mux)
	return srv
}

func TestDistributionCatalog_TokenEndpointErrorsAreNotCatalogErrors(t *testing.T) {
	tests := []struct {
		name        string
		tokenStatus int
		tokenBody   string
	}{
		{name: "token endpoint 404", tokenStatus: http.StatusNotFound},
		{
			name:        "token endpoint 400",
			tokenStatus: http.StatusBadRequest,
			tokenBody:   `{"errors":[{"code":"DENIED","message":"bad token request"}]}`,
		},
		{
			name:        "token endpoint 403 with UNSUPPORTED",
			tokenStatus: http.StatusForbidden,
			tokenBody:   `{"errors":[{"code":"UNSUPPORTED","message":"token service failure"}]}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := tokenFailingServer(t, tt.tokenStatus, tt.tokenBody)
			defer srv.Close()
			host := strings.TrimPrefix(srv.URL, "http://")

			authClient := &auth.Client{
				Client: &http.Client{},
				CredentialFunc: credentials.StaticCredentialFunc(host, credentials.Credential{
					Username: "user",
					Password: "password",
				}),
			}
			catalog, err := NewDistributionCatalog(CatalogOptions{
				Host:       host,
				PlainHTTP:  true,
				AuthClient: authClient,
			})
			require.NoError(t, err)

			err = catalog.Repositories(t.Context(), "", func(repos []string) error { return nil })
			require.Error(t, err)
			require.NotErrorIs(t, err, ErrCatalogUnsupported)
			assert.Contains(t, err.Error(), "failed to list repositories")
			assert.NotContains(t, err.Error(), "rejected the catalog")
		})
	}
}

func TestDistributionCatalog_UnsupportedCodeMapsToUnsupported(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{
			name:   "405 with UNSUPPORTED",
			status: http.StatusMethodNotAllowed,
			body:   `{"errors":[{"code":"UNSUPPORTED","message":"catalog disabled"}]}`,
		},
		{
			name:   "405 with UNSUPPORTED among several errors",
			status: http.StatusMethodNotAllowed,
			body:   `{"errors":[{"code":"DENIED","message":"denied"},{"code":"UNSUPPORTED","message":"catalog disabled"}]}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()

			catalog, err := NewDistributionCatalog(CatalogOptions{
				Host:      strings.TrimPrefix(srv.URL, "http://"),
				PlainHTTP: true,
			})
			require.NoError(t, err)

			err = catalog.Repositories(t.Context(), "", func(repos []string) error { return nil })
			require.ErrorIs(t, err, ErrCatalogUnsupported)
		})
	}
}

func TestDistributionCatalog_BadRequestOnLaterPageNamesItsCursor(t *testing.T) {
	const cursor = "component-descriptors/componentA"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Has("last") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"errors":[{"code":"PAGINATION_NUMBER_INVALID","message":"invalid cursor"}]}`))
			return
		}
		w.Header().Set("Link", fmt.Sprintf("</v2/_catalog?last=%s>; rel=\"next\"", url.QueryEscape(cursor)))
		writeCatalogPage(w, []string{cursor})
	}))
	defer srv.Close()

	catalog, err := NewDistributionCatalog(CatalogOptions{
		Host:      strings.TrimPrefix(srv.URL, "http://"),
		PlainHTTP: true,
	})
	require.NoError(t, err)

	var pages int
	err = catalog.Repositories(t.Context(), "", func(repos []string) error {
		pages++
		return nil
	})
	require.Error(t, err)
	assert.Equal(t, 1, pages)
	assert.Contains(t, err.Error(), fmt.Sprintf("the registry rejected the catalog cursor %q", cursor))
}

func TestDistributionCatalog_BadRequestOnStartCursorNamesIt(t *testing.T) {
	const cursor = "my/sub/component-descriptors/"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"errors":[{"code":"PAGINATION_NUMBER_INVALID","message":"invalid cursor"}]}`))
	}))
	defer srv.Close()

	catalog, err := NewDistributionCatalog(CatalogOptions{
		Host:      strings.TrimPrefix(srv.URL, "http://"),
		PlainHTTP: true,
	})
	require.NoError(t, err)

	err = catalog.Repositories(t.Context(), cursor, func(repos []string) error { return nil })
	require.Error(t, err)
	assert.Contains(t, err.Error(), fmt.Sprintf("the registry rejected the catalog cursor %q", cursor))
}

func TestDistributionCatalog_AuthClientTakesPrecedenceOverHTTPClient(t *testing.T) {
	srv := sortedCatalogServer(t, []string{"component-descriptors/componentA"}, 100)
	defer srv.Close()

	var authCount, httpCount int
	authClient := &auth.Client{Client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		authCount++
		return http.DefaultTransport.RoundTrip(req)
	})}}
	httpClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		httpCount++
		return http.DefaultTransport.RoundTrip(req)
	})}

	catalog, err := NewDistributionCatalog(CatalogOptions{
		Host:       strings.TrimPrefix(srv.URL, "http://"),
		PlainHTTP:  true,
		AuthClient: authClient,
		HTTPClient: httpClient,
	})
	require.NoError(t, err)

	require.NoError(t, catalog.Repositories(t.Context(), "", func(repos []string) error { return nil }))
	assert.Positive(t, authCount, "requests must go through the auth client")
	assert.Zero(t, httpCount, "the HTTP client must not be used when an auth client is set")
}

func TestDistributionCatalog_ListComponentsReturnsCallbackErrorAsIs(t *testing.T) {
	tests := []struct {
		name     string
		sentinel error
	}{
		{name: "own sentinel", sentinel: errors.New("callback failed")},
		{name: "scan limit sentinel", sentinel: ErrCatalogScanLimit},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := sortedCatalogServer(t, []string{"component-descriptors/componentA"}, 100)
			defer srv.Close()

			catalog, err := NewDistributionCatalog(CatalogOptions{
				Host:      strings.TrimPrefix(srv.URL, "http://"),
				PlainHTTP: true,
			})
			require.NoError(t, err)

			err = NewComponentLister(catalog, "").ListComponents(t.Context(), "", func(names []string) error {
				return tt.sentinel
			})
			require.Same(t, tt.sentinel, err)
		})
	}
}

// TestDistributionCatalog_LinkWithOtherPathKeepsCatalogErrors follows an
// absolute same-origin Link whose path is not /v2/_catalog. ORAS accepts it,
// so an error on that page is still an answer from the catalog.
func TestDistributionCatalog_LinkWithOtherPathKeepsCatalogErrors(t *testing.T) {
	const cursor = "component-descriptors/a"
	tests := []struct {
		name        string
		status      int
		body        string
		unsupported bool
	}{
		{
			name:   "400 names the cursor",
			status: http.StatusBadRequest,
			body:   `{"errors":[{"code":"PAGINATION_NUMBER_INVALID","message":"invalid cursor"}]}`,
		},
		{name: "404 is unsupported", status: http.StatusNotFound, unsupported: true},
		{
			name:        "405 with UNSUPPORTED is unsupported",
			status:      http.StatusMethodNotAllowed,
			body:        `{"errors":[{"code":"UNSUPPORTED","message":"catalog disabled"}]}`,
			unsupported: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var srv *httptest.Server
			mux := http.NewServeMux()
			mux.HandleFunc("/v2/_catalog", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				next := fmt.Sprintf("%s/proxy/v2/_catalog?last=%s", srv.URL, url.QueryEscape(cursor))
				w.Header().Set("Link", fmt.Sprintf("<%s>; rel=\"next\"", next))
				writeCatalogPage(w, []string{cursor})
			})
			mux.HandleFunc("/proxy/v2/_catalog", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			})
			srv = httptest.NewServer(mux)
			defer srv.Close()

			catalog, err := NewDistributionCatalog(CatalogOptions{
				Host:      strings.TrimPrefix(srv.URL, "http://"),
				PlainHTTP: true,
			})
			require.NoError(t, err)

			var pages int
			err = catalog.Repositories(t.Context(), "", func(repos []string) error {
				pages++
				return nil
			})
			require.Error(t, err)
			assert.Equal(t, 1, pages)
			if tt.unsupported {
				assert.ErrorIs(t, err, ErrCatalogUnsupported)
				return
			}
			require.NotErrorIs(t, err, ErrCatalogUnsupported)
			assert.Contains(t, err.Error(), fmt.Sprintf("the registry rejected the catalog cursor %q", cursor))
		})
	}
}

// TestDistributionCatalog_TokenServiceAtCatalogPathIsNotCatalogError uses a
// token service on another origin (same hostname, other port, which ORAS
// allows as a realm) whose path is /v2/_catalog. Its errors arrive through the
// auth client and must not be read as catalog answers.
func TestDistributionCatalog_TokenServiceAtCatalogPathIsNotCatalogError(t *testing.T) {
	tests := []struct {
		name        string
		tokenStatus int
		tokenBody   string
	}{
		{name: "token service 404", tokenStatus: http.StatusNotFound},
		{
			name:        "token service 400",
			tokenStatus: http.StatusBadRequest,
			tokenBody:   `{"errors":[{"code":"DENIED","message":"bad token request"}]}`,
		},
		{
			name:        "token service 403 with UNSUPPORTED",
			tokenStatus: http.StatusForbidden,
			tokenBody:   `{"errors":[{"code":"UNSUPPORTED","message":"token service failure"}]}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var tokenRequests int
			tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v2/_catalog" {
					http.Error(w, "unexpected path", http.StatusInternalServerError)
					return
				}
				tokenRequests++
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.tokenStatus)
				_, _ = w.Write([]byte(tt.tokenBody))
			}))
			defer tokenSrv.Close()

			registrySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm=%q,service="x"`, tokenSrv.URL+"/v2/_catalog"))
				w.WriteHeader(http.StatusUnauthorized)
			}))
			defer registrySrv.Close()
			host := strings.TrimPrefix(registrySrv.URL, "http://")

			authClient := &auth.Client{
				Client: &http.Client{},
				CredentialFunc: credentials.StaticCredentialFunc(host, credentials.Credential{
					Username: "user",
					Password: "password",
				}),
			}
			catalog, err := NewDistributionCatalog(CatalogOptions{
				Host:       host,
				PlainHTTP:  true,
				AuthClient: authClient,
			})
			require.NoError(t, err)

			err = catalog.Repositories(t.Context(), "", func(repos []string) error { return nil })
			require.Error(t, err)
			require.Positive(t, tokenRequests, "the token service must be reached")
			require.NotErrorIs(t, err, ErrCatalogUnsupported)
			var errResp *errcode.ErrorResponse
			require.ErrorAs(t, err, &errResp, "callers must still reach the token ErrorResponse")
			assert.Equal(t, "/v2/_catalog", errResp.URL.Path)
			assert.Contains(t, err.Error(), "failed to list repositories")
			assert.NotContains(t, err.Error(), "rejected the catalog")
		})
	}
}

func TestDistributionCatalog_CanceledContextIsNotCatalogError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer srv.Close()

	catalog, err := NewDistributionCatalog(CatalogOptions{
		Host:      strings.TrimPrefix(srv.URL, "http://"),
		PlainHTTP: true,
	})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err = catalog.Repositories(ctx, "", func(repos []string) error { return nil })
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, ErrCatalogUnsupported)
	assert.Contains(t, err.Error(), "failed to list repositories")
}
