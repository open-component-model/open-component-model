package blackduck_test

import (
	"archive/zip"
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan/blackduck"
	"ocm.software/open-component-model/bindings/go/scan/blackduck/blackducktest"
)

// components returns the vulnerable components of a version.
func components(t *testing.T, client *blackduck.Client, versionURL string) []blackduck.VulnerableComponent {
	t.Helper()
	var listed []blackduck.VulnerableComponent
	for component, err := range client.VulnerableComponents(t.Context(), versionURL) {
		require.NoError(t, err)
		listed = append(listed, component)
	}
	return listed
}

func TestClientUpdatesARemediation(t *testing.T) {
	// The server names its resources under a host the client must not write to.
	fake := blackducktest.New(t, blackducktest.WithPublicURL("https://blackduck.internal.invalid"), blackducktest.WithProcessing(1, 1))
	fake.SetFindings(zlib, busybox)
	client := newClient(t, fake)
	versionURL := imported(t, fake, client, project, digestHex)

	listed := components(t, client, versionURL)
	require.Len(t, listed, 2)
	for _, component := range listed {
		require.True(t, strings.HasSuffix(component.RemediationURL, "/vulnerabilities/"+component.Vulnerability.Name+"/remediation"),
			"a vulnerable component names its remediation: %s", component.RemediationURL)
	}

	require.NoError(t, client.UpdateRemediation(t.Context(), listed[0].RemediationURL, blackduck.Remediation{Status: "IGNORED", Comment: "[ODG] accepted"}))
	require.NoError(t, client.UpdateRemediation(t.Context(), listed[1].RemediationURL,
		blackduck.Remediation{Status: "NOT_AFFECTED", Comment: "[ODG] not reachable", Justification: "NOT_EXECUTED"}))
	require.Equal(t, []blackducktest.Update{
		{
			Project: project, Version: digestHex, Component: "zlib", ComponentVersion: "1.2.11", ID: "CVE-2018-25032",
			Status: "IGNORED", Comment: "[ODG] accepted", ContentType: "application/json",
		},
		{
			Project: project, Version: digestHex, Component: "BusyBox", ComponentVersion: "1.33.1", ID: "CVE-2021-42374",
			Status: "NOT_AFFECTED", Comment: "[ODG] not reachable", Justification: "NOT_EXECUTED", ContentType: "application/json",
		},
	}, fake.Updates())

	after := components(t, client, versionURL)
	require.Equal(t, "IGNORED", after[0].Vulnerability.RemediationStatus)
	require.Equal(t, "[ODG] accepted", after[0].Vulnerability.RemediationComment)
	require.Equal(t, blackducktest.DefaultUser, after[0].Vulnerability.RemediationUpdatedBy, "black duck records the user of the api token")
	require.NotEqual(t, after[0].Vulnerability.RemediationCreatedAt, after[0].Vulnerability.RemediationUpdatedAt)

	t.Run("a vulnerability the version does not hold any more", func(t *testing.T) {
		fake.DropFinding(project, digestHex, "zlib", "CVE-2018-25032")
		err := client.UpdateRemediation(t.Context(), listed[0].RemediationURL, blackduck.Remediation{Status: "NEW"})
		require.True(t, blackduck.IsNotFound(err), "%v", err)
	})

	t.Run("what black duck refuses is its answer", func(t *testing.T) {
		err := client.UpdateRemediation(t.Context(), listed[1].RemediationURL, blackduck.Remediation{Status: "NOT_AFFECTED"})
		var refused *blackduck.APIError
		require.ErrorAs(t, err, &refused)
		require.Equal(t, http.StatusBadRequest, refused.Status)
		require.Equal(t, http.MethodPut, refused.Method)
		require.Contains(t, refused.Body, "needs a remediationJustification")
	})

	t.Run("a vulnerable component that names no remediation", func(t *testing.T) {
		require.ErrorContains(t, client.UpdateRemediation(t.Context(), "", blackduck.Remediation{Status: "NEW"}), "names no remediation")
	})
}

