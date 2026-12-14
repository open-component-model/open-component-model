package portable

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"io"
	"log/slog"
	"sort"
)

// Provenance attribute keys attached to every re-emitted plugin log record, so
// a user can always tell a log line came from a plugin and which one.
const (
	logAttrPlugin = "plugin"
	logAttrKind   = "kind"
	// logAttrRaw carries the original, verbatim line when it could not be parsed
	// as a structured (slog JSON) record.
	logAttrRaw = "raw"
)

// malformedLogMessage is the fixed message used when a plugin writes a log line
// that is not valid slog JSON. It makes clear to the user that the line is being
// surfaced as an error because its source was malformed, not (necessarily)
// because the plugin failed.
const malformedLogMessage = "plugin emitted a malformed (non-slog) log line"

// logRecord is the structured content parsed out of a well-formed plugin log
// line.
type logRecord struct {
	msg   string
	level slog.Level
	args  []any
}

// parsePluginLogLine classifies a single plugin log line. It returns ok=true
// with the parsed record only when the line is valid slog JSON carrying a string
// "msg", a "level" slog's own parser accepts, and (any) additional attributes.
// For anything else -- not JSON, missing msg/level, or a level slog rejects -- it
// returns
// ok=false, and the caller surfaces the raw line as a malformed record rather
// than dropping it.
//
// This logic is intentionally a portable-local copy of the native log
// streamer's parser so that changing the portable policy cannot alter native
// plugin log behavior.
func parsePluginLogLine(line string) (logRecord, bool) {
	parsed := map[string]any{}
	if err := json.Unmarshal([]byte(line), &parsed); err != nil {
		return logRecord{}, false
	}
	msgRaw, ok := parsed["msg"]
	if !ok {
		return logRecord{}, false
	}
	msg, ok := msgRaw.(string)
	if !ok {
		return logRecord{}, false
	}
	levelRaw, ok := parsed["level"]
	if !ok {
		return logRecord{}, false
	}
	levelStr, ok := levelRaw.(string)
	if !ok {
		return logRecord{}, false
	}
	// slog.Level.UnmarshalText is the inverse of Level.String(): it accepts
	// exactly the level names slog itself emits (case-insensitively, including
	// offset forms like "INFO+2"). Using it keeps slog as the single source of
	// truth for the level vocabulary; a level it rejects makes the line
	// malformed.
	var level slog.Level
	if err := level.UnmarshalText([]byte(levelStr)); err != nil {
		return logRecord{}, false
	}

	delete(parsed, "msg")
	delete(parsed, "level")

	keys := make([]string, 0, len(parsed))
	for k := range parsed {
		keys = append(keys, k)
	}
	sort.Strings(keys) // determinism

	rec := logRecord{msg: msg, level: level}
	for _, k := range keys {
		rec.args = append(rec.args, k, parsed[k])
	}
	return rec, true
}

// streamPluginLog reads the guest's log stream line by line until EOF, and for
// each line: (1) calls onActivity (the idle-timeout reset), and (2) re-emits the
// line into the host's slog with plugin provenance. A well-formed slog line is
// re-emitted at its own level; a malformed line is never dropped and never
// fatal -- it is emitted as an Error record carrying the fixed malformed message
// and the original text in the "raw" attribute. Nothing is retained in memory.
//
// It returns when the reader reaches EOF (the host closes the pipe writer after
// the guest call completes), so the caller can join it before returning.
func streamPluginLog(ctx context.Context, r io.Reader, pluginID string, onActivity func()) {
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		if onActivity != nil {
			onActivity()
		}
		line := scanner.Text()
		rec, ok := parsePluginLogLine(line)
		if !ok {
			slog.ErrorContext(ctx, malformedLogMessage,
				logAttrPlugin, pluginID, logAttrKind, "portable", logAttrRaw, line)
			continue
		}
		args := append([]any{logAttrPlugin, pluginID, logAttrKind, "portable"}, rec.args...)
		slog.Log(ctx, rec.level, rec.msg, args...)
	}
}
