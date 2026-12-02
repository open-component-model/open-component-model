package importer

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/importer/legacymodel"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

func TestFingerprint(t *testing.T) {
	// SHA-256 of "legacy-db:5432/delivery".
	require.Equal(t, "2fa19e6a9f2e291ba3ee55564c4c436694cf3ccd420461b3dc2b7eb7c70d7ed3", Fingerprint("legacy-db", 5432, "delivery"))
	require.NotEqual(t, Fingerprint("legacy-db", 5432, "delivery"), Fingerprint("legacy-db", 5433, "delivery"))
	require.NotEqual(t, Fingerprint("legacy-db", 5432, "delivery"), Fingerprint("legacy-db", 5432, "other"))
}

func TestOpenSourceRefusesWhatIsNoURLOfADatabase(t *testing.T) {
	never := func(context.Context, string, int, string) (string, string, error) {
		return "", "", errors.New("the graph has no credentials for it")
	}
	tests := []struct {
		name  string
		url   string
		login Login
		want  string
	}{
		{name: "no URL", url: "host=legacy dbname=delivery", want: `scheme ""`},
		{name: "another scheme", url: "mysql://legacy/delivery", want: `scheme "mysql"`},
		{name: "no database", url: "postgres://legacy:5432/", login: never, want: "names no host or no database"},
		{name: "no user and nobody to ask", url: "postgres://legacy:5432/delivery", want: "names no user"},
		{name: "no user and no credentials", url: "postgres://legacy:5432/delivery", login: never, want: "the graph has no credentials for it"},
		{name: "not parseable", url: "postgres://le gacy/delivery", want: "cannot be parsed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := OpenSource(t.Context(), tt.url, tt.login)
			require.ErrorContains(t, err, tt.want)
		})
	}

	t.Run("the login of a URL without user is asked for by host, port and database", func(t *testing.T) {
		var asked []any
		_, err := OpenSource(t.Context(), "postgresql://legacy.example.org/delivery?sslmode=disable",
			func(_ context.Context, host string, port int, database string) (string, string, error) {
				asked = []any{host, port, database}
				return "", "", errors.New("stop here")
			})
		require.ErrorContains(t, err, "stop here")
		require.Equal(t, []any{"legacy.example.org", 5432, "delivery"}, asked)
	})

	t.Run("an error does not repeat what the URL holds", func(t *testing.T) {
		secret := "s3" + "cr3t-of-the-test"
		_, err := OpenSource(t.Context(), "postgres://user:"+secret+"@le gacy/delivery", nil)
		require.Error(t, err)
		require.NotContains(t, err.Error(), secret)
	})
}

func decided(change func(*triage.Rescoring)) *triage.Rescoring {
	allowed := 24 * time.Hour
	due := time.Date(2024, 9, 1, 0, 0, 0, 0, time.UTC)
	rescoring := &triage.Rescoring{
		ID:          "one",
		FindingType: scan.FindingTypeVulnerability,
		Subject:     triage.Subject{Keys: []string{"openssl"}, IDs: []string{"CVE-1", "GHSA-1"}},
		Scope:       triage.RescoringScope{Scope: triage.ScopeComponent, ComponentName: "example.org/app"},
		Severity:    "MEDIUM", Comment: "not reachable",
		AllowedProcessingTime: &allowed, DueDate: &due,
		MatchingRules: []string{"custom-rescoring"},
		CreatedAt:     time.Date(2024, 5, 1, 12, 0, 0, 123_456_000, time.UTC),
	}
	if change != nil {
		change(rescoring)
	}
	return rescoring
}

