package store

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// ReassessBatchSize is the number of pairs of a usage and a finding that are assessed
// at a time.
const ReassessBatchSize = 5000

// AssessCause says why an assessment was made. It is the "cause" of the
// assessment.changed event.
type AssessCause string

// Causes of an assessment.
const (
	// AssessScan: a scan report opened, changed, reopened or resolved the finding.
	AssessScan AssessCause = "scan"
	// AssessLink: the usage was linked to the artifact or a policy began to select it, or
	// the link of the usage to the artifact was taken away.
	AssessLink AssessCause = "link"
	// AssessRescoring: a rescoring was created or revoked.
	AssessRescoring AssessCause = "rescoring"
	// AssessPolicy: another triage policy was put in force.
	AssessPolicy AssessCause = "policy"
	// AssessUpload: the finding was uploaded or imported.
	AssessUpload AssessCause = "upload"
	// AssessExternal: the source of the finding changed its own assessment and the
	// triage policy accepts it, or no longer does.
	AssessExternal AssessCause = "external"
	// AssessDelete: the finding was deleted on request.
	AssessDelete AssessCause = "delete"
)

// Pair is a usage and a finding of the artifact it is: what an assessment is about.
type Pair struct {
	ResourceID int64
	FindingID  int64
}

// AssessScope says which assessments Reassess brings up to date. Exactly one of
// FindingIDs, ResourceIDs and RescoringID is set.
type AssessScope struct {
	// FindingIDs selects the findings in every usage of their artifact.
	FindingIDs []int64
	// ResourceIDs selects every finding of the artifacts the usages are, and every
	// assessment the usages have from an artifact they were before.
	ResourceIDs []int64
	// RescoringID selects the pairs the rescoring can apply to. The rescoring may be
	// revoked: it then stops to apply.
	RescoringID string
	// Cause is recorded with every assessment that changes.
	Cause AssessCause
	// Actor is the actor of the events; empty is ActorSystem.
	Actor string
}

// AssessResult is what an assessment run did.
type AssessResult struct {
	// TriagePolicy is the hash of the policy the pairs were assessed under: the one in
	// force.
	TriagePolicy string
	// Pairs is the number of pairs that were looked at.
	Pairs int64
	// Changed is the number of assessments that were written, each with one
	// assessment.changed event. A pair whose assessment is what it was costs no write.
	Changed int64
	// Kept is the number of pairs that could not be assessed and keep the assessment
	// they had: the rescoring that applies names a categorisation the policy does not
	// have, or the finding cannot be read. A warning is logged for them.
	Kept int64
	// Resources are the usages one of whose assessments changed, sorted. The summaries
	// of the policies selecting them are out of date, and are marked so.
	Resources []int64
	// Writebacks is the number of findings for which the state their source is to hold
	// changed (see SourceWriteback): what is to be written back because of the run.
	Writebacks int64
}

// lockTriage orders assessing against changes of what assessments are made from.
//
// A transaction that assesses findings holds the lock shared until it ends; one that
// creates or revokes a rescoring or puts a triage policy in force holds it exclusively.
// Without it two such transactions could each miss what the other has not committed
// yet (the new finding does not see the rescoring, the rescoring does not see the
// finding), and the assessment would stay wrong until something else touched it.
//
// The lock is taken before the statements that read rescorings, policy and pairs: under
// READ COMMITTED each of them then sees what the transactions it waited for committed.
func (q Queries) lockTriage(ctx context.Context, exclusive bool) error {
	statement := `SELECT pg_advisory_xact_lock_shared($1)`
	if exclusive {
		statement = `SELECT pg_advisory_xact_lock($1)`
	}
	_, err := q.db.Exec(ctx, statement, lockTriageKey)
	return err
}

// Reassess brings the assessments in scope up to date: for every pair of a usage and a
// finding of its artifact it asks the triage policy in force what the effective state
// is (triage.Policy.Assess, with the rescorings that may apply and the external
// assessment of the finding) and stores the answer when it differs from what is stored,
// together with one assessment.changed event. It decides nothing itself.
//
// A finding that is resolved keeps an assessment in state "resolved"; a finding the
// policy does not report (no configuration for its type, filtered out, no
// categorisation) and an assessment from an artifact the usage is no longer linked to
// are set to that state as well. Nothing is deleted. An assessment that is brought to
// an end this way keeps every other value it had, the hash of the triage policy
// included: that open assessments are made under the policy in force is true of open
// assessments only, and a resolved one says under which policy it was last open.
//
// The discovery date of a pair is the first discovery of the finding in the lineage of
// the usage (finding_lineage), recorded as today when there is none yet. For a finding
// type whose configuration does not reuse discovery dates it is the day the pair was
// first assessed.
//
// A usage belongs to one tenant, and the rescorings that can apply to it are those of
// that tenant and those of the empty tenant, which apply to the usages of every tenant.
// The same finding of an artifact that usages of two tenants are is therefore assessed
// once for each, and a rescoring of one tenant changes nothing for the other. Which of
// the rescorings that can apply decides is for triage to say.
//
// What the open assessments of a usage add up to per finding type and datasource
// (SummaryRows) is brought up to date in the same transaction, once, after the last
// assessment was written: the rows of the usages concerned are locked and added up
// again from the assessments.
//
// The summaries of the policies that select a usage whose assessment changed are marked
// dirty (see MarkDirty).
//
// With ResourceIDs or FindingIDs the call first locks the artifacts in scope, in the
// order of their ids (see the package documentation on locks). A transaction therefore
// assesses once, with everything it has to assess, and before it enqueues tasks; several
// calls lock in ascending order only when the caller sees to it.
func (q Queries) Reassess(ctx context.Context, scope AssessScope) (AssessResult, error) {
	var result AssessResult
	err := q.atomic(ctx, func(q Queries) error {
		var err error
		result, _, err = q.reassess(ctx, scope, nil)
		return err
	})
	if err != nil {
		return AssessResult{}, fmt.Errorf("reassessing: %w", err)
	}
	return result, nil
}

