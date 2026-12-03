package sarif_test

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/sarif"
	"ocm.software/open-component-model/bindings/go/scan/service"
)

// foreign is a log as static analysis tools write it: two runs, rules with and without
// a security severity, results with and without fingerprints, and members this package
// has no use for.
const foreign = `{
  "$schema": "https://json.schemastore.org/sarif-2.1.0.json",
  "version": "2.1.0",
  "runs": [
    {
      "tool": {"driver": {
        "name": "CodeQL", "semanticVersion": "2.19.0", "version": "2.19.0",
        "rules": [
          {"id": "go/sql-injection", "name": "SqlInjection",
           "shortDescription": {"text": "Database query built from user-controlled sources"},
           "defaultConfiguration": {"level": "error"},
           "properties": {"security-severity": "8.8", "tags": ["security"], "precision": "high"}},
          {"id": "go/unused-variable", "shortDescription": {"text": "Unused variable"}, "defaultConfiguration": {"level": "note"}},
          {"id": "go/weak-hash", "properties": {"security-severity": "9.1"}}
        ]
      }},
      "invocations": [{"executionSuccessful": true, "startTimeUtc": "2026-12-01T08:00:00Z", "endTimeUtc": "2026-12-01T08:05:00.5Z"}],
      "artifacts": [{"location": {"uri": "db/query.go"}}],
      "results": [
        {
          "ruleId": "go/sql-injection", "ruleIndex": 0,
          "message": {"text": "This query depends on a user-provided value."},
          "locations": [{"physicalLocation": {"artifactLocation": {"uri": "db/query.go", "uriBaseId": "%SRCROOT%"},
                         "region": {"startLine": 42, "startColumn": 7, "endLine": 43}},
                         "logicalLocations": [{"fullyQualifiedName": "db.Query", "kind": "function"}]}],
          "partialFingerprints": {"primaryLocationLineHash": "39fa2ee980eb94b0:1", "primaryLocationStartColumnFingerprint": "6"},
          "codeFlows": [{"threadFlows": []}],
          "properties": {"github/alertNumber": 17}
        },
        {
          "ruleIndex": 1,
          "message": {"id": "default"},
          "locations": [{"physicalLocation": {"artifactLocation": {"uri": "main.go"}, "region": {"startLine": 3}}}]
        },
        {
          "ruleId": "go/weak-hash", "level": "warning",
          "message": {"text": "MD5 is used."},
          "locations": [{"logicalLocations": [{"name": "hash"}]}],
          "suppressions": [{"kind": "inSource", "justification": "checksum of a cache key, not a secret"},
                           {"kind": "external", "status": "rejected", "justification": "not agreed"}]
        },
        {"ruleId": "go/sql-injection", "kind": "pass", "message": {"text": "No injection in handlers."}},
        {"ruleId": "go/sql-injection", "kind": "notApplicable", "message": {"text": "No database."}}
      ]
    },
    {
      "tool": {"driver": {"name": "gitleaks"}},
      "results": [
        {"ruleId": "generic-api-key", "kind": "review", "message": {"text": "Possible key."},
         "fingerprints": {"v1": "abc"}},
        {"ruleId": "aws-access-token", "message": {"text": "Found in the history."}},
        {"ruleId": "aws-access-token", "message": {"text": "Found in the history."}},
        {"ruleId": "info", "kind": "informational", "level": "none", "message": {"text": "Scanned 12 commits."},
         "locations": [{"physicalLocation": {"artifactLocation": {"uri": "."}}}]}
      ]
    }
  ]
}`

