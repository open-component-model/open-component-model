package service

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
	"ocm.software/open-component-model/bindings/go/triage/vex"
)

// The most an import of a VEX document takes.
const (
	// MaxVEXStatements is how many statements a document may have.
	MaxVEXStatements = 10000
	// MaxVEXFindings is how many open vulnerability findings the resources an import is
	// for may have together. Of every finding the few members a statement is matched by
	// are held while the document is applied. A policy with more is imported for
	// resource by resource.
	MaxVEXFindings = 200000
)

// VEXImportInput is a VEX document to apply to the findings of a scan policy.
type VEXImportInput struct {
	// PolicyID is the scan policy whose resources the document is applied to. The
	// rescorings belong to its tenant.
	PolicyID string
	// ResourceID narrows the import to one resource the policy selects; nil is all.
	ResourceID *int64
	// Scope is how far each rescoring reaches from the resource its finding was matched
	// in; empty is triage.ScopeSingle.
	Scope triage.Scope
	// Document is the document, as vex.Read returned it.
	Document *vex.Document
}

// VEXOutcome is what became of a statement of an imported document.
type VEXOutcome string

// The outcomes of a statement.
const (
	// VEXApplied: the statement decides at least one finding, and rescorings say so.
	VEXApplied VEXOutcome = "applied"
	// VEXUnmatched: the statement would decide a finding, and none is one it is about.
	VEXUnmatched VEXOutcome = "unmatched"
	// VEXSkipped: the statement creates nothing: its status decides nothing, or what
	// it is about could not be read.
	VEXSkipped VEXOutcome = "skipped"
)

// VEXRescoring is a rescoring a statement led to.
type VEXRescoring struct {
	ID string
	// Created says that the import created it; false for one that was in force.
	Created bool
	// ResourceIDs are the resources in which the statement was matched to a finding the
	// rescoring is about, sorted.
	ResourceIDs []int64
}

// VEXStatement is what became of one statement.
type VEXStatement struct {
	// Index is the position of the statement in the document.
	Index         int
	Vulnerability string
	Status        vex.Status
	Outcome       VEXOutcome
	// Reason says why the statement was skipped or matched nothing, and for an applied
	// one what part of it could not be read.
	Reason     string
	Rescorings []VEXRescoring
}

// VEXImport is the result of an import.
type VEXImport struct {
	PolicyID string
	// Tenant is the tenant of the policy and of every rescoring of the import.
	Tenant string
	Scope  triage.Scope
	// DocumentID is what the document calls itself.
	DocumentID string
	// Created and Existing count the rescorings the import created and those it found
	// in force.
	Created    int
	Existing   int
	Statements []VEXStatement
}

// importedFinding is an open vulnerability finding of a resource, as far as a statement
// is matched by it and a rescoring is made from it.
type importedFinding struct {
	resource int
	finding  triage.Finding
}

// plannedRescoring is a rescoring statements lead to, before it is known whether it is
// in force already.
type plannedRescoring struct {
	rescoring triage.Rescoring
	// resource is the resource the scope was made for, and selector the reduced finding
	// the subject was made from.
	resource scan.Resource
	selector map[string]any
	// order is where the first statement that led to it stands.
	order int

	id      string
	created bool
}

// sameDecision reports whether two rescorings say the same about the same findings in
// the same place: what makes a second import of a document create nothing.
func sameDecision(a, b *triage.Rescoring) bool {
	return a.Scope == b.Scope && a.Severity == b.Severity && a.Justification == b.Justification && a.Comment == b.Comment &&
		a.FindingType == b.FindingType && slices.Equal(a.Subject.Keys, b.Subject.Keys) && sameSet(a.Subject.IDs, b.Subject.IDs)
}

// sameSet reports whether two lists hold the same texts, in whatever order.
func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	x, y := slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b))
	return slices.Equal(x, y)
}

