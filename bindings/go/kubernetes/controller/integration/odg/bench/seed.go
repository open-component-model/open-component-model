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
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scheduler"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// Scale is the size of the synthetic inventory.
type Scale string

// The scales of plan step 17.2, and a small one for checking the seed itself.
const (
	// ScaleS is 400 artifacts: 840 resources, 20 policies, 20 000 findings, 42 000
	// assessments and 50 rescorings. No benchmark runs on it.
	ScaleS Scale = "s"
	// ScaleM is 5 000 artifacts: 10 500 resources, 20 policies, 250 000 findings,
	// 525 000 assessments and 500 rescorings.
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

	artifactsS          = 400
	artifactsM          = 5000
	usagesPerArtifact   = 2 // the tenant of an artifact uses it in two component versions
	findingsPerArtifact = 50
	policies            = 20
	rescoringsS         = 50
	rescoringsM         = 500
	components          = 100
	packages            = 500
	// What a scanner says about a vulnerability itself is the same wherever it finds it:
	// there is one advisory per vulnerability, which the findings of every artifact with
	// that vulnerability reference. At ScaleM that is 2 000 advisories for 250 000
	// findings: each is shared by the findings of 125 artifacts (10 at ScaleS, 1 250 at
	// ScaleL), every one in another package.
	cves = 2000
	// The policies are dealt out to the tenants in turn: five each.
	tenants           = 4
	policiesPerTenant = policies / tenants
	// Of every eight artifacts in a row the first four belong to the first tenant, the
	// big one; the other four are dealt out to the other tenants.
	tenantBlock = 8
	bigOfBlock  = 4
	// Every tenth artifact is used by a second tenant as well: a policy of that tenant
	// selects the newer of the two component versions.
	overlapEvery   = 10
	overlapVersion = usagesPerArtifact - 1
	// The small policies of the big tenant select usages the big policy selects too: of
	// every ten blocks of artifacts one block each.
	sharedEvery = 10
	// Of every fifty rescorings the first ten are of no tenant and apply to all.
	tenantlessRun   = 10
	tenantlessEvery = 5
	// Every fourth artifact is an image of two platforms; the second platform lacks the
	// last few findings of the first.
	twoPlatformsEvery   = 4
	secondPlatformLacks = 5
	// Discovery dates are spread over this many days before the seeding.
	discoverySpreadDays = 120
)

var versions = [usagesPerArtifact]string{"1.0.0", "1.1.0"}

// Dataset describes a seeded inventory. Ids are dense and start at 1: artifact i is used
// by the resources i and Artifacts+i, both of the tenant the artifact belongs to; the
// resources after 2*Artifacts are the usages second tenants have of every tenth
// artifact. The findings of artifact i have the ids (i-1)*FindingsPerArtifact+1 and
// following.
type Dataset struct {
	Scale Scale

	// Advisories is the number of advisories the findings share: one per vulnerability,
	// whatever the scale.
	Advisories int
	// Evidence is the number of documents of evidence: the report of the seeded scan
	// of every artifact, as the store keeps it (the reports carry no SBOM documents).
	Evidence int

	Artifacts           int
	Resources           int
	Policies            int
	Findings            int
	FindingsPerArtifact int
	Assessments         int
	Rescorings          int
	PolicyResources     int

	// Tenants are the tenants of the policies and of their usages. The first is
	// BigTenant.
	Tenants []string
	// BigTenant is the tenant half of the artifacts belong to.
	BigTenant string
	// ResourcesOfTenant is the number of usages of each tenant.
	ResourcesOfTenant map[string]int
	// ArtifactsOfTwoTenants is the number of artifacts that usages of two tenants are:
	// a tenth. Every other artifact is used by one tenant.
	ArtifactsOfTwoTenants int
	// SharedResources is the number of usages two policies of one tenant select.
	SharedResources int
	// TenantlessRescorings is the number of rescorings of the empty tenant, which apply
	// to the usages of every tenant: a fifth. Every other rescoring is of one tenant.
	TenantlessRescorings int

	// PolicyIDs are the ids of the policies. The first is BigPolicy; policy p is of
	// tenant p modulo the number of tenants.
	PolicyIDs []string
	// BigPolicy selects every usage the big tenant has of its own artifacts: half of
	// the artifacts, in both component versions. The other policies of the big tenant
	// select its usages of other tenants' artifacts and share some usages with the big
	// policy; the policies of every other tenant share that tenant's usages.
	BigPolicy string
	// BigPolicyResources is the number of usages BigPolicy selects: Artifacts.
	BigPolicyResources int
	// SummaryRevision is the highest summary revision of the policies: every policy has
	// a summary, and none changed after this revision.
	SummaryRevision int64
	// TriagePolicy is the hash of the active triage policy: the built-in default, with
	// the sources of WithWriteback when there are any.
	TriagePolicy string
	// Writebacks is the number of findings the store keeps the state of their source
	// for: every finding with WithWriteback for the seeded scanner, none without.
	Writebacks int
	// SeededAt is the time the rows are stamped with.
	SeededAt time.Time
	// Elapsed is how long the seeding took.
	Elapsed time.Duration
}

