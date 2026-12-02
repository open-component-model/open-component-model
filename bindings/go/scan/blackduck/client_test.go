package blackduck_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/blackduck"
	"ocm.software/open-component-model/bindings/go/scan/blackduck/blackducktest"
	"ocm.software/open-component-model/bindings/go/scan/cyclonedx"
)

// minimalDocument returns a CycloneDX document that says it is about name.
func minimalDocument(t *testing.T, name string) []byte {
	t.Helper()
	document, err := cyclonedx.Merge(name, []byte(`{"bomFormat":"CycloneDX","specVersion":"1.6","components":[]}`))
	require.NoError(t, err)
	return document
}

// imported imports a document for a version into the fake and has the fake process it
// to its end.
func imported(t *testing.T, fake *blackducktest.Server, client *blackduck.Client, projectName, versionName string) string {
	t.Helper()
	scanName := projectName + "/" + versionName
	require.NoError(t, client.ImportSBOM(t.Context(), projectName, versionName, "sbom.json", minimalDocument(t, scanName), blackduck.MediaTypeCycloneDX))
	deadline := time.Now().Add(30 * time.Second)
	for {
		require.True(t, time.Now().Before(deadline), "the fake did not process the import")
		versionURL, found, err := client.FindVersion(t.Context(), projectName, versionName)
		require.NoError(t, err)
		if !found {
			continue
		}
		scans, err := client.Scans(t.Context(), versionURL, scanName)
		require.NoError(t, err)
		require.Len(t, scans, 1)
		if scans[0].State != blackduck.ScanStateSuccess {
			continue
		}
		if scans[0].MatchCount == 0 {
			return versionURL
		}
		status, err := client.ScanBOMStatus(t.Context(), versionURL, scans[0].ID)
		require.NoError(t, err)
		if status == blackduck.ScanBOMSuccess {
			return versionURL
		}
	}
}

func TestNewClient(t *testing.T) {
	tests := []struct {
		name, url, token string
		client           *http.Client
		wantErr          string
	}{
		{name: "a server", url: "https://blackduck.example.com", token: "token", client: http.DefaultClient},
		{name: "a server below a path", url: "https://tools.example.com/blackduck/", token: "token", client: http.DefaultClient},
		{name: "no scheme", url: "blackduck.example.com", token: "token", client: http.DefaultClient, wantErr: "an http or https URL with a host is needed"},
		{name: "another scheme", url: "ftp://blackduck.example.com", token: "token", client: http.DefaultClient, wantErr: "an http or https URL with a host is needed"},
		{name: "no host", url: "https://", token: "token", client: http.DefaultClient, wantErr: "an http or https URL with a host is needed"},
		{name: "no token", url: "https://blackduck.example.com", client: http.DefaultClient, wantErr: "no api token"},
		{name: "no http client", url: "https://blackduck.example.com", token: "token", wantErr: "no http client"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client, err := blackduck.NewClient(tc.url, tc.token, tc.client)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, client)
		})
	}
}

func TestClientAuthenticatesOnceAndKeepsTheToken(t *testing.T) {
	fake := blackducktest.New(t, blackducktest.WithVersion("2025.10.1"))
	client := newClient(t, fake)

	for range 3 {
		version, err := client.ServerVersion(t.Context())
		require.NoError(t, err)
		require.Equal(t, "2025.10.1", version)
	}
	require.Equal(t, 1, fake.Count(http.MethodPost, "/api/tokens/authenticate"), "the bearer token is kept")

	require.NoError(t, client.Authenticate(t.Context()))
	require.Equal(t, 2, fake.Count(http.MethodPost, "/api/tokens/authenticate"), "Authenticate obtains a new token whatever the client holds")
}