// ReassessAll assesses the next limit pairs after the given one, in the order of finding
// id and resource id, and returns the last pair it looked at. Fewer pairs than limit in
// the result mean that there are no more; the zero pair is the start.
//
// It is one batch of work that goes over everything, such as the activation of a triage
// policy or the assessment that ends an import: the caller runs it in a transaction of
// its own per batch and stores the returned pair as the position to resume from
// (AdvanceOperation) in that transaction.
//
// A batch locks the artifacts of its findings, as everything does that assesses the
// findings of an artifact: a scan report that is committed for one of them meanwhile and
// the batch then do not overwrite each other with what they read before the other
// committed. A transaction that holds the triage lock exclusively must not call it.
func (q Queries) ReassessAll(ctx context.Context, after Pair, limit int, cause AssessCause, actor string) (Pair, AssessResult, error) {
	if limit <= 0 {
		limit = ReassessBatchSize
	}
	last := after
	var result AssessResult
	err := q.atomic(ctx, func(q Queries) error {
		last = after
		pairs, err := q.nextPairs(ctx, allPairs, after, limit)
		if err != nil {
			return err
		}
		if len(pairs) > 0 {
			last = pairs[len(pairs)-1]
			// In the order of the batch the findings are a range of ids.
			_, err := q.db.Exec(ctx, `
				SELECT a.id FROM artifacts a
				WHERE a.id IN (SELECT f.artifact_id FROM findings f WHERE f.id BETWEEN $1 AND $2)
				ORDER BY a.id FOR NO KEY UPDATE`, pairs[0].FindingID, last.FindingID)
			if err != nil {
				return err
			}
		}
		run, err := q.newAssessment(ctx, false, cause, actor)
		if err != nil {
			return err
		}
		if err := run.assessPairs(ctx, pairs); err != nil {
			return err
		}
		if err := q.summarise(ctx, run.groups); err != nil {
			return err
		}
		if err := run.writeBack(ctx); err != nil {
			return err
		}
		result = run.finish(ctx)
		q.stale.resource(result.Resources...)
		return nil
	})
	if err != nil {
		return after, AssessResult{}, fmt.Errorf("reassessing everything: %w", err)
	}
	return last, result, nil
}

// reassess runs a bounded scope inside the caller's transaction. evidenceFor, when set,
// is a rescoring whose evidence is looked for: the id of the finding seen first most
// recently among those it applies to is returned.
func (q Queries) reassess(ctx context.Context, scope AssessScope, evidenceFor *Rescoring) (AssessResult, int64, error) {
	set := 0
	for _, isSet := range []bool{scope.FindingIDs != nil, scope.ResourceIDs != nil, scope.RescoringID != ""} {
		if isSet {
			set++
		}
	}
	if set != 1 {
		return AssessResult{}, 0, errors.New("exactly one of finding ids, resource ids and rescoring id selects what is assessed")
	}

	var source pairSource
	exclusive := false
	switch {
	case scope.RescoringID != "":
		rescoring := evidenceFor
		if rescoring == nil {
			var err error
			if rescoring, err = q.GetRescoring(ctx, scope.RescoringID); err != nil {
				return AssessResult{}, 0, err
			}
		}
		source = pairsOfRescoring(rescoring)
		exclusive = true
	case len(scope.FindingIDs) > 0:
		if err := q.lockArtifacts(ctx, `SELECT f.artifact_id FROM findings f WHERE f.id = ANY($1::bigint[])`, scope.FindingIDs); err != nil {
			return AssessResult{}, 0, err
		}
		source = pairsOfFindings(scope.FindingIDs)
	case len(scope.ResourceIDs) > 0:
		// With the artifacts the usages are, the ones this transaction took them away
		// from: see formerArtifacts.
		if err := q.lockArtifacts(ctx, `
			SELECT r.artifact_id FROM resources r WHERE r.id = ANY($1::bigint[])
			UNION ALL SELECT former.id FROM unnest($2::bigint[]) AS former(id)`, scope.ResourceIDs, q.former.all()); err != nil {
			return AssessResult{}, 0, err
		}
		source = pairsOfResources(scope.ResourceIDs)
	default:
		// Nothing is in scope; the policy in force is still reported.
		run, err := q.newAssessment(ctx, false, scope.Cause, scope.Actor)
		if err != nil {
			return AssessResult{}, 0, err
		}
		return run.finish(ctx), 0, nil
	}

	run, err := q.newAssessment(ctx, exclusive, scope.Cause, scope.Actor)
	if err != nil {
		return AssessResult{}, 0, err
	}
	if evidenceFor != nil {
		run.evidenceFor = []triage.Rescoring{evidenceFor.Rescoring}
	}
	var after Pair
	for {
		pairs, err := q.nextPairs(ctx, source, after, ReassessBatchSize)
		if err != nil {
			return AssessResult{}, 0, err
		}
		if err := run.assessPairs(ctx, pairs); err != nil {
			return AssessResult{}, 0, err
		}
		if len(pairs) < ReassessBatchSize {
			break
		}
		after = pairs[len(pairs)-1]
	}
	if err := q.summarise(ctx, run.groups); err != nil {
		return AssessResult{}, 0, err
	}
	if err := run.writeBack(ctx); err != nil {
		return AssessResult{}, 0, err
	}
	result := run.finish(ctx)
	q.stale.resource(result.Resources...)
	return result, run.evidenceFinding, nil
}

// lockArtifacts locks the artifacts the query selects, in the order of their ids, until
// the transaction ends. Everything that writes what belongs to an artifact (its scan
// state, its findings and what their source says about them) or assesses its findings
// in all its usages does so, before anything else: a scan report being committed, a
// finding being uploaded or resolved and a usage being linked to the artifact at the
// same time would otherwise each miss what the other adds, or wait for each other.
func (q Queries) lockArtifacts(ctx context.Context, artifactIDs string, args ...any) error {
	_, err := q.db.Exec(ctx, `SELECT a.id FROM artifacts a WHERE a.id IN (`+artifactIDs+`) ORDER BY a.id FOR NO KEY UPDATE`, args...)
	return err
}

// formerArtifacts collects, for one transaction, the artifacts usages were linked to
// until the transaction linked them to another artifact or to none.
//
// The assessments such a usage has from the former artifact are brought to an end by
// the Reassess that names the usage. A scan report that is committed for the former
// artifact at the same time assesses every usage of the artifact it can see, and it
// still sees this one as long as the transaction has not committed: it would write open
// assessments for the usage after they were ended. Reassess therefore locks the former
// artifacts together with the ones the usages are now, in the order of their ids. The
// report then either committed before, and what it assessed is ended with the rest, or
// waits, and no longer finds the usage.
type formerArtifacts struct {
	ids []int64
}

