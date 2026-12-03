package bdba

import "time"

// SetReconnectPace sets the pace of [Scanner.Run] for a test: how soon a failed
// connection is tried again at first and at most, and how often a connection that works
// is tried anyway.
func SetReconnectPace(s *Scanner, first, most, every time.Duration) {
	s.reconnectFirst, s.reconnectMax, s.reconnectEvery = first, most, every
}

// SnakeCaseNames is the renaming the client applies to an analysis before it reads it.
var SnakeCaseNames = snakeCaseNames

// ProductName is the name a unit is uploaded under.
var ProductName = productName
