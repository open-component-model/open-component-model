package portable

import (
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestParsePluginLogLine covers the line classifier directly (white-box). It
// pins the policy: valid slog JSON with a string msg and a level slog's own
// parser accepts is well-formed; everything else is malformed. In particular it
// proves the UnmarshalText-based level check accepts offset levels (INFO+2),
// which a hardcoded level set would have wrongly rejected.
func TestParsePluginLogLine(t *testing.T) {
	tests := []struct {
		name  string
		line  string
		ok    bool
		level slog.Level // only checked when ok
		msg   string     // only checked when ok
	}{
		{name: "well-formed info", line: `{"level":"INFO","msg":"hello"}`, ok: true, level: slog.LevelInfo, msg: "hello"},
		{name: "well-formed error", line: `{"level":"ERROR","msg":"boom"}`, ok: true, level: slog.LevelError, msg: "boom"},
		{name: "offset level accepted", line: `{"level":"INFO+2","msg":"x"}`, ok: true, level: slog.LevelInfo + 2, msg: "x"},
		{name: "lowercase level accepted", line: `{"level":"warn","msg":"y"}`, ok: true, level: slog.LevelWarn, msg: "y"},
		{name: "not json", line: `this is not json`, ok: false},
		{name: "json but no msg", line: `{"level":"INFO"}`, ok: false},
		{name: "json but no level", line: `{"msg":"hi"}`, ok: false},
		{name: "unknown level", line: `{"level":"TRACE","msg":"hi"}`, ok: false},
		{name: "non-string msg", line: `{"level":"INFO","msg":5}`, ok: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec, ok := parsePluginLogLine(tt.line)
			assert.Equal(t, tt.ok, ok)
			if tt.ok {
				assert.Equal(t, tt.level, rec.level)
				assert.Equal(t, tt.msg, rec.msg)
			}
		})
	}
}