func TestClientAuthenticatesAgainOnceWhenItsTokenIsRefused(t *testing.T) {
	fake := blackducktest.New(t)
	client := newClient(t, fake)
	_, err := client.ServerVersion(t.Context())
	require.NoError(t, err)

	t.Run("a token that ended is replaced and the request repeated", func(t *testing.T) {
		fake.ExpireTokens()
		_, _, err := client.FindVersion(t.Context(), project, digestHex)
		require.NoError(t, err)
		require.Equal(t, 2, fake.Count(http.MethodPost, "/api/tokens/authenticate"))
		require.Equal(t, 2, fake.Count(http.MethodGet, "/api/projects"), "refused once, answered once")
	})

	t.Run("an api token that is refused fails the call as unauthorized", func(t *testing.T) {
		fake.SetAPIToken("another")
		_, _, err := client.FindVersion(t.Context(), project, digestHex)
		require.ErrorIs(t, err, blackduck.ErrUnauthorized)
		var failure *blackduck.APIError
		require.ErrorAs(t, err, &failure)
		require.Equal(t, http.StatusUnauthorized, failure.Status)
		require.Equal(t, 3, fake.Count(http.MethodPost, "/api/tokens/authenticate"), "one attempt to authenticate, no more")

		require.ErrorIs(t, client.Authenticate(t.Context()), blackduck.ErrUnauthorized)
	})

	t.Run("with the token accepted again the client works again", func(t *testing.T) {
		fake.SetAPIToken(fake.APIToken)
		_, err := client.ServerVersion(t.Context())
		require.NoError(t, err)
	})
}

func TestClientRateLimit(t *testing.T) {
	fake := blackducktest.New(t)
	// One request every 100 ms, none saved up.
	client := newClient(t, fake, blackduck.WithRateLimit(10, 1))
	require.NoError(t, client.Authenticate(t.Context()))

	started := time.Now()
	for range 3 {
		_, err := client.ServerVersion(t.Context())
		require.NoError(t, err)
	}
	require.GreaterOrEqual(t, time.Since(started), 200*time.Millisecond,
		"three requests under a limit of ten a second take two intervals at least: the request before them used the one token")

	t.Run("a limit that leaves no room before the deadline is the scanner being busy", func(t *testing.T) {
		slow := newClient(t, fake, blackduck.WithRateLimit(0.01, 1))
		require.NoError(t, slow.Authenticate(t.Context()))
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, err := slow.ServerVersion(ctx)
		require.ErrorIs(t, err, scan.ErrBusy)
	})
}

func TestClientWaitsAsBlackDuckAsks(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status)+" with Retry-After is repeated after the wait", func(t *testing.T) {
			fake := blackducktest.New(t)
			client := newClient(t, fake)
			require.NoError(t, client.Authenticate(t.Context()))

			fake.RejectNext(1, status, "1")
			started := time.Now()
			version, err := client.ServerVersion(t.Context())
			require.NoError(t, err)
			require.Equal(t, blackducktest.DefaultVersion, version)
			require.GreaterOrEqual(t, time.Since(started), time.Second, "Retry-After: 1 is a second of waiting")
			require.Equal(t, 1, fake.Rejected())
			require.Equal(t, 2, fake.Count(http.MethodGet, "/api/current-version"))
		})
	}

	t.Run("an import is repeated as well", func(t *testing.T) {
		fake := blackducktest.New(t)
		client := newClient(t, fake)
		require.NoError(t, client.Authenticate(t.Context()))

		fake.RejectNext(1, http.StatusTooManyRequests, "1")
		require.NoError(t, client.ImportSBOM(t.Context(), project, digestHex, "sbom.json", minimalDocument(t, "odg/a"), blackduck.MediaTypeCycloneDX))
		require.Len(t, fake.Imports(), 1, "the body of the request was sent again as a whole")
	})

	t.Run("a wait beyond the budget of a call is the scanner being busy", func(t *testing.T) {
		fake := blackducktest.New(t)
		client := newClient(t, fake, blackduck.WithRetryBudget(0))
		require.NoError(t, client.Authenticate(t.Context()))

		fake.RejectNext(1, http.StatusTooManyRequests, "1")
		_, err := client.ServerVersion(t.Context())
		require.ErrorIs(t, err, scan.ErrBusy)
		var failure *blackduck.APIError
		require.ErrorAs(t, err, &failure)
		require.Equal(t, http.StatusTooManyRequests, failure.Status)
		require.Equal(t, 1, fake.Count(http.MethodGet, "/api/current-version"), "not repeated")
	})

	t.Run("a wait the request has no time for is the scanner being busy, at once", func(t *testing.T) {
		fake := blackducktest.New(t)
		client := newClient(t, fake)
		require.NoError(t, client.Authenticate(t.Context()))

		// Without a Retry-After header the wait is half a minute.
		fake.RejectNext(1, http.StatusServiceUnavailable, "")
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		started := time.Now()
		_, err := client.ServerVersion(ctx)
		require.ErrorIs(t, err, scan.ErrBusy)
		require.Less(t, time.Since(started), 5*time.Second, "the client does not wait for a deadline it cannot meet")
	})
}