func TestKeyOfARescoring(t *testing.T) {
	base, err := keyOf("", decided(nil))
	require.NoError(t, err)

	same := []struct {
		name   string
		change func(*triage.Rescoring)
	}{
		{"another id", func(r *triage.Rescoring) { r.ID = "two" }},
		{"the ids in another order", func(r *triage.Rescoring) { r.Subject.IDs = []string{"GHSA-1", "CVE-1"} }},
		{"other rules", func(r *triage.Rescoring) { r.MatchingRules = nil }},
		{"the same instant in another zone", func(r *triage.Rescoring) { r.CreatedAt = r.CreatedAt.In(time.FixedZone("x", 7200)) }},
		{"less than the database keeps of the instant", func(r *triage.Rescoring) { r.CreatedAt = r.CreatedAt.Add(300 * time.Nanosecond) }},
		{"the due date at another hour of its day", func(r *triage.Rescoring) { r.DueDate = new(r.DueDate.Add(5 * time.Hour)) }},
	}
	for _, tt := range same {
		t.Run("a duplicate: "+tt.name, func(t *testing.T) {
			key, err := keyOf("", decided(tt.change))
			require.NoError(t, err)
			require.Equal(t, base, key)
		})
	}

	different := []struct {
		name   string
		change func(*triage.Rescoring)
	}{
		{"another finding type", func(r *triage.Rescoring) { r.FindingType = triage.FindingTypeLicense }},
		{"another package", func(r *triage.Rescoring) { r.Subject.Keys = []string{"libssl"} }},
		{"another id of the issue", func(r *triage.Rescoring) { r.Subject.IDs = []string{"CVE-1"} }},
		{"another scope", func(r *triage.Rescoring) { r.Scope = triage.RescoringScope{Scope: triage.ScopeGlobal} }},
		{"another component", func(r *triage.Rescoring) { r.Scope.ComponentName = "example.org/other" }},
		{"another severity", func(r *triage.Rescoring) { r.Severity = "NONE" }},
		{"another comment", func(r *triage.Rescoring) { r.Comment = "" }},
		{"no allowed processing time", func(r *triage.Rescoring) { r.AllowedProcessingTime = nil }},
		{"another due date", func(r *triage.Rescoring) { r.DueDate = new(r.DueDate.AddDate(0, 0, 1)) }},
		{"a microsecond later", func(r *triage.Rescoring) { r.CreatedAt = r.CreatedAt.Add(time.Microsecond) }},
	}
	for _, tt := range different {
		t.Run("no duplicate: "+tt.name, func(t *testing.T) {
			key, err := keyOf("", decided(tt.change))
			require.NoError(t, err)
			require.NotEqual(t, base, key)
		})
	}

	t.Run("no duplicate: another tenant", func(t *testing.T) {
		key, err := keyOf("team-a", decided(nil))
		require.NoError(t, err)
		require.NotEqual(t, base, key)
	})
}

func TestCandidatesAboutAFinding(t *testing.T) {
	var c candidates
	c.add(*decided(func(r *triage.Rescoring) { r.ID = "both" }))
	c.add(*decided(func(r *triage.Rescoring) { r.ID = "cve"; r.Subject.IDs = []string{"CVE-1"} }))
	c.add(*decided(func(r *triage.Rescoring) { r.ID = "other"; r.Subject.IDs = []string{"CVE-2"} }))
	c.add(*decided(func(r *triage.Rescoring) { r.ID = "license"; r.FindingType = triage.FindingTypeLicense }))

	ids := func(rescorings []triage.Rescoring) []string {
		var out []string
		for _, r := range rescorings {
			out = append(out, r.ID)
		}
		return out
	}
	require.Equal(t, []string{"both", "cve"}, ids(c.about(scan.FindingTypeVulnerability, []string{"CVE-1"}, nil)))
	require.Equal(t, []string{"both", "cve"}, ids(c.about(scan.FindingTypeVulnerability, []string{"CVE-1", "GHSA-1"}, nil)), "each once")
	require.Equal(t, []string{"other"}, ids(c.about(scan.FindingTypeVulnerability, []string{"CVE-2"}, nil)))
	require.Empty(t, c.about(scan.FindingTypeVulnerability, []string{"CVE-3"}, nil))
	require.Empty(t, c.about(triage.FindingTypeMalware, []string{"CVE-1"}, nil))
	require.Empty(t, (&candidates{}).about(scan.FindingTypeVulnerability, []string{"CVE-1"}, nil))
}

