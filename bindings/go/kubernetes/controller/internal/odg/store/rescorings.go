package store

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// How a rescoring came in (Rescoring.Origin).
const (
	// RescoringManual is the origin of a decision that was made as a rescoring: through
	// the API, the legacy routes or the legacy import.
	RescoringManual = "manual"
	// RescoringVEX is the origin of a decision that was read from a VEX document.
	RescoringVEX = "vex"
)

// Rescoring is a stored triage decision. It is never deleted; a rescoring that no longer
// counts is revoked.
type Rescoring struct {
	// Rescoring is the decision as the triage library reads it: what it is about
	// (finding type and subject), where it applies (scope) and what it says.
	triage.Rescoring

	// Tenant is the tenant the rescoring belongs to; empty applies to every tenant.
	Tenant string
	// ExtraIdentity is the extra identity of the resource the rescoring is bound to,
	// without its version, as it was submitted; nil when it has none (the scope binds
	// no resource, or any extra identity). Scope.ExtraIdentityKey is its normalised
	// form and what matching uses.
	ExtraIdentity map[string]string
	// Selector is the reduced finding the rescoring was made with, as it was submitted.
	// The subject is derived from it.
	Selector jsontext.Value
	// Evidence is the data of the finding the decision was made on: of the findings
	// the rescoring applied to when it was created, the one seen first most recently.
	// "{}" when it applied to none.
	Evidence jsontext.Value
	// TriagePolicy is the hash of the triage policy in force when it was made.
	TriagePolicy string
	// Origin says how the decision came in: RescoringManual or RescoringVEX.
	Origin string
	// AuthorID is the id of the user who made it, empty when there is none (imports).
	AuthorID string
	// Author describes the author, a JSON object the caller defines.
	Author jsontext.Value
	// RevokedAt is when it was revoked, nil while it counts.
	RevokedAt *time.Time
	// RevokedBy is the id of the user who revoked it.
	RevokedBy string
}

// NewRescoring is a rescoring to create.
type NewRescoring struct {
	Tenant      string
	FindingType scan.FindingType
	// Selector is the reduced finding that says which findings the rescoring is about
	// (see triage.RescoringSubject, which derives the subject from it).
	Selector map[string]any
	// Scope is where it applies (triage.ScopeFor).
	Scope triage.RescoringScope
	// ExtraIdentity is the extra identity of the resource the scope was made for. It
	// is kept without its "version" attribute, so that the rescoring can be shown and
	// exported with it; Scope.ExtraIdentityKey must be its normalised form
	// (scan.NormaliseExtraIdentity without the version, which is what triage.ScopeFor
	// sets for a resource with this extra identity).
	ExtraIdentity map[string]string
	Severity      string
	Comment       string
	// Justification says why the findings do not affect the usages, in the words of
	// VEX; empty for none. That it goes with a severity of value 0 only is for the
	// caller to check against the policy, like the severity itself.
	Justification triage.Justification
	// Origin says how the decision came in; empty is RescoringManual.
	Origin string
	// AllowedProcessingTime replaces the allowed processing time of the categorisation
	// when it is set.
	AllowedProcessingTime *time.Duration
	// DueDate is the deadline whatever the discovery date, when it is set.
	DueDate       *time.Time
	MatchingRules []string
	AuthorID      string
	Author        jsontext.Value
	// CreatedAt is when the decision was made; the zero time is now. An import sets it.
	CreatedAt time.Time
	// Actor is the actor of the events; empty is ActorSystem.
	Actor string
}

// RescoringFilter selects rescorings. An empty field does not restrict.
type RescoringFilter struct {
	// Visible restricts the list to rescorings of these tenants. A rescoring of the
	// empty tenant applies to the usages of every tenant and decides their findings: it
	// is listed whenever at least one tenant is visible, whichever. The zero value, and
	// a value that names no tenant, sees nothing.
	Visible Tenants
	// ServiceWide also lists the rescorings of the empty tenant when Visible names no
	// tenant. They apply to every tenant, so whoever holds a reading role may read them,
	// whether or not a tenant exists that the role covers.
	ServiceWide bool
	// Tenant selects the rescorings of exactly this tenant, as far as visible; nil does
	// not restrict, a pointer to "" selects those that apply to every tenant.
	Tenant       *string
	FindingTypes []scan.FindingType
	// SubjectIDs selects the rescorings that are about one of these ids (a
	// vulnerability id or an alias, the name of a licence): those a finding with one of
	// them can be decided by. Empty does not restrict.
	SubjectIDs []string
	// ComponentName selects the rescorings bound to that component.
	ComponentName string
	// IncludeRevoked also lists revoked rescorings.
	IncludeRevoked bool
}