func TestRead(t *testing.T) {
	log, err := sarif.Read(strings.NewReader(foreign))
	require.NoError(t, err)
	require.Len(t, log.Runs, 2)
	assert.Equal(t, "CodeQL", log.Runs[0].Tool.Driver.Name)
	assert.Equal(t, "2.19.0", log.Runs[0].Tool.Driver.Version)
	assert.Len(t, log.Runs[0].Tool.Driver.Rules, 3)
	assert.Len(t, log.Runs[0].Results, 5)
	assert.Equal(t, 0, *log.Runs[0].Results[0].RuleIndex)
	assert.Equal(t, &sarif.Region{StartLine: 42, StartColumn: 7, EndLine: 43}, log.Runs[0].Results[0].Locations[0].PhysicalLocation.Region)

	tests := []struct {
		name, doc, wantErr string
		notSARIF           bool
	}{
		{name: "another version", doc: `{"version": "2.0.0", "runs": []}`, wantErr: `not a SARIF 2.1.0 log: its version is "2.0.0"`, notSARIF: true},
		{name: "something else", doc: `{"bomFormat": "CycloneDX"}`, wantErr: `its version is ""`, notSARIF: true},
		{name: "a list", doc: `[]`, wantErr: "not a JSON object", notSARIF: true},
		{name: "not JSON", doc: `version: 2.1.0`, wantErr: "not a JSON object", notSARIF: true},
		{name: "a run without a tool", doc: `{"version": "2.1.0", "runs": [{"results": []}]}`, wantErr: "runs[0] names no tool"},
		{name: "a member of the wrong kind", doc: `{"version": "2.1.0", "runs": {}}`, wantErr: "failed to decode the SARIF log"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := sarif.Read(strings.NewReader(tt.doc))
			require.ErrorContains(t, err, tt.wantErr)
			assert.Equal(t, tt.notSARIF, errors.Is(err, sarif.ErrNotSARIF))
		})
	}
}

func TestReport(t *testing.T) {
	r := require.New(t)
	log, err := sarif.Read(strings.NewReader(foreign))
	r.NoError(err)
	report, err := sarif.Report(log, sarif.ReportOptions{})
	r.NoError(err)

	// A report as a scanner makes it: it passes what the scanner contract checks.
	r.NoError(service.ValidateReport(report, nil, []scan.FindingType{sarif.DefaultFindingType}))
	r.Equal(scan.TargetKindFile, report.Target)
	r.Len(report.Results, 1)
	r.Empty(report.Results[0].Platform)
	r.Empty(report.Results[0].Vulnerabilities)
	r.Equal(map[string]string{"sarif_tools": "CodeQL 2.19.0, gitleaks", "sarif_results_not_findings": "2"}, report.Details)
	r.Equal(time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC), report.StartedAt)
	r.Equal(time.Date(2026, 12, 1, 8, 5, 0, 500_000_000, time.UTC), report.FinishedAt)
	r.Empty(report.ScannerVersion, "two tools have no one version")

	findings := report.Results[0].Other
	r.Len(findings, 6, "what passed or does not apply is no finding; a result reported twice is one")
	data := make([]map[string]any, len(findings))
	for i, finding := range findings {
		r.Equal(sarif.DefaultFindingType, finding.Type)
		r.NoError(json.Unmarshal(finding.Data, &data[i]))
	}

	r.Equal(map[string]any{
		// The partial fingerprints, in the order of their names.
		"key":      "primaryLocationLineHash=39fa2ee980eb94b0:1;primaryLocationStartColumnFingerprint=6",
		"rule_id":  "go/sql-injection",
		"level":    "error",
		"message":  "This query depends on a user-provided value.",
		"severity": "HIGH",
		"locations": []any{map[string]any{
			"uri": "db/query.go", "start_line": float64(42), "end_line": float64(43), "logical": "db.Query",
		}},
		"tool":       map[string]any{"name": "CodeQL", "version": "2.19.0"},
		"properties": map[string]any{"github/alertNumber": float64(17)},
	}, data[0])
	r.Nil(findings[0].Assessment)

	// No fingerprint: the rule, found by its index, and the place. No message of its
	// own: the description of the rule. No level: the default of the rule.
	r.Equal("go/unused-variable|main.go:3", data[1]["key"])
	r.Equal("go/unused-variable", data[1]["rule_id"])
	r.Equal("Unused variable", data[1]["message"])
	r.Equal("note", data[1]["level"])
	r.Equal("LOW", data[1]["severity"])
	r.Equal(map[string]any{}, data[1]["properties"])

	// The security severity of the rule counts before the level; a suppression that is
	// in force is what the source says about the finding.
	r.Equal("go/weak-hash|hash", data[2]["key"])
	r.Equal("warning", data[2]["level"])
	r.Equal("CRITICAL", data[2]["severity"])
	r.Equal([]any{map[string]any{"logical": "hash"}}, data[2]["locations"])
	r.NotNil(findings[2].Assessment)
	r.Equal("suppressed", findings[2].Assessment.Status)
	r.Equal("checksum of a cache key, not a secret", findings[2].Assessment.Comment)
	r.False(findings[2].Assessment.Automated)
	r.JSONEq(`{"suppressions": [{"kind": "inSource", "justification": "checksum of a cache key, not a secret"}]}`, string(findings[2].Assessment.Raw))

	// The second run. What a tool asks to be reviewed is a finding; it is no failure.
	r.Equal("v1=abc", data[3]["key"])
	r.Equal("none", data[3]["level"])
	r.Equal("NONE", data[3]["severity"])
	r.Equal(map[string]any{"name": "gitleaks"}, data[3]["tool"])
	// Neither fingerprint nor place: the rule and what it says. A warning by default.
	r.Equal("aws-access-token|Found in the history.", data[4]["key"])
	r.Equal("warning", data[4]["level"])
	r.Equal("MEDIUM", data[4]["severity"])
	r.Equal([]any{}, data[4]["locations"])
	r.Equal("info|.", data[5]["key"])
	r.Equal("NONE", data[5]["severity"])
}

