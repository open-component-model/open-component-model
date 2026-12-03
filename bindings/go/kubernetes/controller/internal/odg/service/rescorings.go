package service

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// The matching rules of rescorings and proposals that no rule set stands behind.
const (
	// RuleCustomRescoring is the matching rule of a decision of a person.
	RuleCustomRescoring = "custom-rescoring"
	// RuleOriginalSeverity is the matching rule of a proposal that keeps the severity
	// of the scanner.
	RuleOriginalSeverity = "original-severity"
)

// Rescorings are the triage decisions of persons.
type Rescorings struct{ *core }

// NewRescoring is a rescoring to create.
type NewRescoring struct {
	// Tenant is the tenant the rescoring belongs to; empty applies to every tenant.
	Tenant      string
	FindingType scan.FindingType
	// Subject is the reduced finding that says which findings the rescoring is about
	// (triage.RescoringSubject).
	Subject map[string]any
	Scope   triage.Scope
	// Resource is the usage the decision was made for; what the scope binds is taken
	// from it. An empty kind is a resource.
	Resource scan.Resource
	// Severity is the id of the categorisation the findings get.
	Severity string
	Comment  string
	// Justification says why the findings do not affect the resources the rescoring
	// applies to; empty for none. It goes with a severity of value 0 only.
	Justification triage.Justification
	// AllowedProcessingTime replaces the allowed processing time of the categorisation.
	AllowedProcessingTime *time.Duration
	// DueDate is the deadline whatever the discovery date.
	DueDate *time.Time
	// MatchingRules names the rules the rescoring follows; empty is RuleCustomRescoring.
	MatchingRules []string
}

// RescoringFilter selects rescorings. An empty field does not restrict.
type RescoringFilter struct {
	FindingTypes []scan.FindingType
	// ComponentName selects the rescorings bound to that component.
	ComponentName string
	// IncludeRevoked also lists revoked rescorings.
	IncludeRevoked bool
}

// List returns one page of the rescorings the principal may read, newest first: those of
// the tenants it sees, and those of the empty tenant, which apply to every tenant and
// are therefore read by everybody who holds a reading role.
func (s Rescorings) List(ctx context.Context, p auth.Principal, f RescoringFilter, page store.Page) ([]store.Rescoring, string, error) {
	_, visible, err := s.reading(ctx, p, readers)
	if err != nil {
		return nil, "", err
	}
	rescorings, next, err := s.store.ListRescorings(ctx, store.RescoringFilter{
		Visible:        visible,
		ServiceWide:    true,
		FindingTypes:   f.FindingTypes,
		ComponentName:  f.ComponentName,
		IncludeRevoked: f.IncludeRevoked,
	}, page)
	return rescorings, next, badToken(err)
}

// CreatedRescoring is what became of one rescoring Rescorings.Create was asked for.
type CreatedRescoring struct {
	// Rescoring is the rescoring that is in force for what was asked for.
	store.Rescoring

	// Existing says that nothing was created for it: a rescoring that says the same was
	// in force already (store.Queries.CreateRescoringOnce), and Rescoring is that one,
	// with its own id, author and time.
	Existing bool
}

