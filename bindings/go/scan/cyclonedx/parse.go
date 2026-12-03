package cyclonedx

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"ocm.software/open-component-model/bindings/go/scan"
)

// sourceEPSS is the rating source of an EPSS value: a probability, not a CVSS score.
const sourceEPSS = "FIRST"

// preferredSources are the rating sources preferred for a CVSS v3 score, best first.
var preferredSources = [...]string{"nvd", "redhat", "ghsa"}

// component is what is read of a CycloneDX component.
type component struct {
	BOMRef     string      `json:"bom-ref"`
	Name       string      `json:"name"`
	Version    string      `json:"version"`
	PURL       string      `json:"purl"`
	Components []component `json:"components"`
}

type named struct {
	Name string `json:"name"`
}

// rating is what is read of a CycloneDX vulnerability rating.
type rating struct {
	Source   named    `json:"source"`
	Score    *float64 `json:"score"`
	Severity string   `json:"severity"`
	Method   string   `json:"method"`
	Vector   string   `json:"vector"`
}

// vulnerability is what is read of a CycloneDX vulnerability.
type vulnerability struct {
	ID             string   `json:"id"`
	Source         named    `json:"source"`
	Ratings        []rating `json:"ratings"`
	Description    string   `json:"description"`
	Recommendation string   `json:"recommendation"`
	Advisories     []struct {
		URL string `json:"url"`
	} `json:"advisories"`
	References []struct {
		ID string `json:"id"`
	} `json:"references"`
	Analysis struct {
		State         string   `json:"state"`
		Justification string   `json:"justification"`
		Response      []string `json:"response"`
		Detail        string   `json:"detail"`
		FirstIssued   string   `json:"firstIssued"`
		LastUpdated   string   `json:"lastUpdated"`
	} `json:"analysis"`
	Affects []struct {
		Ref string `json:"ref"`
	} `json:"affects"`
}

// reported is a vulnerability reduced to a finding that still lacks its package, and the
// components it affects.
type reported struct {
	finding scan.VulnerabilityFinding
	refs    []string
	// analysis is the analysis of the vulnerability; it is read only for
	// ParseVulnerabilitiesWithAnalysis.
	analysis *Analysis
}

// ParseVulnerabilities reads a CycloneDX JSON document and returns one finding per
// vulnerability and affected component.
//
// It reads what Trivy and Grype write, and any other producer following these rules:
//
//   - The package of a finding is the component the vulnerability's affects[].ref names by
//     its bom-ref (components at any depth, and metadata.component). A reference to a
//     component that does not exist, or that has no name or no version, is an error.
//   - The score is taken from the ratings that have one, leaving out EPSS (source FIRST):
//     among the CVSS v3 ratings the one of source nvd, else redhat, else ghsa, else the
//     first; without a CVSS v3 rating the first scored rating. The vector is kept only
//     when it is a CVSS v3 vector.
//   - The severity is the one of the rating the score comes from, else of the first rating
//     that has one. A vulnerability without a score keeps a nil CVSSScore.
//   - A vulnerability whose analysis state is not_affected is no finding.
//   - The same vulnerability id reported twice for a component gives one finding, the first.
//
// skipped counts the vulnerabilities that are affecting but could not become findings:
// those with neither a score nor a severity, and those that name no affected component.
// A vulnerability without an id is an error.
func ParseVulnerabilities(r io.Reader) (findings []scan.VulnerabilityFinding, skipped int, err error) {
	return parseVulnerabilities(r, parseOptions{})
}

// parseOptions are what the readers of vulnerabilities differ in. The zero value is
// ParseVulnerabilities.
type parseOptions struct {
	// analyses, when set, receives the analysis of every finding, in the order of the
	// findings and nil for a vulnerability without one. Vulnerabilities whose analysis
	// says not_affected are findings then.
	analyses *[]*Analysis
	// within, when set, receives for every finding the component its package is part
	// of, in the order of the findings and nil where there is none.
	within *[]*Component
	// versionless accepts an affected component without a version.
	versionless bool
	// unrated makes a vulnerability with neither a score nor a severity a finding.
	unrated bool
}