func TestReportOptions(t *testing.T) {
	log := &sarif.Log{Version: sarif.Version, Runs: []sarif.Run{{
		Tool:    sarif.Tool{Driver: sarif.ToolComponent{Name: "semgrep", Version: "1.90.0"}},
		Results: []sarif.Result{{RuleID: "a", Message: sarif.Message{Text: "found"}, Properties: map[string]any{"security-severity": 4.0}}},
	}}}
	report, err := sarif.Report(log, sarif.ReportOptions{FindingType: "finding/semgrep"})
	require.NoError(t, err)
	require.Len(t, report.Results[0].Other, 1)
	assert.Equal(t, scan.FindingType("finding/semgrep"), report.Results[0].Other[0].Type)
	assert.Contains(t, string(report.Results[0].Other[0].Data), `"severity":"MEDIUM"`, "a security severity of the result itself, as a number")
	assert.Equal(t, "1.90.0", report.ScannerVersion, "the version of the one tool")
	assert.Equal(t, map[string]string{"sarif_tools": "semgrep 1.90.0"}, report.Details)

	_, err = sarif.Report(log, sarif.ReportOptions{FindingType: scan.FindingTypeVulnerability})
	require.ErrorContains(t, err, `cannot become findings of type "finding/vulnerability"`)
	_, err = sarif.Report(nil, sarif.ReportOptions{})
	require.Error(t, err)

	// A result nothing identifies cannot be told from the next one.
	log.Runs[0].Results = []sarif.Result{{}}
	_, err = sarif.Report(log, sarif.ReportOptions{})
	require.ErrorContains(t, err, "runs[0].results[0]: the result has neither a fingerprint nor a rule nor a location nor a message")

	// No results is a report without findings, and still a report.
	log.Runs[0].Results = nil
	report, err = sarif.Report(log, sarif.ReportOptions{})
	require.NoError(t, err)
	require.Len(t, report.Results, 1)
	assert.Empty(t, report.Results[0].Other)
	require.NoError(t, service.ValidateReport(report, nil, nil))
}