// FindingRescorings are the rescorings that apply to one finding in one usage.
type FindingRescorings struct {
	FindingID int64
	// Rescorings are ordered by precedence (triage.ApplicableRescorings): the first
	// decides.
	Rescorings []Rescoring
}

// The columns of a rescoring, in the order scanRescoring reads them. The candidates of
// an assessment are read without the documents triage does not look at.
const (
	rescoringKey   = `rs.id::text, rs.tenant, rs.finding_type, rs.subject_key, rs.subject_ids, `
	rescoringScope = `rs.scope, COALESCE(rs.component_name, ''), COALESCE(rs.resource_name, ''), COALESCE(rs.extra_identity_key, ''),
	COALESCE(rs.resource_version, ''), COALESCE(rs.component_version, ''), COALESCE(rs.artefact_kind, ''),
	rs.severity, COALESCE(rs.comment, ''), COALESCE(rs.justification, ''), rs.origin, rs.allowed_processing_time_seconds, rs.due_date,
	rs.matching_rules, rs.triage_policy, COALESCE(rs.author_id::text, ''), `
	rescoringTimes = `rs.created_at, rs.revoked_at, COALESCE(rs.revoked_by::text, '')`

	rescoringColumns = rescoringKey + `rs.subject, rs.evidence, rs.extra_identity, ` + rescoringScope + `rs.author, ` + rescoringTimes
	candidateColumns = rescoringKey + `'{}'::jsonb, '{}'::jsonb, NULL::jsonb, ` + rescoringScope + `'{}'::jsonb, ` + rescoringTimes
)

func scanRescoring(row pgx.Row) (Rescoring, error) {
	var (
		r          Rescoring
		subjectKey string
		seconds    *int64
		extra      []byte
	)
	err := row.Scan(&r.ID, &r.Tenant, &r.FindingType, &subjectKey, &r.Subject.IDs, (*[]byte)(&r.Selector), (*[]byte)(&r.Evidence), &extra,
		&r.Scope.Scope, &r.Scope.ComponentName, &r.Scope.ResourceName, &r.Scope.ExtraIdentityKey,
		&r.Scope.ResourceVersion, &r.Scope.ComponentVersion, &r.Scope.Kind,
		&r.Severity, &r.Comment, &r.Justification, &r.Origin, &seconds, &r.DueDate, &r.MatchingRules,
		&r.TriagePolicy, &r.AuthorID, (*[]byte)(&r.Author), &r.CreatedAt, &r.RevokedAt, &r.RevokedBy)
	if err != nil {
		return Rescoring{}, err
	}
	if extra != nil {
		if err := json.Unmarshal(extra, &r.ExtraIdentity); err != nil {
			return Rescoring{}, fmt.Errorf("rescoring %s: extra identity: %w", r.ID, err)
		}
	}
	r.Subject.Keys = []string{subjectKey}
	if seconds != nil {
		r.AllowedProcessingTime = new(time.Duration(*seconds) * time.Second)
	}
	return r, nil
}

// validUUID reports whether s is the text of a UUID: what the id of a rescoring or a
// user is.
func validUUID(s string) bool {
	var id pgtype.UUID
	return id.Scan(s) == nil && id.Valid
}

// CreateRescoring stores a triage decision, applies it and writes its rescoring.created
// event: the assessments of the pairs it can apply to are brought up to date
// (assessment.changed events with cause "rescoring") and the summaries of the policies
// selecting them are marked dirty.
//
// The subject comes from triage.RescoringSubject, the policy hash from the policy in
// force (ErrNotFound when none is). Whether the severity is a categorisation that may
// be chosen is for the caller to check against that policy.
//
// It stores the decision whatever is stored already: an import of history keeps every
// decision that was made. Whoever takes decisions from clients, which send one again
// when they are not sure it arrived, calls CreateRescoringOnce.
func (q Queries) CreateRescoring(ctx context.Context, in NewRescoring) (*Rescoring, error) {
	rescoring, _, err := q.createRescoring(ctx, in, unlessNothing, nil)
	return rescoring, err
}

