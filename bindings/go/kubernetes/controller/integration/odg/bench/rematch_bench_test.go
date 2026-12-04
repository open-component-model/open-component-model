package bench

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json/v2"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/dispatch"
	odgserver "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/server"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/service"
)

// The shape of B14: two dispatcher processes with sixteen workers each.
const (
	waveDispatchers = 2
	waveWorkers     = 16
	// waveTimeout bounds one wave: a wave that does not end is a failure, not a hang.
	waveTimeout = 30 * time.Minute
)

// seededScanner is the scanner of the seeded inventory as a scanner service would run
// it: for an artifact it reports what the seed stored as the artifact's last report, so
// committing its report changes nothing.
type seededScanner struct {
	data  Dataset
	scans atomic.Int64
}

func (s *seededScanner) Capabilities(context.Context) (scan.Capabilities, error) {
	return scan.Capabilities{
		Name: Scanner, Version: "0.76.2", DBUpdatedAt: s.data.SeededAt.Add(-6 * time.Hour),
		FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
	}, nil
}

func (s *seededScanner) Scan(_ context.Context, req scan.Request) (*scan.Report, error) {
	artifact, err := strconv.ParseInt(strings.TrimPrefix(req.Resource.Digest, "sha256:"), 16, 64)
	if err != nil || artifact < 1 || int(artifact) > s.data.Artifacts {
		return nil, fmt.Errorf("the request names no artifact of the inventory: digest %q", req.Resource.Digest)
	}
	if req.Target.Kind != scan.TargetKindSBOM {
		return nil, fmt.Errorf("%w: a wave matches stored sboms, the request has a target of kind %q", scan.ErrUnsupported, req.Target.Kind)
	}
	s.scans.Add(1)
	return s.data.Report(int(artifact)), nil
}

// storeSBOMs gives every artifact of the inventory the SBOMs its scanner would have
// stored with the first scan: one per platform of its seeded report, with the number of
// its components beside it as the store writes it. The seed stores none; a match task
// needs them. The inventory holds a component: one that holds none is not matched
// before the scanner has been asked about the content once more, which is not what a
// wave in the steady state does.
func storeSBOMs(tb testing.TB, db *storetest.DB) {
	tb.Helper()
	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	_, err := zw.Write([]byte(`{"bomFormat":"CycloneDX","specVersion":"1.6","version":1,"components":[{"type":"library","name":"openssl","version":"3.0.0"}]}`))
	require.NoError(tb, err)
	require.NoError(tb, zw.Close())
	db.Exec(tb, `INSERT INTO artifact_sboms (artifact_id, source, platform, format, content, components)
		SELECT id, $1, 'linux/amd64', 'cyclonedx', $2, 1 FROM artifacts ON CONFLICT DO NOTHING`, Scanner, compressed.Bytes())
	db.Exec(tb, `INSERT INTO artifact_sboms (artifact_id, source, platform, format, content, components)
		SELECT id, $1, 'linux/arm64', 'cyclonedx', $2, 1 FROM artifacts WHERE id % $3 = 0 ON CONFLICT DO NOTHING`,
		Scanner, compressed.Bytes(), twoPlatformsEvery)
}

// dispatcherConfig writes the OCM configuration of a dispatcher process for the database
// and the scanner of the benchmark, and returns its path.
func dispatcherConfig(tb testing.TB, db *storetest.DB, scannerURL string) string {
	tb.Helper()
	type entry = map[string]any
	document := entry{"type": "generic.config.ocm.software/v1", "configurations": []entry{
		{
			"type":     "odg.config.ocm.software/v1alpha1",
			"roles":    []string{string(odgv1alpha1.RoleDispatcher)},
			"server":   entry{"bindAddress": "127.0.0.1:0", "shutdownGrace": "20s"},
			"database": entry{"host": db.Config.Host, "port": db.Config.Port, "name": db.Config.Database, "sslMode": db.Config.SSLMode, "maxConns": waveWorkers + 4},
			"auth":     entry{"disabled": true},
		},
		{
			"type": "credentials.config.ocm.software/v1",
			"consumers": []entry{{
				"identity": entry{"type": "PostgreSQL/v1", "hostname": db.Config.Host, "port": strconv.Itoa(db.Config.Port), "path": db.Config.Database},
				"credentials": []entry{{
					"type":       "Credentials/v1",
					"properties": entry{"username": db.Config.User, "password": db.Config.Password},
				}},
			}},
		},
		{"type": "filesystem.config.ocm.software/v1alpha1", "tempFolder": tb.TempDir()},
		{
			"type": "scan.config.ocm.software/v1alpha1",
			"scanners": []entry{{
				"name": Scanner, "endpoint": scannerURL, "concurrency": waveWorkers, "timeout": "1m",
			}},
		},
	}}
	raw, err := json.Marshal(document, ocmruntime.JSONOptions)
	require.NoError(tb, err)
	path := filepath.Join(tb.TempDir(), "dispatcher.json")
	require.NoError(tb, os.WriteFile(path, raw, 0o600))
	return path
}