// Create creates rescorings in one transaction, all or none, and applies them. Each is
// checked against the triage policy in force: the policy configures the finding type;
// the severity is a categorisation of that type a person may choose; a categorisation
// whose processing time is given with the decision needs a due date; there is a comment;
// the resource names what the scope binds.
//
// A rescoring that says the same as one that is in force is not created again: a client
// that sends a decision twice, because it was not sure the first request arrived or
// because somebody pressed the button again, leaves one rescoring. Whether one is in
// force is looked up in the transaction that creates, so of two such requests at the
// same time one creates and the other one is told what the first created. The result
// has one entry per entry asked for, in their order.
func (s Rescorings) Create(ctx context.Context, p auth.Principal, entries []NewRescoring) ([]CreatedRescoring, error) {
	scope, err := scopeOf(p, writers)
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, invalidf("rescorings: at least one rescoring is required")
	}
	// The policy is read from the database, not from the cache of the process: the
	// checks must be made against the policy the rescorings are stored under.
	policy, err := s.store.ActiveTriagePolicy(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading the triage policy in force: %w", err)
	}
	author, err := authorOf(p)
	if err != nil {
		return nil, err
	}
	prepared := make([]store.NewRescoring, 0, len(entries))
	for i, entry := range entries {
		rescoring, err := prepareRescoring(policy, entry)
		if err != nil {
			var bad *Error
			if errors.As(err, &bad) && len(entries) > 1 {
				return nil, &Error{Kind: bad.Kind, Message: fmt.Sprintf("rescorings[%d]: %s", i, bad.Message)}
			}
			return nil, err
		}
		if !scope.Matches(entry.Tenant) {
			return nil, deniedf("no role of the principal permits rescorings of tenant %q", entry.Tenant)
		}
		rescoring.AuthorID, rescoring.Author, rescoring.Actor = p.UserID, author, p.Actor()
		prepared = append(prepared, rescoring)
	}

	var created []CreatedRescoring
	err = s.store.InTx(ctx, func(tx *store.Tx) error {
		created = make([]CreatedRescoring, 0, len(prepared))
		for i := range prepared {
			rescoring, fresh, err := tx.CreateRescoringOnce(ctx, prepared[i])
			if err != nil {
				return err
			}
			created = append(created, CreatedRescoring{Rescoring: *rescoring, Existing: !fresh})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return created, nil
}

// authorOf describes the principal as the author of a rescoring.
func authorOf(p auth.Principal) (jsontext.Value, error) {
	author := map[string]string{"id": p.Actor()}
	for member, value := range map[string]string{
		"issuer": p.Issuer, "subject": p.Subject, "email": p.Email, "display_name": p.DisplayName,
	} {
		if value != "" {
			author[member] = value
		}
	}
	return json.Marshal(author, ocmruntime.JSONOptions)
}

// prepareRescoring checks a rescoring against the triage policy and returns it as the
// store takes it.
func prepareRescoring(policy triage.Policy, in NewRescoring) (store.NewRescoring, error) {
	var none store.NewRescoring
	if in.FindingType == "" {
		return none, invalidf("finding_type is required")
	}
	config, ok := policy.Config(in.FindingType)
	if !ok {
		return none, invalidf("the triage policy in force (%s) does not configure finding type %q", policy.Hash, in.FindingType)
	}
	if in.Severity == "" {
		return none, invalidf("severity is required")
	}
	categorisation, ok := config.CategorisationByID(in.Severity)
	if !ok {
		return none, invalidf("severity %q is not a categorisation of %s in the triage policy in force", in.Severity, in.FindingType)
	}
	if !categorisation.AllowsRescoring(triage.RescoringManual) {
		return none, invalidf("severity %q of %s cannot be chosen by a person: its rescoring does not contain %q",
			in.Severity, in.FindingType, triage.RescoringManual)
	}
	if categorisation.AllowedProcessingTime.Input() && in.DueDate == nil {
		return none, invalidf("severity %q takes its deadline from the decision: due_date is required", in.Severity)
	}
	if strings.TrimSpace(in.Comment) == "" {
		return none, invalidf("comment is required")
	}
	if in.Justification != "" {
		if err := in.Justification.Validate(); err != nil {
			return none, invalidf("justification: %v", err)
		}
		// Why something does not affect a resource is said of what is decided not to
		// affect it, and of nothing that is still to be dealt with.
		if categorisation.Value != 0 {
			return none, invalidf("justification %q goes with a severity of value 0 only: severity %q of %s has the value %d",
				in.Justification, in.Severity, in.FindingType, categorisation.Value)
		}
	}
	if in.AllowedProcessingTime != nil && *in.AllowedProcessingTime < 0 {
		return none, invalidf("allowed_processing_time_seconds must not be negative")
	}
	if !in.Scope.Valid() {
		return none, invalidf("scope %q is not one of global, component, artefact and single", in.Scope)
	}
	resource := in.Resource
	if resource.Kind == "" {
		resource.Kind = scan.KindResource
	}
	if !scan.ValidKind(resource.Kind) {
		return none, invalidf("resource.kind %q is not one of resource, source and runtime", resource.Kind)
	}
	scope := triage.ScopeFor(resource, in.Scope)
	if err := scope.Validate(); err != nil {
		return none, invalidf("resource does not name what scope %q binds: %v", in.Scope, err)
	}
	subject, err := triage.RescoringSubject(in.FindingType, in.Subject)
	if err != nil {
		return none, invalidf("subject: %v", err)
	}
	if len(subject.Keys) == 0 || len(subject.IDs) == 0 {
		return none, invalidf("subject names no finding of type %s", in.FindingType)
	}
	rules := in.MatchingRules
	if len(rules) == 0 {
		rules = []string{RuleCustomRescoring}
	}
	rescoring := store.NewRescoring{
		Tenant:                in.Tenant,
		FindingType:           in.FindingType,
		Selector:              in.Subject,
		Scope:                 scope,
		Severity:              in.Severity,
		Comment:               in.Comment,
		Justification:         in.Justification,
		AllowedProcessingTime: in.AllowedProcessingTime,
		DueDate:               in.DueDate,
		MatchingRules:         rules,
	}
	if scope.ExtraIdentityKey != "" {
		// The scope is bound to an extra identity: the store keeps the identity the key
		// was made of, and wants none for a scope that binds none.
		rescoring.ExtraIdentity = resource.ExtraIdentity
	}
	return rescoring, nil
}

// Revoke revokes a rescoring and returns it; one that is revoked already is returned
// unchanged.
func (s Rescorings) Revoke(ctx context.Context, p auth.Principal, id string) (*store.Rescoring, error) {
	write, err := scopeOf(p, writers)
	if err != nil {
		return nil, err
	}
	existing, err := s.store.GetRescoring(ctx, id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	// A rescoring of the empty tenant is read by everybody who holds a reading role.
	if err != nil || (existing.Tenant != "" && !p.Scope(readers...).Matches(existing.Tenant)) {
		return nil, notFoundf("rescoring %q does not exist", id)
	}
	if !write.Matches(existing.Tenant) {
		return nil, deniedf("no role of the principal permits rescorings of tenant %q", existing.Tenant)
	}
	rescoring, _, err := s.store.RevokeRescoring(ctx, id, p.UserID, p.Actor())
	if errors.Is(err, store.ErrNotFound) {
		return nil, notFoundf("rescoring %q does not exist", id)
	}
	return rescoring, err
}

// Proposal is a proposed rescoring: the open findings of one resource that one rescoring
// would be about, with the severity in force and the severity that is proposed.
type Proposal struct {
	Resource    store.Resource
	FindingType scan.FindingType
	// Finding is the data of one of the findings of the group: the one that is due
	// first. A rescoring for the group takes its subject from it.
	Finding jsontext.Value
	// PackageVersions are the distinct package versions of the findings, sorted.
	PackageVersions []string
	// CurrentSeverity is the effective severity in force.
	CurrentSeverity string
	// ProposedSeverity is the severity a rescoring is proposed with.
	ProposedSeverity string
	// MatchingRules say why: the rules of the rescoring in force, the rules of the
	// rescoring rule set that matched, or RuleOriginalSeverity.
	MatchingRules []string
	// ApplicableRescorings are the rescorings that apply, the one that decides first.
	ApplicableRescorings []store.Rescoring
	DiscoveredAt         time.Time
	// DueDate is nil when there is no deadline.
	DueDate *time.Time
}

// ProposeInput names the resources proposals are asked for. At least one of Resources,
// Selectors and ResourceIDs is required.
type ProposeInput struct {
	// Resources are selectors without tenant (see Selector).
	Resources []scan.Resource
	// Selectors are further selectors, which may name a tenant. Resources and Selectors
	// together are at most MaxSelectors.
	Selectors []Selector
	// ResourceIDs names resources by their ids, at most MaxResourceIDs.
	ResourceIDs []int64
	// Types restricts the finding types; none stands for every type the triage policy
	// configures.
	Types []scan.FindingType
}

// Propose returns proposals for the open findings of the resources that selectors
// without tenant name (see ProposeFor).
func (s Rescorings) Propose(ctx context.Context, p auth.Principal, resources []scan.Resource, types []scan.FindingType) ([]Proposal, error) {
	return s.ProposeFor(ctx, p, ProposeInput{Resources: resources, Types: types})
}

// ProposeFor returns proposals for the open findings of resources: first those the
// selectors name, in their order, then those the ids name, in the order of the ids; per
// resource by finding type and subject. A selector must name one resource: one that
// matches several is refused (when it is the same resource in several tenants, the
// error names the tenants); a selector or an id that names nothing the principal sees
// has no proposals.
//
// The findings of a resource are grouped by what a rescoring would be about. The
// proposed severity of a group is that of the rescoring in force; without one, for a
// vulnerability with a CVSS vector in a resource with a risk profile, what the rescoring
// rule set of the triage policy gives; else the severity the scanner reports. The
// rescorings that apply are those of the tenant of the resource and of the empty
// tenant, never those of another tenant.
func (s Rescorings) ProposeFor(ctx context.Context, p auth.Principal, in ProposeInput) ([]Proposal, error) {
	_, visible, err := s.reading(ctx, p, readers)
	if err != nil {
		return nil, err
	}
	named := selectors(in.Resources, in.Selectors)
	if len(named) == 0 && len(in.ResourceIDs) == 0 {
		return nil, invalidf("at least one of resources and resource_ids is required")
	}
	if err := checkSelectors(named); err != nil {
		return nil, err
	}
	if err := checkIDs(in.ResourceIDs); err != nil {
		return nil, err
	}
	policy, err := s.policy(ctx)
	if err != nil {
		return nil, err
	}
	types := in.Types
	if len(types) == 0 {
		for i := range policy.Findings {
			types = append(types, policy.Findings[i].Type)
		}
	}

	var resources []store.Resource
	for _, selector := range named {
		matched, more, err := s.match(ctx, visible, selector, ambiguityShown)
		if err != nil {
			return nil, err
		}
		if len(matched) > 1 {
			return nil, ambiguous(selector, matched, more)
		}
		if len(matched) == 1 {
			resources = append(resources, matched[0].Resource)
		}
	}
	found, err := s.byIDs(ctx, visible, in.ResourceIDs)
	if err != nil {
		return nil, err
	}
	for _, id := range in.ResourceIDs {
		at, ok := slices.BinarySearchFunc(found, id, func(r store.TrackedResource, id int64) int { return cmp.Compare(r.ID, id) })
		if ok {
			resources = append(resources, found[at].Resource)
		}
	}

	proposals := []Proposal{}
	if len(types) == 0 {
		return proposals, nil
	}
	for i := range resources {
		proposed, err := s.propose(ctx, policy, visible, resources[i], types)
		if err != nil {
			return nil, err
		}
		proposals = append(proposals, proposed...)
	}
	return proposals, nil
}

// group is the open findings of a resource one rescoring would be about.
type group struct {
	findingType scan.FindingType
	subject     string
	// first is the finding of the group that is due first, with its data decoded.
	first    store.Assessment
	data     map[string]any
	versions []string
}

// propose returns the proposals for one resource.
func (c *core) propose(ctx context.Context, policy triage.Policy, visible store.Tenants, resource store.Resource, types []scan.FindingType) ([]Proposal, error) {
	filter := store.AssessmentFilter{Visible: visible, ResourceIDs: []int64{resource.ID}, Types: types}
	groups := map[string]*group{}
	var order []*group
	page := store.Page{Size: store.MaxPageSize}
	for {
		assessments, next, err := c.store.ListAssessments(ctx, filter, page)
		if err != nil {
			return nil, err
		}
		for i := range assessments {
			var data map[string]any
			if err := json.Unmarshal(assessments[i].Finding.Data, &data); err != nil {
				return nil, fmt.Errorf("data of finding %d: %w", assessments[i].Finding.ID, err)
			}
			findingType := assessments[i].Finding.Type
			subject, err := triage.LineageSubject(findingType, data)
			if err != nil {
				return nil, fmt.Errorf("subject of finding %d: %w", assessments[i].Finding.ID, err)
			}
			key := string(findingType) + "\x00" + subject
			g, ok := groups[key]
			if !ok {
				g = &group{findingType: findingType, subject: subject, first: assessments[i], data: data}
				groups[key] = g
				order = append(order, g)
			}
			if version, _ := data["package_version"].(string); version != "" && !slices.Contains(g.versions, version) {
				g.versions = append(g.versions, version)
			}
		}
		if next == "" {
			break
		}
		page.Token = next
	}
	if len(order) == 0 {
		return nil, nil
	}
	slices.SortFunc(order, func(a, b *group) int {
		return cmp.Or(cmp.Compare(a.findingType, b.findingType), cmp.Compare(a.subject, b.subject))
	})

	applicable, err := c.store.ApplicableRescorings(ctx, resource.ID, types)
	if err != nil {
		return nil, err
	}
	byFinding := make(map[int64][]store.Rescoring, len(applicable))
	for _, entry := range applicable {
		byFinding[entry.FindingID] = entry.Rescorings
	}
	profile, profiled := riskProfile(ctx, resource)

	proposals := make([]Proposal, 0, len(order))
	for _, g := range order {
		slices.Sort(g.versions)
		proposal := Proposal{
			Resource:             resource,
			FindingType:          g.findingType,
			Finding:              g.first.Finding.Data,
			PackageVersions:      append([]string{}, g.versions...),
			CurrentSeverity:      g.first.EffectiveSeverity,
			ProposedSeverity:     g.first.Severity,
			MatchingRules:        []string{RuleOriginalSeverity},
			ApplicableRescorings: append([]store.Rescoring{}, byFinding[g.first.Finding.ID]...),
			DiscoveredAt:         g.first.DiscoveredAt,
			DueDate:              g.first.DueDate,
		}
		switch {
		case len(proposal.ApplicableRescorings) > 0:
			inForce := proposal.ApplicableRescorings[0]
			proposal.ProposedSeverity = inForce.Severity
			proposal.MatchingRules = append([]string{}, inForce.MatchingRules...)
		case profiled:
			if severity, rules, ok := ruleSetProposal(ctx, policy, profile, g); ok {
				proposal.ProposedSeverity, proposal.MatchingRules = severity, rules
			}
		}
		proposals = append(proposals, proposal)
	}
	return proposals, nil
}

// riskProfile reads the risk profile of a resource from the labels stored with it.
// A profile that cannot be read is no profile: proposals then keep the severity of the
// scanner, and the log says why.
func riskProfile(ctx context.Context, resource store.Resource) (triage.RiskProfile, bool) {
	if len(resource.Labels) == 0 {
		return triage.RiskProfile{}, false
	}
	var labels []descriptor.Label
	if err := json.Unmarshal(resource.Labels, &labels); err != nil {
		slog.WarnContext(ctx, "the labels of a resource cannot be read; no rescoring is proposed from its risk profile",
			"resource_id", resource.ID, "error", err)
		return triage.RiskProfile{}, false
	}
	profile, ok, err := triage.RiskProfileFromLabels(labels, nil)
	if err != nil {
		slog.WarnContext(ctx, "the risk profile of a resource cannot be read; no rescoring is proposed from it",
			"resource_id", resource.ID, "error", err)
		return triage.RiskProfile{}, false
	}
	return profile, ok
}

// ruleSetProposal asks the rescoring rule set of the triage policy what a vulnerability
// with a CVSS vector is in a resource with the risk profile. ok is false when the rule
// set has nothing to say: there is none for the type, the finding has no vector, or no
// rule matched.
func ruleSetProposal(ctx context.Context, policy triage.Policy, profile triage.RiskProfile, g *group) (severity string, rules []string, ok bool) {
	config, found := policy.Config(g.findingType)
	if !found || config.RescoringRuleSet == nil {
		return "", nil, false
	}
	vector, found := triage.CVSSv3FromData(g.data)
	if !found {
		return "", nil, false
	}
	severity, rules, err := config.RescoringRuleSet.Rescore(profile, vector, g.first.Severity)
	if err != nil {
		slog.WarnContext(ctx, "the rescoring rule set cannot be applied to a finding; the severity of the scanner is proposed",
			"finding_id", g.first.Finding.ID, "severity", g.first.Severity, "error", err)
		return "", nil, false
	}
	if len(rules) == 0 {
		return "", nil, false
	}
	return severity, rules, true
}
