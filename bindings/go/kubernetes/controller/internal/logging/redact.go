// Package logging holds what the controller applies to its logger as a whole.
package logging

import (
	"errors"

	"github.com/go-logr/logr"

	"ocm.software/open-component-model/bindings/go/http/redact"
)

// Redacted returns logger with the credentials of URLs removed from every message, error and
// string value it writes, whichever library they come from.
func Redacted(logger logr.Logger) logr.Logger {
	inner := logger.GetSink()
	if inner == nil {
		return logger
	}
	// The sink below is one more frame between the caller and the wrapped sink.
	if withDepth, ok := inner.(logr.CallDepthLogSink); ok {
		inner = withDepth.WithCallDepth(1)
	}

	return logger.WithSink(&redactingSink{LogSink: inner})
}

type redactingSink struct {
	logr.LogSink
}

// Init does not reach the wrapped sink: its logger initialized it already.
func (s *redactingSink) Init(logr.RuntimeInfo) {}

func (s *redactingSink) Info(level int, msg string, keysAndValues ...any) {
	s.LogSink.Info(level, redact.Text(msg), redactValues(keysAndValues)...)
}

func (s *redactingSink) Error(err error, msg string, keysAndValues ...any) {
	s.LogSink.Error(redactError(err), redact.Text(msg), redactValues(keysAndValues)...)
}

func (s *redactingSink) WithValues(keysAndValues ...any) logr.LogSink {
	return &redactingSink{LogSink: s.LogSink.WithValues(redactValues(keysAndValues)...)}
}

func (s *redactingSink) WithName(name string) logr.LogSink {
	return &redactingSink{LogSink: s.LogSink.WithName(name)}
}

func (s *redactingSink) WithCallDepth(depth int) logr.LogSink {
	withDepth, ok := s.LogSink.(logr.CallDepthLogSink)
	if !ok {
		return s
	}

	return &redactingSink{LogSink: withDepth.WithCallDepth(depth)}
}

func redactError(err error) error {
	if err == nil {
		return nil
	}
	if text := err.Error(); redact.Text(text) != text {
		return errors.New(redact.Text(text))
	}

	return err
}

// redactValues handles strings and errors only: other values, Kubernetes objects among them,
// are too costly to render on every log call.
func redactValues(keysAndValues []any) []any {
	var redacted []any
	for i := 1; i < len(keysAndValues); i += 2 {
		var value any
		switch v := keysAndValues[i].(type) {
		case string:
			if text := redact.Text(v); text != v {
				value = text
			}
		case error:
			if err := redactError(v); err != v { //nolint:errorlint // identity tells whether the error was replaced
				value = err
			}
		}
		if value == nil {
			continue
		}
		// The caller owns keysAndValues, so the first change copies it.
		if redacted == nil {
			redacted = append(redacted, keysAndValues...)
		}
		redacted[i] = value
	}
	if redacted == nil {
		return keysAndValues
	}

	return redacted
}
