package exchange

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage/vex"
)

// openVEXIDPrefix starts the IRI of a document that is given none: the namespace OpenVEX
// keeps for documents nobody else names, followed by a hash of what the document says.
const openVEXIDPrefix = "https://openvex.dev/docs/public/vex-"

// OpenVEX returns an OpenVEX 0.2.0 document with one statement per vulnerability finding
// of the results that were scanned.
//
//   - The product is the artifact of the resource (vex.ProductFor: its package URL and
//     its digest as hash), the package of the finding its subcomponent
//     (vex.PackageComponent). The usage, component and resource, is not part of what
//     identifies a product: the statements about two usages of one artifact are about
//     one product, and say different things where the usages were assessed differently.
//   - A finding that was found on several platforms keeps the package URL of one of
//     them. Its subcomponent is named without the qualifier "arch", so that a tool that
//     looks at another platform of the artifact finds the statement to be about the
//     package it sees there.
//   - The status is the state of the finding (see the package documentation). A
//     statement that says not_affected carries the justification of the rescoring and
//     its comment as impact statement; without either, the impact statement says which
//     severity the finding was rescored to, because OpenVEX demands one of the two.
//     A statement that says affected carries the recommendation of the finding as
//     action statement, else that remediation is required, with the due date.
//   - The timestamp of a statement is when the rescoring was made; without one the
//     statement has the timestamp of the document.
//   - OpenVEX has no member for the severities, the due date, the scope of the
//     rescoring, the platforms, the scanner and the triage policy, and allows no
//     members of its own. They are listed in the status notes as "odg: name=value …"
//     with the names of the properties (PropertyPrefix left off), after the comment of
//     the rescoring where no other member took it.
//   - Statements that differ in nothing but the package share one statement; the
//     statements are ordered by vulnerability, product and package.
//
// Findings of other types are not vulnerabilities: omitted counts them. Resources that
// were skipped or failed have no statements, and nothing in the document says so.
//
// A document without statements is returned as it is. The JSON schema of OpenVEX asks
// for at least one: such a document says nothing, and does not validate.
func OpenVEX(results []Result, o Options) (document *vex.Document, omitted int, err error) {
	if o.Timestamp.IsZero() {
		return nil, 0, errors.New("an OpenVEX document needs a timestamp")
	}
	document = &vex.Document{
		Context:    vex.Context,
		ID:         o.ID,
		Author:     cmp.Or(o.Author, DefaultAuthor),
		Timestamp:  o.Timestamp.UTC(),
		Version:    1,
		Tooling:    Tooling,
		Statements: []vex.Statement{},
	}
	index := map[string]int{}
	for ri := range results {
		result := &results[ri]
		if !result.Succeeded() {
			continue
		}
		product := vex.ProductFor(result.Resource)
		for fi := range result.Findings {
			finding := &result.Findings[fi]
			if finding.Observation.Type != scan.FindingTypeVulnerability {
				omitted++
				continue
			}
			data := finding.Observation.Data
			name, id := stringMember(data, "package_name"), stringMember(data, "cve")
			if name == "" || id == "" {
				return nil, 0, fmt.Errorf("%s: vulnerability %q: its data names no package or no id", usageName(result.Resource), finding.Observation.Key)
			}
			statement := openVEXStatement(result, finding, o)
			content, err := json.Marshal(statement, runtime.JSONOptions)
			if err != nil {
				return nil, 0, fmt.Errorf("failed to encode the statement about %s: %w", id, err)
			}
			purl := stringMember(data, "purl")
			if len(finding.Observation.Platforms) > 1 {
				purl = withoutArchitecture(purl)
			}
			pkg := vex.PackageComponent(name, stringMember(data, "package_version"), purl)
			at, ok := index[string(content)]
			if !ok {
				at = len(document.Statements)
				index[string(content)] = at
				document.Statements = append(document.Statements, statement)
			}
			addPackage(&document.Statements[at], product, pkg)
		}
	}
	for i := range document.Statements {
		products := document.Statements[i].Products
		for j := range products {
			slices.SortFunc(products[j].Subcomponents, func(a, b vex.Component) int { return cmp.Compare(a.ID, b.ID) })
		}
		slices.SortFunc(products, func(a, b vex.Product) int { return cmp.Compare(a.ID, b.ID) })
	}
	slices.SortStableFunc(document.Statements, func(a, b vex.Statement) int {
		return cmp.Or(
			cmp.Compare(a.Vulnerability.Name, b.Vulnerability.Name),
			cmp.Compare(a.Products[0].ID, b.Products[0].ID),
			cmp.Compare(a.Products[0].Subcomponents[0].ID, b.Products[0].Subcomponents[0].ID),
			cmp.Compare(a.Status, b.Status),
		)
	})
	if document.ID == "" {
		content, err := json.Marshal(document, runtime.JSONOptions)
		if err != nil {
			return nil, 0, fmt.Errorf("failed to encode the OpenVEX document: %w", err)
		}
		sum := sha256.Sum256(content)
		document.ID = openVEXIDPrefix + hex.EncodeToString(sum[:])
	}
	if err := document.Validate(); err != nil {
		return nil, 0, err
	}
	return document, omitted, nil
}

