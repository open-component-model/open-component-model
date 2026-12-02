// Package bench holds the database and scenario benchmarks of Open Delivery Gear and the
// synthetic inventory they run on.
//
// The benchmarks need PostgreSQL in Docker and run only when the environment variable
// ODG_BENCH_TIER is "m" or "l" (see the bench/odg task); without it every benchmark is
// skipped and nothing is started.
package bench

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// Scale is the size of the synthetic inventory.
type Scale string

// The scales of plan step 17.2.
const (
	// ScaleM is 5 000 artifacts, 10 000 resources, 20 policies, 250 000 findings,
	// 500 000 assessments and 500 rescorings.
	ScaleM Scale = "m"
	// ScaleL is ten times ScaleM.
	ScaleL Scale = "l"
)

// ParseScale returns the scale a benchmark tier runs at; ok is false for a tier without
// database benchmarks.
func ParseScale(tier string) (scale Scale, ok bool) {
	switch Scale(tier) {
	case ScaleM:
		return ScaleM, true
	case ScaleL:
		return ScaleL, true
	default:
		return "", false
	}
}

// Shape of the inventory. Everything is derived from the number of artifacts.
const (
	// Scanner is the scanner that has scanned every artifact, and the datasource of every
	// finding.
	Scanner = "trivy"

	artifactsM          = 5000
	usagesPerArtifact   = 2 // two component versions use every artifact
	findingsPerArtifact = 50
	policies            = 20
	rescoringsM         = 500
	components          = 100
	packages            = 500
	cves                = 2000
	tenants             = 4
	// Every fourth artifact is an image of two platforms; the second platform lacks the
	// last few findings of the first.
	twoPlatformsEvery   = 4
	secondPlatformLacks = 5
	// Discovery dates are spread over this many days before the seeding.
	discoverySpreadDays = 120
)

var versions = [usagesPerArtifact]string{"1.0.0", "1.1.0"}

// Dataset describes a seeded inventory. Ids are dense and start at 1: artifact i is used
// by the resources i and Artifacts+i; its findings have the ids
// (i-1)*FindingsPerArtifact+1 and following.
type Dataset struct {
	Scale Scale

	Artifacts           int
	Resources           int
	Policies            int
	Findings            int
	FindingsPerArtifact int
	Assessments         int
	Rescorings          int
	PolicyResources     int

	// PolicyIDs are the ids of the policies. The first is BigPolicy.
	PolicyIDs []string
	// BigPolicy selects half of the resources (every resource of the first component
	// version); the other policies share the rest.
	BigPolicy string
	// TriagePolicy is the hash of the active triage policy, the built-in default.
	TriagePolicy string
	// SeededAt is the time the rows are stamped with.
	SeededAt time.Time
	// Elapsed is how long the seeding took.
	Elapsed time.Duration
}

// seed is the state of one seeding.
type seed struct {
	artifacts  int
	rescorings int
	now        time.Time
	today      time.Time
	policy     triage.Policy
	// candidates are the rescorings by the id of the vulnerability they are about.
	candidates map[string][]triage.Rescoring
	rows       []rescoringRow
}