// PolicyTenant returns the tenant of the policy at index p of PolicyIDs.
func (d Dataset) PolicyTenant(p int) string {
	return d.Tenants[p%len(d.Tenants)]
}

// usage is one resource row: an artifact in a component version, used by a tenant.
type usage struct {
	artifact int // 1-based
	version  int // index into versions
	tenant   int
	// policy is the policy that selects the usage; a few usages are selected by a
	// second one, see reference.
	policy int
}

// reference is a policy selecting a resource (by id).
type reference struct {
	policy, resource int
}

// seed is the state of one seeding.
type seed struct {
	artifacts  int
	rescorings int
	now        time.Time
	today      time.Time
	policy     triage.Policy
	// writeback are the sources the triage policy writes decisions back to.
	writeback []triage.WritebackSource
	// usages are the resources in the order of their ids, and usagesOf the usages of
	// each artifact as indexes of them.
	usages     []usage
	usagesOf   [][]int
	references []reference
	// candidates are the rescorings, as indexes of rows, by the id of the vulnerability
	// they are about.
	candidates map[string][]int
	rows       []rescoringRow
	// applicable is what assess collects the rescorings of a usage in.
	applicable []triage.Rescoring
	// evidence are the digests of the evidence of the seeded scans, by artifact (the
	// first at index 0), once the evidence is loaded.
	evidence [][]byte
}

// SeedOption changes what Seed loads.
type SeedOption func(*seed)

// WithWriteback seeds an inventory whose triage policy writes decisions back to the
// given sources (triage.WritebackSource): the built-in policy with these entries is in
// force, and for every finding of such a source the store has the state the source is
// to hold, as it has after every finding was assessed under that policy. A state that
// is a decision (every usage of the artifact has the finding rescored to the same
// status of the source) is seeded as written, so nothing is pending.
//
// The findings of the inventory are all of the scanner Scanner: an entry for another
// source changes the policy and keeps no state.
func WithWriteback(sources ...triage.WritebackSource) SeedOption {
	return func(s *seed) { s.writeback = append(s.writeback, sources...) }
}

func tenantName(t int) string {
	return "bench/t" + strconv.Itoa(t)
}

// homeTenant returns the tenant artifact i belongs to: the big one for the first half
// of every block, the others by turns for the rest, so that every tenant has artifacts
// of every kind (number of platforms, component, overlap).
func homeTenant(i int) int {
	block, place := (i-1)/tenantBlock, (i-1)%tenantBlock
	if place < bigOfBlock {
		return 0
	}
	return 1 + (block+place)%(tenants-1)
}

// overlaps reports whether a second tenant uses artifact i.
func overlaps(i int) bool {
	return i%overlapEvery == 0
}

// guestTenant returns the second tenant that uses artifact i, for an artifact that
// overlaps: the big tenant for the artifacts of the others, one of the others by turns
// for an artifact of the big tenant.
func guestTenant(i int) int {
	if homeTenant(i) != 0 {
		return 0
	}
	return 1 + (i/overlapEvery)%(tenants-1)
}