func TestLegacyState(t *testing.T) {
	policy, err := triage.NewPolicy(triage.DefaultConfig(), nil)
	require.NoError(t, err)
	discovered := time.Date(2024, 4, 20, 0, 0, 0, 0, time.UTC)
	resource := scan.Resource{ComponentName: "example.org/app", ComponentVersion: "1.2.0", Name: "image", Version: "1.2.0", Type: "ociImage"}
	finding := &legacymodel.Finding{
		Resource: resource, Datasource: "bdba", DiscoveredAt: discovered,
		Finding: triage.Finding{Type: scan.FindingTypeVulnerability, Data: map[string]any{
			"severity": "HIGH", "package_name": "openssl", "package_version": "1.1.1", "cve": "CVE-2024-0001", "cvss_score": 7.5,
		}},
	}
	entry := &legacymodel.Entry{AllowedProcessingTime: "2592000s"}
	rescoring := func(id string, scope triage.Scope, severity string, at time.Time) triage.Rescoring {
		return triage.Rescoring{
			ID: id, FindingType: scan.FindingTypeVulnerability,
			Subject:  triage.Subject{Keys: []string{"openssl"}, IDs: []string{"CVE-2024-0001"}},
			Scope:    triage.ScopeFor(resource, scope),
			Severity: severity, CreatedAt: at,
		}
	}
	older, newer := discovered.AddDate(0, 0, 1), discovered.AddDate(0, 0, 2)

	t.Run("without a rescoring it is what the policy makes of the finding", func(t *testing.T) {
		state, err := legacyState(&policy, entry, finding, nil)
		require.NoError(t, err)
		require.Equal(t, LegacyEffective{
			Severity: "HIGH", EffectiveSeverity: "HIGH", DueDate: new("2024-05-20"), DiscoveryDate: "2024-04-20",
			AllowedProcessingTime: "2592000s", TriagePolicy: policy.Hash,
		}, state)
	})

	t.Run("of the rescorings that apply the newest counts, whatever its scope", func(t *testing.T) {
		state, err := legacyState(&policy, entry, finding, []triage.Rescoring{
			rescoring("artefact", triage.ScopeArtefact, "MEDIUM", older),
			rescoring("global", triage.ScopeGlobal, "NONE", newer),
		})
		require.NoError(t, err)
		require.Equal(t, "NONE", state.EffectiveSeverity)
		require.Equal(t, &LegacyEffectiveRescoring{LegacyID: "global", CreationDate: newer, Severity: "NONE", Scope: triage.ScopeGlobal}, state.Rescoring)
		require.Nil(t, state.DueDate, "what is not to be fixed has no deadline")

		// The service decides the other way round: by scope first.
		selected, err := triage.SelectRescoring(resource, finding.Finding, []triage.Rescoring{
			rescoring("artefact", triage.ScopeArtefact, "MEDIUM", older),
			rescoring("global", triage.ScopeGlobal, "NONE", newer),
		})
		require.NoError(t, err)
		require.Equal(t, "artefact", selected.ID)
	})

	t.Run("a rescoring that applies sets the deadline the policy gives its severity", func(t *testing.T) {
		state, err := legacyState(&policy, entry, finding, []triage.Rescoring{rescoring("only", triage.ScopeSingle, "MEDIUM", older)})
		require.NoError(t, err)
		require.Equal(t, "MEDIUM", state.EffectiveSeverity)
		require.Equal(t, new("2024-07-19"), state.DueDate, "90 days after the discovery")
	})

	t.Run("a rescoring for another usage does not apply", func(t *testing.T) {
		elsewhere := rescoring("elsewhere", triage.ScopeComponent, "NONE", newer)
		elsewhere.Scope.ComponentName = "example.org/other"
		state, err := legacyState(&policy, entry, finding, []triage.Rescoring{elsewhere})
		require.NoError(t, err)
		require.Nil(t, state.Rescoring)
		require.Equal(t, "HIGH", state.EffectiveSeverity)
	})

	t.Run("a severity the policy does not have is recorded as the rescoring says it", func(t *testing.T) {
		state, err := legacyState(&policy, entry, finding, []triage.Rescoring{rescoring("old", triage.ScopeGlobal, "BLOCKER", newer)})
		require.NoError(t, err)
		require.Equal(t, "BLOCKER", state.EffectiveSeverity)
		require.NotNil(t, state.Rescoring)
		require.Nil(t, state.DueDate)
	})

	t.Run("a finding of a type the policy does not know keeps the severity of its data", func(t *testing.T) {
		malware := &legacymodel.Finding{
			Resource: resource, Datasource: "clamav", DiscoveredAt: discovered,
			Finding: triage.Finding{Type: triage.FindingTypeMalware, Data: map[string]any{
				"severity": "BLOCKER", "finding": map[string]any{"filename": "bin/x", "content_digest": "sha256:aa", "malware": "Eicar"},
			}},
		}
		state, err := legacyState(&policy, &legacymodel.Entry{}, malware, nil)
		require.NoError(t, err)
		require.Equal(t, LegacyEffective{Severity: "BLOCKER", EffectiveSeverity: "BLOCKER", DiscoveryDate: "2024-04-20", TriagePolicy: policy.Hash}, state)

		document, err := json.Marshal(state, ocmruntime.JSONOptions)
		require.NoError(t, err)
		require.JSONEq(t, `{"severity":"BLOCKER","effective_severity":"BLOCKER","rescoring":null,"due_date":null,
			"discovery_date":"2024-04-20","triage_policy":"`+policy.Hash+`"}`, string(document))
	})
}