// CreateRescoringOnce is CreateRescoring for a decision that is not to be in force
// twice: when a rescoring is in force that says the same, that one is returned, created
// is false, and nothing is written, no event either. Two rescorings say the same when
// they are of one tenant and one origin and equal in the finding type, in what they are
// about (the subject key and the ids, in whatever order), in the scope and everything
// it binds, in the severity, the comment, the justification, the allowed processing
// time and the due date. Who made them and the matching rules they name make no
// difference, and a revoked rescoring is not in force.
//
// The look and the creation are one step: both happen while the caller holds the triage
// lock exclusively, which every creation and every revocation takes first. Of two
// calls for the same decision at the same time, one creates and the other one returns
// what the first created.
func (q Queries) CreateRescoringOnce(ctx context.Context, in NewRescoring) (rescoring *Rescoring, created bool, err error) {
	return q.createRescoring(ctx, in, unlessSame, nil)
}

// Decision is what a rescoring says about findings: where, and what becomes of them.
// Who says it, when, in which words and how it came in are not part of it, and neither
// is a deadline.
type Decision struct {
	Tenant      string
	FindingType scan.FindingType
	// Scope is where it applies. Of its coordinates those count that a scope of its
	// kind binds.
	Scope         triage.RescoringScope
	Severity      string
	Justification triage.Justification
}

// Decides reports whether the rescoring says d about every one of the findings, each
// given by its subject (triage.FindingSubject): it is of that tenant and finding type,
// has that scope with everything such a scope binds, that severity and that
// justification, and is about each of the findings (triage.Subject.Matches). A rescoring
// can be about a finding without having the subject a rescoring made from that finding
// has: one that names a package by its name is about the findings of the package that
// carry a package URL as well. Without a finding it decides nothing.
//
// Whether the rescoring is in force is not looked at.
func (r *Rescoring) Decides(d Decision, findings []triage.Subject) bool {
	if len(findings) == 0 || r.Tenant != d.Tenant || r.FindingType != d.FindingType ||
		r.Severity != d.Severity || r.Justification != d.Justification {
		return false
	}
	a, b := r.Scope, d.Scope
	rank := triage.Rank(a.Scope)
	switch {
	case a.Scope != b.Scope:
		return false
	case rank >= triage.Rank(triage.ScopeComponent) && a.ComponentName != b.ComponentName:
		return false
	case rank >= triage.Rank(triage.ScopeArtefact) &&
		(a.ResourceName != b.ResourceName || a.ExtraIdentityKey != b.ExtraIdentityKey || a.Kind != b.Kind):
		return false
	case rank >= triage.Rank(triage.ScopeSingle) &&
		(a.ResourceVersion != b.ResourceVersion || a.ComponentVersion != b.ComponentVersion):
		return false
	}
	for _, finding := range findings {
		if !r.Subject.Matches(finding) {
			return false
		}
	}
	return true
}

// CreateRescoringUnlessDecided is CreateRescoring for a decision that is taken over
// from elsewhere, a statement of a VEX document for example, for the findings it was
// matched to, each given by its subject: when a rescoring in force decides these
// findings that way already (Rescoring.Decides, with the tenant, finding type, scope,
// severity and justification of in), that one is returned, the newest of several,
// created is false, and nothing is written, no event either.
//
// Other than for CreateRescoringOnce, the origin and the comment of the rescoring in
// force make no difference, nor do a processing time and a due date: a decision that a
// person made by hand is not made again because a document says the same in other
// words. Its subject need not be the one of in either, as long as it is about every
// one of the findings. At least one finding is required.
//
// The look and the creation are one step, as for CreateRescoringOnce.
func (q Queries) CreateRescoringUnlessDecided(
	ctx context.Context, in NewRescoring, findings []triage.Subject,
) (rescoring *Rescoring, created bool, err error) {
	if len(findings) == 0 {
		return nil, false, errors.New("creating a rescoring: no finding is given that it would decide")
	}
	return q.createRescoring(ctx, in, unlessDecided, findings)
}

// existingRule says which rescoring in force stands in for one that is to be created.
type existingRule int

const (
	// unlessNothing: none, the rescoring is created whatever is stored (CreateRescoring).
	unlessNothing existingRule = iota
	// unlessSame: one that says the same in the same words (CreateRescoringOnce).
	unlessSame
	// unlessDecided: one that decides the given findings the same way
	// (CreateRescoringUnlessDecided).
	unlessDecided
)