// layout decides which usages there are, of which tenant, and which policies select
// them. A policy selects usages of its own tenant only.
func (s *seed) layout() {
	s.usages = make([]usage, 0, s.artifacts*usagesPerArtifact+s.artifacts/overlapEvery)
	// Within a tenant the artifacts go to its policies by turns; the big tenant's own
	// artifacts all go to the big policy.
	var turn [tenants]int
	home := make([]int, s.artifacts+1)
	for i := 1; i <= s.artifacts; i++ {
		if t := homeTenant(i); t != 0 {
			home[i] = t + tenants*(turn[t]%policiesPerTenant)
			turn[t]++
		}
	}
	for v := range versions {
		for i := 1; i <= s.artifacts; i++ {
			s.usages = append(s.usages, usage{artifact: i, version: v, tenant: homeTenant(i), policy: home[i]})
		}
	}
	turn = [tenants]int{}
	for i := overlapEvery; i <= s.artifacts; i += overlapEvery {
		t := guestTenant(i)
		policy := t + tenants*(turn[t]%policiesPerTenant)
		if t == 0 {
			// Not the big policy: the small ones of its tenant.
			policy = tenants * (1 + turn[t]%(policiesPerTenant-1))
		}
		turn[t]++
		s.usages = append(s.usages, usage{artifact: i, version: overlapVersion, tenant: t, policy: policy})
	}

	s.references = make([]reference, 0, len(s.usages)+s.artifacts/sharedEvery)
	for j, u := range s.usages {
		s.references = append(s.references, reference{policy: u.policy, resource: j + 1})
	}
	for i := 1; i <= s.artifacts; i++ {
		// Small policy q of the big tenant also selects the newer version of the big
		// tenant's artifacts in block q of every ten blocks.
		if q := ((i - 1) / tenantBlock) % sharedEvery; homeTenant(i) == 0 && q >= 1 && q < policiesPerTenant {
			s.references = append(s.references, reference{policy: q * tenants, resource: overlapVersion*s.artifacts + i})
		}
	}
}

// describe lays out the inventory of the scale and says what it holds; nothing is
// loaded.
func describe(scale Scale, now time.Time, opts ...SeedOption) (*seed, Dataset, error) {
	s := &seed{now: now, today: time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)}
	switch scale {
	case ScaleS:
		s.artifacts, s.rescorings = artifactsS, rescoringsS
	case ScaleM:
		s.artifacts, s.rescorings = artifactsM, rescoringsM
	case ScaleL:
		s.artifacts, s.rescorings = 10*artifactsM, 10*rescoringsM
	default:
		return nil, Dataset{}, fmt.Errorf("unknown scale %q", scale)
	}
	for _, opt := range opts {
		opt(s)
	}
	// Without sources the policy is the built-in one, with its hash.
	var policyOptions []triage.PolicyOption
	if len(s.writeback) > 0 {
		policyOptions = append(policyOptions, triage.WithWriteback(s.writeback...))
	}
	var err error
	if s.policy, err = triage.NewPolicy(triage.DefaultConfig(), nil, policyOptions...); err != nil {
		return nil, Dataset{}, err
	}
	s.layout()
	if err := s.buildRescorings(); err != nil {
		return nil, Dataset{}, err
	}

	d := Dataset{
		Scale:                 scale,
		Advisories:            cves,
		Evidence:              s.artifacts,
		Artifacts:             s.artifacts,
		Resources:             len(s.usages),
		Policies:              policies,
		Findings:              s.artifacts * findingsPerArtifact,
		FindingsPerArtifact:   findingsPerArtifact,
		Assessments:           len(s.usages) * findingsPerArtifact,
		Rescorings:            s.rescorings,
		PolicyResources:       len(s.references),
		ResourcesOfTenant:     make(map[string]int, tenants),
		ArtifactsOfTwoTenants: len(s.usages) - s.artifacts*usagesPerArtifact,
		SharedResources:       len(s.references) - len(s.usages),
		SummaryRevision:       policies,
		TriagePolicy:          s.policy.Hash,
		SeededAt:              now,
	}
	if _, kept := s.policy.WritebackSourceFor(Scanner); kept {
		d.Writebacks = d.Findings
	}
	for t := range tenants {
		d.Tenants = append(d.Tenants, tenantName(t))
	}
	d.BigTenant = d.Tenants[0]
	for p := range policies {
		d.PolicyIDs = append(d.PolicyIDs, policyID(p))
	}
	d.BigPolicy = d.PolicyIDs[0]
	for _, u := range s.usages {
		d.ResourcesOfTenant[tenantName(u.tenant)]++
	}
	for _, r := range s.references {
		if r.policy == 0 {
			d.BigPolicyResources++
		}
	}
	for i := range s.rows {
		if s.rows[i].tenant == "" {
			d.TenantlessRescorings++
		}
	}
	return s, d, nil
}