func TestSecuritySeverityBands(t *testing.T) {
	for value, want := range map[string]string{
		"10.0": "CRITICAL", "9.0": "CRITICAL", "8.9": "HIGH", "7.0": "HIGH", "6.9": "MEDIUM", "4.0": "MEDIUM", "3.9": "LOW", "0.1": "LOW",
		// What is no security severity leaves the level to say: an error.
		"0.0": "HIGH", "11": "HIGH", "high": "HIGH", "": "HIGH",
	} {
		log := &sarif.Log{Version: sarif.Version, Runs: []sarif.Run{{
			Tool:    sarif.Tool{Driver: sarif.ToolComponent{Name: "tool", Rules: []sarif.Rule{{ID: "a", Properties: map[string]any{"security-severity": value}}}}},
			Results: []sarif.Result{{RuleID: "a", Level: sarif.LevelError, Message: sarif.Message{Text: "found"}}},
		}}}
		report, err := sarif.Report(log, sarif.ReportOptions{})
		require.NoError(t, err)
		assert.Contains(t, string(report.Results[0].Other[0].Data), `"severity":"`+want+`"`, value)
	}
}

func TestWrite(t *testing.T) {
	log := &sarif.Log{Runs: []sarif.Run{
		{Tool: sarif.Tool{Driver: sarif.ToolComponent{Name: "empty"}}},
		{
			Tool: sarif.Tool{Driver: sarif.ToolComponent{Name: "tool", Version: "1", Rules: []sarif.Rule{{ID: "a"}}}},
			Results: []sarif.Result{{
				RuleID: "a", RuleIndex: new(0), Level: sarif.LevelNote, Message: sarif.Message{Text: "found"},
				Locations: []sarif.Location{{PhysicalLocation: &sarif.PhysicalLocation{
					ArtifactLocation: sarif.ArtifactLocation{URI: "a/b"}, Region: &sarif.Region{StartLine: 1},
				}}},
				Properties: map[string]any{"b": 1, "a": []string{"x"}},
			}},
		},
	}}
	var out bytes.Buffer
	require.NoError(t, log.Write(&out))
	// Line by line: the order of the members and the indentation are part of what is
	// promised, which comparing the logs as JSON would not see.
	assert.Equal(t, strings.Split(`{
  "$schema": "https://docs.oasis-open.org/sarif/sarif/v2.1.0/errata01/os/schemas/sarif-schema-2.1.0.json",
  "version": "2.1.0",
  "runs": [
    {
      "tool": {
        "driver": {
          "name": "empty"
        }
      },
      "results": []
    },
    {
      "tool": {
        "driver": {
          "name": "tool",
          "version": "1",
          "rules": [
            {
              "id": "a"
            }
          ]
        }
      },
      "results": [
        {
          "ruleId": "a",
          "ruleIndex": 0,
          "level": "note",
          "message": {
            "text": "found"
          },
          "locations": [
            {
              "physicalLocation": {
                "artifactLocation": {
                  "uri": "a/b"
                },
                "region": {
                  "startLine": 1
                }
              }
            }
          ],
          "properties": {
            "a": [
              "x"
            ],
            "b": 1
          }
        }
      ]
    }
  ]
}
`, "\n"), strings.Split(out.String(), "\n"), "an index of 0 is written, a column of 0 is not, and the properties are in the order of their names")
	assert.Empty(t, log.Version, "the log is not changed by writing it")

	read, err := sarif.Read(bytes.NewReader(out.Bytes()))
	require.NoError(t, err)
	assert.Equal(t, sarif.Version, read.Version)
	assert.Len(t, read.Runs, 2)

	var none *sarif.Log
	require.Error(t, none.Write(&out))
	require.ErrorContains(t, (&sarif.Log{Runs: []sarif.Run{{}}}).Write(&out), "runs[0] names no tool")

	out.Reset()
	require.NoError(t, (&sarif.Log{}).Write(&out))
	assert.Contains(t, out.String(), `"runs": []`, "a log without runs has an empty list of them")
}