// Seed fills an empty, migrated database with the synthetic inventory of the scale. The
// rows are generated deterministically (the same call gives the same inventory, apart
// from timestamps) and loaded with COPY.
//
// What is seeded is consistent, as if the service had produced it: findings carry the
// keys and subjects the triage library derives, every assessment is what the active
// triage policy and the seeded rescorings give, every artifact has a succeeded scan
// whose report hash is that of Report.
//
// Monthly partitions are not created; call the store's EnsurePartitions first so that
// the scan history lands in its month.
func Seed(ctx context.Context, pool *pgxpool.Pool, scale Scale) (Dataset, error) {
	factor := 1
	switch scale {
	case ScaleM:
	case ScaleL:
		factor = 10
	default:
		return Dataset{}, fmt.Errorf("unknown scale %q", scale)
	}
	start := time.Now()
	policy, err := triage.NewPolicy(triage.DefaultConfig(), nil)
	if err != nil {
		return Dataset{}, err
	}
	now := start.UTC().Truncate(time.Microsecond)
	s := &seed{
		artifacts:  artifactsM * factor,
		rescorings: rescoringsM * factor,
		now:        now,
		today:      time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC),
		policy:     policy,
	}
	if err := s.buildRescorings(); err != nil {
		return Dataset{}, err
	}

	d := Dataset{
		Scale:               scale,
		Artifacts:           s.artifacts,
		Resources:           s.artifacts * usagesPerArtifact,
		Policies:            policies,
		Findings:            s.artifacts * findingsPerArtifact,
		FindingsPerArtifact: findingsPerArtifact,
		Assessments:         s.artifacts * usagesPerArtifact * findingsPerArtifact,
		Rescorings:          s.rescorings,
		PolicyResources:     s.artifacts * usagesPerArtifact,
		TriagePolicy:        policy.Hash,
		SeededAt:            now,
	}
	for p := range policies {
		d.PolicyIDs = append(d.PolicyIDs, policyID(p))
	}
	d.BigPolicy = d.PolicyIDs[0]

	for _, step := range []struct {
		name string
		load func(context.Context, *pgxpool.Pool) (int64, error)
		want int
	}{
		{"triage_policies", s.loadTriagePolicy, 1},
		{"artifacts", s.loadArtifacts, d.Artifacts},
		{"resources", s.loadResources, d.Resources},
		{"scan_policies", s.loadPolicies, d.Policies},
		{"policy_resources", s.loadPolicyResources, d.PolicyResources},
		{"findings", s.loadFindings, d.Findings},
		{"finding_lineage", s.loadLineage, d.Findings},
		{"rescorings", s.loadRescorings, d.Rescorings},
		{"assessments", s.loadAssessments, d.Assessments},
		{"resource_summaries", s.loadSummaries, d.Resources},
		{"scans", s.loadScans, d.Artifacts},
		{"artifact_scans", s.loadArtifactScans, d.Artifacts},
	} {
		n, err := step.load(ctx, pool)
		if err != nil {
			return Dataset{}, fmt.Errorf("seeding %s: %w", step.name, err)
		}
		if n != int64(step.want) {
			return Dataset{}, fmt.Errorf("seeding %s: loaded %d rows, expected %d", step.name, n, step.want)
		}
	}

	// COPY sets the ids itself: move the sequences behind them. Then give the planner
	// statistics; autovacuum would only get to it after the benchmarks have run.
	for _, statement := range []string{
		`SELECT setval(pg_get_serial_sequence('artifacts', 'id'), (SELECT max(id) FROM artifacts))`,
		`SELECT setval(pg_get_serial_sequence('resources', 'id'), (SELECT max(id) FROM resources))`,
		`SELECT setval(pg_get_serial_sequence('findings', 'id'), (SELECT max(id) FROM findings))`,
		`SELECT setval(pg_get_serial_sequence('scans', 'id'), (SELECT max(id) FROM scans))`,
		`ANALYZE`,
	} {
		if _, err := pool.Exec(ctx, statement); err != nil {
			return Dataset{}, fmt.Errorf("seeding: %s: %w", statement, err)
		}
	}
	d.Elapsed = time.Since(start)
	return d, nil
}

// Digest returns the digest of artifact i (1-based).
func Digest(i int) string {
	return fmt.Sprintf("sha256:%064x", i)
}

func policyID(p int) string {
	return "bench.t" + strconv.Itoa(p%tenants) + ".policy-" + strconv.Itoa(p)
}

// usage returns the resource with id j (1-based) and the artifact it is.
func (s *seed) usage(j int) (res scan.Resource, artifact int) {
	artifact = (j-1)%s.artifacts + 1
	version := versions[(j-1)/s.artifacts]
	return scan.Resource{
		ComponentName:    "example.org/bench/component-" + strconv.Itoa(artifact%components),
		ComponentVersion: version,
		Name:             "image-" + strconv.Itoa(artifact),
		Version:          version,
		Type:             "ociImage",
		Kind:             scan.KindResource,
		Digest:           Digest(artifact),
	}, artifact
}

// policyOf returns the policy that selects resource j: the first policy selects the
// resources of the first component version, the others share the second.
func (s *seed) policyOf(j int) int {
	if j <= s.artifacts {
		return 0
	}
	return 1 + (j-s.artifacts-1)%(policies-1)
}