// vexMembers are the members of the data of a vulnerability finding that a statement is
// matched by and that the subject of a rescoring is made from.
var vexMembers = []string{"package_name", "package_version", "purl", "cve", "aliases"}

// ImportVEX applies a VEX document to the open vulnerability findings of the resources
// a scan policy selects, or of one of them, and returns what became of every statement.
//
// What a statement means for a finding is decided by triage/vex: a statement that says
// not_affected or fixed becomes a rescoring to the categorisation of value 0 of every
// finding it is about, matched by the vulnerability and the package of the finding (and,
// for a statement about an artifact, the digest of the resource), with the subject of
// that finding. The rescorings belong to the tenant of the policy; the scope is the
// caller's and is made for the resource the finding was matched in. They are checked
// like rescorings a person creates, carry the origin store.RescoringVEX and the
// principal as author, and are created in one transaction. A rescoring of that origin
// that is in force for the tenant and says the same (sameDecision) is not created again.
//
// The principal needs a writing role for the tenant of the policy, as for a rescoring
// made by hand; every scope is open to it, since no rescoring reaches beyond that tenant.
func (s Exchange) ImportVEX(ctx context.Context, p auth.Principal, in VEXImportInput) (*VEXImport, error) {
	write, err := scopeOf(p, writers)
	if err != nil {
		return nil, err
	}
	if !ValidPolicyID(in.PolicyID) {
		return nil, invalidf("%q is not the id of a scan policy", in.PolicyID)
	}
	scope := cmp.Or(in.Scope, triage.ScopeSingle)
	if !scope.Valid() {
		return nil, invalidf("scope %q is not one of global, component, artefact and single", in.Scope)
	}
	document := in.Document
	switch {
	case document == nil:
		return nil, invalidf("a VEX document is required")
	case len(document.Statements) > MaxVEXStatements:
		return nil, invalidf("the document has %d statements, at most %d are imported at a time", len(document.Statements), MaxVEXStatements)
	}
	policy, err := s.policyVisible(ctx, in.PolicyID, p.Scope(readers...))
	if err != nil {
		return nil, err
	}
	if policy == nil || policy.DeletedAt != nil {
		return nil, notFoundf("scan policy %q does not exist", in.PolicyID)
	}
	if !write.Matches(policy.Tenant) {
		return nil, deniedf("no role of the principal permits rescorings of tenant %q", policy.Tenant)
	}
	// From the database, as for rescorings made by hand: the checks are made against
	// the policy the rescorings are stored under.
	triagePolicy, err := s.store.ActiveTriagePolicy(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading the triage policy in force: %w", err)
	}
	resources, findings, err := s.importedFindings(ctx, policy, in.ResourceID)
	if err != nil {
		return nil, err
	}
	result := &VEXImport{
		PolicyID: policy.ID, Tenant: policy.Tenant, Scope: scope, DocumentID: document.ID,
		Statements: make([]VEXStatement, len(document.Statements)),
	}
	planned, led, err := matchVEX(document, triagePolicy, scope, resources, findings, result)
	if err != nil {
		return nil, err
	}

	if err := s.inForce(ctx, policy.Tenant, planned); err != nil {
		return nil, err
	}
	if err := s.createVEX(ctx, p, policy, triagePolicy, scope, planned, result); err != nil {
		return nil, err
	}

	for i := range result.Statements {
		outcome := &result.Statements[i]
		for plan, resourceIDs := range led[i] {
			slices.Sort(resourceIDs)
			outcome.Rescorings = append(outcome.Rescorings, VEXRescoring{ID: plan.id, Created: plan.created, ResourceIDs: resourceIDs})
		}
		slices.SortFunc(outcome.Rescorings, func(a, b VEXRescoring) int {
			return cmp.Or(cmp.Compare(a.ResourceIDs[0], b.ResourceIDs[0]), cmp.Compare(a.ID, b.ID))
		})
	}
	return result, nil
}