// parseVulnerabilities is ParseVulnerabilities, and with options
// ParseVulnerabilitiesWithAnalysis: the two differ in nothing but what the options say.
func parseVulnerabilities(r io.Reader, o parseOptions) (findings []scan.VulnerabilityFinding, skipped int, err error) {
	var (
		packages = map[string]pkg{}
		// parents has the bom-ref of the component a component is nested in. It is
		// kept only for the reader that returns what a package is part of.
		parents map[string]string
		root    component
		reports []reported
		total   int
	)
	if o.within != nil {
		parents = map[string]string{}
	}

	dec := jsontext.NewDecoder(r)
	if dec.PeekKind() != '{' {
		if _, err := dec.ReadToken(); err != nil {
			return nil, 0, fmt.Errorf("failed to read cyclonedx document: %w", err)
		}
		return nil, 0, errors.New("failed to read cyclonedx document: not a JSON object")
	}
	if _, err := dec.ReadToken(); err != nil {
		return nil, 0, fmt.Errorf("failed to read cyclonedx document: %w", err)
	}
	for dec.PeekKind() != '}' {
		name, err := dec.ReadToken()
		if err != nil {
			return nil, 0, fmt.Errorf("failed to read cyclonedx document: %w", err)
		}
		// The token is gone with the next read.
		member := name.String()
		switch member {
		case "components":
			err = readArray(dec, func() error {
				var c component
				if err := json.UnmarshalDecode(dec, &c); err != nil {
					return err
				}
				index(packages, c)
				if parents != nil {
					indexParents(parents, c, "")
				}
				return nil
			})
		case "metadata":
			var metadata struct {
				Component component `json:"component"`
			}
			err = json.UnmarshalDecode(dec, &metadata)
			root = metadata.Component
		case "vulnerabilities":
			var v vulnerability
			err = readArray(dec, func() error {
				// Members absent from the JSON keep their value: start from an empty
				// vulnerability, keeping only the capacity of its lists.
				v = vulnerability{
					Ratings:    v.Ratings[:0],
					Advisories: v.Advisories[:0],
					References: v.References[:0],
					Affects:    v.Affects[:0],
				}
				if err := json.UnmarshalDecode(dec, &v); err != nil {
					return err
				}
				rep, skip, err := reduce(&v, o)
				if err != nil {
					return err
				}
				if skip {
					skipped++
				}
				if len(rep.refs) > 0 {
					total += len(rep.refs)
					reports = append(reports, rep)
				}
				return nil
			})
		default:
			err = dec.SkipValue()
		}
		if err != nil {
			return nil, 0, fmt.Errorf("failed to read cyclonedx %s: %w", member, err)
		}
	}
	if _, err := dec.ReadToken(); err != nil {
		return nil, 0, fmt.Errorf("failed to read cyclonedx document: %w", err)
	}
	if _, err := dec.ReadToken(); !errors.Is(err, io.EOF) {
		return nil, 0, errors.New("failed to read cyclonedx document: unexpected data after the document")
	}

	// A component listed under components wins over metadata.component of the same ref.
	index(packages, root)
	if parents != nil {
		indexParents(parents, root, "")
	}

	if total == 0 {
		return nil, skipped, nil
	}
	type pair struct{ ref, id string }
	seen := make(map[pair]struct{}, total)
	findings = make([]scan.VulnerabilityFinding, 0, total)
	for i := range reports {
		rep := &reports[i]
		shared := false
		for _, ref := range rep.refs {
			key := pair{ref: ref, id: rep.finding.CVE}
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}

			p, ok := packages[ref]
			switch {
			case !ok:
				return nil, 0, fmt.Errorf("cyclonedx vulnerability %s affects %q, which is no component of the document", rep.finding.CVE, ref)
			case p.name == "":
				return nil, 0, fmt.Errorf("cyclonedx vulnerability %s affects component %q, which has no name", rep.finding.CVE, ref)
			case p.version == "" && !o.versionless:
				return nil, 0, fmt.Errorf("cyclonedx vulnerability %s affects component %q, which has no version", rep.finding.CVE, ref)
			}

			f := rep.finding
			if shared {
				// Findings must not share what a caller may change.
				f.Aliases = slices.Clone(f.Aliases)
				f.URLs = slices.Clone(f.URLs)
				if f.CVSSScore != nil {
					score := *f.CVSSScore
					f.CVSSScore = &score
				}
			}
			shared = true
			f.PackageName = p.name
			f.PackageVersion = p.version
			f.PURL = p.purl
			findings = append(findings, f)
			if o.analyses != nil {
				*o.analyses = append(*o.analyses, rep.analysis.clone())
			}
			if o.within != nil {
				*o.within = append(*o.within, enclosing(packages, parents, &root, ref))
			}
		}
	}
	return findings, skipped, nil
}

// readArray calls element for every element of the JSON array dec is positioned at. The
// element function must consume exactly one value. A JSON null is an empty array.
func readArray(dec *jsontext.Decoder, element func() error) error {
	switch kind := dec.PeekKind(); kind {
	case 'n':
		return dec.SkipValue()
	case '[':
	default:
		if _, err := dec.ReadToken(); err != nil {
			return err
		}
		return fmt.Errorf("expected an array, got %s", kind)
	}
	if _, err := dec.ReadToken(); err != nil {
		return err
	}
	for dec.PeekKind() != ']' {
		if err := element(); err != nil {
			return err
		}
	}
	_, err := dec.ReadToken()
	return err
}

// pkg is what a finding takes from the component it is about.
type pkg struct {
	name, version, purl string
}

// index adds c and the components nested in it to packages by their bom-ref. The first
// component of a bom-ref wins.
func index(packages map[string]pkg, c component) {
	if c.BOMRef != "" {
		if _, ok := packages[c.BOMRef]; !ok {
			packages[c.BOMRef] = pkg{name: c.Name, version: c.Version, purl: c.PURL}
		}
	}
	for _, nested := range c.Components {
		index(packages, nested)
	}
}

