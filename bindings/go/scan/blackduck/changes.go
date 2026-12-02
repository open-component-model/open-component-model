package blackduck

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"
)

// MaxCursorAge is the age beyond which a cursor of the change feed is given up and the
// feed starts over from now. Black Duck keeps notifications for 14 days by default: a
// cursor near that age has lost changes already, and the periodic re-reading of every
// artifact covers the gap either way.
const MaxCursorAge = 7 * 24 * time.Hour

// Changes returns the digests of the artifacts Black Duck announced changes for since
// cursor, sorted, and the cursor to ask with next.
//
// The cursor is an instant (RFC 3339): how far the feed has been read, which is the
// time of the read or, when that is later, of the newest notification that was seen.
// It never goes back. An empty cursor returns no digests and a cursor for now, and so
// does a cursor older than [MaxCursorAge] and one that is no instant: the feed starts
// over rather than standing still.
//
// Notifications are read again from the feed overlap before the cursor, for those that
// became visible late, so a change is returned more than once: by every read whose
// cursor is less than the overlap past it, and by no read after that. A caller that
// reads the feed every minute with the default overlap of ten minutes is told about a
// change about ten times, and then no more.
//
// The cursor is read from the clock of this process, the notifications carry the time
// of the server. A server whose clock is behind by less than the overlap loses nothing:
// its notifications are older than the cursor by the difference, which the overlap
// covers. One that is behind by more loses changes until the periodic re-reading of
// every artifact finds them. A server whose clock is ahead is asked for nothing newer
// than the time of the read, so its notifications are returned late by the difference,
// and for as much longer.
//
// The feed is the vulnerability notifications of the user the scanner acts as, for the
// versions of the scanner's project. Black Duck announces vulnerabilities that were
// added to or removed from a component, and changed mappings between CVE and BDSA
// entries. It announces no changed remediation and no changed score: what people decide
// in Black Duck reaches the caller only when it reads the artifact again.
//
// The error matches [ErrNotReady] while the scanner is not connected and
// [scan.ErrBusy] when Black Duck turns requests away for too long.
func (s *Scanner) Changes(ctx context.Context, cursor string) (digests []string, next string, err error) {
	if _, err := s.ready(); err != nil {
		return nil, "", err
	}
	now := s.now().UTC()
	if cursor == "" {
		return nil, formatCursor(now), nil
	}
	since, err := time.Parse(time.RFC3339Nano, cursor)
	switch {
	case err != nil:
		slog.WarnContext(ctx, "the cursor of the black duck change feed is no instant; the feed starts over", "cursor", cursor)
		return nil, formatCursor(now), nil
	case now.Sub(since) > MaxCursorAge:
		slog.WarnContext(ctx, "the cursor of the black duck change feed is too old; the feed starts over",
			"cursor", cursor, "max_age", MaxCursorAge.String())
		return nil, formatCursor(now), nil
	}

	newest := since
	changed := map[string]struct{}{}
	for notification, err := range s.client.Notifications(ctx, since.Add(-s.feedOverlap), now) {
		if err != nil {
			return nil, "", s.failed(fmt.Errorf("blackduck: change feed: %w", err))
		}
		if notification.CreatedAt.After(newest) {
			newest = notification.CreatedAt
		}
		for _, affected := range notification.Affected {
			// A version of the project that is no digest was not made by the scanner.
			if affected.ProjectName == s.project && isDigestHex(affected.ProjectVersionName) {
				changed[digestAlgorithm+affected.ProjectVersionName] = struct{}{}
			}
		}
	}
	digests = make([]string, 0, len(changed))
	for digest := range changed {
		digests = append(digests, digest)
	}
	slices.Sort(digests)
	// The feed has been read up to now. A cursor that stayed at the newest notification
	// would keep that notification inside the overlap of every later read, and its
	// artifact would be announced again with each of them, for good.
	read := newest
	if now.After(read) {
		read = now
	}
	return digests, formatCursor(read), nil
}

// formatCursor returns the cursor for an instant.
func formatCursor(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}