func (f *formerArtifacts) add(artifactID *int64) {
	if f != nil && artifactID != nil {
		f.ids = append(f.ids, *artifactID)
	}
}

// all returns what was collected, never nil.
func (f *formerArtifacts) all() []int64 {
	if f == nil || f.ids == nil {
		return []int64{}
	}
	return f.ids
}

// countPairs returns how many pairs of a usage and a finding of its artifact there are.
func (q Queries) countPairs(ctx context.Context) (int64, error) {
	var pairs int64
	err := q.db.QueryRow(ctx, `
		SELECT COALESCE(sum(u.usages * f.findings), 0)::bigint
		FROM (SELECT artifact_id, count(*) AS usages FROM resources WHERE artifact_id IS NOT NULL GROUP BY artifact_id) u
		JOIN (SELECT artifact_id, count(*) AS findings FROM findings GROUP BY artifact_id) f USING (artifact_id)`).Scan(&pairs)
	return pairs, err
}

// pairSource writes the statement that selects the next pairs of a scope, resource id
// and finding id: those after the given pair in the order of the source, at most as
// many as the placeholder limit says. Every source bounds the leading column of its
// order by a condition of its own beside the comparison of the pair, so that the scan
// starts at the position and costs what the batch costs, wherever the position is.
type pairSource func(c *conditions, after Pair, limit string) string

// pairsOfFindings selects the usages of the artifacts of the findings, finding by
// finding: a finding of an artifact with many usages is read once for all of them.
func pairsOfFindings(ids []int64) pairSource {
	return func(c *conditions, after Pair, limit string) string {
		finding, resource := c.arg(after.FindingID)+`::bigint`, c.arg(after.ResourceID)+`::bigint`
		return `SELECT r.id, f.id
			FROM findings f JOIN resources r ON r.artifact_id = f.artifact_id
			WHERE f.id = ANY(` + c.arg(ids) + `::bigint[]) AND f.id >= ` + finding + ` AND (f.id, r.id) > (` + finding + `, ` + resource + `)
			ORDER BY f.id, r.id LIMIT ` + limit
	}
}

// pairsOfResources selects, resource by resource, the findings of the artifacts the
// resources are and the assessments the resources have: those from an artifact a
// resource was linked to before are brought to an end.
func pairsOfResources(ids []int64) pairSource {
	return func(c *conditions, after Pair, limit string) string {
		resources := c.arg(ids) + `::bigint[]`
		resource, finding := c.arg(after.ResourceID)+`::bigint`, c.arg(after.FindingID)+`::bigint`
		return `SELECT u.resource_id, u.finding_id FROM (
				(SELECT r.id AS resource_id, f.id AS finding_id
				 FROM resources r JOIN findings f ON f.artifact_id = r.artifact_id
				 WHERE r.id = ANY(` + resources + `) AND r.id >= ` + resource + ` AND (r.id, f.id) > (` + resource + `, ` + finding + `)
				 ORDER BY r.id, f.id LIMIT ` + limit + `)
				UNION
				(SELECT a.resource_id, a.finding_id FROM assessments a
				 WHERE a.resource_id = ANY(` + resources + `) AND a.resource_id >= ` + resource + `
				   AND (a.resource_id, a.finding_id) > (` + resource + `, ` + finding + `)
				 ORDER BY a.resource_id, a.finding_id LIMIT ` + limit + `)
			) u ORDER BY u.resource_id, u.finding_id LIMIT ` + limit
	}
}

// allPairs selects every pair, finding by finding: the usages of the artifact of each
// finding, and the assessments the finding has in usages that are no longer its artifact.
func allPairs(c *conditions, after Pair, limit string) string {
	finding, resource := c.arg(after.FindingID)+`::bigint`, c.arg(after.ResourceID)+`::bigint`
	return `SELECT u.resource_id, u.finding_id FROM (
			(SELECT r.id AS resource_id, f.id AS finding_id
			 FROM findings f JOIN resources r ON r.artifact_id = f.artifact_id
			 WHERE f.id >= ` + finding + ` AND (f.id, r.id) > (` + finding + `, ` + resource + `)
			 ORDER BY f.id, r.id LIMIT ` + limit + `)
			UNION
			(SELECT a.resource_id, a.finding_id FROM assessments a
			 WHERE a.finding_id >= ` + finding + ` AND (a.finding_id, a.resource_id) > (` + finding + `, ` + resource + `)
			 ORDER BY a.finding_id, a.resource_id LIMIT ` + limit + `)
		) u ORDER BY u.finding_id, u.resource_id LIMIT ` + limit
}

// pairsOfRescoring selects the pairs a rescoring can apply to, finding by finding. The
// conditions narrow the search and decide nothing: a finding qualifies when it shares an
// id with the rescoring, a usage when it is of the component and has the resource name
// the scope is bound to, and of the tenant the rescoring belongs to (every usage for a
// rescoring of the empty tenant). Whether the rescoring applies to a pair, and whether
// it is the one that decides, says triage.
func pairsOfRescoring(r *Rescoring) pairSource {
	return func(c *conditions, after Pair, limit string) string {
		tenant := c.arg(r.Tenant)
		finding, resource := c.arg(after.FindingID)+`::bigint`, c.arg(after.ResourceID)+`::bigint`
		return `SELECT r.id, f.id
			FROM findings f JOIN resources r ON r.artifact_id = f.artifact_id
			WHERE f.type = ` + c.arg(string(r.FindingType)) + ` AND f.subject_ids && ` + c.arg(r.Subject.IDs) + `::text[]
			  AND r.component_name = COALESCE(` + c.arg(nullIfEmpty(r.Scope.ComponentName)) + `::text, r.component_name)
			  AND r.name = COALESCE(` + c.arg(nullIfEmpty(r.Scope.ResourceName)) + `::text, r.name)
			  AND (` + tenant + ` = '' OR r.tenant = ` + tenant + `)
			  AND f.id >= ` + finding + ` AND (f.id, r.id) > (` + finding + `, ` + resource + `)
			ORDER BY f.id, r.id LIMIT ` + limit
	}
}

// assessmentValues is what an assessment row says.
type assessmentValues struct {
	findingType     string
	datasource      string
	state           string
	severity        string
	severityValue   int
	effective       string
	effectiveValue  int
	rescoringID     string
	discovered      time.Time
	due             *time.Time
	policy          string
	externalApplied bool
}