// startDispatcher runs a service process with the dispatcher role in this process until
// stop is called, and waits until it is ready.
func startDispatcher(tb testing.TB, configPath string) (stop func() error) {
	tb.Helper()
	config, err := odgserver.LoadConfig(configPath)
	require.NoError(tb, err)
	ctx, cancel := context.WithCancel(context.Background())
	listening := make(chan net.Addr, 1)
	ended := make(chan error, 1)
	go func() {
		ended <- odgserver.Run(ctx, config, odgserver.Options{
			Version: "bench",
			// The workers of the binary, asked to look for work without the pause a
			// production process makes when its lane is empty: the wave is measured from
			// the moment it is enqueued.
			Components: []odgserver.Registration{{
				Role: odgv1alpha1.RoleDispatcher, Name: "dispatcher",
				New: dispatch.NewWith(dispatch.Options{IdleMin: 20 * time.Millisecond, IdleMax: 50 * time.Millisecond}),
			}},
			Listening: func(addr net.Addr) { listening <- addr },
		})
	}()
	stop = func() error {
		cancel()
		select {
		case err := <-ended:
			return err
		case <-time.After(time.Minute):
			return fmt.Errorf("the dispatcher did not stop")
		}
	}

	var address string
	select {
	case addr := <-listening:
		address = addr.String()
	case err := <-ended:
		require.FailNow(tb, "the dispatcher did not start", "%v", err)
	case <-time.After(time.Minute):
		_ = stop()
		require.FailNow(tb, "the dispatcher did not open its listener")
	}
	deadline := time.Now().Add(time.Minute)
	for {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+address+odgserver.PathReady, nil)
		require.NoError(tb, err)
		response, err := http.DefaultClient.Do(request)
		if err == nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return stop
			}
		}
		if time.Now().After(deadline) {
			_ = stop()
			require.FailNow(tb, "the dispatcher did not become ready")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// B14: a re-match wave over every artifact of the scale. The scanner is a stub behind
// the handler of the scanner contract, reached over HTTP as a scanner service is, and
// answers with the report that is stored already; two dispatcher processes with sixteen
// workers each work the wave off.
//
// Budget: at least 400 artifacts/s, no finding row written, and no evidence stored: the
// scan of an unchanged re-match references the evidence of the seeded scan.
func BenchmarkRematchWave(b *testing.B) {
	scale := tier(b)
	db, data := mutable(b, scale)
	ctx := b.Context()
	storeSBOMs(b, db)
	db.Exec(b, `TRUNCATE scan_tasks`)

	scanner := &seededScanner{data: data}
	served := httptest.NewServer(service.NewHandler(scanner, 4*waveDispatchers*waveWorkers, b.TempDir()))
	defer served.Close()
	configPath := dispatcherConfig(b, db, served.URL)
	stops := make([]func() error, 0, waveDispatchers)
	defer func() {
		for _, stop := range stops {
			if err := stop(); err != nil {
				b.Errorf("stopping a dispatcher: %v", err)
			}
		}
	}()
	for range waveDispatchers {
		stops = append(stops, startDispatcher(b, configPath))
	}

	// What a wave must not touch: the rows of the findings. A row that is written gets
	// the id of the transaction that wrote it.
	const versions = `SELECT count(*)::text || ':' || COALESCE(max(xmin::text::bigint), 0)::text FROM findings`
	findings := storetest.Value[string](b, db, versions)
	events := storetest.Value[int64](b, db, `SELECT count(*) FROM events WHERE kind LIKE 'finding.%' OR kind LIKE 'assessment.%' OR kind = 'scan.evidence'`)
	evidence := evidenceVersions(b, db)

	var artifacts int64
	var measured time.Duration
	for b.Loop() {
		start := time.Now()
		enqueued, err := db.Store.EnqueueMatchForScanner(ctx, Scanner, "")
		require.NoError(b, err)
		require.EqualValues(b, data.Artifacts, enqueued, "one task per artifact")
		for deadline := start.Add(waveTimeout); ; {
			var left, failed int64
			require.NoError(b, db.Pool.QueryRow(ctx,
				`SELECT count(*) FILTER (WHERE state <> 'failed'), count(*) FILTER (WHERE state = 'failed') FROM scan_tasks`).Scan(&left, &failed))
			require.Zero(b, failed, "a task of the wave failed")
			if left == 0 {
				break
			}
			require.True(b, time.Now().Before(deadline), "the wave was not worked off: %d tasks are left", left)
			time.Sleep(20 * time.Millisecond)
		}
		measured += time.Since(start)
		artifacts += enqueued
	}
	b.StopTimer()

	require.Equal(b, artifacts, scanner.scans.Load(), "every artifact was matched once per wave")
	require.Equal(b, findings, storetest.Value[string](b, db, versions), "no finding row is written")
	require.Equal(b, events, storetest.Value[int64](b, db, `SELECT count(*) FROM events WHERE kind LIKE 'finding.%' OR kind LIKE 'assessment.%' OR kind = 'scan.evidence'`),
		"no event about a finding or about evidence is written")
	require.Zero(b, storetest.Value[int64](b, db, `SELECT count(*) FROM scans WHERE cause = 'rematch' AND status <> 'succeeded'`))
	require.Equal(b, evidence, evidenceVersions(b, db), "no evidence is written")
	// The scans of the wave are those of the seeded scanner (the other benchmarks of
	// the database commit for a scanner of their own). The seeded scan of an artifact
	// has the id of the artifact.
	require.Zero(b, storetest.Value[int64](b, db, `
		SELECT count(*) FROM scans s WHERE s.scanner = $1 AND s.cause = 'rematch' AND (
			s.evidence_scan_id IS DISTINCT FROM s.artifact_id OR s.evidence_digest IS DISTINCT FROM
				(SELECT seeded.evidence_digest FROM scans seeded WHERE seeded.id = s.artifact_id))`, Scanner),
		"every scan of a wave references the evidence of the seeded scan")
	b.ReportMetric(float64(artifacts)/measured.Seconds(), "artifacts/s")
	b.ReportMetric(0, "finding_rows/op")
	b.ReportMetric(0, "evidence_rows/op")
}
