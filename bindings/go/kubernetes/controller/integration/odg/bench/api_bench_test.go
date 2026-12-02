package bench

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/apiv2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scanners"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/service"
	"ocm.software/open-component-model/bindings/go/triage"
)

// apiClients is the number of clients that call the API at the same time.
const apiClients = 50

// B16: 50 concurrent clients on three reads of /api/v2, each through HTTP and the
// handlers, the services and the store, as the anonymous administrator:
//
//   - queryFindings: a page of 500 findings of the scan policy that selects half of the
//     inventory, as the aggregated API server reads them;
//   - listResourceReports: a page of 500 reports of the namespace that policy is in, as
//     `kubectl get resourcereports -n` reads them;
//   - listScanPolicies: the policies of the cluster that changed since a revision, as
//     the poller of the controller reads them.
//
// Budget: p95 at most 150 ms each.
func BenchmarkAPI(b *testing.B) {
	scale := tier(b)
	db, data := seeded(b, scale)

	registry, err := scanners.New(nil, &http.Client{})
	require.NoError(b, err)
	// The policy in force is read once, as the runtime of the service caches it.
	policy := sync.OnceValues(func() (triage.Policy, error) { return db.Store.ActiveTriagePolicy(context.Background()) })
	services, err := service.New(service.Options{
		Store: db.Store, Scanners: registry,
		TriagePolicy: func(context.Context) (triage.Policy, error) { return policy() },
	})
	require.NoError(b, err)
	api, err := apiv2.NewAPI(apiv2.Options{Services: services, AuthDisabled: true})
	require.NoError(b, err)
	server := httptest.NewServer(api.Handler())
	b.Cleanup(server.Close)
	client := &http.Client{
		Timeout:   time.Minute,
		Transport: &http.Transport{MaxIdleConns: apiClients, MaxIdleConnsPerHost: apiClients, MaxConnsPerHost: apiClients},
	}
	b.Cleanup(client.CloseIdleConnections)

	for _, c := range []struct {
		name, method, path, body string
		// entries is the member of the answer that holds the page, and how many entries
		// the page has.
		entries string
		want    int
	}{
		{
			name: "queryFindings", method: http.MethodPost, path: "/api/v2/findings/query",
			body: `{"policy_id":"` + data.BigPolicy + `","page_size":500}`, entries: `"key":`, want: 500,
		},
		{
			name: "listResourceReports", method: http.MethodGet,
			path: "/api/v2/resource-reports?origin_cluster=bench&origin_namespace=t0&page_size=500", entries: `"policy_id":`, want: 500,
		},
		{
			name: "listScanPolicies", method: http.MethodGet,
			path: "/api/v2/scan-policies?origin_cluster=bench&since_revision=0&page_size=500", entries: `"generation":`, want: 0,
		},
	} {
		b.Run(c.name, func(b *testing.B) {
			call := func() (time.Duration, error) {
				var body io.Reader
				if c.body != "" {
					body = strings.NewReader(c.body)
				}
				req, err := http.NewRequestWithContext(b.Context(), c.method, server.URL+c.path, body)
				if err != nil {
					return 0, err
				}
				start := time.Now()
				resp, err := client.Do(req)
				if err != nil {
					return 0, err
				}
				answer, err := io.ReadAll(resp.Body)
				elapsed := time.Since(start)
				if closeErr := resp.Body.Close(); err == nil {
					err = closeErr
				}
				if err != nil {
					return 0, err
				}
				if resp.StatusCode != http.StatusOK {
					return 0, fmt.Errorf("status %d: %s", resp.StatusCode, answer)
				}
				if got := strings.Count(string(answer), c.entries); got != c.want {
					return 0, fmt.Errorf("%d entries in the page, want %d", got, c.want)
				}
				return elapsed, nil
			}
			// One request before the clock starts: connections and plans are warm, and
			// a request that cannot be served fails here.
			_, err := call()
			require.NoError(b, err)

			var (
				next      atomic.Int64
				wg        sync.WaitGroup
				mu        sync.Mutex
				latencies []time.Duration
				failed    error
			)
			b.ResetTimer()
			for range apiClients {
				wg.Go(func() {
					var own []time.Duration
					var err error
					for err == nil && next.Add(1) <= int64(b.N) {
						var elapsed time.Duration
						if elapsed, err = call(); err == nil {
							own = append(own, elapsed)
						}
					}
					mu.Lock()
					defer mu.Unlock()
					latencies = append(latencies, own...)
					if err != nil && failed == nil {
						failed = err
					}
				})
			}
			wg.Wait()
			b.StopTimer()
			require.NoError(b, failed)
			require.NotEmpty(b, latencies)
			slices.Sort(latencies)
			b.ReportMetric(float64(latencies[len(latencies)*95/100].Microseconds())/1000, "p95-ms")
			b.ReportMetric(float64(latencies[len(latencies)/2].Microseconds())/1000, "p50-ms")
			b.ReportMetric(float64(len(latencies))/b.Elapsed().Seconds(), "req/s")
		})
	}
}