// planFor returns the planned rescoring that says what the given one says, adding it to
// the plans when there is none yet. usage is the resource its scope was made for, data
// the finding its subject was made from, order the statement it comes from.
func planFor(planned *[]*plannedRescoring, rescoring *triage.Rescoring, usage scan.Resource, data map[string]any, order int) *plannedRescoring {
	for _, plan := range *planned {
		if sameDecision(&plan.rescoring, rescoring) {
			return plan
		}
	}
	selector := map[string]any{}
	for _, member := range []string{"package_name", "purl", "cve", "aliases"} {
		if value, ok := data[member]; ok && value != nil {
			selector[member] = value
		}
	}
	plan := &plannedRescoring{rescoring: *rescoring, resource: usage, selector: selector, order: order}
	*planned = append(*planned, plan)
	return plan
}

// importedFindings reads the resources the policy selects, or the one named, and their
// open vulnerability findings, each with the members a statement is matched by.
func (c *core) importedFindings(ctx context.Context, policy *store.Policy, resourceID *int64) ([]store.PolicyResource, []importedFinding, error) {
	visible := store.OnlyTenants(policy.Tenant)
	var (
		resources []store.PolicyResource
		findings  []importedFinding
	)
	err := c.store.Snapshot(ctx, func(tx *store.Tx) error {
		filter := store.AssessmentFilter{Visible: visible, PolicyID: policy.ID, Types: []scan.FindingType{scan.FindingTypeVulnerability}}
		if resourceID != nil {
			report, err := tx.GetPolicyResource(ctx, policy.ID, *resourceID, visible)
			if errors.Is(err, store.ErrNotFound) {
				return notFoundf("scan policy %q does not select resource %d", policy.ID, *resourceID)
			}
			if err != nil {
				return err
			}
			resources = []store.PolicyResource{*report}
			filter.PolicyID, filter.ResourceIDs = "", []int64{*resourceID}
		} else {
			page := store.Page{Size: store.MaxPageSize}
			for {
				listed, next, err := tx.ListPolicyResources(ctx, store.PolicyResourceFilter{Visible: visible, PolicyID: policy.ID}, page)
				if err != nil {
					return err
				}
				resources = append(resources, listed...)
				if next == "" {
					break
				}
				page.Token = next
			}
		}
		at := make(map[int64]int, len(resources))
		for i := range resources {
			at[resources[i].ID] = i
		}
		page := store.Page{Size: store.MaxPageSize}
		for {
			assessments, next, err := tx.ListAssessments(ctx, filter, page)
			if err != nil {
				return err
			}
			if len(findings)+len(assessments) > MaxVEXFindings {
				return invalidf("scan policy %q has more than %d open vulnerability findings, which is as many as one import looks at: "+
					"import the document resource by resource (resource_id)", policy.ID, MaxVEXFindings)
			}
			for i := range assessments {
				resource, selected := at[assessments[i].ResourceID]
				if !selected {
					return fmt.Errorf("an assessment of resource %d, which scan policy %q does not select", assessments[i].ResourceID, policy.ID)
				}
				var data map[string]any
				if err := json.Unmarshal(assessments[i].Finding.Data, &data); err != nil {
					return fmt.Errorf("data of finding %d: %w", assessments[i].Finding.ID, err)
				}
				kept := make(map[string]any, len(vexMembers))
				for _, member := range vexMembers {
					if value, ok := data[member]; ok {
						kept[member] = value
					}
				}
				findings = append(findings, importedFinding{resource: resource, finding: triage.Finding{Type: scan.FindingTypeVulnerability, Data: kept}})
			}
			if next == "" {
				break
			}
			page.Token = next
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return resources, findings, nil
}

// subjectIDsPerRead is how many ids of findings the rescorings in force are asked for
// with one statement.
const subjectIDsPerRead = 500

// inForce says of every planned rescoring whether one of the origin store.RescoringVEX
// that says the same is in force for the tenant, and which. It is a look without a lock,
// which spares an import that brings nothing new its transaction; what it does not
// find is looked for again where it is created (createVEX).
func (c *core) inForce(ctx context.Context, tenant string, planned []*plannedRescoring) error {
	var ids []string
	for _, plan := range planned {
		for _, id := range plan.rescoring.Subject.IDs {
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	for chunk := range slices.Chunk(ids, subjectIDsPerRead) {
		page := store.Page{Size: store.MaxPageSize}
		for {
			rescorings, next, err := c.store.ListRescorings(ctx, store.RescoringFilter{
				Visible: store.OnlyTenants(tenant), Tenant: &tenant,
				FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability}, SubjectIDs: chunk,
			}, page)
			if err != nil {
				return err
			}
			for i := range rescorings {
				if rescorings[i].Origin != store.RescoringVEX {
					continue
				}
				for _, plan := range planned {
					if plan.id == "" && sameDecision(&plan.rescoring, &rescorings[i].Rescoring) {
						plan.id = rescorings[i].ID
					}
				}
			}
			if next == "" {
				break
			}
			page.Token = next
		}
	}
	return nil
}

// matchVEX tries every statement of the document on the findings and returns the
// rescorings the statements lead to, and per statement which of them it led to with the
// resources it was matched in. It fills in what became of every statement but the
// rescorings, which are not created yet.
func matchVEX(
	document *vex.Document, triagePolicy triage.Policy, scope triage.Scope,
	resources []store.PolicyResource, findings []importedFinding, result *VEXImport,
) ([]*plannedRescoring, []map[*plannedRescoring][]int64, error) {
	// byID holds, for every id a finding goes by (its own and its aliases), the findings
	// that go by it: a statement is tried on those that share an id with it, and what
	// it is about is then decided by the library.
	byID := map[string][]int{}
	for i := range findings {
		data := findings[i].finding.Data
		ids := []string{}
		if id, _ := data["cve"].(string); id != "" {
			ids = append(ids, id)
		}
		if aliases, _ := data["aliases"].([]any); len(aliases) > 0 {
			for _, alias := range aliases {
				if id, _ := alias.(string); id != "" && !slices.Contains(ids, id) {
					ids = append(ids, id)
				}
			}
		}
		for _, id := range ids {
			byID[id] = append(byID[id], i)
		}
	}

	var planned []*plannedRescoring
	// led holds, per statement, the planned rescorings it led to and the resources it
	// was matched in for each.
	led := make([]map[*plannedRescoring][]int64, len(document.Statements))
	for i := range document.Statements {
		statement := &document.Statements[i]
		outcome := &result.Statements[i]
		*outcome = VEXStatement{Index: i, Vulnerability: statement.Vulnerability.Name, Status: statement.Status, Rescorings: []VEXRescoring{}}
		if statement.Status != vex.StatusNotAffected && statement.Status != vex.StatusFixed {
			outcome.Outcome = VEXSkipped
			outcome.Reason = fmt.Sprintf("the statement says %s: it decides nothing a finding does not say already", statement.Status)
			continue
		}
		var candidates []int
		for _, id := range append([]string{statement.Vulnerability.Name}, statement.Vulnerability.Aliases...) {
			for _, at := range byID[id] {
				if !slices.Contains(candidates, at) {
					candidates = append(candidates, at)
				}
			}
		}
		slices.Sort(candidates)
		// The statement alone, so that what the library answers is about this statement.
		single := *document
		single.Statements = document.Statements[i : i+1]
		var reasons []string
		for _, at := range candidates {
			matched := &findings[at]
			resource := resources[matched.resource]
			usage := resource.Resource.Resource
			rescorings, skipped, err := single.RescoringsFor([]triage.Finding{matched.finding}, vex.Conversion{
				Policy: triagePolicy, Scope: triage.ScopeFor(usage, scope), Resource: &usage,
			})
			if err != nil {
				return nil, nil, invalidf("statements[%d]: %v", i, err)
			}
			for _, skip := range skipped {
				if !slices.Contains(reasons, skip.Reason) {
					reasons = append(reasons, skip.Reason)
				}
			}
			for r := range rescorings {
				plan := planFor(&planned, &rescorings[r], usage, matched.finding.Data, i)
				if led[i] == nil {
					led[i] = map[*plannedRescoring][]int64{}
				}
				if !slices.Contains(led[i][plan], resource.ID) {
					led[i][plan] = append(led[i][plan], resource.ID)
				}
			}
		}
		if len(candidates) == 0 {
			// Nothing was asked of the library: what of the statement cannot be read is
			// still to be said.
			_, skipped, err := single.RescoringsFor(nil, vex.Conversion{Policy: triagePolicy, Scope: triage.RescoringScope{Scope: triage.ScopeGlobal}})
			if err != nil {
				return nil, nil, invalidf("statements[%d]: %v", i, err)
			}
			for _, skip := range skipped {
				reasons = append(reasons, skip.Reason)
			}
		}
		outcome.Reason = strings.Join(reasons, "; ")
		switch {
		case len(led[i]) > 0:
			outcome.Outcome = VEXApplied
		case outcome.Reason != "":
			outcome.Outcome = VEXSkipped
		default:
			outcome.Outcome = VEXUnmatched
			outcome.Reason = "no open vulnerability finding of the resources is one the statement is about"
		}
	}
	return planned, led, nil
}

// createVEX creates the planned rescorings that are not in force already, checked like
// rescorings a person creates, in one transaction, and counts both kinds.
//
// What inForce did not find is created through store.Queries.CreateRescoringOnce, which
// looks again in the creating transaction: of two imports of one document at the same
// time, one creates each rescoring and the other one finds it in force.
func (c *core) createVEX(
	ctx context.Context, p auth.Principal, policy *store.Policy, triagePolicy triage.Policy, scope triage.Scope,
	planned []*plannedRescoring, result *VEXImport,
) error {
	s := c
	author, err := authorOf(p)
	if err != nil {
		return err
	}
	var fresh []*plannedRescoring
	prepared := map[*plannedRescoring]store.NewRescoring{}
	now := time.Now()
	for _, plan := range planned {
		if plan.id != "" {
			result.Existing++
			continue
		}
		rescoring, err := prepareRescoring(triagePolicy, NewRescoring{
			Tenant: policy.Tenant, FindingType: plan.rescoring.FindingType, Subject: plan.selector, Scope: scope, Resource: plan.resource,
			Severity: plan.rescoring.Severity, Comment: plan.rescoring.Comment, Justification: plan.rescoring.Justification,
			MatchingRules: plan.rescoring.MatchingRules,
		})
		if err != nil {
			var bad *Error
			if errors.As(err, &bad) {
				return &Error{Kind: bad.Kind, Message: fmt.Sprintf("statements[%d]: %s", plan.order, bad.Message)}
			}
			return err
		}
		rescoring.Origin = store.RescoringVEX
		rescoring.AuthorID, rescoring.Author, rescoring.Actor = p.UserID, author, p.Actor()
		// A decision was made when its statement was made, and never in the future.
		if at := plan.rescoring.CreatedAt; !at.IsZero() && at.Before(now) {
			rescoring.CreatedAt = at
		}
		prepared[plan] = rescoring
		fresh = append(fresh, plan)
	}
	if len(fresh) > 0 {
		err := s.store.InTx(ctx, func(tx *store.Tx) error {
			for _, plan := range fresh {
				stored, created, err := tx.CreateRescoringOnce(ctx, prepared[plan])
				if err != nil {
					return err
				}
				plan.id, plan.created = stored.ID, created
			}
			return nil
		})
		if err != nil {
			return err
		}
		for _, plan := range fresh {
			if plan.created {
				result.Created++
			} else {
				result.Existing++
			}
		}
	}
	return nil
}
