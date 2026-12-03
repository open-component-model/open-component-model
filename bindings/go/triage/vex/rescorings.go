package vex

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// MatchingRule is the matching rule of a rescoring that was made from a VEX statement
// (triage.Rescoring.MatchingRules): it tells such a rescoring from a decision that was
// made in place.
const MatchingRule = "vex"

// Conversion says how the statements of a document become rescorings.
type Conversion struct {
	// Policy is the triage policy the rescorings are for. A statement that says that
	// a product is not affected, or fixed, becomes a rescoring to the categorisation of
	// value 0 the policy has for vulnerabilities.
	Policy triage.Policy
	// Scope is the scope every rescoring gets, with the coordinates it binds
	// (triage.ScopeFor). It is the caller's decision how far a statement reaches: it
	// is never derived from what a statement names. The zero value leaves the
	// rescorings without scope, for the caller to set.
	Scope triage.RescoringScope
	// Resource, when set, is the resource the rescorings are for: a statement about
	// products that are artifacts is used only when one of them is the artifact of the
	// resource (Product.Matches). Without it such statements are used whatever
	// artifact they name.
	Resource *scan.Resource
}

// Skipped is a statement that would lead to a rescoring and cannot.
type Skipped struct {
	// Statement is the index of the statement in the document.
	Statement int
	// Vulnerability is the name of the vulnerability the statement is about.
	Vulnerability string
	// Reason says why it cannot become a rescoring.
	Reason string
}

// Rescorings turns the statements of the document into candidates for rescorings of
// vulnerability findings, taking every statement as it is written.
//
//   - A statement that says not_affected or fixed becomes rescorings to the
//     categorisation of value 0 of the policy; one that says not_affected keeps its
//     justification. A statement that says affected or under_investigation makes
//     nothing: it decides nothing a finding does not say already.
//   - There is one rescoring per package the statement names: the subcomponents of its
//     products, or a product that is a package itself. A package is matched by its
//     package URL without the version (triage.RescoringSubject); one named by a generic
//     package URL ("pkg:generic/<name>") by its name. The version of a package is not
//     kept: a rescoring is about a package in the usages of its scope, whatever version
//     it has there. Where that matters, RescoringsFor looks at the findings.
//   - A statement about a product as a whole, without packages, is skipped: no rescoring
//     can say "every package". RescoringsFor turns it into rescorings of the findings a
//     resource has.
//   - With Conversion.Resource, statements about other artifacts are left out.
//
// Every rescoring has the scope of the conversion, the comment "VEX <status>: <text>
// (<author>)" with the impact statement, else the status notes, else the action statement
// as text, MatchingRule as matching rule, and is created when the statement was made
// (its timestamp, else the one of the document). Equal rescorings are returned once.
//
// It fails when the policy has no configuration for vulnerabilities or no
// categorisation of value 0 for them (the error matches
// triage.ErrUnknownCategorisation).
func (d *Document) Rescorings(c Conversion) ([]triage.Rescoring, []Skipped, error) {
	return d.rescorings(c, nil, false)
}

// RescoringsFor turns the statements of the document into candidates for rescorings of
// the given findings: the vulnerability findings of the resource of the conversion, or
// of any resource when the conversion names none. It differs from Rescorings in what a
// statement applies to:
//
//   - A statement makes a rescoring for every finding it is about, with the subject of
//     that finding, and none where it is about no finding.
//   - It is about a finding when it names the vulnerability by its id or an alias, and
//     the package: by the same package URL, qualifiers aside and with the same version
//     when the statement gives one, or, for a generic package URL, by the same name and
//     version. A statement about a product as a whole is about every package.
//
// Findings of other types are not looked at.
func (d *Document) RescoringsFor(findings []triage.Finding, c Conversion) ([]triage.Rescoring, []Skipped, error) {
	return d.rescorings(c, findings, true)
}