// createRescoring is CreateRescoring, CreateRescoringOnce or, with the findings the
// decision is taken for, CreateRescoringUnlessDecided.
func (q Queries) createRescoring(
	ctx context.Context, in NewRescoring, unless existingRule, findings []triage.Subject,
) (*Rescoring, bool, error) {
	invalid := func(err error) (*Rescoring, bool, error) {
		return nil, false, fmt.Errorf("creating a rescoring: %w", err)
	}
	if in.FindingType == "" || in.Severity == "" {
		return invalid(errors.New("finding type and severity are required"))
	}
	if err := in.Justification.Validate(); err != nil {
		return invalid(err)
	}
	origin := in.Origin
	switch origin {
	case "":
		origin = RescoringManual
	case RescoringManual, RescoringVEX:
	default:
		return invalid(fmt.Errorf("unknown origin %q", origin))
	}
	if err := in.Scope.Validate(); err != nil {
		return invalid(err)
	}
	// The key matching uses and the extra identity that is shown must say the same.
	if key := scan.NormaliseExtraIdentity(in.ExtraIdentity, true); key != in.Scope.ExtraIdentityKey {
		return invalid(fmt.Errorf("the scope is bound to the extra identity %q, the extra identity given is %q",
			in.Scope.ExtraIdentityKey, key))
	}
	var extraIdentity []byte
	if in.Scope.ExtraIdentityKey != "" && triage.Rank(in.Scope.Scope) >= triage.Rank(triage.ScopeArtefact) {
		versionless := maps.Clone(in.ExtraIdentity)
		delete(versionless, "version")
		var err error
		if extraIdentity, err = json.Marshal(versionless, ocmruntime.JSONOptions); err != nil {
			return invalid(fmt.Errorf("extra identity: %w", err))
		}
	}
	subject, err := triage.RescoringSubject(in.FindingType, in.Selector)
	if err != nil {
		return invalid(fmt.Errorf("subject: %w", err))
	}
	if len(subject.Keys) == 0 || len(subject.IDs) == 0 {
		return invalid(errors.New("the selector names no finding"))
	}
	selector, err := json.Marshal(in.Selector, ocmruntime.JSONOptions)
	if err != nil {
		return invalid(fmt.Errorf("selector: %w", err))
	}
	if in.AuthorID != "" && !validUUID(in.AuthorID) {
		return invalid(fmt.Errorf("author id %q is not the id of a user", in.AuthorID))
	}
	var seconds *int64
	if in.AllowedProcessingTime != nil {
		seconds = new(int64(*in.AllowedProcessingTime / time.Second))
	}
	var due *time.Time
	if in.DueDate != nil {
		due = new(dateOf(*in.DueDate))
	}
	var createdAt *time.Time
	if !in.CreatedAt.IsZero() {
		createdAt = &in.CreatedAt
	}
	rules := in.MatchingRules
	if rules == nil {
		rules = []string{}
	}
	// Which columns a scope binds follows from its rank.
	rank := triage.Rank(in.Scope.Scope)
	bound := func(minRank triage.Scope, value string, emptyIsAny bool) *string {
		if rank < triage.Rank(minRank) || (emptyIsAny && value == "") {
			return nil
		}
		return &value
	}

	var (
		rescoring *Rescoring
		created   bool
	)
	err = q.atomic(ctx, func(q Queries) error {
		rescoring, created = nil, false
		// Held from here on: no assessment is made while the rescoring comes into being,
		// and no other rescoring comes into being or is revoked.
		if err := q.lockTriage(ctx, true); err != nil {
			return err
		}
		policy, err := q.activeTriagePolicyHash(ctx)
		if err != nil {
			return err
		}
		if policy == "" {
			return fmt.Errorf("no triage policy is in force: %w", ErrNotFound)
		}
		coordinates := []any{
			in.Tenant, in.FindingType, subject.Keys[0], subject.IDs, in.Scope.Scope,
			bound(triage.ScopeComponent, in.Scope.ComponentName, false),
			bound(triage.ScopeArtefact, in.Scope.ResourceName, false),
			bound(triage.ScopeArtefact, in.Scope.ExtraIdentityKey, false),
			bound(triage.ScopeSingle, in.Scope.ResourceVersion, false),
			bound(triage.ScopeSingle, in.Scope.ComponentVersion, true),
			bound(triage.ScopeArtefact, in.Scope.Kind, true),
			in.Severity, in.Comment, seconds, due, string(in.Justification), origin,
		}
		rescoring, err = q.standIn(ctx, unless, &in, coordinates, findings)
		if err != nil || rescoring != nil {
			return err
		}
		rescoring, err = one(q.db.QueryRow(ctx, `
INSERT INTO rescorings AS rs (tenant, finding_type, subject_key, subject_ids, scope, component_name, resource_name,
	extra_identity_key, resource_version, component_version, artefact_kind, severity, comment,
	allowed_processing_time_seconds, due_date, justification, origin,
	subject, matching_rules, triage_policy, author_id, author, created_at, extra_identity)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, NULLIF($13, ''), $14, $15, NULLIF($16, ''), $17,
	$18, $19, $20, NULLIF($21, '')::uuid, $22, COALESCE($23, now()), $24)
RETURNING `+rescoringColumns,
			append(coordinates, selector, rules, policy, in.AuthorID, jsonOr(in.Author, "{}"), createdAt, extraIdentity)...,
		), scanRescoring)
		if err != nil {
			return err
		}
		created = true
		_, evidence, err := q.reassess(ctx, AssessScope{RescoringID: rescoring.ID, Cause: AssessRescoring, Actor: in.Actor}, rescoring)
		if err != nil {
			return err
		}
		if evidence != 0 {
			err := q.db.QueryRow(ctx, `
				UPDATE rescorings SET evidence = (SELECT `+findingData+` FROM findings f WHERE f.id = $2)
				WHERE id = $1::uuid RETURNING evidence`,
				rescoring.ID, evidence).Scan((*[]byte)(&rescoring.Evidence))
			if err != nil {
				return err
			}
		}
		return q.appendRescoringEvent(ctx, EventRescoringCreated, rescoring, in.Actor)
	})
	if err != nil {
		return nil, false, fmt.Errorf("creating a rescoring of %s: %w", in.FindingType, err)
	}
	return rescoring, created, nil
}