func TestClientReport(t *testing.T) {
	fake := blackducktest.New(t, blackducktest.WithPublicURL("https://blackduck.internal.invalid"),
		blackducktest.WithProcessing(1, 1), blackducktest.WithReportProcessing(3))
	fake.SetFindings(zlib)
	versionURL := imported(t, fake, newClient(t, fake), project, digestHex)

	t.Run("the document of the report, in the kind the client is told", func(t *testing.T) {
		for kind, specVersion := range map[string]string{
			blackduck.DefaultReport:     "1.6",
			blackduck.ReportCycloneDX15: "1.5",
			blackduck.ReportCycloneDX14: "1.4",
		} {
			before := len(fake.Reports())
			document, err := newClient(t, fake, blackduck.WithReport(kind)).Report(t.Context(), versionURL, time.Millisecond)
			require.NoError(t, err)
			require.Contains(t, string(document), `"bomFormat":"CycloneDX"`)
			require.Contains(t, string(document), `"specVersion":"`+specVersion+`"`)
			require.Contains(t, string(document), `"CVE-2018-25032"`)

			reports := fake.Reports()[before:]
			require.Equal(t, []blackducktest.Report{
				{Project: project, Version: digestHex, Kind: kind, Status: "COMPLETED", Downloaded: 1, Deleted: true},
			}, reports, "asked for once, read once and removed")
		}
		require.GreaterOrEqual(t, fake.Count(http.MethodGet, "/download.zip"), 3)
	})

	t.Run("a client that is told to ask for none asks for none", func(t *testing.T) {
		requests := len(fake.Requests())
		_, err := newClient(t, fake, blackduck.WithReport("")).Report(t.Context(), versionURL, time.Millisecond)
		require.ErrorIs(t, err, blackduck.ErrNoReport)
		require.Len(t, fake.Requests(), requests)
	})

	t.Run("a report black duck fails to write", func(t *testing.T) {
		fake.ReportsEndIn("FAILED")
		t.Cleanup(func() { fake.ReportsEndIn("COMPLETED") })
		_, err := newClient(t, fake).Report(t.Context(), versionURL, time.Millisecond)
		require.ErrorIs(t, err, blackduck.ErrNoReport)
		reports := fake.Reports()
		require.True(t, reports[len(reports)-1].Deleted)
	})

	t.Run("a kind black duck does not write", func(t *testing.T) {
		_, err := newClient(t, fake, blackduck.WithReport("SPDX_23")).Report(t.Context(), versionURL, time.Millisecond)
		var refused *blackduck.APIError
		require.ErrorAs(t, err, &refused)
		require.Equal(t, http.StatusBadRequest, refused.Status)
		require.NotErrorIs(t, err, blackduck.ErrNoReport)
	})

	t.Run("a server that knows no reports", func(t *testing.T) {
		old := blackducktest.New(t, blackducktest.WithoutReports(), blackducktest.WithProcessing(1, 1))
		client := newClient(t, old)
		_, err := client.Report(t.Context(), imported(t, old, client, project, digestHex), time.Millisecond)
		require.True(t, blackduck.IsNotFound(err), "%v", err)
	})

	t.Run("a wait that is given up removes the report", func(t *testing.T) {
		slow := blackducktest.New(t, blackducktest.WithProcessing(1, 1), blackducktest.WithReportProcessing(1<<30))
		client := newClient(t, slow)
		versionURL := imported(t, slow, client, project, digestHex)
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		_, err := client.Report(ctx, versionURL, time.Millisecond)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, []blackducktest.Report{{Project: project, Version: digestHex, Kind: blackduck.DefaultReport, Status: "IN_PROGRESS", Deleted: true}}, slow.Reports())
	})
}

// archive returns a ZIP archive with the given files.
func archive(t *testing.T, files ...[2]string) []byte {
	t.Helper()
	var buffer bytes.Buffer
	packed := zip.NewWriter(&buffer)
	for _, file := range files {
		written, err := packed.Create(file[0])
		require.NoError(t, err)
		_, err = written.Write([]byte(file[1]))
		require.NoError(t, err)
	}
	require.NoError(t, packed.Close())
	return buffer.Bytes()
}

// TestClientReadsWhatAReportHolds is about reports no Black Duck of the tests writes:
// the server is one that answers the calls of a report with what the case says.
func TestClientReadsWhatAReportHolds(t *testing.T) {
	tests := []struct {
		name       string
		noLocation bool
		download   []byte
		want       string
		wantErr    string
	}{
		{
			name:     "the first JSON file of the archive, wherever it is",
			download: archive(t, [2]string{"report/", ""}, [2]string{"report/README.txt", "read me"}, [2]string{"report/sbom.JSON", `{"bomFormat":"CycloneDX"}`}, [2]string{"report/other.json", `{}`}),
			want:     `{"bomFormat":"CycloneDX"}`,
		},
		{name: "an answer that does not say where the report is", noLocation: true, wantErr: "does not say where the report is"},
		{name: "a download that is no archive", download: []byte(`{"bomFormat":"CycloneDX"}`), wantErr: "is no ZIP archive"},
		{name: "an archive without a JSON document", download: archive(t, [2]string{"report/sbom.rdf", "<rdf/>"}), wantErr: "holds no JSON document"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var removed atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc("POST /api/tokens/authenticate", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"bearerToken":"granted","expiresInMilliseconds":7200000}`))
			})
			mux.HandleFunc("POST /api/projects/p/versions/v/sbom-reports", func(w http.ResponseWriter, r *http.Request) {
				if !tc.noLocation {
					w.Header().Set("Location", "http://"+r.Host+"/api/projects/p/versions/v/reports/r")
				}
				w.WriteHeader(http.StatusCreated)
			})
			mux.HandleFunc("GET /api/projects/p/versions/v/reports/r", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"status":"COMPLETED"}`))
			})
			mux.HandleFunc("GET /api/projects/p/versions/v/reports/r/download.zip", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(tc.download)
			})
			mux.HandleFunc("DELETE /api/projects/p/versions/v/reports/r", func(w http.ResponseWriter, _ *http.Request) {
				removed.Add(1)
				w.WriteHeader(http.StatusNoContent)
			})
			server := httptest.NewServer(mux)
			t.Cleanup(server.Close)
			client, err := blackduck.NewClient(server.URL, "token", httpClient(t))
			require.NoError(t, err)

			document, err := client.Report(t.Context(), server.URL+"/api/projects/p/versions/v", time.Millisecond)
			if tc.wantErr != "" {
				require.ErrorIs(t, err, blackduck.ErrNoReport)
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.want, string(document))
			}
			if !tc.noLocation {
				require.EqualValues(t, 1, removed.Load(), "the report is removed whatever it held")
			}
		})
	}
}
