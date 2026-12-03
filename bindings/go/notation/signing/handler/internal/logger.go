package internal

import (
	"context"
	"fmt"
	"log/slog"

	notationlog "github.com/notaryproject/notation-go/log"
)

// WithSlogLogger installs a notation-go logger that forwards to the slog
// logger carried by ctx. Without it, notation-go discards every message it
// produces, including the warnings an unenforced trust-policy validation emits.
func WithSlogLogger(ctx context.Context) context.Context {
	return notationlog.WithLogger(ctx, &slogLogger{ctx: ctx})
}

// slogLogger adapts slog to notation-go's printf/println-style logger. It
// keeps the context so slog handlers that read context values still see them.
type slogLogger struct {
	ctx context.Context
}

var _ notationlog.Logger = (*slogLogger)(nil)

func (l *slogLogger) log(level slog.Level, msg string) {
	slog.Default().Log(l.ctx, level, msg, "component", "notation-go")
}

func (l *slogLogger) Debug(args ...any) { l.log(slog.LevelDebug, fmt.Sprint(args...)) }
func (l *slogLogger) Debugf(format string, args ...any) {
	l.log(slog.LevelDebug, fmt.Sprintf(format, args...))
}
func (l *slogLogger) Debugln(args ...any) { l.log(slog.LevelDebug, fmt.Sprintln(args...)) }
func (l *slogLogger) Info(args ...any)    { l.log(slog.LevelInfo, fmt.Sprint(args...)) }
func (l *slogLogger) Infof(format string, args ...any) {
	l.log(slog.LevelInfo, fmt.Sprintf(format, args...))
}
func (l *slogLogger) Infoln(args ...any) { l.log(slog.LevelInfo, fmt.Sprintln(args...)) }
func (l *slogLogger) Warn(args ...any)   { l.log(slog.LevelWarn, fmt.Sprint(args...)) }
func (l *slogLogger) Warnf(format string, args ...any) {
	l.log(slog.LevelWarn, fmt.Sprintf(format, args...))
}
func (l *slogLogger) Warnln(args ...any) { l.log(slog.LevelWarn, fmt.Sprintln(args...)) }
func (l *slogLogger) Error(args ...any)  { l.log(slog.LevelError, fmt.Sprint(args...)) }
func (l *slogLogger) Errorf(format string, args ...any) {
	l.log(slog.LevelError, fmt.Sprintf(format, args...))
}
func (l *slogLogger) Errorln(args ...any) { l.log(slog.LevelError, fmt.Sprintln(args...)) }