func (v *assessmentValues) equal(o *assessmentValues) bool {
	if (v.due == nil) != (o.due == nil) || (v.due != nil && !v.due.Equal(*o.due)) {
		return false
	}
	return v.findingType == o.findingType && v.datasource == o.datasource && v.state == o.state &&
		v.severity == o.severity && v.severityValue == o.severityValue &&
		v.effective == o.effective && v.effectiveValue == o.effectiveValue &&
		v.rescoringID == o.rescoringID && v.discovered.Equal(o.discovered) &&
		v.policy == o.policy && v.externalApplied == o.externalApplied
}

// States of an assessment.
const (
	// AssessmentOpen is the state of an assessment whose finding is there. It says
	// nothing about whether something is to be done: that is the effective value.
	AssessmentOpen = "open"
	// AssessmentResolved is the state of an assessment whose finding is resolved, not
	// reported under the policy in force, or of an artifact the usage no longer is.
	AssessmentResolved = "resolved"
)

// pairRow is one pair of a batch with what is stored about it.
type pairRow struct {
	Pair

	// linked says that the usage is the artifact of the finding.
	linked bool
	// lineage is the first discovery in the lineage of the usage, nil when none is
	// recorded.
	lineage *time.Time
	// stored says that the pair has an assessment; existing is that assessment.
	stored   bool
	existing assessmentValues
}

// assessedFinding is a finding as an assessment needs it.
type assessedFinding struct {
	findingType scan.FindingType
	datasource  string
	data        map[string]any
	subjectIDs  []string
	resolved    bool
	firstSeen   time.Time
	external    *scan.SourceAssessment
}

// assessmentWrites collects the assessments of a batch that differ from what is stored,
// column by column.
type assessmentWrites struct {
	resourceID      []int64
	findingID       []int64
	findingType     []string
	datasource      []string
	state           []string
	severity        []string
	severityValue   []int
	effective       []string
	effectiveValue  []int
	rescoringID     []*string
	discovered      []time.Time
	due             []*time.Time
	policy          []string
	externalApplied []bool
	cause           []string
	// tenant is the tenant of the usage: the event of the write carries it.
	tenant []string
}

func (w *assessmentWrites) add(p Pair, v *assessmentValues, cause AssessCause, tenant string) {
	w.tenant = append(w.tenant, tenant)
	w.resourceID = append(w.resourceID, p.ResourceID)
	w.findingID = append(w.findingID, p.FindingID)
	w.findingType = append(w.findingType, v.findingType)
	w.datasource = append(w.datasource, v.datasource)
	w.state = append(w.state, v.state)
	w.severity = append(w.severity, v.severity)
	w.severityValue = append(w.severityValue, v.severityValue)
	w.effective = append(w.effective, v.effective)
	w.effectiveValue = append(w.effectiveValue, v.effectiveValue)
	w.rescoringID = append(w.rescoringID, nullIfEmpty(v.rescoringID))
	w.discovered = append(w.discovered, v.discovered)
	w.due = append(w.due, v.due)
	w.policy = append(w.policy, v.policy)
	w.externalApplied = append(w.externalApplied, v.externalApplied)
	w.cause = append(w.cause, string(cause))
}

// assessment is one run of Reassess or ReassessAll inside a transaction.
type assessment struct {
	q      Queries
	policy triage.Policy
	// today is the date new discoveries are recorded with (UTC).
	today time.Time
	cause AssessCause
	actor string

	result  AssessResult
	changed map[int64]struct{}
	// groups are the summaries the assessments written so far belong to: they are
	// brought up to date when the run ends (summarise).
	groups map[summaryGroup]struct{}
	// findings holds the findings of the batches so far: the usages of an artifact
	// follow each other, and their findings are read once.
	findings map[int64]*assessedFinding
	// advisories holds the advisories of those findings by their row, each read and
	// decoded once: findings of many artifacts share one.
	advisories map[int64]map[string]any
	// firstError is the first error that made a pair keep its assessment.
	firstError error
	// writebacks are the findings the run looked at whose source the policy writes
	// decisions back to, with that source: the state the source is to hold for them is
	// worked out again when the run ends (writeBack). Nil when the policy writes
	// nothing back.
	writebacks map[int64]string

	// evidenceFor is the rescoring whose evidence is looked for, as the only element.
	evidenceFor     []triage.Rescoring
	evidenceFinding int64
	evidenceSeen    time.Time
}

// newAssessment takes the triage lock and reads the policy in force.
func (q Queries) newAssessment(ctx context.Context, exclusive bool, cause AssessCause, actor string) (*assessment, error) {
	if cause == "" {
		return nil, errors.New("an assessment needs a cause")
	}
	if actor == "" {
		actor = ActorSystem
	}
	if err := q.lockTriage(ctx, exclusive); err != nil {
		return nil, err
	}
	// Read after the lock is held: a policy that was put in force while this
	// transaction waited is the one to assess under.
	run := &assessment{
		q: q, cause: cause, actor: actor,
		changed: map[int64]struct{}{}, groups: map[summaryGroup]struct{}{}, findings: map[int64]*assessedFinding{},
		advisories: map[int64]map[string]any{},
	}
	var hash string
	err := q.db.QueryRow(ctx, `
		SELECT (now() AT TIME ZONE 'utc')::date, COALESCE((SELECT value->>'hash' FROM settings WHERE key = $1), '')`,
		SettingActiveTriagePolicy).Scan(&run.today, &hash)
	if err != nil {
		return nil, err
	}
	if hash == "" {
		return nil, fmt.Errorf("no triage policy is in force: %w", ErrNotFound)
	}
	if run.policy, err = q.GetTriagePolicy(ctx, hash); err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, fmt.Errorf("the triage policy in force, %s, is not stored", hash)
		}
		return nil, err
	}
	run.result.TriagePolicy = hash
	if len(run.policy.Writeback) > 0 {
		run.writebacks = map[int64]string{}
	}
	return run, nil
}

// finish returns the result of the run and logs what could not be assessed.
func (a *assessment) finish(ctx context.Context) AssessResult {
	a.result.Resources = make([]int64, 0, len(a.changed))
	for id := range a.changed {
		a.result.Resources = append(a.result.Resources, id)
	}
	slices.Sort(a.result.Resources)
	if a.result.Kept > 0 {
		slog.WarnContext(ctx, "findings could not be assessed and keep the assessment they had",
			"pairs", a.result.Kept, "triage_policy", a.policy.Hash, "cause", string(a.cause), "first_error", a.firstError.Error())
	}
	return a.result
}

