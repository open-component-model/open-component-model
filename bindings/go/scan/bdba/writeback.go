package bdba

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"ocm.software/open-component-model/bindings/go/scan"
)

const spanWrite = "bdba.write_assessments"

var _ scan.AssessmentWriter = (*Scanner)(nil)

// held is one product of an artifact as a write finds it: the vulnerabilities BDBA
// lists for it as findings, and the triages Open Delivery Gear wrote for it.
type held struct {
	id       int
	platform string
	// versions holds, for every vulnerability the product has, the version BDBA gives
	// its component: empty for a component without one.
	versions map[vulnerabilityID]string
	// own are the triages that are for this product alone and whose description begins
	// with [scan.WrittenAssessmentPrefix], by vulnerability, in the order of their ids.
	own map[vulnerabilityID][]ProductTriage
}

// WriteAssessments sets the triage of vulnerabilities of the artifact with the digest
// of resource at BDBA. It implements [scan.AssessmentWriter].
//
// BDBA keeps one product per platform of an artifact, and a triage belongs to a
// product. A decision is about the vulnerability a scan reported as the finding with
// the same package_name, package_version and cve, and is written to every product of
// the artifact that has that vulnerability: all platforms hold the same state
// afterwards. Every triage the scanner writes is for one product and nothing else (the
// scope BDBA calls "scan"): never for a group, a file name or an account, where it
// would reach artifacts nobody decided about.
//
//   - The status of a decision is the reason literal of the triage, one of
//     [WritableReasons] ("OT", "MI", …): what a scan reports as the status of a
//     vulnerability somebody triaged. The comment is the description of the triage,
//     cut at its end to [MaxTriageDescription] characters. It has to begin with
//     [scan.WrittenAssessmentPrefix]: that is the one thing that tells a triage of
//     Open Delivery Gear from the triage of a person.
//   - A decision without status takes the triage back: the triages Open Delivery Gear
//     wrote for the vulnerability are removed from the products.
//
// The scanner changes and removes only triages it wrote itself, those whose
// description begins with [scan.WrittenAssessmentPrefix]. What a person recorded in
// BDBA is never changed and never removed, whatever is written: a decision is
// recorded beside it, as the triage that was changed last and therefore the one a scan
// reports; and when a decision is taken back while the triage of a person exists, that
// triage stays and is what the next scan reports. A triage of a wider scope is not
// touched either.
//
// BDBA is read before it is written, so writing is idempotent: a decision whose reason
// and description the products hold already as a triage of Open Delivery Gear, and a
// decision that is taken back where there is none, write nothing and are answered
// [scan.AssessmentUnchanged]. A decision about a vulnerability no product of the
// artifact has (any more), about an artifact BDBA holds no product of, or about
// something that is no vulnerability is answered [scan.AssessmentNotFound]. A status
// BDBA cannot be written, a comment without the prefix and a write BDBA refuses are
// answered [scan.AssessmentFailed], with the reason.
//
// A call reads the products of the artifact (one request), and of every product what
// it has and the triages that are for it (two requests, more for a product with more
// than a hundred triages of its own); a decision costs one request per product it
// changes. All of them share the rate limit of the client, and a request BDBA turns
// away is repeated as for a scan.
//
// The error matches
//   - [scan.ErrUnsupported] for a resource without a sha256 digest, and when the BDBA
//     server does not have the API triages are written with ([ErrNoTriageAPI]);
//   - [ErrNotReady] while the scanner is not connected, and when BDBA refuses the API
//     token;
//   - [scan.ErrBusy] when BDBA turns requests away for longer than the call can wait,
//     and while BDBA is analysing a product of the artifact: what it has is not known
//     until the analysis is done.
func (s *Scanner) WriteAssessments(ctx context.Context, resource scan.Resource, decisions []scan.AssessmentDecision) (results []scan.AssessmentResult, err error) {
	hex, ok := digestHex(resource.Digest)
	if !ok {
		return nil, fmt.Errorf("%w: digest %q of the resource: bdba keeps an artifact by its sha256 digest", scan.ErrUnsupported, resource.Digest)
	}
	if err := s.ready(); err != nil {
		return nil, err
	}
	results = make([]scan.AssessmentResult, len(decisions))
	if len(decisions) == 0 {
		return results, nil
	}

	ctx, span := otel.Tracer(scan.TracerName).Start(ctx, spanWrite, trace.WithAttributes(
		attribute.Int("bdba.group", s.group),
		attribute.String("bdba.digest", hex),
		attribute.Int("bdba.decisions", len(decisions)),
	))
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()
	failed := func(err error) ([]scan.AssessmentResult, error) {
		err = s.failed(fmt.Errorf("bdba: %s%s: %w", digestAlgorithm, hex, err))
		if errors.Is(err, ErrNoTriageAPI) {
			err = fmt.Errorf("%w: %w", scan.ErrUnsupported, err)
		}
		return nil, err
	}

	products, err := s.heldProducts(ctx, hex)
	if err != nil {
		return failed(err)
	}
	span.SetAttributes(attribute.Int("bdba.products", len(products)))
	for i := range decisions {
		if results[i], err = s.write(ctx, products, &decisions[i]); err != nil {
			return failed(err)
		}
	}
	return results, nil
}

