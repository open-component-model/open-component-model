// Package logdedup provides a slog.Handler that drops a log record when an
// equal one was logged less than Window ago. A transfer opens many
// short-lived clients for the same registry, and each would log the same
// warning again.
//
// Two records are equal when level, message and attributes match. Records
// above slog.LevelWarn always pass. Each handler from NewHandler remembers at
// most MaxEntries records of its own.
//
//	logger := slog.New(logdedup.NewHandler(slog.NewTextHandler(os.Stderr, nil)))
//	logger.Warn("plain HTTP is enabled", "host", "registry.local:5000")
//	logger.Warn("plain HTTP is enabled", "host", "registry.local:5000") // dropped
package logdedup