// pairDetail reads what is stored about the pairs of a batch, in their order. The pairs
// are a few thousand keys into tables of any size: every lookup is one probe of an index
// (the subqueries with OFFSET 0 keep the planner from joining whole tables instead).
const pairDetail = `
SELECT p.resource_id, p.finding_id, r.artifact_id IS NOT NULL AND r.artifact_id = f.artifact_id,
       (SELECT l.first_discovered_at FROM finding_lineage l
        WHERE l.lineage_key = r.lineage_key AND l.type = f.type AND l.subject = f.lineage_subject),
       a.stored IS NOT NULL,
       COALESCE(a.type, ''), COALESCE(a.datasource, ''), COALESCE(a.state, ''), COALESCE(a.severity, ''),
       COALESCE(a.severity_value, 0), COALESCE(a.effective_severity, ''), COALESCE(a.effective_value, 0),
       COALESCE(a.rescoring_id::text, ''), COALESCE(a.discovered_at, 'epoch'::date), a.due_date,
       COALESCE(a.triage_policy, ''), COALESCE(a.external_applied, false)
FROM unnest($1::bigint[], $2::bigint[]) WITH ORDINALITY AS p(resource_id, finding_id, position)
JOIN resources r ON r.id = p.resource_id
CROSS JOIN LATERAL (
	SELECT fx.artifact_id, fx.type, fx.lineage_subject FROM findings fx WHERE fx.id = p.finding_id OFFSET 0
) f
LEFT JOIN LATERAL (
	SELECT true AS stored, ax.type, ax.datasource, ax.state, ax.severity, ax.severity_value, ax.effective_severity,
	       ax.effective_value, ax.rescoring_id, ax.discovered_at, ax.due_date, ax.triage_policy, ax.external_applied
	FROM assessments ax WHERE ax.resource_id = p.resource_id AND ax.finding_id = p.finding_id OFFSET 0
) a ON true
ORDER BY p.position`

func scanPairRow(row pgx.Row) (pairRow, error) {
	var p pairRow
	e := &p.existing
	err := row.Scan(&p.ResourceID, &p.FindingID, &p.linked, &p.lineage, &p.stored,
		&e.findingType, &e.datasource, &e.state, &e.severity, &e.severityValue, &e.effective, &e.effectiveValue,
		&e.rescoringID, &e.discovered, &e.due, &e.policy, &e.externalApplied)
	return p, err
}

// nextPairs returns the next pairs of the source after the given one, at most limit, in
// the order of the source.
func (q Queries) nextPairs(ctx context.Context, source pairSource, after Pair, limit int) ([]Pair, error) {
	var c conditions
	statement := source(&c, after, c.arg(limit))
	rows, err := q.db.Query(ctx, statement, c.args...)
	pairs, err := collect(rows, err, func(row pgx.Row) (Pair, error) {
		var p Pair
		err := row.Scan(&p.ResourceID, &p.FindingID)
		return p, err
	})
	if err != nil {
		return nil, fmt.Errorf("selecting pairs: %w", err)
	}
	return pairs, nil
}

// assessPairs assesses the given pairs and writes what differs from what is stored.
func (a *assessment) assessPairs(ctx context.Context, selected []Pair) error {
	if len(selected) == 0 {
		return nil
	}
	resourceIDs := make([]int64, len(selected))
	findingIDs := make([]int64, len(selected))
	for i, p := range selected {
		resourceIDs[i], findingIDs[i] = p.ResourceID, p.FindingID
	}
	rows, err := a.q.db.Query(ctx, pairDetail, resourceIDs, findingIDs)
	pairs, err := collect(rows, err, scanPairRow)
	if err != nil {
		return fmt.Errorf("reading pairs: %w", err)
	}
	a.result.Pairs += int64(len(selected))
	if len(pairs) == 0 {
		// The resources or findings are gone: nothing of that kind is ever deleted.
		return nil
	}

	resources, err := a.loadResources(ctx, pairs)
	if err != nil {
		return err
	}
	if err := a.loadFindings(ctx, pairs); err != nil {
		return err
	}
	candidates, err := a.loadCandidates(ctx, pairs, resources)
	if err != nil {
		return err
	}
	if err := a.recordDiscoveries(ctx, pairs); err != nil {
		return err
	}

	var writes assessmentWrites
	for i := range pairs {
		a.assess(&pairs[i], resources[pairs[i].ResourceID], candidates, &writes)
	}
	if err := a.write(ctx, &writes); err != nil {
		return err
	}
	// Findings of earlier batches are kept for the usages that follow; not without bound.
	if len(a.findings) > 2*ReassessBatchSize {
		clear(a.findings)
	}
	if len(a.advisories) > 2*ReassessBatchSize {
		clear(a.advisories)
	}
	return nil
}

// assessedResource is a usage as an assessment needs it.
type assessedResource struct {
	scan.Resource

	// tenant is the tenant the usage belongs to: rescorings of that tenant and of the
	// empty tenant can apply to it.
	tenant string
}