func vulnerability(i, k int) scan.VulnerabilityFinding {
	pkg := (i*7 + k) % packages
	cve := (i*13 + k*17) % cves
	name := "package-" + strconv.Itoa(pkg)
	version := "1." + strconv.Itoa(pkg%9) + "." + strconv.Itoa(pkg%17)
	id := "CVE-2024-" + strconv.Itoa(10000+cve)
	return scan.VulnerabilityFinding{
		PackageName:    name,
		PackageVersion: version,
		PURL:           "pkg:deb/debian/" + name + "@" + version + "?arch=amd64&distro=debian-12",
		CVE:            id,
		CVSSScore:      new([4]float64{2.5, 5.0, 7.5, 9.8}[cve%4]),
		CVSSVector:     "AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H",
		RatingSource:   "nvd",
		Summary:        "A flaw was found in the way " + name + " handles its input.",
		Recommendation: "Upgrade " + name + " to version 2.0.0",
		URLs:           []string{"https://nvd.nist.gov/vuln/detail/" + id},
	}
}

// Report returns the report the seeded scan of artifact i (1-based) stands for: the
// findings that are stored for the artifact, as a scanner would report them. Committing
// it again changes nothing.
func (d Dataset) Report(i int) *scan.Report {
	return report(i, d.SeededAt)
}

func report(i int, at time.Time) *scan.Report {
	platforms := []string{"linux/amd64"}
	if i%twoPlatformsEvery == 0 {
		platforms = append(platforms, "linux/arm64")
	}
	r := &scan.Report{
		Target:         scan.TargetKindSBOM,
		ScannerVersion: "0.76.2",
		DBUpdatedAt:    at.Add(-6 * time.Hour),
		StartedAt:      at.Add(-time.Second),
		FinishedAt:     at,
	}
	for p, platform := range platforms {
		n := findingsPerArtifact
		if p > 0 {
			n -= secondPlatformLacks
		}
		result := scan.PlatformResult{Platform: platform, Vulnerabilities: make([]scan.VulnerabilityFinding, n)}
		for k := range n {
			result.Vulnerabilities[k] = vulnerability(i, k)
		}
		r.Results = append(r.Results, result)
	}
	return r
}

// finding is one stored finding of an artifact with what is derived from it.
type finding struct {
	triage.Observation

	subject    triage.Subject
	lineage    string
	data       []byte
	discovered time.Time
}

// findings returns the findings of artifact i in the order of their ids, and the hash
// of the report they come from.
func (s *seed) findings(i int) ([]finding, [32]byte, error) {
	observations, _, err := triage.Observations(report(i, s.now))
	if err != nil {
		return nil, [32]byte{}, err
	}
	if len(observations) != findingsPerArtifact {
		return nil, [32]byte{}, fmt.Errorf("artifact %d has %d findings, expected %d", i, len(observations), findingsPerArtifact)
	}
	out := make([]finding, len(observations))
	for k, o := range observations {
		f := finding{Observation: o}
		if f.subject, err = triage.FindingSubject(o.Type, o.Data); err != nil {
			return nil, [32]byte{}, err
		}
		if f.lineage, err = triage.LineageSubject(o.Type, o.Data); err != nil {
			return nil, [32]byte{}, err
		}
		if f.data, err = json.Marshal(o.Data, ocmruntime.JSONOptions); err != nil {
			return nil, [32]byte{}, err
		}
		f.discovered = s.today.AddDate(0, 0, -((i + k) % discoverySpreadDays))
		out[k] = f
	}
	return out, triage.ReportHash(observations), nil
}

// rescoringRow is a rescoring with the columns of its scope.
type rescoringRow struct {
	triage.Rescoring

	subjectJSON []byte
	evidence    []byte
}