// standIn returns the rescoring in force that stands in for the one that is to be
// created, by the rule the caller goes by; nil when there is none, and always for
// unlessNothing. coordinates are the columns of the rescoring to create that say what
// it says, as createRescoring inserts them. Of several the newest is returned, which
// there can be from before decisions were stored once: it is the one that decides among
// them. The caller holds the triage lock.
func (q Queries) standIn(
	ctx context.Context, unless existingRule, in *NewRescoring, coordinates []any, findings []triage.Subject,
) (*Rescoring, error) {
	switch unless {
	case unlessSame:
		return one(q.db.QueryRow(ctx, `
SELECT `+rescoringColumns+` FROM rescorings rs
WHERE rs.revoked_at IS NULL AND rs.tenant = $1 AND rs.finding_type = $2 AND rs.subject_key = $3
  AND rs.subject_ids @> $4::text[] AND rs.subject_ids <@ $4::text[] AND rs.scope = $5
  AND rs.component_name IS NOT DISTINCT FROM $6::text AND rs.resource_name IS NOT DISTINCT FROM $7::text
  AND rs.extra_identity_key IS NOT DISTINCT FROM $8::text AND rs.resource_version IS NOT DISTINCT FROM $9::text
  AND rs.component_version IS NOT DISTINCT FROM $10::text AND rs.artefact_kind IS NOT DISTINCT FROM $11::text
  AND rs.severity = $12 AND COALESCE(rs.comment, '') = $13::text
  AND rs.allowed_processing_time_seconds IS NOT DISTINCT FROM $14::bigint AND rs.due_date IS NOT DISTINCT FROM $15::date
  AND COALESCE(rs.justification, '') = $16::text AND rs.origin = $17
ORDER BY rs.created_at DESC, rs.id DESC LIMIT 1`, coordinates...), scanRescoring)
	case unlessDecided:
		// The ids narrow the look to rescorings that can be about one of the findings;
		// whether one decides them all is said by Decides.
		var ids []string
		for _, finding := range findings {
			ids = append(ids, finding.IDs...)
		}
		rows, err := q.db.Query(ctx, `
SELECT `+rescoringColumns+` FROM rescorings rs
WHERE rs.revoked_at IS NULL AND rs.tenant = $1 AND rs.finding_type = $2 AND rs.subject_ids && $3::text[]
  AND rs.scope = $4 AND rs.severity = $5
ORDER BY rs.created_at DESC, rs.id DESC`, in.Tenant, in.FindingType, ids, in.Scope.Scope, in.Severity)
		candidates, err := collect(rows, err, scanRescoring)
		if err != nil {
			return nil, err
		}
		decision := Decision{
			Tenant: in.Tenant, FindingType: in.FindingType, Scope: in.Scope, Severity: in.Severity, Justification: in.Justification,
		}
		for i := range candidates {
			if candidates[i].Decides(decision, findings) {
				return &candidates[i], nil
			}
		}
		return nil, nil
	default:
		return nil, nil
	}
}