// heldProducts reads the products BDBA holds for the artifact with the given digest,
// in the order of their platforms: what each of them has, and the triages that were
// written for it.
func (s *Scanner) heldProducts(ctx context.Context, hex string) ([]*held, error) {
	byPlatform, err := s.productsOf(ctx, hex)
	if err != nil {
		return nil, err
	}
	products := make([]*held, 0, len(byPlatform))
	for _, platform := range slices.Sorted(maps.Keys(byPlatform)) {
		product := &held{id: byPlatform[platform], platform: platform, versions: map[vulnerabilityID]string{}, own: map[vulnerabilityID][]ProductTriage{}}
		analysis, err := s.client.Analysis(ctx, product.id)
		switch {
		case IsNotFound(err):
			// Listed a moment ago and gone now: it has nothing.
			continue
		case err != nil:
			return nil, err
		case analysis.Status == StatusFailed:
			// A product BDBA could not analyse has no findings.
		case analysis.Status != StatusReady:
			return nil, fmt.Errorf("%w: bdba is analysing product %d%s (status %q): what it has is not known yet",
				scan.ErrBusy, product.id, onPlatform(displayed(platform)), analysis.Status)
		default:
			for i := range analysis.Components {
				component := &analysis.Components[i]
				for j := range component.Vulnerabilities {
					vulnerability := &component.Vulnerabilities[j]
					if vulnerability.Vuln.CVE == "" || !vulnerability.Exact {
						// No finding of a scan either.
						continue
					}
					product.versions[decided(component.Lib, component.Version, vulnerability.Vuln.CVE)] = component.Version
				}
			}
		}
		triages, err := s.client.ProductTriages(ctx, product.id)
		if err != nil {
			return nil, err
		}
		for _, triage := range triages {
			if !strings.HasPrefix(triage.Description, scan.WrittenAssessmentPrefix) {
				// The triage of a person: nothing a write looks at.
				continue
			}
			id := decided(triage.Component, triage.Version, triage.VulnID)
			product.own[id] = append(product.own[id], triage)
		}
		for _, own := range product.own {
			slices.SortFunc(own, func(a, b ProductTriage) int { return cmp.Compare(a.ID, b.ID) })
		}
		products = append(products, product)
	}
	return products, nil
}

// displayed returns the platform a product is kept under as a message names it: none
// for a product of an artifact without platforms.
func displayed(platform string) string {
	if platform == NoPlatform {
		return ""
	}
	return platform
}

// decided returns what a decision knows a vulnerability of a component by: the version
// of a component BDBA gives none for is [UnknownVersion], as in a finding.
func decided(component, version, id string) vulnerabilityID {
	return vulnerabilityID{component: component, version: cmp.Or(version, UnknownVersion), id: id}
}

// write sets what one decision asks for in every product that has the vulnerability,
// and says what became of it. The error is not nil for what ends the whole call.
func (s *Scanner) write(ctx context.Context, products []*held, decision *scan.AssessmentDecision) (scan.AssessmentResult, error) {
	notFound := func(message string) (scan.AssessmentResult, error) {
		return scan.AssessmentResult{Outcome: scan.AssessmentNotFound, Message: message}, nil
	}
	refused := func(message string) (scan.AssessmentResult, error) {
		return scan.AssessmentResult{Outcome: scan.AssessmentFailed, Message: message}, nil
	}
	if decision.Type != scan.FindingTypeVulnerability {
		return notFound(fmt.Sprintf("bdba keeps triages of vulnerabilities only, none of a %s", decision.Type))
	}
	id, err := decidedVulnerability(decision.Data)
	if err != nil {
		return notFound(err.Error())
	}
	if len(products) == 0 {
		return notFound("bdba holds no product of the artifact")
	}
	holders := make([]*held, 0, len(products))
	for _, product := range products {
		if _, has := product.versions[id]; has {
			holders = append(holders, product)
		}
	}
	if len(holders) == 0 {
		return notFound("no product of the artifact has such a vulnerability at bdba")
	}

	description := cutDescription(decision.Comment)
	if decision.Status != StatusUntriaged {
		if _, err := rationale(decision.Status); err != nil {
			return refused(err.Error())
		}
		if !strings.HasPrefix(description, scan.WrittenAssessmentPrefix) {
			return refused(fmt.Sprintf("the comment of a decision begins with %q: a triage without it could not be told from the triage of a person, and never be taken back",
				scan.WrittenAssessmentPrefix))
		}
	}

	outcome := scan.AssessmentUnchanged
	for _, product := range holders {
		var changed bool
		if decision.Status == StatusUntriaged {
			changed, err = s.takeBack(ctx, product, id)
		} else {
			changed, err = s.record(ctx, product, id, decision.Status, description)
		}
		var answered *APIError
		switch {
		case err == nil:
		case errors.Is(err, ErrUnauthorized), errors.Is(err, scan.ErrBusy), !errors.As(err, &answered):
			// The token, a BDBA that takes no requests, the connection or the end of
			// the call: none of them is about this decision.
			return scan.AssessmentResult{}, err
		default:
			return refused(fmt.Sprintf("product %d%s: %s", product.id, onPlatform(displayed(product.platform)), err))
		}
		if changed {
			outcome = scan.AssessmentWritten
		}
	}
	return scan.AssessmentResult{Outcome: outcome}, nil
}