// buildRescorings derives the rescorings from findings that exist, so that each of them
// applies to something: by scope a tenth global, three tenths per component, four
// tenths per artefact and two tenths for a single resource version.
func (s *seed) buildRescorings() error {
	s.candidates = make(map[string][]triage.Rescoring)
	scopes := [10]triage.Scope{
		triage.ScopeGlobal,
		triage.ScopeComponent, triage.ScopeComponent, triage.ScopeComponent,
		triage.ScopeArtefact, triage.ScopeArtefact, triage.ScopeArtefact, triage.ScopeArtefact,
		triage.ScopeSingle, triage.ScopeSingle,
	}
	severities := [3]string{"NONE", "LOW", "MEDIUM"}
	for r := range s.rescorings {
		// A finding to decide about: spread over the artifacts and their findings.
		i := (r*7919)%s.artifacts + 1
		k := r % findingsPerArtifact
		v := vulnerability(i, k)
		res, _ := s.usage(i + (r%usagesPerArtifact)*s.artifacts)
		selector := map[string]any{"package_name": v.PackageName, "cve": v.CVE}
		subject, err := triage.RescoringSubject(scan.FindingTypeVulnerability, selector)
		if err != nil {
			return err
		}
		row := rescoringRow{Rescoring: triage.Rescoring{
			ID:            fmt.Sprintf("00000000-0000-4000-8000-%012x", r+1),
			FindingType:   scan.FindingTypeVulnerability,
			Subject:       subject,
			Scope:         triage.ScopeFor(res, scopes[r%len(scopes)]),
			Severity:      severities[r%len(severities)],
			Comment:       "seeded rescoring " + strconv.Itoa(r+1),
			MatchingRules: []string{"custom-rescoring"},
			CreatedAt:     s.now.Add(-time.Duration(r+1) * time.Minute),
		}}
		if err := row.Scope.Validate(); err != nil {
			return err
		}
		if row.subjectJSON, err = json.Marshal(selector, ocmruntime.JSONOptions); err != nil {
			return err
		}
		if row.evidence, err = json.Marshal(v, ocmruntime.JSONOptions); err != nil {
			return err
		}
		s.rows = append(s.rows, row)
		for _, id := range subject.IDs {
			s.candidates[id] = append(s.candidates[id], row.Rescoring)
		}
	}
	return nil
}

func (s *seed) loadTriagePolicy(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	config, err := s.policy.JSON()
	if err != nil {
		return 0, err
	}
	active, err := json.Marshal(map[string]string{"hash": s.policy.Hash}, ocmruntime.JSONOptions)
	if err != nil {
		return 0, err
	}
	if _, err := pool.Exec(ctx, `INSERT INTO settings (key, value) VALUES ('active_triage_policy', $1)`, active); err != nil {
		return 0, err
	}
	tag, err := pool.Exec(ctx, `INSERT INTO triage_policies (hash, config, activated_at) VALUES ($1, $2, $3)`, s.policy.Hash, config, s.now)
	return tag.RowsAffected(), err
}

// copyRows loads count rows that row produces by index.
func copyRows(ctx context.Context, pool *pgxpool.Pool, table string, columns []string, count int, row func(n int) ([]any, error)) (int64, error) {
	n := 0
	return pool.CopyFrom(ctx, pgx.Identifier{table}, columns, pgx.CopyFromFunc(func() ([]any, error) {
		if n >= count {
			return nil, nil
		}
		values, err := row(n)
		n++
		return values, err
	}))
}

func (s *seed) loadArtifacts(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	return copyRows(ctx, pool, "artifacts", []string{"id", "digest", "media_type", "created_at"}, s.artifacts,
		func(n int) ([]any, error) {
			return []any{int64(n + 1), Digest(n + 1), "application/vnd.oci.image.index.v1+json", s.now}, nil
		})
}

func (s *seed) loadResources(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	repository := []byte(`{"type":"OCIRegistry","baseUrl":"registry.example.org/bench"}`)
	columns := []string{
		"id", "component_name", "component_version", "kind", "name", "type", "version", "extra_identity",
		"extra_identity_key", "lineage_key", "labels", "repository", "artifact_id", "origin", "first_seen_at", "last_seen_at",
	}
	return copyRows(ctx, pool, "resources", columns, s.artifacts*usagesPerArtifact, func(n int) ([]any, error) {
		res, artifact := s.usage(n + 1)
		return []any{
			int64(n + 1), res.ComponentName, res.ComponentVersion, res.Kind, res.Name, res.Type, res.Version, []byte(`{}`),
			scan.NormaliseExtraIdentity(res.ExtraIdentity, false), res.LineageKey(), []byte(`[]`), repository,
			int64(artifact), "policy", s.now, s.now,
		}, nil
	})
}

func (s *seed) loadPolicies(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	columns := []string{"id", "tenant", "spec", "origin", "next_expand_at", "last_expanded_at", "created_at", "updated_at"}
	return copyRows(ctx, pool, "scan_policies", columns, policies, func(p int) ([]any, error) {
		tenant := "bench/t" + strconv.Itoa(p%tenants)
		origin, err := json.Marshal(map[string]string{
			"cluster": "bench", "namespace": "t" + strconv.Itoa(p%tenants), "name": "policy-" + strconv.Itoa(p),
		}, ocmruntime.JSONOptions)
		if err != nil {
			return nil, err
		}
		spec := []byte(`{"repository":{"type":"OCIRegistry","baseUrl":"registry.example.org/bench"},"component":"example.org/bench"}`)
		// Not due while the benchmarks run.
		return []any{policyID(p), tenant, spec, origin, s.now.Add(24 * time.Hour), s.now, s.now, s.now}, nil
	})
}

