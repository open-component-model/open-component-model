package setup

import (
	"log/slog"

	"github.com/go-logr/logr"
	"go.uber.org/zap/zapcore"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"ocm.software/open-component-model/bindings/go/internal/logging"
)

// NewSlogLogger returns a slog logger that writes through l and logs a record
// at warn level or lower once per logging.DedupWindow.
//
// The bindings log through the default slog logger, so the controller sets
// this one as the default. Otherwise their logs bypass zap and are not
// deduplicated.
//
// Pass the zap logger itself, not ctrl.Log: its delegating sink does not
// implement logr.SlogSink, so slog warnings would be written at info level.
func NewSlogLogger(l logr.Logger) *slog.Logger {
	return slog.New(logging.NewDedupHandler(logr.ToSlogHandler(l)))
}

// ZapOptions returns the controller's default zap options. The --zap-* flags
// override them.
//
// Development mode adds a stack trace to every warning, and binding warnings
// such as plain HTTP reach zap through NewSlogLogger, so stack traces start
// at error level.
func ZapOptions() zap.Options {
	return zap.Options{
		Development:     true,
		StacktraceLevel: zapcore.ErrorLevel,
	}
}
