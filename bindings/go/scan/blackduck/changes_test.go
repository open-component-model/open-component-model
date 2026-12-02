package blackduck_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"strings"
	"sync"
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
		require.False(t, instant(t, next).Before(instant(t, cursor)), "the cursor never goes back")
	})

	// Two notifications: one for the project of the scanner, one for a foreign project.
	fake.AddFinding(project, digestHex, openssl)
	fake.NotifyForeign("somebody-elses", otherHex)
	// And one for the version of the project that is no artifact.
	fake.Notify(project, "release-1.0")

	digests, next, err := scanner.Changes(t.Context(), cursor)
	require.NoError(t, err)
	require.Equal(t, []string{digest}, digests, "only the versions of the scanner's project that are digests")
	require.True(t, instant(t, next).After(instant(t, cursor)), "the feed has been read further")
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
		require.False(t, instant(t, afterRemediation).Before(instant(t, next)))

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

// feedClock is a clock a test moves. It is the clock of the scanner and, with a
// difference, the clock of the server.
type feedClock struct {
	mu sync.Mutex
	at time.Time
}

func newFeedClock() *feedClock {
	return &feedClock{at: time.Now().UTC().Truncate(time.Second)}
}

func (c *feedClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *feedClock) advance(by time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(by)
}

// shifted is the clock of a server that is ahead of this one by a difference, or
// behind it by a negative one.
func (c *feedClock) shifted(by time.Duration) func() time.Time {
	return func() time.Time { return c.now().Add(by) }
}

// TestChangesReturnsAChangeForAsLongAsTheOverlapAndNoLonger pins how often a change is
// returned to a caller that reads the feed every minute, as the service does: by the
// read that finds it and by those of the overlap after it, and by none later. A feed
// whose cursor stays at the newest notification returns that notification with every
// read for good, and the caller reads the artifact again every time.
func TestChangesReturnsAChangeForAsLongAsTheOverlapAndNoLonger(t *testing.T) {
	clock := newFeedClock()
	fake := blackducktest.New(t, blackducktest.WithClock(clock.now))
	fake.SetFindings(zlib)
	scanner := connected(t, fake) // the overlap is the default: ten minutes
	blackduck.SetClock(scanner, clock.now)
	_, err := scanner.Scan(t.Context(), request(t, digest))
	require.NoError(t, err)
	_, cursor, err := scanner.Changes(t.Context(), "")
	require.NoError(t, err)

	clock.advance(30 * time.Second)
	fake.Notify(project, digestHex)

	const rounds = 60
	var returnedIn []int
	for round := 1; round <= rounds; round++ {
		clock.advance(time.Minute)
		digests, next, err := scanner.Changes(t.Context(), cursor)
		require.NoError(t, err)
		require.Equal(t, clock.now(), instant(t, next), "the feed has been read up to the time of the read")
		if len(digests) > 0 {
			require.Equal(t, []string{digest}, digests)
			returnedIn = append(returnedIn, round)
		}
		cursor = next
	}
	require.Equal(t, []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}, returnedIn,
		"the read that found the change and those of the ten minutes after it, of %d reads", rounds)

	t.Run("a cursor that stood at the newest notification moves on", func(t *testing.T) {
		// What the scanner returned as cursor before: the time of the notification it saw
		// last. It is an instant like any other cursor.
		clock.advance(time.Hour)
		fake.Notify(project, digestHex)
		stood := clock.now().Add(time.Millisecond).Format(time.RFC3339Nano)

		clock.advance(3 * time.Hour)
		digests, next, err := scanner.Changes(t.Context(), stood)
		require.NoError(t, err)
		require.Equal(t, []string{digest}, digests, "the notification at the cursor is inside the overlap once more")
		require.Equal(t, clock.now(), instant(t, next))

		clock.advance(time.Minute)
		digests, _, err = scanner.Changes(t.Context(), next)
		require.NoError(t, err)
		require.Empty(t, digests)
	})
}

// TestChangesWithAServerWhoseClockDiffers pins that a server whose clock differs from
// the clock of the scanner by less than the overlap loses no change: the cursor is a
// time of the scanner, the notifications carry the time of the server. A server that is
// behind is covered by the overlap. A server that is ahead is asked for nothing newer
// than the time of the read, so what it announces is returned late by the difference.
// Either way a change stops being returned.
func TestChangesWithAServerWhoseClockDiffers(t *testing.T) {
	const thirdHex = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"
	artifacts := []string{digest, "sha256:" + otherHex, "sha256:" + thirdHex}

	tests := []struct {
		name string
		// server is how far the clock of the server is ahead.
		server time.Duration
		// firstAfter and lastAfter are the first and the last read that return a change,
		// counted in reads after the one that follows the change.
		firstAfter, lastAfter int
	}{
		{name: "five minutes behind", server: -5 * time.Minute, firstAfter: 0, lastAfter: 5},
		{name: "five minutes ahead", server: 5 * time.Minute, firstAfter: 5, lastAfter: 15},
		{name: "the same", server: 0, firstAfter: 0, lastAfter: 10},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clock := newFeedClock()
			fake := blackducktest.New(t, blackducktest.WithClock(clock.shifted(tc.server)))
			fake.SetFindings(zlib)
			scanner := connected(t, fake) // the overlap is the default: ten minutes
			blackduck.SetClock(scanner, clock.now)
			for _, artifact := range artifacts {
				_, err := scanner.Scan(t.Context(), request(t, artifact))
				require.NoError(t, err)
			}
			_, cursor, err := scanner.Changes(t.Context(), "")
			require.NoError(t, err)

			// The feed is read every minute. Every eight minutes Black Duck announces a
			// change of another artifact, half a minute before a read.
			announced, first, last := map[string]int{}, map[string]int{}, map[string]int{}
			for round := 1; round <= 60; round++ {
				clock.advance(30 * time.Second)
				if n := (round - 1) / 8; (round-1)%8 == 0 && n < len(artifacts) {
					fake.Notify(project, strings.TrimPrefix(artifacts[n], "sha256:"))
					announced[artifacts[n]] = round
				}
				clock.advance(30 * time.Second)
				digests, next, err := scanner.Changes(t.Context(), cursor)
				require.NoError(t, err)
				require.False(t, instant(t, next).Before(instant(t, cursor)), "the cursor never goes back")
				for _, changed := range digests {
					if first[changed] == 0 {
						first[changed] = round
					}
					last[changed] = round
				}
				cursor = next
			}
			for _, artifact := range artifacts {
				require.NotZero(t, first[artifact], "the change of %s was never returned", artifact)
				require.Equal(t, tc.firstAfter, first[artifact]-announced[artifact], "%s: when the change is returned first", artifact)
				require.Equal(t, tc.lastAfter, last[artifact]-announced[artifact], "%s: when the change is returned last", artifact)
			}
		})
	}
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