func (q Queries) appendRescoringEvent(ctx context.Context, kind string, r *Rescoring, actor string) error {
	data, err := json.Marshal(map[string]string{
		"finding_type": string(r.FindingType), "scope": string(r.Scope.Scope), "severity": r.Severity,
	}, ocmruntime.JSONOptions)
	if err != nil {
		return err
	}
	if actor == "" {
		actor = ActorSystem
	}
	return q.AppendEvent(ctx, Event{Kind: kind, Actor: actor, Tenant: r.Tenant, RescoringID: r.ID, Data: data})
}

// RevokeRescoring revokes a rescoring: it stops to apply, the assessments it decided
// are brought up to date and a rescoring.revoked event is written. The row stays.
//
// It returns the rescoring and whether this call revoked it; a rescoring that was
// revoked before is returned unchanged. ErrNotFound when there is none with that id.
// revokedBy is the id of the user who revokes, or empty.
func (q Queries) RevokeRescoring(ctx context.Context, id, revokedBy, actor string) (rescoring *Rescoring, revoked bool, err error) {
	if !validUUID(id) {
		return nil, false, ErrNotFound
	}
	if revokedBy != "" && !validUUID(revokedBy) {
		return nil, false, fmt.Errorf("revoking rescoring %s: %q is not the id of a user", id, revokedBy)
	}
	err = q.atomic(ctx, func(q Queries) error {
		revoked = false
		if err := q.lockTriage(ctx, true); err != nil {
			return err
		}
		var err error
		rescoring, err = one(q.db.QueryRow(ctx, `
			UPDATE rescorings rs SET revoked_at = now(), revoked_by = NULLIF($2, '')::uuid
			WHERE rs.id = $1::uuid AND rs.revoked_at IS NULL
			RETURNING `+rescoringColumns, id, revokedBy), scanRescoring)
		if err != nil {
			return err
		}
		if rescoring == nil {
			rescoring, err = q.GetRescoring(ctx, id)
			return err
		}
		revoked = true
		if _, _, err := q.reassess(ctx, AssessScope{RescoringID: id, Cause: AssessRescoring, Actor: actor}, nil); err != nil {
			return err
		}
		return q.appendRescoringEvent(ctx, EventRescoringRevoked, rescoring, actor)
	})
	if errors.Is(err, ErrNotFound) {
		return nil, false, ErrNotFound
	}
	if err != nil {
		return nil, false, fmt.Errorf("revoking rescoring %s: %w", id, err)
	}
	return rescoring, revoked, nil
}

// GetRescoring returns a rescoring by id, revoked or not.
func (q Queries) GetRescoring(ctx context.Context, id string) (*Rescoring, error) {
	if !validUUID(id) {
		return nil, ErrNotFound
	}
	return found(one(q.db.QueryRow(ctx, `SELECT `+rescoringColumns+` FROM rescorings rs WHERE rs.id = $1::uuid`, id), scanRescoring))
}

// GetRescorings returns the rescorings with the given ids, revoked or not, ordered by
// id, with what triage decides on and without selector, evidence and author. Ids that
// name no rescoring are left out.
func (q Queries) GetRescorings(ctx context.Context, ids []string) ([]Rescoring, error) {
	ids = slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return !validUUID(id) })
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := q.db.Query(ctx, `SELECT `+candidateColumns+` FROM rescorings rs
		WHERE rs.id = ANY($1::text[]::uuid[]) ORDER BY rs.id`, ids)
	rescorings, err := collect(rows, err, scanRescoring)
	if err != nil {
		return nil, fmt.Errorf("reading rescorings: %w", err)
	}
	return rescorings, nil
}

const pageRescorings = "rescorings"