func TestClientFindsVersionsByTheirWholeName(t *testing.T) {
	// A page holds one item: every lookup has to page.
	fake := blackducktest.New(t, blackducktest.WithMaxPageSize(1), blackducktest.WithProcessing(0, 0))
	client := newClient(t, fake)

	// Projects and versions whose names contain the names that are looked for. The
	// filter of Black Duck returns them all.
	imported(t, fake, client, "odg-staging", digestHex)
	imported(t, fake, client, "my-odg", digestHex)
	imported(t, fake, client, project, digestHex+"-old")
	wanted := imported(t, fake, client, project, digestHex)
	imported(t, fake, client, project, "x"+digestHex)

	versionURL, found, err := client.FindVersion(t.Context(), project, digestHex)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, wanted, versionURL)

	_, found, err = client.FindVersion(t.Context(), project, otherHex)
	require.NoError(t, err)
	require.False(t, found, "a version that does not exist")

	_, found, err = client.FindVersion(t.Context(), "od", digestHex)
	require.NoError(t, err)
	require.False(t, found, "a project whose name is only the beginning of others")

	t.Run("the scans of a version are those mapped to it", func(t *testing.T) {
		scans, err := client.Scans(t.Context(), versionURL, project+"/"+digestHex)
		require.NoError(t, err)
		require.Len(t, scans, 1, "the scan of the version with the longer name begins alike and belongs to another version")
		require.Equal(t, project+"/"+digestHex, scans[0].Name)
		require.Equal(t, blackduck.ScanStateSuccess, scans[0].State)
		require.NotEmpty(t, scans[0].ID)
		require.Zero(t, scans[0].MatchCount, "the fake knows nothing")
	})
}

func TestClientReadsListsPageByPage(t *testing.T) {
	fake := blackducktest.New(t, blackducktest.WithMaxPageSize(2), blackducktest.WithProcessing(0, 0))
	var known []blackducktest.Finding
	for _, id := range []string{"CVE-2024-0001", "CVE-2024-0002", "CVE-2024-0003", "CVE-2024-0004", "CVE-2024-0005"} {
		finding := zlib
		finding.ID = id
		known = append(known, finding)
	}
	fake.SetFindings(known...)
	client := newClient(t, fake)
	versionURL := imported(t, fake, client, project, digestHex)

	var ids []string
	for component, err := range client.VulnerableComponents(t.Context(), versionURL) {
		require.NoError(t, err)
		require.Equal(t, "zlib", component.ComponentName)
		require.Equal(t, "1.2.11", component.ComponentVersionName)
		require.NotEmpty(t, component.Raw, "the remediation as black duck sent it")
		ids = append(ids, component.Vulnerability.Name)
	}
	require.Equal(t, []string{"CVE-2024-0001", "CVE-2024-0002", "CVE-2024-0003", "CVE-2024-0004", "CVE-2024-0005"}, ids)
	require.Equal(t, 3, fake.Count(http.MethodGet, "/vulnerable-bom-components"), "five items in pages of two")

	for _, request := range fake.Requests() {
		if strings.HasSuffix(request.Path, "/vulnerable-bom-components") {
			require.Equal(t, blackducktest.MediaTypeBOM, request.Accept, "the media type selects the shape of the answer")
			require.Equal(t, "500", request.Query.Get("limit"))
			require.Equal(t, "true", request.Query.Get("showUnscoredRelatedVulnerability"))
		}
	}
}