func TestMergeFindings(t *testing.T) {
	at := func(day int) time.Time { return time.Date(2024, 5, day, 0, 0, 0, 0, time.UTC) }
	finding := func(name, cve, severity string, first, last, discovered time.Time) legacymodel.Finding {
		return legacymodel.Finding{
			Resource: scan.Resource{Name: name}, Datasource: "bdba", Key: "openssl|1|" + cve,
			Finding:     triage.Finding{Type: scan.FindingTypeVulnerability, Data: map[string]any{"cve": cve, "severity": severity}},
			FirstSeenAt: first, LastSeenAt: last, DiscoveredAt: discovered,
		}
	}
	// Two usages that are one artifact, and one that is another.
	artifacts := map[string]int64{"a": 7, "b": 7, "c": 9}
	uploads := mergeFindings([]legacymodel.Finding{
		finding("a", "CVE-1", "HIGH", at(3), at(20), at(2)),
		finding("c", "CVE-1", "HIGH", at(4), at(5), at(4)),
		finding("b", "CVE-1", "LOW", at(5), at(10), at(1)),
		finding("b", "CVE-2", "LOW", at(6), at(7), time.Time{}),
	}, func(f *legacymodel.Finding) int64 { return artifacts[f.Resource.Name] })

	require.Len(t, uploads, 3)
	merged := uploads[0]
	assert.Equal(t, int64(7), merged.ArtifactID)
	assert.Equal(t, "LOW", merged.Data["severity"], "the data of the last row")
	assert.True(t, at(3).Equal(merged.FirstSeenAt), "seen first when the first of them was")
	assert.True(t, at(20).Equal(merged.LastSeenAt), "seen last when the last of them was")
	assert.True(t, at(1).Equal(merged.DiscoveredAt), "discovered when the first of them was")
	assert.Equal(t, int64(9), uploads[1].ArtifactID)
	assert.Equal(t, "CVE-2", uploads[2].Data["cve"])
	assert.True(t, uploads[2].DiscoveredAt.IsZero())
}

