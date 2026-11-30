package triage_test

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/triage"
)

func TestParseCVSSv3(t *testing.T) {
	want := triage.CVSSv3{
		AccessVector:       "N",
		AttackComplexity:   "L",
		PrivilegesRequired: "H",
		UserInteraction:    "R",
		Scope:              "C",
		Confidentiality:    "H",
		Integrity:          "L",
		Availability:       "N",
	}
	tests := []struct {
		name    string
		vector  string
		want    triage.CVSSv3
		wantErr string
	}{
		{name: "without prefix", vector: "AV:N/AC:L/PR:H/UI:R/S:C/C:H/I:L/A:N", want: want},
		{name: "with the 3.1 prefix", vector: "CVSS:3.1/AV:N/AC:L/PR:H/UI:R/S:C/C:H/I:L/A:N", want: want},
		{name: "with the 3.0 prefix", vector: "CVSS:3.0/AV:N/AC:L/PR:H/UI:R/S:C/C:H/I:L/A:N", want: want},
		{name: "in another order", vector: "A:N/I:L/C:H/S:C/UI:R/PR:H/AC:L/AV:N", want: want},
		{name: "temporal and environmental metrics are ignored", vector: "AV:N/AC:L/PR:H/UI:R/S:C/C:H/I:L/A:N/E:P/RL:O/RC:C/CR:H", want: want},
		{name: "the last of a repeated metric counts", vector: "AV:P/AC:L/PR:H/UI:R/S:C/C:H/I:L/A:N/AV:N", want: want},
		{name: "a metric is missing", vector: "AV:N/AC:L/PR:H/UI:R/S:C/C:H/I:L", wantErr: "A is missing"},
		{name: "a value the metric does not have", vector: "AV:X/AC:L/PR:H/UI:R/S:C/C:H/I:L/A:N", wantErr: `"X" is not a value of AV`},
		{name: "a value of more than one letter", vector: "AV:NN/AC:L/PR:H/UI:R/S:C/C:H/I:L/A:N", wantErr: "is not a value of AV"},
		{name: "a part without value", vector: "AV:N/AC/PR:H/UI:R/S:C/C:H/I:L/A:N", wantErr: "not of the form metric:value"},
		{name: "a vector of version 2", vector: "AV:N/AC:L/Au:N/C:P/I:P/A:P", wantErr: `"P" is not a value of C`},
		{name: "a vector of version 4", vector: "CVSS:4.0/AV:N/AC:L/AT:N/PR:N/UI:N/VC:H/VI:H/VA:H/SC:N/SI:N/SA:N", wantErr: "another version"},
		{name: "empty", vector: "", wantErr: "AV is missing"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := triage.ParseCVSSv3(tt.vector)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			require.NoError(t, got.Validate())
		})
	}
}

func TestCVSSv3Forms(t *testing.T) {
	const vector = "AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H"
	cvss, err := triage.ParseCVSSv3("CVSS:3.1/" + vector)
	require.NoError(t, err)
	assert.Equal(t, vector, cvss.String())

	// The object odg-core stores as the "cvss" member of a vulnerability.
	data, err := json.Marshal(cvss, runtime.JSONOptions)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"access_vector": "N", "attack_complexity": "L", "user_interaction": "N", "privileges_required": "N",
		"scope": "U", "confidentiality": "H", "integrity": "H", "availability": "H"
	}`, string(data))

	var members map[string]any
	require.NoError(t, json.Unmarshal(data, &members))
	back, ok := triage.CVSSv3FromData(map[string]any{"cvss": members})
	require.True(t, ok)
	assert.Equal(t, cvss, back)
}

func TestCVSSv3FromData(t *testing.T) {
	_, ok := triage.CVSSv3FromData(map[string]any{"cvss": nil})
	assert.False(t, ok, "a vulnerability without vector")
	_, ok = triage.CVSSv3FromData(map[string]any{})
	assert.False(t, ok)
	_, ok = triage.CVSSv3FromData(map[string]any{"cvss": map[string]any{"access_vector": "N"}})
	assert.False(t, ok, "metrics that are not complete")

	require.ErrorContains(t, triage.CVSSv3{AccessVector: "Q"}.Validate(), "invalid CVSS v3 metric AV")
}