func (s *seed) loadPolicyResources(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	return copyRows(ctx, pool, "policy_resources", []string{"policy_id", "resource_id", "started_at"}, s.artifacts*usagesPerArtifact,
		func(n int) ([]any, error) {
			return []any{policyID(s.policyOf(n + 1)), int64(n + 1), s.now}, nil
		})
}

// perArtifact calls row for every finding of every artifact, in the order of the
// finding ids, computing the findings of an artifact once.
func (s *seed) perArtifact(row func(i, k int, f *finding, hash [32]byte) ([]any, error)) func(n int) ([]any, error) {
	var (
		current []finding
		hash    [32]byte
		loaded  int
	)
	return func(n int) ([]any, error) {
		i, k := n/findingsPerArtifact+1, n%findingsPerArtifact
		if i != loaded {
			var err error
			if current, hash, err = s.findings(i); err != nil {
				return nil, err
			}
			loaded = i
		}
		return row(i, k, &current[k], hash)
	}
}

func (s *seed) loadFindings(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	columns := []string{
		"id", "artifact_id", "type", "datasource", "key", "subject_keys", "subject_ids", "lineage_subject", "data",
		"platforms", "first_seen_at", "last_seen_at", "first_scan_id", "last_scan_id",
	}
	return copyRows(ctx, pool, "findings", columns, s.artifacts*findingsPerArtifact,
		s.perArtifact(func(i, k int, f *finding, _ [32]byte) ([]any, error) {
			return []any{
				int64((i-1)*findingsPerArtifact + k + 1), int64(i), string(f.Type), Scanner, f.Key, f.subject.Keys, f.subject.IDs,
				f.lineage, f.data, f.Platforms, s.now, s.now, int64(i), int64(i),
			}, nil
		}))
}

func (s *seed) loadLineage(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	// The two usages of an artifact are two versions of one resource: one lineage.
	return copyRows(ctx, pool, "finding_lineage", []string{"lineage_key", "type", "subject", "first_discovered_at"},
		s.artifacts*findingsPerArtifact,
		s.perArtifact(func(i, _ int, f *finding, _ [32]byte) ([]any, error) {
			res, _ := s.usage(i)
			return []any{res.LineageKey(), string(f.Type), f.lineage, f.discovered}, nil
		}))
}

func (s *seed) loadRescorings(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	columns := []string{
		"id", "tenant", "finding_type", "subject_key", "subject_ids", "subject", "evidence", "scope", "component_name",
		"resource_name", "extra_identity_key", "resource_version", "component_version", "artefact_kind", "severity",
		"comment", "matching_rules", "triage_policy", "author", "created_at",
	}
	null := func(scopes ...triage.Scope) func(scope triage.Scope, value string) *string {
		return func(scope triage.Scope, value string) *string {
			for _, s := range scopes {
				if s == scope {
					return &value
				}
			}
			return nil
		}
	}
	component := null(triage.ScopeComponent, triage.ScopeArtefact, triage.ScopeSingle)
	artefact := null(triage.ScopeArtefact, triage.ScopeSingle)
	single := null(triage.ScopeSingle)
	return copyRows(ctx, pool, "rescorings", columns, len(s.rows), func(n int) ([]any, error) {
		r := &s.rows[n]
		scope := r.Scope.Scope
		var kind *string
		if r.Scope.Kind != "" {
			kind = &r.Scope.Kind
		}
		// COPY sends values in binary form, which for a uuid needs the typed value.
		var id pgtype.UUID
		if err := id.Scan(r.ID); err != nil {
			return nil, err
		}
		return []any{
			id, "", string(r.FindingType), r.Subject.Keys[0], r.Subject.IDs, r.subjectJSON, r.evidence, string(scope),
			component(scope, r.Scope.ComponentName), artefact(scope, r.Scope.ResourceName),
			artefact(scope, r.Scope.ExtraIdentityKey), single(scope, r.Scope.ResourceVersion),
			single(scope, r.Scope.ComponentVersion), kind, r.Severity, r.Comment, r.MatchingRules, s.policy.Hash,
			[]byte(`{"name":"bench"}`), r.CreatedAt,
		}, nil
	})
}