func (d *Document) rescorings(c Conversion, findings []triage.Finding, forFindings bool) ([]triage.Rescoring, []Skipped, error) {
	cfg, ok := c.Policy.Config(scan.FindingTypeVulnerability)
	if !ok {
		return nil, nil, fmt.Errorf("the triage policy has no configuration for %s: a VEX statement cannot become a rescoring", scan.FindingTypeVulnerability)
	}
	none, ok := cfg.NoneCategorisation()
	if !ok {
		return nil, nil, fmt.Errorf("%w: %s has none of value 0 for a VEX statement that says not_affected or fixed",
			triage.ErrUnknownCategorisation, scan.FindingTypeVulnerability)
	}

	var (
		rescorings []triage.Rescoring
		skipped    []Skipped
		seen       = map[string]struct{}{}
	)
	for i := range d.Statements {
		statement := &d.Statements[i]
		if statement.Status != StatusNotAffected && statement.Status != StatusFixed {
			continue
		}
		skip := func(reason string) {
			skipped = append(skipped, Skipped{Statement: i, Vulnerability: statement.Vulnerability.Name, Reason: reason})
		}
		packages, whole, unreadable := statement.packagesFor(c.Resource)
		if unreadable != "" {
			skip(unreadable)
		}
		template := triage.Rescoring{
			FindingType: scan.FindingTypeVulnerability,
			Scope:       c.Scope,
			Severity:    none.ID,
			Comment:     d.commentOf(statement),
			CreatedAt:   statement.Timestamp,
		}
		if statement.Status == StatusNotAffected {
			template.Justification = statement.Justification
		}
		if template.CreatedAt.IsZero() {
			template.CreatedAt = d.Timestamp
		}
		add := func(subject triage.Subject) {
			key := strings.Join(subject.Keys, "\x00") + "\x01" + strings.Join(subject.IDs, "\x00") + "\x01" +
				template.Comment + "\x01" + string(template.Justification) + "\x01" + template.CreatedAt.UTC().Format(time.RFC3339Nano)
			if _, ok := seen[key]; ok {
				return
			}
			seen[key] = struct{}{}
			rescoring := template
			rescoring.Subject = subject
			rescoring.MatchingRules = []string{MatchingRule}
			rescorings = append(rescorings, rescoring)
		}

		if forFindings {
			for fi := range findings {
				finding := &findings[fi]
				if finding.Type != scan.FindingTypeVulnerability || !statement.Vulnerability.names(finding.Data) {
					continue
				}
				if !whole && !slices.ContainsFunc(packages, func(p packageName) bool { return p.is(finding.Data) }) {
					continue
				}
				subject, err := triage.RescoringSubject(finding.Type, finding.Data)
				if err != nil {
					return nil, nil, fmt.Errorf("finding %d: %w", fi, err)
				}
				add(subject)
			}
			continue
		}
		if whole {
			skip("the statement is about a product as a whole and names no package: it can only be applied to the findings of a resource")
		}
		for _, pkg := range packages {
			selector := map[string]any{"package_name": pkg.name, "cve": statement.Vulnerability.Name}
			if pkg.purl != "" {
				selector["purl"] = pkg.purl
			}
			if len(statement.Vulnerability.Aliases) > 0 {
				selector["aliases"] = statement.Vulnerability.Aliases
			}
			subject, err := triage.RescoringSubject(scan.FindingTypeVulnerability, selector)
			if err != nil {
				return nil, nil, fmt.Errorf("statements[%d]: %w", i, err)
			}
			add(subject)
		}
	}
	return rescorings, skipped, nil
}

// commentOf returns the comment of the rescorings a statement leads to.
func (d *Document) commentOf(s *Statement) string {
	comment := "VEX " + string(s.Status)
	for _, text := range []string{s.ImpactStatement, s.StatusNotes, s.ActionStatement} {
		if text = strings.TrimSpace(text); text != "" {
			comment += ": " + text
			break
		}
	}
	if d.Author != "" {
		comment += " (" + d.Author + ")"
	}
	return comment
}

// names reports whether the vulnerability is the one of a finding: its name or one of
// its aliases is the id of the finding or one of the aliases of that.
func (v *Vulnerability) names(data map[string]any) bool {
	is := func(id string) bool { return id != "" && (id == v.Name || slices.Contains(v.Aliases, id)) }
	if id, _ := data["cve"].(string); is(id) {
		return true
	}
	switch aliases := data["aliases"].(type) {
	case []string:
		return slices.ContainsFunc(aliases, is)
	case []any:
		return slices.ContainsFunc(aliases, func(alias any) bool {
			id, _ := alias.(string)
			return is(id)
		})
	default:
		return false
	}
}

// packageName is a package as a statement names it.
type packageName struct {
	// purl is its package URL, "" for a package that is known by its name.
	purl string
	// base is purl without version, qualifiers and subpath.
	base string
	// name and version are the name and, when the statement gives one, the version.
	name, version string
}

// packageNameOf reads the package a component names. It reports false for a component
// that is identified by no package URL.
func packageNameOf(c *Component) (packageName, bool) {
	id := purlOf(c)
	parsed, ok := parsePURL(id)
	if !ok {
		return packageName{}, false
	}
	if parsed.kind == purlTypeGeneric {
		return packageName{name: parsed.name, version: parsed.version}, true
	}
	return packageName{purl: id, base: parsed.base, name: parsed.name, version: parsed.version}, true
}

// is reports whether the package is the one of a finding.
func (p packageName) is(data map[string]any) bool {
	version, _ := data["package_version"].(string)
	if p.purl == "" {
		name, _ := data["package_name"].(string)
		return name == p.name && (p.version == "" || p.version == version)
	}
	found, _ := data["purl"].(string)
	parsed, ok := parsePURL(found)
	if !ok || parsed.base != p.base {
		return false
	}
	return p.version == "" || p.version == parsed.version || (parsed.version == "" && p.version == version)
}

// packagesFor returns the packages a statement is about for the resource r, or for any
// resource when r is nil. whole reports that it is about a product as a whole that is,
// or may be, the artifact of the resource: about every package in it. unreadable names
// what of the statement could not be read as a package.
func (s *Statement) packagesFor(r *scan.Resource) (packages []packageName, whole bool, unreadable string) {
	if len(s.Products) == 0 {
		// The products may be given by what the statement is embedded in.
		return nil, true, ""
	}
	var unread []string
	for i := range s.Products {
		product := &s.Products[i]
		isArtifact := product.namesArtifact()
		if r != nil {
			switch {
			case product.Matches(*r):
				isArtifact = true
			case isArtifact:
				// Another artifact.
				continue
			}
		}
		if !isArtifact {
			if pkg, ok := packageNameOf(&product.Component); ok {
				packages = append(packages, pkg)
			}
			continue
		}
		if len(product.Subcomponents) == 0 {
			whole = true
			continue
		}
		for j := range product.Subcomponents {
			pkg, ok := packageNameOf(&product.Subcomponents[j])
			if !ok {
				unread = append(unread, fmt.Sprintf("products[%d].subcomponents[%d]", i, j))
				continue
			}
			packages = append(packages, pkg)
		}
	}
	if len(unread) > 0 {
		unreadable = strings.Join(unread, ", ") + ": only a package URL identifies a package"
	}
	return packages, whole, unreadable
}