// ListRescorings returns one page of the rescorings matching the filter, newest first.
func (q Queries) ListRescorings(ctx context.Context, f RescoringFilter, page Page) ([]Rescoring, string, error) {
	var c conditions
	visible := c.arg(f.Visible.arg())
	c.sql = append(c.sql, "("+visible+"::text[] IS NULL OR rs.tenant = ANY("+visible+"::text[])"+
		" OR (rs.tenant = '' AND (cardinality("+visible+"::text[]) > 0 OR "+c.arg(f.ServiceWide)+"::boolean)))")
	if f.Tenant != nil {
		c.add("rs.tenant = ?", *f.Tenant)
	}
	if len(f.FindingTypes) > 0 {
		c.add("rs.finding_type = ANY(?::text[])", f.FindingTypes)
	}
	if len(f.SubjectIDs) > 0 {
		c.add("rs.subject_ids && ?::text[]", f.SubjectIDs)
	}
	if f.ComponentName != "" {
		c.add("rs.component_name = ?", f.ComponentName)
	}
	if !f.IncludeRevoked {
		c.sql = append(c.sql, "rs.revoked_at IS NULL")
	}
	if token, err := parsePageToken(pageRescorings, page.Token, 2); err != nil {
		return nil, "", err
	} else if token != nil {
		before, err := parseTokenTime(token[0])
		if err != nil || !validUUID(token[1]) {
			return nil, "", ErrInvalidPageToken
		}
		at := c.arg(before)
		c.sql = append(c.sql, "(rs.created_at, rs.id) < ("+at+", "+c.arg(token[1])+"::uuid)")
	}
	limit := page.limit()
	rows, err := q.db.Query(ctx, `SELECT `+rescoringColumns+` FROM rescorings rs`+c.where()+
		` ORDER BY rs.created_at DESC, rs.id DESC LIMIT `+strconv.Itoa(limit+1), c.args...)
	rescorings, err := collect(rows, err, scanRescoring)
	if err != nil {
		return nil, "", fmt.Errorf("listing rescorings: %w", err)
	}
	next := ""
	if len(rescorings) > limit {
		rescorings = rescorings[:limit]
		last := rescorings[limit-1]
		next = pageToken(pageRescorings, formatTokenTime(last.CreatedAt), last.ID)
	}
	return rescorings, next, nil
}

// candidateSearchByIndex is up to how many ids the candidate rescorings are searched
// through the index of their ids. The index is probed per id, which only pays for few.
const candidateSearchByIndex = 64

// candidateRescorings returns the rescorings that are not revoked, are for one of the
// finding types, share an id with ids and belong to one of the tenants, with what triage
// decides on: selector, evidence and author are left out. It is the search every
// assessment starts from; which of the candidates apply to a finding in a usage decides
// triage. tenants are the empty tenant, whose rescorings apply to every usage, and the
// tenants of the usages that are assessed.
//
// The ids of a single finding or a small report are looked up in the index of the
// rescorings' ids, so that a small change does not read every rescoring. For the
// thousands of ids of a batch the ids of all rescorings are joined with the ids of the
// batch instead, as one set with another (compared byte by byte, which is what makes
// sorting or hashing them cheap): the cost grows with the number of rescorings and of
// ids, not with their product, as an overlap test per rescoring would.
func (q Queries) candidateRescorings(ctx context.Context, types, ids, tenants []string) ([]Rescoring, error) {
	if len(types) == 0 || len(ids) == 0 {
		return nil, nil
	}
	shared := `rs.subject_ids && $2::text[]`
	if len(ids) > candidateSearchByIndex {
		shared = `rs.id IN (
			SELECT other.id FROM rescorings other
			CROSS JOIN LATERAL unnest(other.subject_ids) AS own(id)
			JOIN unnest($2::text[]) AS wanted(id) ON wanted.id = own.id COLLATE "C"
			WHERE other.revoked_at IS NULL)`
	}
	rows, err := q.db.Query(ctx, `SELECT `+candidateColumns+` FROM rescorings rs
		WHERE rs.revoked_at IS NULL AND rs.finding_type = ANY($1::text[]) AND rs.tenant = ANY($3::text[]) AND `+shared+`
		ORDER BY rs.created_at, rs.id`, types, ids, tenants)
	rescorings, err := collect(rows, err, scanRescoring)
	if err != nil {
		return nil, fmt.Errorf("reading candidate rescorings: %w", err)
	}
	return rescorings, nil
}