func (s *seed) loadAssessments(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	columns := []string{
		"resource_id", "finding_id", "type", "datasource", "state", "severity", "severity_value", "effective_severity",
		"effective_value", "rescoring_id", "discovered_at", "due_date", "triage_policy", "external_applied", "updated_at",
	}
	var (
		current []finding
		loaded  int
	)
	return copyRows(ctx, pool, "assessments", columns, s.artifacts*usagesPerArtifact*findingsPerArtifact, func(n int) ([]any, error) {
		j, k := n/findingsPerArtifact+1, n%findingsPerArtifact
		res, i := s.usage(j)
		if j != loaded {
			var err error
			if current, _, err = s.findings(i); err != nil {
				return nil, err
			}
			loaded = j
		}
		f := &current[k]
		var candidates []triage.Rescoring
		for _, id := range f.subject.IDs {
			candidates = append(candidates, s.candidates[id]...)
		}
		assessment, ok, err := s.policy.Assess(res, f.Finding, candidates, nil, f.discovered)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("finding %s of artifact %d is not assessed by the default policy", f.Key, i)
		}
		var rescoringID pgtype.UUID // NULL unless a rescoring applies
		if assessment.Rescoring != nil {
			if err := rescoringID.Scan(assessment.Rescoring.ID); err != nil {
				return nil, err
			}
		}
		var due *time.Time
		if !assessment.DueDate.IsZero() {
			due = &assessment.DueDate
		}
		return []any{
			int64(j), int64((i-1)*findingsPerArtifact + k + 1), string(f.Type), Scanner, "open", assessment.Severity,
			assessment.SeverityValue, assessment.EffectiveSeverity, assessment.EffectiveValue, rescoringID,
			f.discovered, due, s.policy.Hash, false, s.now,
		}, nil
	})
}

// loadSummaries adds up the open assessments of every usage, as the store keeps them
// wherever it writes assessments: every usage has assessments of one finding type and
// datasource, so one row each.
func (s *seed) loadSummaries(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	tag, err := pool.Exec(ctx, `
		INSERT INTO resource_summaries (resource_id, type, datasource, findings, open, worst_severity, worst_value, earliest_due)
		SELECT a.resource_id, a.type, a.datasource, count(*), count(*) FILTER (WHERE a.effective_value > 0),
		       (array_agg(a.effective_severity ORDER BY a.effective_value DESC, a.effective_severity))[1],
		       max(a.effective_value), min(a.due_date)
		FROM assessments a
		WHERE a.state = 'open'
		GROUP BY a.resource_id, a.type, a.datasource`)
	return tag.RowsAffected(), err
}

func (s *seed) platforms(i int) []string {
	if i%twoPlatformsEvery == 0 {
		return []string{"linux/amd64", "linux/arm64"}
	}
	return []string{"linux/amd64"}
}

func (s *seed) loadScans(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	columns := []string{
		"id", "artifact_id", "scanner", "kind", "status", "target", "scanner_version", "db_updated_at", "platforms",
		"cause", "started_at", "finished_at",
	}
	return copyRows(ctx, pool, "scans", columns, s.artifacts, func(n int) ([]any, error) {
		i := n + 1
		return []any{
			int64(i), int64(i), Scanner, "content", "succeeded", string(scan.TargetKindOCILayout), "0.76.2",
			s.now.Add(-6 * time.Hour), s.platforms(i), "expansion", s.now.Add(-time.Second), s.now,
		}, nil
	})
}

func (s *seed) loadArtifactScans(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	columns := []string{
		"artifact_id", "scanner", "last_scan_id", "last_status", "last_finished_at", "last_db_updated_at",
		"last_platforms", "last_report_hash", "last_succeeded_at", "last_changed_scan_id",
	}
	return copyRows(ctx, pool, "artifact_scans", columns, s.artifacts, func(n int) ([]any, error) {
		i := n + 1
		_, hash, err := s.findings(i)
		if err != nil {
			return nil, err
		}
		return []any{
			int64(i), Scanner, int64(i), "succeeded", s.now, s.now.Add(-6 * time.Hour), s.platforms(i), hash[:], s.now, int64(i),
		}, nil
	})
}
