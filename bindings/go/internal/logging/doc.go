// Package logging holds slog handlers shared by the ocm CLI and the
// controller.
//
// NewDedupHandler returns a slog.Handler that drops a log record when an
// equal one was logged less than DedupWindow ago. A transfer opens many
// short-lived clients for the same registry, and each would log the same
// warning again.
//
// Two records are equal when level, message and attributes match. Only warnings
// are deduplicated; WithDedupLevel includes lower levels. Errors always pass.
// Each handler from NewDedupHandler remembers at most DedupMaxEntries records
// of its own.
//
//	logger := slog.New(logging.NewDedupHandler(slog.NewTextHandler(os.Stderr, nil)))
//	logger.Warn("plain HTTP is enabled", "host", "registry.local:5000")
//	logger.Warn("plain HTTP is enabled", "host", "registry.local:5000") // dropped
package logging
