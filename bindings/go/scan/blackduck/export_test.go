package blackduck

import "time"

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