func TestClientStaysOnItsHost(t *testing.T) {
	// The server names its resources under a host the client cannot reach, and must
	// not send its token to.
	fake := blackducktest.New(t, blackducktest.WithPublicURL("https://blackduck.internal.invalid"), blackducktest.WithProcessing(1, 1))
	fake.SetFindings(zlib)
	client := newClient(t, fake)
	versionURL := imported(t, fake, client, project, digestHex)
	require.True(t, strings.HasPrefix(versionURL, "https://blackduck.internal.invalid/"), "the URL as the server names it: %s", versionURL)

	count := 0
	for _, err := range client.VulnerableComponents(t.Context(), versionURL) {
		require.NoError(t, err)
		count++
	}
	require.Equal(t, 1, count)
}

func TestClientNotifications(t *testing.T) {
	fake := blackducktest.New(t, blackducktest.WithMaxPageSize(1), blackducktest.WithProcessing(0, 0))
	fake.SetFindings(zlib)
	client := newClient(t, fake)
	before := time.Now().Add(-time.Minute)
	// The import leaves a notification of another type: the BOM was computed.
	imported(t, fake, client, project, digestHex)
	fake.AddFinding(project, digestHex, openssl)
	fake.NotifyForeign("somebody-elses", otherHex)

	var notifications []blackduck.Notification
	for notification, err := range client.Notifications(t.Context(), before, time.Now().Add(time.Minute)) {
		require.NoError(t, err)
		notifications = append(notifications, notification)
	}
	require.Len(t, notifications, 2, "the notifications about vulnerabilities, not the one about the BOM")
	require.Equal(t, []blackduck.AffectedProjectVersion{{ProjectName: "somebody-elses", ProjectVersionName: otherHex}}, notifications[0].Affected, "newest first, as black duck sends them")
	require.Equal(t, []blackduck.AffectedProjectVersion{{ProjectName: project, ProjectVersionName: digestHex}}, notifications[1].Affected)
	for _, notification := range notifications {
		require.WithinDuration(t, time.Now(), notification.CreatedAt, time.Minute)
	}

	t.Run("nothing outside of the dates", func(t *testing.T) {
		for notification, err := range client.Notifications(t.Context(), before.Add(-time.Hour), before) {
			require.NoError(t, err)
			require.Fail(t, "unexpected notification", "%v", notification)
		}
	})
}

func TestAPIError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tokens/authenticate" {
			_, _ = w.Write([]byte(`{"bearerToken":"b","expiresInMilliseconds":7200000}`))
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(strings.Repeat("x", 10_000)))
	}))
	t.Cleanup(server.Close)
	client, err := blackduck.NewClient(server.URL, "token", httpClient(t))
	require.NoError(t, err)

	_, err = client.ServerVersion(t.Context())
	var failure *blackduck.APIError
	require.ErrorAs(t, err, &failure)
	require.Equal(t, http.StatusInternalServerError, failure.Status)
	require.Equal(t, http.MethodGet, failure.Method)
	require.Equal(t, "/api/current-version", failure.Path)
	require.Len(t, failure.Body, blackduck.MaxErrorBody, "the answer is cut")
	require.False(t, blackduck.IsNotFound(err))
	require.Contains(t, err.Error(), "black duck answered GET /api/current-version with status 500")
}