// record makes a product hold one triage of Open Delivery Gear for a vulnerability,
// with the given reason and description, and reports whether it changed anything. The
// newest triage the scanner wrote for the vulnerability is changed when there is one,
// older ones are removed, and one is recorded when there is none.
func (s *Scanner) record(ctx context.Context, product *held, id vulnerabilityID, reason, description string) (changed bool, err error) {
	own := product.own[id]
	if len(own) == 0 {
		created, err := s.client.CreateTriage(ctx, ProductTriage{
			ProductID: product.id, Component: id.component, Version: product.versions[id], VulnID: id.id,
			Reason: reason, Description: description,
		})
		if err != nil {
			return false, err
		}
		// A second decision about the same vulnerability sees what the first one wrote.
		product.own[id] = []ProductTriage{created}
		return true, nil
	}
	for _, older := range own[:len(own)-1] {
		if err := s.remove(ctx, product, older); err != nil {
			return changed, err
		}
		changed = true
	}
	kept := own[len(own)-1]
	product.own[id] = []ProductTriage{kept}
	if kept.Reason == reason && kept.Description == description {
		return changed, nil
	}
	if kept.ID == 0 {
		return changed, noID(product, kept)
	}
	if err := s.client.UpdateTriage(ctx, kept.ID, reason, description); err != nil {
		return changed, err
	}
	kept.Reason, kept.Description = reason, description
	product.own[id] = []ProductTriage{kept}
	return true, nil
}

// takeBack removes the triages Open Delivery Gear wrote for a vulnerability from a
// product, and reports whether there was any.
func (s *Scanner) takeBack(ctx context.Context, product *held, id vulnerabilityID) (changed bool, err error) {
	for _, own := range product.own[id] {
		if err := s.remove(ctx, product, own); err != nil {
			return changed, err
		}
		changed = true
	}
	delete(product.own, id)
	return changed, nil
}

// remove removes one triage the scanner wrote from a product.
func (s *Scanner) remove(ctx context.Context, product *held, own ProductTriage) error {
	if own.ID == 0 {
		return noID(product, own)
	}
	return s.client.DeleteTriage(ctx, own.ID)
}

// noID is the error of a triage that cannot be changed or removed because BDBA listed
// it without an id. It is an answer of BDBA the scanner cannot work with, and is
// reported as a write BDBA refused.
func noID(product *held, own ProductTriage) error {
	return &APIError{
		Method: "GET", Path: "/api-v2/triages", Status: 200,
		Body: fmt.Sprintf("bdba lists the triage of %s for product %d without an id: it cannot be changed or removed", own.VulnID, product.id),
	}
}

// decidedVulnerability returns the vulnerability the data of a decision names: the one
// of the finding with its package_name, package_version and cve.
func decidedVulnerability(data jsontext.Value) (vulnerabilityID, error) {
	var named struct {
		PackageName    string `json:"package_name"`
		PackageVersion string `json:"package_version"`
		CVE            string `json:"cve"`
	}
	if err := decode(data, &named); err != nil {
		return vulnerabilityID{}, fmt.Errorf("the data of the finding cannot be read: %w", err)
	}
	if named.PackageName == "" || named.PackageVersion == "" || named.CVE == "" {
		return vulnerabilityID{}, errors.New("the data of the finding lacks package_name, package_version or cve: it names no vulnerability of a component")
	}
	return vulnerabilityID{component: named.PackageName, version: named.PackageVersion, id: named.CVE}, nil
}

// cutDescription returns a comment as it is written as the description of a triage:
// without white space around it and cut at its end to [MaxTriageDescription]
// characters.
func cutDescription(comment string) string {
	comment = strings.TrimSpace(comment)
	count := 0
	for i := range comment {
		if count == MaxTriageDescription {
			return strings.TrimSpace(comment[:i])
		}
		count++
	}
	return comment
}