// ApplicableRescorings returns, for every open finding of a usage that has any, the
// rescorings that apply to it there, in the order of triage.ApplicableRescorings: the
// first is the one its assessment follows. They are rescorings of the tenant of the
// usage and of the empty tenant, never those of another tenant. types restricts the
// findings; none means every type. The findings are ordered by id. ErrNotFound when the
// resource does not exist.
func (q Queries) ApplicableRescorings(ctx context.Context, resourceID int64, types []scan.FindingType) ([]FindingRescorings, error) {
	var out []FindingRescorings
	err := q.atomic(ctx, func(q Queries) error {
		out = nil
		resource, err := q.GetResource(ctx, resourceID)
		if err != nil {
			return err
		}
		var typeNames []string
		for _, t := range types {
			typeNames = append(typeNames, string(t))
		}
		rows, err := q.db.Query(ctx, `
			SELECT f.id, f.type, `+findingDataColumns+`, f.subject_ids
			FROM assessments a JOIN findings f ON f.id = a.finding_id
			WHERE a.resource_id = $1 AND a.state = 'open' AND ($2::text[] IS NULL OR a.type = ANY($2::text[]))
			ORDER BY f.id`, resourceID, typeNames)
		if err != nil {
			return err
		}
		type openFinding struct {
			id      int64
			finding triage.Finding
		}
		var (
			findings []openFinding
			seenType = map[string]struct{}{}
			seenID   = map[string]struct{}{}
			allTypes []string
			allIDs   []string

			id         int64
			typeName   string
			data       []byte
			advisory   []byte
			subjectIDs []string
		)
		_, err = pgx.ForEachRow(rows, []any{&id, &typeName, &data, &advisory, &subjectIDs}, func() error {
			f := openFinding{id: id, finding: triage.Finding{Type: scan.FindingType(typeName)}}
			if err := json.Unmarshal(assembleFindingData(data, advisory), &f.finding.Data); err != nil {
				return fmt.Errorf("finding %d: data: %w", id, err)
			}
			findings = append(findings, f)
			if _, ok := seenType[typeName]; !ok {
				seenType[typeName] = struct{}{}
				allTypes = append(allTypes, typeName)
			}
			for _, subject := range subjectIDs {
				if _, ok := seenID[subject]; !ok {
					seenID[subject] = struct{}{}
					allIDs = append(allIDs, subject)
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		tenants := []string{""}
		if resource.Tenant != "" {
			tenants = append(tenants, resource.Tenant)
		}
		stored, err := q.candidateRescorings(ctx, allTypes, allIDs, tenants)
		if err != nil {
			return err
		}
		candidates := make([]triage.Rescoring, 0, len(stored))
		for i := range stored {
			candidates = append(candidates, stored[i].Rescoring)
		}
		if len(candidates) == 0 {
			return nil
		}
		type applied struct {
			findingID int64
			ids       []string
		}
		var (
			perFinding []applied
			wanted     []string
		)
		for _, f := range findings {
			applicable, err := triage.ApplicableRescorings(resource.Resource, f.finding, candidates)
			if err != nil {
				return fmt.Errorf("finding %d: %w", f.id, err)
			}
			if len(applicable) == 0 {
				continue
			}
			entry := applied{findingID: f.id}
			for _, r := range applicable {
				entry.ids = append(entry.ids, r.ID)
				if !slices.Contains(wanted, r.ID) {
					wanted = append(wanted, r.ID)
				}
			}
			perFinding = append(perFinding, entry)
		}
		// The candidates carry what triage decides on; those that apply are read in full.
		rows, err = q.db.Query(ctx, `SELECT `+rescoringColumns+` FROM rescorings rs WHERE rs.id = ANY($1::text[]::uuid[])`, wanted)
		full, err := collect(rows, err, scanRescoring)
		if err != nil {
			return err
		}
		byID := make(map[string]*Rescoring, len(full))
		for i := range full {
			byID[full[i].ID] = &full[i]
		}
		for _, entry := range perFinding {
			item := FindingRescorings{FindingID: entry.findingID, Rescorings: make([]Rescoring, 0, len(entry.ids))}
			for _, id := range entry.ids {
				if r := byID[id]; r != nil {
					item.Rescorings = append(item.Rescorings, *r)
				}
			}
			out = append(out, item)
		}
		return nil
	})
	if errors.Is(err, ErrNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("reading the rescorings that apply to resource %d: %w", resourceID, err)
	}
	return out, nil
}
