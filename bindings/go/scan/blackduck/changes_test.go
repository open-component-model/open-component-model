package blackduck_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/blackduck"
	"ocm.software/open-component-model/bindings/go/scan/blackduck/blackducktest"
)

// rawMember returns a member of a JSON object as JSON.
func rawMember(t *testing.T, object jsontext.Value, name string) string {
	t.Helper()
	var members map[string]jsontext.Value
	require.NoError(t, json.Unmarshal(object, &members), "not a JSON object: %s", object)
	require.Contains(t, members, name)
	return string(members[name])
}

// instant reads a cursor of the change feed.
func instant(t *testing.T, cursor string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339Nano, cursor)
	require.NoError(t, err, "the cursor is an instant")
	return at
}

func TestChangesWithoutACursorReturnsOnlyACursor(t *testing.T) {
	fake := blackducktest.New(t)
	fake.SetFindings(zlib)
	scanner := connected(t, fake)
	_, err := scanner.Scan(t.Context(), request(t, digest))
	require.NoError(t, err)
	fake.Notify(project, digestHex)

	digests, next, err := scanner.Changes(t.Context(), "")
	require.NoError(t, err)
	require.Empty(t, digests, "what happened before the feed began is not a change")
	require.WithinDuration(t, time.Now(), instant(t, next), time.Minute, "the cursor means now")
	require.Zero(t, fake.Count(http.MethodGet, "/api/notifications"), "black duck is not asked")
}

func TestChangesReturnsTheDigestsBlackDuckAnnouncedChangesFor(t *testing.T) {
	fake := blackducktest.New(t, blackducktest.WithMaxPageSize(2))
	fake.SetFindings(zlib)
	scanner := connected(t, fake)
	for _, artifact := range []string{digest, "sha256:" + otherHex} {
		_, err := scanner.Scan(t.Context(), request(t, artifact))
		require.NoError(t, err)
	}
	// A version of the project somebody made by hand.
	client := newClient(t, fake)
	imported(t, fake, client, project, "release-1.0")

	_, cursor, err := scanner.Changes(t.Context(), "")
	require.NoError(t, err)

	t.Run("nothing happened", func(t *testing.T) {
		digests, next, err := scanner.Changes(t.Context(), cursor)
		require.NoError(t, err)
		require.Empty(t, digests, "the notifications about the BOMs that were built are of another type")
		require.Equal(t, cursor, next, "without a newer notification the cursor stays")
	})

	// Two notifications: one for the project of the scanner, one for a foreign project.
	fake.AddFinding(project, digestHex, openssl)
	fake.NotifyForeign("somebody-elses", otherHex)
	// And one for the version of the project that is no artifact.
	fake.Notify(project, "release-1.0")

	digests, next, err := scanner.Changes(t.Context(), cursor)
	require.NoError(t, err)
	require.Equal(t, []string{digest}, digests, "only the versions of the scanner's project that are digests")
	require.True(t, instant(t, next).After(instant(t, cursor)), "the cursor is the time of the newest notification")
	require.GreaterOrEqual(t, fake.Count(http.MethodGet, "/api/notifications"), 3, "every page was read")

	for _, sent := range fake.Requests() {
		if sent.Path != "/api/notifications" {
			continue
		}
		for _, name := range []string{"startDate", "endDate"} {
			_, err := time.Parse("2006-01-02T15:04:05.000Z", sent.Query.Get(name))
			require.NoError(t, err, "%s is UTC with milliseconds", name)
		}
		require.Equal(t, "notificationType:VULNERABILITY", sent.Query.Get("filter"))
	}

	t.Run("a removed vulnerability and a changed mapping are changes, a changed remediation is none", func(t *testing.T) {
		fake.Remediate(project, otherHex, "zlib", "CVE-2018-25032", blackducktest.Remediation{Status: "NOT_AFFECTED", By: "jane"})
		digests, afterRemediation, err := scanner.Changes(t.Context(), next)
		require.NoError(t, err)
		require.Equal(t, []string{digest}, digests, "within the overlap the change before the cursor is returned again; the remediation is not announced")
		require.Equal(t, next, afterRemediation)

		fake.DropFinding(project, otherHex, "zlib", "CVE-2018-25032")
		fake.Notify(project, digestHex)
		digests, _, err = scanner.Changes(t.Context(), next)
		require.NoError(t, err)
		require.Equal(t, []string{digest, "sha256:" + otherHex}, digests, "sorted, each once")
	})
}

func TestChangesOverlap(t *testing.T) {
	fake := blackducktest.New(t)
	fake.SetFindings(zlib)
	withOverlap := connected(t, fake)
	withoutOverlap := connected(t, fake, blackduck.WithFeedOverlap(0))
	_, err := withOverlap.Scan(t.Context(), request(t, digest))
	require.NoError(t, err)

	// A notification that became visible only after the feed had passed its time.
	fake.Notify(project, digestHex)
	cursor := time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)

	digests, next, err := withOverlap.Changes(t.Context(), cursor)
	require.NoError(t, err)
	require.Equal(t, []string{digest}, digests, "read again from ten minutes before the cursor")
	require.Equal(t, cursor, next, "the cursor never goes back")

	digests, next, err = withoutOverlap.Changes(t.Context(), cursor)
	require.NoError(t, err)
	require.Empty(t, digests)
	require.Equal(t, cursor, next)
}

func TestChangesStartsOverWithACursorItCannotUse(t *testing.T) {
	fake := blackducktest.New(t)
	fake.SetFindings(zlib)
	scanner := connected(t, fake)
	_, err := scanner.Scan(t.Context(), request(t, digest))
	require.NoError(t, err)
	fake.Notify(project, digestHex)

	tests := []struct{ name, cursor string }{
		{name: "older than black duck keeps notifications safely", cursor: time.Now().Add(-blackduck.MaxCursorAge - time.Hour).UTC().Format(time.RFC3339Nano)},
		{name: "no instant", cursor: "page-17"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			digests, next, err := scanner.Changes(t.Context(), tc.cursor)
			require.NoError(t, err, "a feed that stands still helps nobody: the periodic re-reading covers the gap")
			require.Empty(t, digests)
			require.WithinDuration(t, time.Now(), instant(t, next), time.Minute)
		})
	}
	require.Zero(t, fake.Count(http.MethodGet, "/api/notifications"))

	t.Run("a cursor just young enough is used", func(t *testing.T) {
		cursor := time.Now().Add(-blackduck.MaxCursorAge + time.Hour).UTC().Format(time.RFC3339Nano)
		digests, _, err := scanner.Changes(t.Context(), cursor)
		require.NoError(t, err)
		require.Equal(t, []string{digest}, digests)
	})
}

func TestChangesWhenBlackDuckTurnsRequestsAway(t *testing.T) {
	fake := blackducktest.New(t)
	client := newClient(t, fake, blackduck.WithRetryBudget(0))
	scanner := blackduck.New(client)
	require.NoError(t, scanner.Connect(t.Context()))
	_, cursor, err := scanner.Changes(t.Context(), "")
	require.NoError(t, err)

	fake.RejectNext(1, http.StatusTooManyRequests, "60")
	digests, next, err := scanner.Changes(t.Context(), cursor)
	require.ErrorIs(t, err, scan.ErrBusy)
	require.Empty(t, digests)
	require.Empty(t, next, "a failed call has no cursor: the caller keeps the one it has")
}