// Seed fills an empty, migrated database with the synthetic inventory of the scale. The
// rows are generated deterministically (the same call gives the same inventory, apart
// from timestamps) and loaded with COPY.
//
// What is seeded is consistent, as if the service had produced it: every usage belongs
// to the tenant of the policies that select it, findings carry the keys and subjects
// the triage library derives and are divided into occurrence and advisory as the store
// divides them, every assessment is what the active triage policy and the
// seeded rescorings of the usage's tenant and of no tenant give, every usage has the
// summary of its assessments and every policy the summary of its usages, every artifact
// has a succeeded scan whose report hash is that of Report, and the scan has that
// report as its evidence, in the documents the store keeps evidence as. With
// WithWriteback the policy writes decisions back, and the states that sources are to
// hold are seeded too.
//
// Monthly partitions are not created; call the store's EnsurePartitions first so that
// the scan history lands in its month.
func Seed(ctx context.Context, pool *pgxpool.Pool, scale Scale, opts ...SeedOption) (Dataset, error) {
	start := time.Now()
	s, d, err := describe(scale, start.UTC().Truncate(time.Microsecond), opts...)
	if err != nil {
		return Dataset{}, err
	}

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
		{"advisories", s.loadAdvisories, d.Advisories},
		{"findings", s.loadFindings, d.Findings},
		{"finding_lineage", s.loadLineage, d.Findings},
		{"rescorings", s.loadRescorings, d.Rescorings},
		{"assessments", s.loadAssessments, d.Assessments},
		{"source_writebacks", s.loadWritebacks, d.Writebacks},
		{"resource_summaries", s.loadSummaries, d.Resources},
		{"evidence", s.loadEvidence, d.Evidence},
		{"scans", s.loadScans, d.Artifacts},
		{"artifact_scans", s.loadArtifactScans, d.Artifacts},
		{"summaries of scan_policies", s.loadPolicySummaries, d.Policies},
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
	// statistics and vacuum what was loaded: autovacuum would get to both only after
	// the benchmarks have started, and a server that vacuums millions of loaded rows
	// in one database commits several times as slowly in all of them meanwhile.
	for _, statement := range []string{
		`SELECT setval(pg_get_serial_sequence('artifacts', 'id'), (SELECT max(id) FROM artifacts))`,
		`SELECT setval(pg_get_serial_sequence('resources', 'id'), (SELECT max(id) FROM resources))`,
		`SELECT setval(pg_get_serial_sequence('findings', 'id'), (SELECT max(id) FROM findings))`,
		`SELECT setval(pg_get_serial_sequence('advisories', 'id'), (SELECT max(id) FROM advisories))`,
		`SELECT setval(pg_get_serial_sequence('scans', 'id'), (SELECT max(id) FROM scans))`,
		`SELECT setval('scan_policy_revision', (SELECT max(summary_revision) FROM scan_policies))`,
		`VACUUM (ANALYZE)`,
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

// resource returns the resource of a usage: the coordinates are those of the artifact
// in the component version, whatever the tenant.
func (u usage) resource() scan.Resource {
	version := versions[u.version]
	return scan.Resource{
		ComponentName:    "example.org/bench/component-" + strconv.Itoa(u.artifact%components),
		ComponentVersion: version,
		Name:             "image-" + strconv.Itoa(u.artifact),
		Version:          version,
		Type:             "ociImage",
		Kind:             scan.KindResource,
		Digest:           Digest(u.artifact),
	}
}

func vulnerability(i, k int) scan.VulnerabilityFinding {
	return vulnerabilityIn((i*7+k)%packages, (i*13+k*17)%cves)
}

const cveIDPrefix = "CVE-2024-"

// vulnerabilityIn returns the finding of vulnerability cve in package pkg. What it says
// about the vulnerability itself (id, score, vector, summary, recommendation, URLs)
// depends on the vulnerability alone, as in the reports of the scanners: the advice
// names the package the vulnerability was first known in, not the one it was found in.
func vulnerabilityIn(pkg, cve int) scan.VulnerabilityFinding {
	name := "package-" + strconv.Itoa(pkg)
	origin := "package-" + strconv.Itoa(cve%packages)
	version := "1." + strconv.Itoa(pkg%9) + "." + strconv.Itoa(pkg%17)
	id := cveIDPrefix + strconv.Itoa(10000+cve)
	return scan.VulnerabilityFinding{
		PackageName:    name,
		PackageVersion: version,
		PURL:           "pkg:deb/debian/" + name + "@" + version + "?arch=amd64&distro=debian-12",
		CVE:            id,
		CVSSScore:      new([4]float64{2.5, 5.0, 7.5, 9.8}[cve%4]),
		CVSSVector:     "AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H",
		RatingSource:   "nvd",
		Summary:        "A flaw was found in the way " + origin + " handles its input.",
		Recommendation: "Upgrade " + origin + " to version 2.0.0",
		URLs:           []string{"https://nvd.nist.gov/vuln/detail/" + id},
	}
}

// advisoryRow returns the id of the row of the advisory of a seeded vulnerability, by
// the id of the vulnerability: the advisories are loaded in the order of their numbers.
func advisoryRow(id string) (int64, error) {
	number, err := strconv.Atoi(strings.TrimPrefix(id, cveIDPrefix))
	if err != nil || number < 10000 || number >= 10000+cves {
		return 0, fmt.Errorf("%q is not the id of a seeded vulnerability", id)
	}
	return int64(number - 10000 + 1), nil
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
		// The findings of artifacts repeat (every artifact has those of the one 2 000
		// before it); the manifest of a platform is the artifact's own, so the report,
		// and with it the evidence of the scan, is not another artifact's.
		result := scan.PlatformResult{
			Platform: platform, Digest: fmt.Sprintf("sha256:%032x%032x", p+1, i), Vulnerabilities: make([]scan.VulnerabilityFinding, n),
		}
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

	subject triage.Subject
	lineage string
	// data is what the store keeps with the finding, advisory the row of the advisory
	// that holds the rest of its data (store.SplitFinding).
	data       []byte
	advisory   int64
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
		occurrence, _, id := store.SplitFinding(o.Type, o.Data)
		if f.data, err = json.Marshal(occurrence, ocmruntime.JSONOptions); err != nil {
			return nil, [32]byte{}, err
		}
		if f.advisory, err = advisoryRow(id); err != nil {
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

	// tenant is the tenant whose usages the rescoring applies to; empty for all.
	tenant      string
	subjectJSON []byte
	evidence    []byte
}

// buildRescorings derives the rescorings from findings that exist, so that each of them
// applies to something: by scope a tenth global, three tenths per component, four
// tenths per artefact and two tenths for a single resource version.
//
// A fifth of them, of every scope, are of no tenant and apply to the usages of all.
// Every other one is of a tenant that uses the artifact of its finding: the tenant the
// artifact belongs to, or, for some of those about an artifact two tenants use, the
// second tenant.
func (s *seed) buildRescorings() error {
	s.candidates = make(map[string][]int)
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
		version := r % usagesPerArtifact
		res := usage{artifact: i, version: version}.resource()
		tenant := tenantName(homeTenant(i))
		switch {
		case (r/tenantlessRun)%tenantlessEvery == 0:
			tenant = ""
		case overlaps(i) && version == overlapVersion && (r/usagesPerArtifact)%2 == 1:
			tenant = tenantName(guestTenant(i))
		}
		selector := map[string]any{"package_name": v.PackageName, "cve": v.CVE}
		subject, err := triage.RescoringSubject(scan.FindingTypeVulnerability, selector)
		if err != nil {
			return err
		}
		row := rescoringRow{tenant: tenant, Rescoring: triage.Rescoring{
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
			s.candidates[id] = append(s.candidates[id], r)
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
		"id", "tenant", "component_name", "component_version", "kind", "name", "type", "version", "extra_identity",
		"extra_identity_key", "lineage_key", "labels", "repository", "artifact_id", "origin", "first_seen_at", "last_seen_at",
	}
	return copyRows(ctx, pool, "resources", columns, len(s.usages), func(n int) ([]any, error) {
		u := s.usages[n]
		res := u.resource()
		return []any{
			int64(n + 1), tenantName(u.tenant), res.ComponentName, res.ComponentVersion, res.Kind, res.Name, res.Type, res.Version,
			[]byte(`{}`), scan.NormaliseExtraIdentity(res.ExtraIdentity, false), res.LineageKey(), []byte(`[]`), repository,
			int64(u.artifact), "policy", s.now, s.now,
		}, nil
	})
}

func (s *seed) loadPolicies(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	columns := []string{
		"id", "tenant", "spec", "origin", "expanded_generation", "next_expand_at", "last_expanded_at", "created_at", "updated_at",
	}
	return copyRows(ctx, pool, "scan_policies", columns, policies, func(p int) ([]any, error) {
		origin, err := json.Marshal(map[string]string{
			"cluster": "bench", "namespace": "t" + strconv.Itoa(p%tenants), "name": "policy-" + strconv.Itoa(p),
		}, ocmruntime.JSONOptions)
		if err != nil {
			return nil, err
		}
		spec := []byte(`{"repository":{"type":"OCIRegistry","baseUrl":"registry.example.org/bench"},"component":"example.org/bench"}`)
		// Expanded once, and not due while the benchmarks run.
		return []any{policyID(p), tenantName(p % tenants), spec, origin, int64(1), s.now.Add(24 * time.Hour), s.now, s.now, s.now}, nil
	})
}

func (s *seed) loadPolicyResources(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	return copyRows(ctx, pool, "policy_resources", []string{"policy_id", "resource_id", "started_at"}, len(s.references),
		func(n int) ([]any, error) {
			return []any{policyID(s.references[n].policy), int64(s.references[n].resource), s.now}, nil
		})
}

// loadAdvisories loads the advisory of every vulnerability, in the order of their
// numbers: what the store keeps of a finding of that vulnerability apart from its
// occurrence. The hash the rows are addressed by is the database's own.
func (s *seed) loadAdvisories(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	return copyRows(ctx, pool, "advisories", []string{"id", "datasource", "advisory_id", "data", "created_at"}, cves,
		func(n int) ([]any, error) {
			observations, _, err := triage.Observations(&scan.Report{
				Results: []scan.PlatformResult{{Vulnerabilities: []scan.VulnerabilityFinding{vulnerabilityIn(0, n)}}},
			})
			if err != nil {
				return nil, err
			}
			if len(observations) != 1 {
				return nil, fmt.Errorf("vulnerability %d is %d findings", n, len(observations))
			}
			_, advisory, id := store.SplitFinding(observations[0].Type, observations[0].Data)
			data, err := json.Marshal(advisory, ocmruntime.JSONOptions)
			if err != nil {
				return nil, err
			}
			row, err := advisoryRow(id)
			if err != nil {
				return nil, err
			}
			return []any{row, Scanner, id, data, s.now}, nil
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
		"advisory_ref", "platforms", "first_seen_at", "last_seen_at", "first_scan_id", "last_scan_id",
	}
	return copyRows(ctx, pool, "findings", columns, s.artifacts*findingsPerArtifact,
		s.perArtifact(func(i, k int, f *finding, _ [32]byte) ([]any, error) {
			return []any{
				int64((i-1)*findingsPerArtifact + k + 1), int64(i), string(f.Type), Scanner, f.Key, f.subject.Keys, f.subject.IDs,
				f.lineage, f.data, f.advisory, f.Platforms, s.now, s.now, int64(i), int64(i),
			}, nil
		}))
}

func (s *seed) loadLineage(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	// The usages of an artifact are versions of one resource, whatever the tenant: one
	// lineage, and one discovery date for all of them.
	return copyRows(ctx, pool, "finding_lineage", []string{"lineage_key", "type", "subject", "first_discovered_at"},
		s.artifacts*findingsPerArtifact,
		s.perArtifact(func(i, _ int, f *finding, _ [32]byte) ([]any, error) {
			res := usage{artifact: i}.resource()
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
			id, r.tenant, string(r.FindingType), r.Subject.Keys[0], r.Subject.IDs, r.subjectJSON, r.evidence, string(scope),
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
	return copyRows(ctx, pool, "assessments", columns, len(s.usages)*findingsPerArtifact, func(n int) ([]any, error) {
		j, k := n/findingsPerArtifact+1, n%findingsPerArtifact
		u := s.usages[j-1]
		i := u.artifact
		if j != loaded {
			var err error
			if current, _, err = s.findings(i); err != nil {
				return nil, err
			}
			loaded = j
		}
		f := &current[k]
		assessment, err := s.assess(u, f)
		if err != nil {
			return nil, err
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

// assess returns what the policy and the rescorings make of a finding in a usage.
func (s *seed) assess(u usage, f *finding) (triage.Assessment, error) {
	// The rescorings that can apply to a usage are those of its tenant and those of no
	// tenant.
	tenant := tenantName(u.tenant)
	s.applicable = s.applicable[:0]
	for _, id := range f.subject.IDs {
		for _, r := range s.candidates[id] {
			if row := &s.rows[r]; row.tenant == "" || row.tenant == tenant {
				s.applicable = append(s.applicable, row.Rescoring)
			}
		}
	}
	assessment, ok, err := s.policy.Assess(u.resource(), f.Finding, s.applicable, nil, f.discovered)
	if err != nil {
		return triage.Assessment{}, err
	}
	if !ok {
		return triage.Assessment{}, fmt.Errorf("finding %s of artifact %d is not assessed by the default policy", f.Key, u.artifact)
	}
	return assessment, nil
}

// loadWritebacks loads, for every finding, the state its source is to hold: what the
// triage policy makes of the assessments the finding has in the usages of its artifact,
// of every tenant (triage.Policy.WritebackFor), which is what the store works out when
// it assesses. Nothing is loaded when the policy writes nothing back to the scanner of
// the findings.
func (s *seed) loadWritebacks(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	if _, kept := s.policy.WritebackSourceFor(Scanner); !kept {
		return 0, nil
	}
	if s.usagesOf == nil {
		s.usagesOf = make([][]int, s.artifacts+1)
		for j, u := range s.usages {
			s.usagesOf[u.artifact] = append(s.usagesOf[u.artifact], j)
		}
	}
	columns := []string{
		"finding_id", "source", "artifact_id", "desired_status", "desired_comment", "desired_at", "pending",
		"written_status", "written_comment", "written_at", "result",
	}
	var usages []triage.WritebackUsage
	return copyRows(ctx, pool, "source_writebacks", columns, s.artifacts*findingsPerArtifact,
		s.perArtifact(func(i, k int, f *finding, _ [32]byte) ([]any, error) {
			usages = usages[:0]
			for _, j := range s.usagesOf[i] {
				assessment, err := s.assess(s.usages[j], f)
				if err != nil {
					return nil, err
				}
				assessed := triage.WritebackUsage{EffectiveSeverity: assessment.EffectiveSeverity}
				if assessment.Rescoring != nil {
					assessed.RescoringID, assessed.RescoringComment = assessment.Rescoring.ID, assessment.Rescoring.Comment
				}
				usages = append(usages, assessed)
			}
			state, _ := s.policy.WritebackFor(Scanner, usages)
			// A decision is seeded as written: what the source holds is what it is to hold.
			var (
				writtenStatus, result *string
				writtenAt             *time.Time
				writtenComment        string
			)
			if state.Decided {
				writtenStatus, writtenComment, writtenAt, result = &state.Status, state.Comment, &s.now, new(string(scan.AssessmentWritten))
			}
			return []any{
				int64((i-1)*findingsPerArtifact + k + 1), Scanner, int64(i), state.Status, state.Comment, s.now, false,
				writtenStatus, writtenComment, writtenAt, result,
			}, nil
		}))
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

// loadPolicySummaries gives every policy the summary the summariser of the service
// computes for it from what is seeded: its usages, each scanned once and with nothing
// in the queue, and the summaries of their assessments. With the summary goes the
// digest of the revisions of those usages, as the store reads it when it saves a
// summary: a summary the service computes afterwards is no new one. The revisions are
// those of twenty summaries saved one after the other.
func (s *seed) loadPolicySummaries(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	rows, err := pool.Query(ctx, `
		SELECT resource_id, type, datasource, findings, open, worst_severity, worst_value, earliest_due
		FROM resource_summaries ORDER BY resource_id, type, datasource`)
	if err != nil {
		return 0, err
	}
	findings, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (store.SummaryRow, error) {
		var r store.SummaryRow
		err := row.Scan(&r.ResourceID, &r.Type, &r.Datasource, &r.Findings, &r.Open, &r.WorstSeverity, &r.WorstValue, &r.EarliestDue)
		return r, err
	})
	if err != nil {
		return 0, err
	}
	if len(findings) != len(s.usages) {
		return 0, fmt.Errorf("%d summaries of resources for %d resources", len(findings), len(s.usages))
	}

	// The policies that select a usage, in the order the database gives them.
	rows, err = pool.Query(ctx, `
		SELECT pr.resource_id, array_agg(pr.policy_id ORDER BY pr.policy_id)
		FROM policy_resources pr WHERE pr.ended_at IS NULL GROUP BY pr.resource_id`)
	if err != nil {
		return 0, err
	}
	selecting := make(map[int][]string, len(s.usages))
	var (
		resourceID int
		selectors  []string
	)
	if _, err := pgx.ForEachRow(rows, []any{&resourceID, &selectors}, func() error {
		selecting[resourceID] = slices.Clone(selectors)
		return nil
	}); err != nil {
		return 0, err
	}

	selected := make([][]int, policies)
	for _, r := range s.references {
		selected[r.policy] = append(selected[r.policy], r.resource)
	}
	var saved int64
	for p, resources := range selected {
		slices.Sort(resources)
		data := &store.PolicySummaryData{}
		for _, j := range resources {
			u := s.usages[j-1]
			res, artifact := u.resource(), int64(u.artifact)
			data.Usages = append(data.Usages, store.PolicyUsage{
				ResourceID: int64(j), ComponentName: res.ComponentName, ComponentVersion: res.ComponentVersion,
				ArtifactID: &artifact, LastSeenAt: s.now, ScansSucceeded: 1, LastScanAt: &s.now,
			})
			// One summary row per resource, in the order of the ids.
			data.Findings = append(data.Findings, findings[j-1])
		}
		summary, err := json.Marshal(scheduler.Summarise(data), ocmruntime.JSONOptions)
		if err != nil {
			return saved, err
		}
		digest := store.ResourcesDigest(func(yield func(int64, string) bool) {
			for _, j := range resources {
				artifact := s.usages[j-1].artifact
				state := store.UsageState{
					Digest:   Digest(artifact),
					Policies: selecting[j],
					// The one scan of the artifact said something new: it is its own.
					Scans: []store.ScanOutcome{{
						Scanner: Scanner, Status: store.ScanSucceeded, ChangedScanID: int64(artifact), Platforms: s.platforms(artifact),
					}},
				}
				if !yield(int64(j), state.Revision()) {
					return
				}
			}
		})
		tag, err := pool.Exec(ctx, `
			UPDATE scan_policies SET summary = $2, summary_revision = $3, summary_generation = expanded_generation, summary_resources = $4
			WHERE id = $1`, policyID(p), summary, int64(p+1), digest)
		if err != nil {
			return saved, err
		}
		saved += tag.RowsAffected()
	}
	return saved, nil
}

func (s *seed) platforms(i int) []string {
	if i%twoPlatformsEvery == 0 {
		return []string{"linux/amd64", "linux/arm64"}
	}
	return []string{"linux/amd64"}
}

// loadEvidence stores the report of the seeded scan of every artifact as the store
// stores the evidence of a scan (store.ReportEvidence), and remembers the digests for
// the scans that reference them.
func (s *seed) loadEvidence(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	s.evidence = make([][]byte, s.artifacts)
	columns := []string{"digest", "kind", "media_type", "size", "content", "parts", "created_at"}
	return copyRows(ctx, pool, "evidence", columns, s.artifacts, func(n int) ([]any, error) {
		documents, err := store.ReportEvidence(report(n+1, s.now)).Documents()
		if err != nil {
			return nil, err
		}
		if len(documents) != 1 {
			return nil, fmt.Errorf("the report of artifact %d is %d documents of evidence, expected the report alone", n+1, len(documents))
		}
		d := documents[0]
		s.evidence[n] = d.Digest
		return []any{d.Digest, d.Kind, d.MediaType, d.Size, d.Content, [][]byte{}, s.now}, nil
	})
}

func (s *seed) loadScans(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	columns := []string{
		"id", "artifact_id", "scanner", "kind", "status", "target", "scanner_version", "db_updated_at", "platforms",
		"cause", "started_at", "finished_at", "evidence_digest", "evidence_scan_id",
	}
	return copyRows(ctx, pool, "scans", columns, s.artifacts, func(n int) ([]any, error) {
		i := n + 1
		return []any{
			int64(i), int64(i), Scanner, "content", "succeeded", string(scan.TargetKindOCILayout), "0.76.2",
			s.now.Add(-6 * time.Hour), s.platforms(i), "expansion", s.now.Add(-time.Second), s.now, s.evidence[n], int64(i),
		}, nil
	})
}

func (s *seed) loadArtifactScans(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	columns := []string{
		"artifact_id", "scanner", "last_scan_id", "last_status", "last_finished_at", "last_db_updated_at",
		"last_platforms", "last_report_hash", "last_succeeded_at", "last_changed_scan_id", "last_evidence_digest",
	}
	return copyRows(ctx, pool, "artifact_scans", columns, s.artifacts, func(n int) ([]any, error) {
		i := n + 1
		_, hash, err := s.findings(i)
		if err != nil {
			return nil, err
		}
		return []any{
			int64(i), Scanner, int64(i), "succeeded", s.now, s.now.Add(-6 * time.Hour), s.platforms(i), hash[:], s.now, int64(i), s.evidence[n],
		}, nil
	})
}