func (a *assessment) loadResources(ctx context.Context, pairs []pairRow) (map[int64]*assessedResource, error) {
	ids := make([]int64, 0, 64)
	seen := make(map[int64]struct{}, 64)
	for i := range pairs {
		if _, ok := seen[pairs[i].ResourceID]; !ok {
			seen[pairs[i].ResourceID] = struct{}{}
			ids = append(ids, pairs[i].ResourceID)
		}
	}
	rows, err := a.q.db.Query(ctx, `
		SELECT r.id, r.tenant, r.component_name, r.component_version, r.kind, r.name, r.type, r.version, r.extra_identity
		FROM resources r WHERE r.id = ANY($1::bigint[])`, ids)
	if err != nil {
		return nil, fmt.Errorf("reading resources: %w", err)
	}
	resources := make(map[int64]*assessedResource, len(ids))
	var (
		id            int64
		tenant        string
		res           scan.Resource
		extraIdentity []byte
	)
	_, err = pgx.ForEachRow(rows, []any{
		&id, &tenant, &res.ComponentName, &res.ComponentVersion, &res.Kind, &res.Name, &res.Type, &res.Version, &extraIdentity,
	}, func() error {
		r := &assessedResource{Resource: res, tenant: tenant}
		r.ExtraIdentity = nil
		if err := json.Unmarshal(extraIdentity, &r.ExtraIdentity); err != nil {
			return fmt.Errorf("resource %d: extra identity: %w", id, err)
		}
		if len(r.ExtraIdentity) == 0 {
			r.ExtraIdentity = nil
		}
		resources[id] = r
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("reading resources: %w", err)
	}
	return resources, nil
}

// loadFindings reads the findings of the pairs that are not held yet, each with its
// data as it was reported: what is stored with the finding and, for a finding that
// references an advisory, the members of the advisory. The members of an advisory are
// shared by the findings that reference it; nothing changes them.
func (a *assessment) loadFindings(ctx context.Context, pairs []pairRow) error {
	missing := make([]int64, 0, len(pairs))
	requested := make(map[int64]struct{}, len(pairs))
	for i := range pairs {
		id := pairs[i].FindingID
		if _, ok := a.findings[id]; ok {
			continue
		}
		if _, ok := requested[id]; ok {
			continue
		}
		requested[id] = struct{}{}
		missing = append(missing, id)
	}
	if len(missing) == 0 {
		return nil
	}
	rows, err := a.q.db.Query(ctx, `
		SELECT f.id, f.type, f.datasource, f.data, f.advisory_ref, f.subject_ids, f.resolved_at IS NOT NULL, f.first_seen_at,
		       e.finding_id IS NOT NULL, COALESCE(e.status, ''), COALESCE(e.comment, ''), COALESCE(e.automated, false), e.source_updated_at
		FROM findings f LEFT JOIN external_assessments e ON e.finding_id = f.id AND e.source = f.datasource
		WHERE f.id = ANY($1::bigint[])`, missing)
	if err != nil {
		return fmt.Errorf("reading findings: %w", err)
	}
	type referencing struct {
		id       int64
		finding  *assessedFinding
		advisory int64
	}
	var (
		id          int64
		f           assessedFinding
		data        []byte
		advisory    *int64
		hasExternal bool
		external    scan.SourceAssessment
		updatedAt   *time.Time

		references []referencing
		unread     []int64
	)
	_, err = pgx.ForEachRow(rows, []any{
		&id, &f.findingType, &f.datasource, &data, &advisory, &f.subjectIDs, &f.resolved, &f.firstSeen,
		&hasExternal, &external.Status, &external.Comment, &external.Automated, &updatedAt,
	}, func() error {
		finding := f
		finding.subjectIDs = slices.Clone(f.subjectIDs)
		finding.data = nil
		if err := json.Unmarshal(data, &finding.data); err != nil {
			return fmt.Errorf("finding %d: data: %w", id, err)
		}
		if hasExternal {
			source := external
			if updatedAt != nil {
				source.UpdatedAt = *updatedAt
			}
			finding.external = &source
		}
		if advisory != nil {
			references = append(references, referencing{id: id, finding: &finding, advisory: *advisory})
			if _, ok := a.advisories[*advisory]; !ok {
				// Marked as asked for; filled in below.
				a.advisories[*advisory] = nil
				unread = append(unread, *advisory)
			}
		}
		a.findings[id] = &finding
		return nil
	})
	if err != nil {
		return fmt.Errorf("reading findings: %w", err)
	}
	if len(unread) > 0 {
		rows, err := a.q.db.Query(ctx, `SELECT a.id, a.data FROM advisories a WHERE a.id = ANY($1::bigint[])`, unread)
		if err != nil {
			return fmt.Errorf("reading advisories: %w", err)
		}
		_, err = pgx.ForEachRow(rows, []any{&id, &data}, func() error {
			var members map[string]any
			if err := json.Unmarshal(data, &members); err != nil {
				return fmt.Errorf("advisory %d: data: %w", id, err)
			}
			a.advisories[id] = members
			return nil
		})
		if err != nil {
			return fmt.Errorf("reading advisories: %w", err)
		}
	}
	for _, r := range references {
		members := a.advisories[r.advisory]
		if members == nil {
			return fmt.Errorf("reading findings: finding %d references advisory %d, which does not exist", r.id, r.advisory)
		}
		if r.finding.data == nil {
			r.finding.data = make(map[string]any, len(members))
		}
		maps.Copy(r.finding.data, members)
	}
	return nil
}

// candidateSet holds the rescorings that may apply to the findings of a batch.
type candidateSet struct {
	// byID holds the candidates by each id of the issue they are about.
	byID map[string][]triage.Rescoring
	// tenants names the tenant of the candidates that belong to one, by rescoring id.
	tenants map[string]string
	merged  []triage.Rescoring
	visible []triage.Rescoring
}

// loadCandidates reads the rescorings that are not revoked, share a finding type and an
// id with the findings of the batch and are of the empty tenant or of the tenant of one
// of its usages. That narrows the search; which of them apply to a pair decides triage.
func (a *assessment) loadCandidates(ctx context.Context, pairs []pairRow, resources map[int64]*assessedResource) (*candidateSet, error) {
	var (
		types []string
		ids   []string
	)
	seenType := map[scan.FindingType]struct{}{}
	seenID := map[string]struct{}{}
	seenFinding := make(map[int64]struct{}, len(pairs))
	for i := range pairs {
		id := pairs[i].FindingID
		if _, ok := seenFinding[id]; ok {
			continue
		}
		seenFinding[id] = struct{}{}
		f := a.findings[id]
		if f == nil {
			return nil, fmt.Errorf("finding %d of resource %d does not exist", id, pairs[i].ResourceID)
		}
		if _, ok := seenType[f.findingType]; !ok {
			seenType[f.findingType] = struct{}{}
			types = append(types, string(f.findingType))
		}
		for _, subject := range f.subjectIDs {
			if _, ok := seenID[subject]; !ok {
				seenID[subject] = struct{}{}
				ids = append(ids, subject)
			}
		}
	}
	tenants := []string{""}
	for _, r := range resources {
		if !slices.Contains(tenants, r.tenant) {
			tenants = append(tenants, r.tenant)
		}
	}
	slices.Sort(tenants)
	rescorings, err := a.q.candidateRescorings(ctx, types, ids, tenants)
	if err != nil {
		return nil, err
	}
	set := &candidateSet{}
	if len(rescorings) == 0 {
		return set, nil
	}
	set.byID = make(map[string][]triage.Rescoring, len(rescorings))
	for i := range rescorings {
		r := &rescorings[i]
		for _, id := range r.Subject.IDs {
			set.byID[id] = append(set.byID[id], r.Rescoring)
		}
		if r.Tenant != "" {
			if set.tenants == nil {
				set.tenants = map[string]string{}
			}
			set.tenants[r.ID] = r.Tenant
		}
	}
	return set, nil
}

// of returns the candidates for one finding in one usage: those about one of the ids of
// the finding that belong to the empty tenant or to the tenant of the usage. The result
// is valid until the next call.
func (c *candidateSet) of(f *assessedFinding, r *assessedResource) []triage.Rescoring {
	if len(c.byID) == 0 {
		return nil
	}
	var list []triage.Rescoring
	if len(f.subjectIDs) == 1 {
		list = c.byID[f.subjectIDs[0]]
	} else {
		c.merged = c.merged[:0]
		for _, id := range f.subjectIDs {
			for i := range c.byID[id] {
				candidate := &c.byID[id][i]
				if !slices.ContainsFunc(c.merged, func(m triage.Rescoring) bool { return m.ID == candidate.ID }) {
					c.merged = append(c.merged, *candidate)
				}
			}
		}
		list = c.merged
	}
	if len(c.tenants) == 0 || len(list) == 0 {
		return list
	}
	c.visible = c.visible[:0]
	for i := range list {
		if tenant, bound := c.tenants[list[i].ID]; !bound || tenant == r.tenant {
			c.visible = append(c.visible, list[i])
		}
	}
	return c.visible
}

// recordDiscoveries records today as the first discovery for the pairs of open findings
// whose lineage has none yet, and fills in the date that is recorded then: the one of
// another transaction when that was first.
func (a *assessment) recordDiscoveries(ctx context.Context, pairs []pairRow) error {
	var resourceIDs, findingIDs []int64
	index := map[Pair]int{}
	for i := range pairs {
		p := &pairs[i]
		if p.lineage != nil || !p.linked || a.findings[p.FindingID].resolved {
			continue
		}
		index[p.Pair] = i
		resourceIDs = append(resourceIDs, p.ResourceID)
		findingIDs = append(findingIDs, p.FindingID)
	}
	if len(index) == 0 {
		return nil
	}
	rows, err := a.q.db.Query(ctx, `
WITH p AS (
	SELECT p.resource_id, p.finding_id, r.lineage_key, f.type, f.lineage_subject AS subject
	FROM unnest($1::bigint[], $2::bigint[]) AS p(resource_id, finding_id)
	JOIN resources r ON r.id = p.resource_id
	JOIN findings f ON f.id = p.finding_id
), recorded AS (
	INSERT INTO finding_lineage AS l (lineage_key, type, subject, first_discovered_at)
	SELECT DISTINCT p.lineage_key, p.type, p.subject, $3::date FROM p
	ORDER BY 1, 2, 3
	ON CONFLICT (lineage_key, type, subject) DO UPDATE SET first_discovered_at = l.first_discovered_at
	RETURNING l.lineage_key, l.type, l.subject, l.first_discovered_at
)
SELECT p.resource_id, p.finding_id, recorded.first_discovered_at
FROM p JOIN recorded USING (lineage_key, type, subject)`, resourceIDs, findingIDs, a.today)
	if err != nil {
		return fmt.Errorf("recording discoveries: %w", err)
	}
	var (
		pair       Pair
		discovered time.Time
	)
	_, err = pgx.ForEachRow(rows, []any{&pair.ResourceID, &pair.FindingID, &discovered}, func() error {
		if i, ok := index[pair]; ok {
			date := discovered
			pairs[i].lineage = &date
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("recording discoveries: %w", err)
	}
	return nil
}

// assess works out the assessment of one pair and adds it to the writes when it differs
// from the stored one.
func (a *assessment) assess(p *pairRow, r *assessedResource, candidates *candidateSet, writes *assessmentWrites) {
	f := a.findings[p.FindingID]
	if a.writebacks != nil {
		// Whatever becomes of the pair: that it was looked at means that the usages of
		// the artifact or what is decided for one of them may have changed.
		if _, ok := a.policy.WritebackSourceFor(f.datasource); ok {
			a.writebacks[p.FindingID] = f.datasource
		}
	}
	if r == nil {
		return
	}
	// ended is the stored assessment brought to an end; everything else stays as it was.
	ended := func() {
		if p.stored && p.existing.state != AssessmentResolved {
			values := p.existing
			values.state = AssessmentResolved
			writes.add(p.Pair, &values, a.cause, r.tenant)
		}
	}
	if !p.linked {
		ended()
		return
	}
	if f.resolved && !p.stored {
		// The finding was gone before the usage had it.
		return
	}

	finding := triage.Finding{Type: f.findingType, Data: f.data}
	cfg, configured := a.policy.Config(f.findingType)
	discovered := a.today
	switch {
	case configured && !cfg.ReuseDiscoveryDate.Enabled:
		if p.stored {
			discovered = p.existing.discovered
		}
	case p.lineage != nil:
		discovered = *p.lineage
	case p.stored:
		discovered = p.existing.discovered
	}

	applicable := candidates.of(f, r)
	if a.evidenceFor != nil && !f.firstSeen.Before(a.evidenceSeen) {
		if matching, err := triage.ApplicableRescorings(r.Resource, finding, a.evidenceFor); err == nil && len(matching) > 0 {
			if f.firstSeen.After(a.evidenceSeen) || p.FindingID > a.evidenceFinding {
				a.evidenceFinding, a.evidenceSeen = p.FindingID, f.firstSeen
			}
		}
	}
	assessed, reported, err := a.policy.Assess(r.Resource, finding, applicable, a.policy.ExternalFor(f.datasource, f.external), discovered)
	if err != nil {
		// Never silently "nothing to do": the pair keeps the assessment it had.
		a.result.Kept++
		if a.firstError == nil {
			a.firstError = fmt.Errorf("finding %d of resource %d: %w", p.FindingID, p.ResourceID, err)
		}
		return
	}
	if !reported {
		ended()
		return
	}

	values := assessmentValues{
		findingType:     string(f.findingType),
		datasource:      f.datasource,
		state:           AssessmentOpen,
		severity:        assessed.Severity,
		severityValue:   assessed.SeverityValue,
		effective:       assessed.EffectiveSeverity,
		effectiveValue:  assessed.EffectiveValue,
		discovered:      discovered,
		policy:          a.policy.Hash,
		externalApplied: assessed.ExternalApplied,
	}
	if f.resolved {
		values.state = AssessmentResolved
	}
	if assessed.Rescoring != nil {
		values.rescoringID = assessed.Rescoring.ID
	}
	if !assessed.DueDate.IsZero() {
		due := dateOf(assessed.DueDate)
		values.due = &due
	}
	if p.stored && values.equal(&p.existing) {
		return
	}
	cause := a.cause
	if values.externalApplied != (p.stored && p.existing.externalApplied) {
		cause = AssessExternal
	}
	if p.stored && (p.existing.findingType != values.findingType || p.existing.datasource != values.datasource) {
		// The group the assessment leaves is not the one of the row that is written.
		a.groups[summaryGroup{p.ResourceID, p.existing.findingType, p.existing.datasource}] = struct{}{}
	}
	writes.add(p.Pair, &values, cause, r.tenant)
}

// dateOf returns the day of t in UTC, at midnight: what a date column holds.
func dateOf(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// write stores the assessments that differ and appends one assessment.changed event for
// each row that was written. The condition on the stored row makes the statement right
// when another transaction wrote the same assessment in the meantime: the row is then
// not written again, and there is no second event.
func (a *assessment) write(ctx context.Context, w *assessmentWrites) error {
	if len(w.resourceID) == 0 {
		return nil
	}
	rows, err := a.q.db.Query(ctx, `
WITH input AS MATERIALIZED (
	SELECT i.resource_id, i.finding_id, i.type, i.datasource, i.state, i.severity, i.severity_value, i.effective_severity,
	       i.effective_value, i.rescoring_id, i.discovered_at, i.due_date, i.triage_policy, i.external_applied, i.cause, i.tenant
	FROM unnest($1::bigint[], $2::bigint[], $3::text[], $4::text[], $5::text[], $6::text[], $7::int[], $8::text[],
	            $9::int[], $10::text[], $11::date[], $12::date[], $13::text[], $14::boolean[], $15::text[], $18::text[])
	AS i(resource_id, finding_id, type, datasource, state, severity, severity_value, effective_severity,
	     effective_value, rescoring_id, discovered_at, due_date, triage_policy, external_applied, cause, tenant)
), written AS (
	INSERT INTO assessments AS a (resource_id, finding_id, type, datasource, state, severity, severity_value,
		effective_severity, effective_value, rescoring_id, discovered_at, due_date, triage_policy, external_applied)
	SELECT i.resource_id, i.finding_id, i.type, i.datasource, i.state, i.severity, i.severity_value,
	       i.effective_severity, i.effective_value, i.rescoring_id::uuid, i.discovered_at, i.due_date, i.triage_policy, i.external_applied
	FROM input i ORDER BY i.resource_id, i.finding_id
	ON CONFLICT (resource_id, finding_id) DO UPDATE SET
		type = EXCLUDED.type, datasource = EXCLUDED.datasource, state = EXCLUDED.state,
		severity = EXCLUDED.severity, severity_value = EXCLUDED.severity_value,
		effective_severity = EXCLUDED.effective_severity, effective_value = EXCLUDED.effective_value,
		rescoring_id = EXCLUDED.rescoring_id, discovered_at = EXCLUDED.discovered_at, due_date = EXCLUDED.due_date,
		triage_policy = EXCLUDED.triage_policy, external_applied = EXCLUDED.external_applied, updated_at = now()
	WHERE (a.type, a.datasource, a.state, a.severity, a.severity_value, a.effective_severity, a.effective_value,
	       a.rescoring_id, a.discovered_at, a.due_date, a.triage_policy, a.external_applied)
	      IS DISTINCT FROM
	      (EXCLUDED.type, EXCLUDED.datasource, EXCLUDED.state, EXCLUDED.severity, EXCLUDED.severity_value,
	       EXCLUDED.effective_severity, EXCLUDED.effective_value, EXCLUDED.rescoring_id, EXCLUDED.discovered_at,
	       EXCLUDED.due_date, EXCLUDED.triage_policy, EXCLUDED.external_applied)
	RETURNING a.resource_id, a.finding_id, a.type, a.datasource, a.state, a.severity, a.severity_value, a.effective_severity,
	          a.effective_value, a.rescoring_id, a.discovered_at, a.due_date, a.triage_policy, a.external_applied
), recorded AS (
	INSERT INTO events (kind, actor, tenant, resource_id, finding_id, rescoring_id, data)
	SELECT $16, $17, i.tenant, w.resource_id, w.finding_id, w.rescoring_id, jsonb_build_object(
		'state', w.state, 'severity', w.severity, 'severity_value', w.severity_value,
		'effective_severity', w.effective_severity, 'effective_value', w.effective_value,
		'rescoring_id', w.rescoring_id, 'discovered_at', w.discovered_at, 'due_date', w.due_date,
		'triage_policy', w.triage_policy, 'external_applied', w.external_applied, 'cause', i.cause)
	FROM written w JOIN input i ON i.resource_id = w.resource_id AND i.finding_id = w.finding_id
)
SELECT resource_id, type, datasource FROM written`,
		w.resourceID, w.findingID, w.findingType, w.datasource, w.state, w.severity, w.severityValue, w.effective,
		w.effectiveValue, w.rescoringID, w.discovered, w.due, w.policy, w.externalApplied, w.cause,
		EventAssessmentChanged, a.actor, w.tenant)
	if err != nil {
		return fmt.Errorf("writing assessments: %w", err)
	}
	// The summaries that are brought up to date, and get a new revision, are those of
	// the rows that were written: a pair another transaction wrote the same way
	// meanwhile changes nothing here.
	var (
		resourceID              int64
		findingType, datasource string
	)
	_, err = pgx.ForEachRow(rows, []any{&resourceID, &findingType, &datasource}, func() error {
		a.result.Changed++
		a.changed[resourceID] = struct{}{}
		a.groups[summaryGroup{resourceID, findingType, datasource}] = struct{}{}
		return nil
	})
	if err != nil {
		return fmt.Errorf("writing assessments: %w", err)
	}
	return nil
}
