package blackduck

import (
	"io"
	"time"

	"ocm.software/open-component-model/bindings/go/scan"
)

// SetReconnectPace sets the pace of [Scanner.Run] for a test: how soon a failed
// connection is tried again at first and at most, and how often a connection that works
// is renewed.
func SetReconnectPace(s *Scanner, first, most, every time.Duration) {
	s.reconnectFirst, s.reconnectMax, s.reconnectEvery = first, most, every
}

// SetClock sets the clock [Scanner.Changes] reads its cursor from.
func SetClock(s *Scanner, now func() time.Time) {
	s.now = now
}

// SetReportParser replaces the reader of the SBOM report of a scanner: the seam the
// reader of the shared CycloneDX package is behind.
func SetReportParser(s *Scanner, parse func(document io.Reader) ([]scan.VulnerabilityFinding, int, error)) {
	s.parseReport = parse
}

// CutComment returns a comment as [Scanner.WriteAssessments] writes it.
func CutComment(comment string) string {
	return cutComment(comment)
}
