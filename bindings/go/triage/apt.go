package triage

import (
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// aptInputLiteral is the allowed processing time of a categorisation whose deadline is
// given by the person who rescores to it.
const aptInputLiteral = "input"

type aptKind uint8

const (
	aptNone aptKind = iota
	aptInput
	aptDuration
)

// maxAPTSeconds is the largest allowed processing time, so that it fits a time.Duration.
const maxAPTSeconds = math.MaxInt64 / int64(time.Second)

// maxBareDays is the largest number that is read as a number of days when it has no
// unit: a hundred years. What odg-core's /features route emits (MarshalFeatures) are
// numbers of seconds; a day in seconds is already more than this, so a document of that
// form is rejected instead of being read as something else.
const maxBareDays = 100 * 365

// APT is the allowed processing time of a categorisation: how long after its discovery a
// finding of that categorisation may stay unassessed.
//
// It is one of three things: nothing (the zero value; findings of the categorisation have
// no deadline), a duration, or "input" (the deadline is given by the person who rescores
// a finding to the categorisation).
//
// A duration is written as a number with an optional unit: s or sec, m or min, h or hr,
// d (the default), w, and y, yr or a for 365 days. A number without unit, in a
// configuration file as well as in JSON, counts days and may be at most 36500; a larger
// one is rejected, because it is most likely a number of seconds. APT itself is written
// as "<seconds>s", so that what was written can be read again without changing its
// meaning.
type APT struct {
	kind    aptKind
	seconds int64
}

// APTSeconds returns the allowed processing time of the given number of seconds. A
// negative number counts as zero.
func APTSeconds(seconds int64) APT {
	return APT{kind: aptDuration, seconds: min(max(seconds, 0), maxAPTSeconds)}
}

// APTInput returns the allowed processing time "input".
func APTInput() APT {
	return APT{kind: aptInput}
}

// ParseAPT parses "input" or a number with an optional unit, as described at APT. An
// empty string is no allowed processing time.
func ParseAPT(s string) (APT, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return APT{}, nil
	}
	if s == aptInputLiteral {
		return APTInput(), nil
	}
	digits := 0
	for digits < len(s) && s[digits] >= '0' && s[digits] <= '9' {
		digits++
	}
	if digits == 0 {
		return APT{}, fmt.Errorf("invalid allowed processing time %q: must be %q or a number with an optional unit", s, aptInputLiteral)
	}
	count, err := strconv.ParseInt(s[:digits], 10, 64)
	if err != nil {
		return APT{}, fmt.Errorf("invalid allowed processing time %q: %w", s, err)
	}
	var perUnit int64
	switch unit := strings.ToLower(strings.TrimSpace(s[digits:])); unit {
	case "s", "sec":
		perUnit = 1
	case "m", "min":
		perUnit = 60
	case "h", "hr":
		perUnit = 60 * 60
	case "":
		if count > maxBareDays {
			return APT{}, newBareNumberError(s)
		}
		perUnit = 24 * 60 * 60
	case "d":
		perUnit = 24 * 60 * 60
	case "w":
		perUnit = 7 * 24 * 60 * 60
	case "y", "yr", "a":
		perUnit = 365 * 24 * 60 * 60
	default:
		return APT{}, fmt.Errorf("invalid allowed processing time %q: unknown unit %q, must be one of s, sec, m, min, h, hr, d, w, y, yr, a", s, unit)
	}
	if count > maxAPTSeconds/perUnit {
		return APT{}, fmt.Errorf("invalid allowed processing time %q: too long", s)
	}
	return APT{kind: aptDuration, seconds: count * perUnit}, nil
}

// IsZero reports whether a is no allowed processing time at all.
func (a APT) IsZero() bool {
	return a.kind == aptNone
}

// Input reports whether a is "input".
func (a APT) Input() bool {
	return a.kind == aptInput
}

// Seconds returns the duration in seconds. It reports false when a is not a duration.
func (a APT) Seconds() (int64, bool) {
	return a.seconds, a.kind == aptDuration
}

// Duration returns the duration. It reports false when a is not a duration.
func (a APT) Duration() (time.Duration, bool) {
	return time.Duration(a.seconds) * time.Second, a.kind == aptDuration
}

// String returns a in the form ParseAPT reads: "", "input" or "<seconds>s".
func (a APT) String() string {
	switch a.kind {
	case aptInput:
		return aptInputLiteral
	case aptDuration:
		return strconv.FormatInt(a.seconds, 10) + "s"
	default:
		return ""
	}
}

// MarshalJSONTo writes a as null, "input" or "<seconds>s".
func (a APT) MarshalJSONTo(enc *jsontext.Encoder) error {
	if a.kind == aptNone {
		return enc.WriteToken(jsontext.Null)
	}
	return enc.WriteToken(jsontext.String(a.String()))
}

// UnmarshalJSONFrom reads null, "input", a number (days) or a string holding a number
// with an optional unit.
func (a *APT) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	tok, err := dec.ReadToken()
	if err != nil {
		return err
	}
	switch tok.Kind() {
	case 'n':
		*a = APT{}
		return nil
	case '"':
		*a, err = ParseAPT(tok.String())
		return err
	case '0':
		// A whole number that is written with a fraction ("120.0") is what YAML makes of a
		// float; it counts days like any other bare number.
		days, err := tok.Float()
		if err != nil || days < 0 || days != math.Trunc(days) {
			return fmt.Errorf("invalid allowed processing time %s: must be a whole, non-negative number of days", tok.String())
		}
		if days > maxBareDays {
			return newBareNumberError(tok.String())
		}
		*a = APT{kind: aptDuration, seconds: int64(days) * 24 * 60 * 60}
		return nil
	default:
		return errors.New("invalid allowed processing time: must be null, a number of days or a string")
	}
}

// newBareNumberError rejects a number without unit that is too large to be a number of days.
func newBareNumberError(number string) error {
	return fmt.Errorf("invalid allowed processing time %s: a number without unit counts days, and this many are more than %d years; "+
		"for a number of seconds write %q", number, maxBareDays/365, number+"s")
}

// marshalAPTAsSeconds writes an allowed processing time the way odg-core's /features route
// does: a number of seconds, "input" or null.
func marshalAPTAsSeconds(enc *jsontext.Encoder, a APT) error {
	switch a.kind {
	case aptInput:
		return enc.WriteToken(jsontext.String(aptInputLiteral))
	case aptDuration:
		return enc.WriteToken(jsontext.Int(a.seconds))
	default:
		return enc.WriteToken(jsontext.Null)
	}
}