func TestPositionAfterAPass(t *testing.T) {
	counts := Counts{Assessed: 3}
	c := cursor{Phase: PhaseRows, Pass: passRescorings, LastID: "ff", Counts: counts}
	c.after()
	require.Equal(t, cursor{Phase: PhaseRows, Pass: passScanInfos, Counts: counts}, c)
	c.LastID = "ff"
	c.after()
	require.Equal(t, cursor{Phase: PhaseRows, Pass: passEntries, Counts: counts}, c)
	c.LastID = "ff"
	c.after()
	require.Equal(t, cursor{Phase: PhaseReassess, Counts: counts}, c)

	for _, pass := range []string{passRescorings, passScanInfos, passEntries} {
		_, err := selectionOf(pass)
		require.NoError(t, err)
	}
	_, err := selectionOf("findings")
	require.ErrorContains(t, err, `unknown pass "findings"`)
}

func TestMapEntries(t *testing.T) {
	entry := func(id, datatype, data string) legacymodel.Entry {
		return legacymodel.Entry{
			ID: id, Type: datatype, Datasource: "bdba", ComponentName: "example.org/app", ComponentVersion: "1.0.0",
			ArtefactKind: "resource", ArtefactName: "image", ArtefactVersion: "1.0.0", ArtefactType: "ociImage",
			Data: jsontext.Value(data), CreationDate: time.Date(2024, 5, 1, 0, 0, 0, 0, time.UTC),
		}
	}
	entries := []legacymodel.Entry{
		entry("01", "finding/vulnerability", `{"severity":"HIGH","package_name":"openssl","package_version":"1","cve":"CVE-1","cvss_score":7.5}`),
		entry("02", "finding/vulnerability", `{"package_name":"openssl","package_version":"1","cve":"CVE-2"}`),
		entry("03", "finding/vulnerability", `{"severity":"HIGH","package_name":"openssl"}`),
		entry("04", "meta/artefact_scan_info", `{}`),
		entry("05", "rescorings", `{"finding":{"package_name":"openssl","cve":"CVE-1"},"referenced_type":"finding/vulnerability","severity":"NONE","user":{"username":"jane"}}`),
		entry("06", "rescorings", `{"finding":{"package_name":"openssl","cve":"CVE-1"},"referenced_type":"finding/vulnerability"}`),
		entry("07", "meta/responsibles", `{"referenced_type":"finding/vulnerability"}`),
		entry("08", "compliance/snapshots", `{"state":[]}`),
		entry("09", "", `{}`),
	}
	// odg-core copies the referenced type of the data into the column.
	entries[6].ReferencedType = "finding/vulnerability"
	r := &run{}
	b := r.mapEntries(entries)
	require.Equal(t, 9, b.rows)
	require.Equal(t, "09", b.lastID)
	require.Len(t, b.findings, 1)
	require.Len(t, b.scans, 1)
	require.Len(t, b.rescorings, 1)
	require.Len(t, b.metadata, 1)
	require.Len(t, b.metadata[0].ID, 64)
	require.Equal(t, "meta/responsibles", b.metadata[0].Type)
	require.Equal(t, "finding/vulnerability", b.metadata[0].ReferencedType)

	require.Equal(t, map[string]*TypeCount{
		"finding/vulnerability": {Rows: 3, Imported: 1, Skipped: map[string]int64{
			legacymodel.ReasonNotCategorisable: 1, legacymodel.ReasonFinding: 1,
		}},
		// Whether scan information and rescorings are imported is decided against what is stored.
		"meta/artefact_scan_info": {Rows: 1},
		"rescorings":              {Rows: 2, Skipped: map[string]int64{legacymodel.ReasonNoSeverity: 1}},
		"meta/responsibles":       {Rows: 1, Imported: 1},
		"compliance/snapshots":    {Rows: 1, Skipped: map[string]int64{ReasonNotImported: 1}},
		"(none)":                  {Rows: 1, Skipped: map[string]int64{ReasonNoType: 1}},
	}, b.counts.Types)
}