// indexParents adds, for the components nested in c, the bom-ref of the nearest
// component around them that has one: c itself, else parent. The first component of a
// bom-ref wins, as in index.
func indexParents(parents map[string]string, c component, parent string) {
	if c.BOMRef != "" {
		parent = c.BOMRef
	}
	for _, nested := range c.Components {
		if nested.BOMRef != "" && parent != "" {
			if _, ok := parents[nested.BOMRef]; !ok {
				parents[nested.BOMRef] = parent
			}
		}
		indexParents(parents, nested, parent)
	}
}

// enclosing returns the component the component ref is part of: the one it is nested
// in, else the one the document is about. Nil when there is neither, and for the
// component the document is about.
func enclosing(packages map[string]pkg, parents map[string]string, root *component, ref string) *Component {
	if parent, ok := parents[ref]; ok {
		p := packages[parent]
		return &Component{BOMRef: parent, Name: p.name, Version: p.version, PURL: p.purl}
	}
	if root.Name == "" || (root.BOMRef != "" && root.BOMRef == ref) {
		return nil
	}
	return &Component{BOMRef: root.BOMRef, Name: root.Name, Version: root.Version, PURL: root.PURL}
}

// reduce turns a vulnerability into a finding without package and the references of the
// components it affects. skip reports a vulnerability that is affecting but cannot become
// a finding; it then has no references.
func reduce(v *vulnerability, o parseOptions) (rep reported, skip bool, err error) {
	if v.ID == "" {
		return reported{}, false, errors.New("vulnerability without id")
	}
	if v.Analysis.State == "not_affected" && o.analyses == nil {
		return reported{}, false, nil
	}

	f := scan.VulnerabilityFinding{
		CVE:            v.ID,
		Summary:        v.Description,
		Recommendation: v.Recommendation,
	}

	scored := pick(v.Ratings)
	from := scored
	if scored != nil {
		// The decoder allocates the score anew for every rating it reads.
		f.CVSSScore = scored.Score
		if strings.HasPrefix(scored.Vector, "CVSS:3") {
			if _, vector, ok := strings.Cut(scored.Vector, "/"); ok {
				f.CVSSVector = vector
			}
		}
		f.Severity = scored.Severity
	}
	if f.Severity == "" {
		for i := range v.Ratings {
			r := &v.Ratings[i]
			if r.Severity == "" || strings.EqualFold(r.Source.Name, sourceEPSS) {
				continue
			}
			f.Severity = r.Severity
			if from == nil {
				from = r
			}
			break
		}
	}
	switch {
	case from != nil:
		f.Severity = strings.ToUpper(f.Severity)
		f.RatingSource = from.Source.Name
		if f.RatingSource == "" {
			f.RatingSource = v.Source.Name
		}
	case o.unrated:
		f.RatingSource = v.Source.Name
	default:
		// Neither a score nor a severity: nothing the finding could be categorised by.
		return reported{}, true, nil
	}

	if len(v.Affects) == 0 {
		return reported{}, true, nil
	}
	refs := make([]string, 0, len(v.Affects))
	for _, affected := range v.Affects {
		refs = append(refs, affected.Ref)
	}

	for _, reference := range v.References {
		if reference.ID != "" && reference.ID != v.ID && !slices.Contains(f.Aliases, reference.ID) {
			f.Aliases = append(f.Aliases, reference.ID)
		}
	}

	for _, advisory := range v.Advisories {
		if advisory.URL == "" || slices.Contains(f.URLs, advisory.URL) {
			continue
		}
		if f.URLs == nil {
			f.URLs = make([]string, 0, len(v.Advisories)+1)
		}
		f.URLs = append(f.URLs, advisory.URL)
	}
	if strings.HasPrefix(v.ID, "CVE-") {
		if nvd := "https://nvd.nist.gov/vuln/detail/" + v.ID; !slices.Contains(f.URLs, nvd) {
			f.URLs = append(f.URLs, nvd)
		}
	}

	rep = reported{finding: f, refs: refs}
	if o.analyses != nil {
		rep.analysis = analysisOf(v)
	}
	return rep, false, nil
}

// pick returns the rating the score is taken from, nil when no rating has a CVSS score.
func pick(ratings []rating) *rating {
	var first, firstV3 *rating
	best := len(preferredSources)
	var preferred *rating
	for i := range ratings {
		r := &ratings[i]
		if r.Score == nil || strings.EqualFold(r.Source.Name, sourceEPSS) {
			continue
		}
		if first == nil {
			first = r
		}
		if !containsFold(r.Method, "v3") {
			continue
		}
		if firstV3 == nil {
			firstV3 = r
		}
		for rank := range best {
			if strings.EqualFold(r.Source.Name, preferredSources[rank]) {
				best, preferred = rank, r
				break
			}
		}
	}
	switch {
	case preferred != nil:
		return preferred
	case firstV3 != nil:
		return firstV3
	default:
		return first
	}
}

// containsFold reports whether s contains substr, which must be lower case, ignoring the
// case of ASCII letters in s.
func containsFold(s, substr string) bool {
	for i := 0; i+len(substr) <= len(s); i++ {
		if strings.EqualFold(s[i:i+len(substr)], substr) {
			return true
		}
	}
	return false
}
