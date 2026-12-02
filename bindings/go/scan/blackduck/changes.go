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
// The cursor is an instant (RFC 3339): the time of the newest notification that was
// seen. An empty cursor returns no digests and a cursor for now, and so does a cursor
// older than [MaxCursorAge] and one that is no instant: the feed starts over rather
// than standing still. Notifications are read again from the feed overlap before the
// cursor, for those that became visible late, so a change can be returned more than
// once.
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
	now := time.Now().UTC()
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
	return digests, formatCursor(newest), nil
}

// formatCursor returns the cursor for an instant.
func formatCursor(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}
