package triage_test

import (
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/triage"
)

const day = 24 * 60 * 60

func TestAPTUnmarshal(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		seconds int64
		input   bool
		none    bool
		wantErr string
	}{
		{name: "null is no processing time", in: `null`, none: true},
		{name: "the literal input", in: `"input"`, input: true},
		{name: "a bare number counts days", in: `120`, seconds: 120 * day},
		{name: "zero is a processing time", in: `0`, seconds: 0},
		{name: "a whole number written as a float counts days", in: `30.0`, seconds: 30 * day},
		{name: "a string without unit counts days", in: `"90"`, seconds: 90 * day},
		{name: "seconds", in: `"45s"`, seconds: 45},
		{name: "seconds, long", in: `"45sec"`, seconds: 45},
		{name: "minutes", in: `"3m"`, seconds: 180},
		{name: "minutes, long", in: `"3min"`, seconds: 180},
		{name: "hours", in: `"2h"`, seconds: 7200},
		{name: "hours, long", in: `"2hr"`, seconds: 7200},
		{name: "days", in: `"7d"`, seconds: 7 * day},
		{name: "weeks", in: `"2w"`, seconds: 14 * day},
		{name: "years", in: `"1y"`, seconds: 365 * day},
		{name: "years, long", in: `"1yr"`, seconds: 365 * day},
		{name: "years, as odg-core documents them", in: `"1a"`, seconds: 365 * day},
		{name: "a space before the unit and upper case", in: `" 10 D "`, seconds: 10 * day},
		{name: "what APT writes", in: `"10368000s"`, seconds: 120 * day},
		{name: "an empty string is no processing time", in: `""`, none: true},
		{name: "an unknown unit", in: `"3 fortnights"`, wantErr: "unknown unit"},
		{name: "no number", in: `"soon"`, wantErr: "must be"},
		{name: "a negative number", in: `-1`, wantErr: "whole, non-negative"},
		{name: "a fraction", in: `1.5`, wantErr: "whole, non-negative"},
		{name: "a hundred years of days", in: `36500`, seconds: 36500 * day},
		{name: "a number that can only be seconds", in: `86400`, wantErr: `for a number of seconds write "86400s"`},
		{name: "the same number as a string", in: `"86400"`, wantErr: `for a number of seconds write "86400s"`},
		{name: "a boolean", in: `true`, wantErr: "must be null"},
		{name: "too long", in: `"999999999999999y"`, wantErr: "too long"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var apt triage.APT
			err := json.Unmarshal([]byte(tt.in), &apt)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)

			seconds, isDuration := apt.Seconds()
			assert.Equal(t, tt.input, apt.Input())
			assert.Equal(t, tt.none, apt.IsZero())
			assert.Equal(t, !tt.input && !tt.none, isDuration)
			if isDuration {
				assert.Equal(t, tt.seconds, seconds)
				duration, ok := apt.Duration()
				assert.True(t, ok)
				assert.Equal(t, time.Duration(tt.seconds)*time.Second, duration)
			}
		})
	}
}

func TestAPTMarshalIsReadBackUnchanged(t *testing.T) {
	tests := []struct {
		name string
		apt  triage.APT
		want string
	}{
		{name: "none", apt: triage.APT{}, want: `null`},
		{name: "input", apt: triage.APTInput(), want: `"input"`},
		{name: "a duration is written in seconds with its unit", apt: triage.APTSeconds(120 * day), want: `"10368000s"`},
		{name: "zero", apt: triage.APTSeconds(0), want: `"0s"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, err := json.Marshal(tt.apt, runtime.JSONOptions)
			require.NoError(t, err)
			assert.Equal(t, tt.want, string(data))

			var back triage.APT
			require.NoError(t, json.Unmarshal(data, &back))
			assert.Equal(t, tt.apt, back)
		})
	}
}

func TestParseAPT(t *testing.T) {
	apt, err := triage.ParseAPT("2w")
	require.NoError(t, err)
	assert.Equal(t, "1209600s", apt.String())
	assert.Equal(t, "input", triage.APTInput().String())
	assert.Empty(t, triage.APT{}.String())

	negative, ok := triage.APTSeconds(-5).Seconds()
	assert.True(t, ok)
	assert.Zero(t, negative)
}