// withoutArchitecture returns a package URL without its qualifier "arch".
func withoutArchitecture(purl string) string {
	base, rest, ok := strings.Cut(purl, "?")
	if !ok {
		return purl
	}
	query, subpath, hasSubpath := strings.Cut(rest, "#")
	kept := make([]string, 0, 4)
	for qualifier := range strings.SplitSeq(query, "&") {
		if name, _, _ := strings.Cut(qualifier, "="); qualifier != "" && !strings.EqualFold(name, "arch") {
			kept = append(kept, qualifier)
		}
	}
	if len(kept) > 0 {
		base += "?" + strings.Join(kept, "&")
	}
	if hasSubpath {
		base += "#" + subpath
	}
	return base
}

// addPackage adds a package of a product to what a statement is about.
func addPackage(statement *vex.Statement, product vex.Product, pkg vex.Component) {
	for i := range statement.Products {
		existing := &statement.Products[i]
		if existing.ID != product.ID {
			continue
		}
		if !slices.ContainsFunc(existing.Subcomponents, func(c vex.Component) bool { return c.ID == pkg.ID }) {
			existing.Subcomponents = append(existing.Subcomponents, pkg)
		}
		return
	}
	product.Subcomponents = []vex.Component{pkg}
	statement.Products = append(statement.Products, product)
}

// openVEXStatement returns the statement about a finding, without its products.
func openVEXStatement(r *Result, f *Finding, o Options) vex.Statement {
	data := f.Observation.Data
	decided := stateOf(f)
	statement := vex.Statement{
		Vulnerability: vex.Vulnerability{Name: stringMember(data, "cve"), Aliases: stringsMember(data, "aliases")},
		Status:        decided.status,
	}
	if !decided.at.IsZero() {
		statement.Timestamp = decided.at.UTC()
	}
	var notes []string
	switch decided.status {
	case vex.StatusNotAffected:
		statement.Justification = decided.justification
		statement.ImpactStatement = decided.detail
		if statement.Justification == "" && statement.ImpactStatement == "" {
			statement.ImpactStatement = "rescored to " + f.Assessment.EffectiveSeverity
		}
	case vex.StatusAffected:
		statement.ActionStatement = stringMember(data, "recommendation")
		if statement.ActionStatement == "" {
			statement.ActionStatement = "Remediation is required."
			if !f.Assessment.DueDate.IsZero() {
				statement.ActionStatement = "Remediation is required by " + f.Assessment.DueDate.Format(time.DateOnly) + "."
			}
		}
		if decided.detail != "" {
			notes = append(notes, decided.detail)
		}
	case vex.StatusFixed, vex.StatusUnderInvestigation:
		if decided.detail != "" {
			notes = append(notes, decided.detail)
		}
	}

	var values []string
	for _, p := range findingProperties(r, f) {
		if p.name == PropertyFindingType {
			continue
		}
		values = append(values, strings.TrimPrefix(p.name, PropertyPrefix)+"="+p.text())
	}
	if o.TriagePolicy != "" {
		values = append(values, strings.TrimPrefix(PropertyTriagePolicy, PropertyPrefix)+"="+o.TriagePolicy)
	}
	notes = append(notes, "odg: "+strings.Join(values, " "))
	statement.StatusNotes = strings.Join(notes, " | ")
	return statement
}