func TestCountsAreCopiedAndMerged(t *testing.T) {
	var counts Counts
	counts.row("rescorings")
	counts.skip("rescorings", ReasonDuplicate)
	counts.note("rescorings", NoteWidened)

	copied := counts.clone()
	copied.imported("rescorings")
	copied.skip("rescorings", ReasonDuplicate)
	copied.note("rescorings", NoteWidened)
	copied.row("structure_info")
	require.Equal(t, &TypeCount{Rows: 1, Skipped: map[string]int64{ReasonDuplicate: 1}, Notes: map[string]int64{NoteWidened: 1}}, counts.Types["rescorings"])
	require.NotContains(t, counts.Types, "structure_info")

	sum := merged(counts.clone(), &copied)
	require.Equal(t, int64(2), sum.Types["rescorings"].Rows)
	require.Equal(t, int64(1), sum.Types["rescorings"].Imported)
	require.Equal(t, int64(3), sum.Types["rescorings"].Skipped[ReasonDuplicate])
	require.Equal(t, int64(3), sum.Types["rescorings"].SkippedRows())
	require.Equal(t, int64(1), sum.Types["structure_info"].Rows)
}

func TestReport(t *testing.T) {
	report := &Report{Source: `database "delivery" on legacy:5432`, Operation: 7}
	report.Types = map[string]*TypeCount{
		"finding/vulnerability": {Rows: 10, Imported: 8, Skipped: map[string]int64{legacymodel.ReasonNotCategorisable: 2}},
		"rescorings":            {Rows: 3, Imported: 2, Skipped: map[string]int64{ReasonDuplicate: 1}, Notes: map[string]int64{NoteWidened: 1}},
	}
	report.FindingsOpened, report.Assessed, report.AssessmentsChanged, report.LegacyStates, report.LegacyRescored = 8, 8, 8, 8, 2

	var out bytes.Buffer
	require.NoError(t, report.Write(&out))
	// Line by line, whatever the widths of the columns.
	var lines [][]string
	for line := range strings.Lines(out.String()) {
		lines = append(lines, strings.Fields(line))
	}
	want := []string{
		`legacy import of database "delivery" on legacy:5432 (operation 7)`,
		`TYPE ROWS IMPORTED SKIPPED`,
		`finding/vulnerability 10 8 2`,
		`skipped: cannot be categorised by any policy 2`,
		`rescorings 3 2 1`,
		`skipped: duplicate 1`,
		`total 13 10 3`,
		`note: 1 of the imported rescorings: component version not kept: the scope binds none`,
		`findings: 8 new, 0 changed`,
		`assessed: 8 finding(s) in their usages, 8 assessment(s) written, 0 could not be assessed`,
		`legacy effective state: recorded for 8 finding(s), 2 of them rescored in the legacy database`,
	}
	require.Len(t, lines, len(want), out.String())
	for i := range want {
		require.Equal(t, strings.Fields(want[i]), lines[i])
	}
	require.NotRegexp(t, `[ \t]\n`, out.String(), "no line ends in blanks")

	t.Run("a dry run says so and reports the rows only", func(t *testing.T) {
		report.DryRun, report.Operation = true, 0
		var out bytes.Buffer
		require.NoError(t, report.Write(&out))
		require.Contains(t, out.String(), "(dry run: nothing was written)")
		require.NotContains(t, out.String(), "assessed:")
	})

	t.Run("a source that was imported", func(t *testing.T) {
		report.DryRun, report.AlreadyImported, report.Operation = false, true, 7
		var out bytes.Buffer
		require.NoError(t, report.Write(&out))
		require.Contains(t, out.String(), `already imported: database "delivery" on legacy:5432 (operation 7)`)
	})

	require.InDelta(t, 250.0, PhaseTiming{Items: 500, Duration: 2 * time.Second}.Rate(), 0.001)
	require.Zero(t, PhaseTiming{Items: 500}.Rate())
}
