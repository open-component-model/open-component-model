package triage

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"slices"

	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
)

// Observation is one finding of an artifact, merged over the platforms that reported it.
type Observation struct {
	// Finding is the type of the finding and its data in the shape odg-core stores.
	Finding
	// Key identifies the finding among the findings of its type that one source reports
	// for one artifact. See ObservationKey.
	Key string
	// Platforms are the platforms the finding was reported for, sorted and without
	// duplicates. Empty when the scanner attributes findings to no platform.
	Platforms []string
	// Assessment is the triage state the scanner's source holds for the finding, nil for
	// scanners without triage.
	Assessment *scan.SourceAssessment
}

// observationID is what makes two findings of a report the same observation.
type observationID struct {
	findingType scan.FindingType
	key         string
}

// Observations turns the results of a scan report into the findings of the artifact.
//
// A vulnerability becomes the data
//
//	{package_name, package_version, cve, aliases, purl, cvss_score, cvss, rating_source,
//	 summary, recommendation, urls}
//
// where cvss is the object form of the CVSS v3 vector (CVSSv3) or null, and what the
// scanner does not give is null. A vulnerability without a score has a null cvss_score
// and in addition the member severity, the literal of its scanner. A finding of another
// type keeps its data.
//
// Findings of the same type and key (ObservationKey) are one observation: its data and
// assessment are the ones of the first platform in alphabetical order that reports it,
// its platforms are all that do. The observations are ordered by type and key.
//
// skipped counts the findings no policy can categorise and that are therefore left out
// (Observe): vulnerabilities with neither score nor severity, and findings of other
// types that carry what is needed to categorise them neither. A finding is counted once
// per platform that reports it.
//
// It is an error when a finding has no key, or data that is not a JSON object.
func Observations(r *scan.Report) (obs []Observation, skipped int, err error) {
	if r == nil {
		return nil, 0, nil
	}
	// Results are visited in the order of their platform, so that the first report of a
	// finding is the one of its first platform and platforms are collected in order.
	order := make([]int, len(r.Results))
	largest := 0
	for i := range r.Results {
		order[i] = i
		largest = max(largest, len(r.Results[i].Vulnerabilities)+len(r.Results[i].Other))
	}
	slices.SortStableFunc(order, func(a, b int) int {
		return cmp.Compare(r.Results[a].Platform, r.Results[b].Platform)
	})

	index := make(map[observationID]int, largest)
	obs = make([]Observation, 0, largest)
	// seen reports whether the finding is an observation already, and adds the platform
	// to it then.
	seen := func(id observationID, platform string) bool {
		i, ok := index[id]
		if !ok {
			return false
		}
		if platforms := obs[i].Platforms; platform != "" && (len(platforms) == 0 || platforms[len(platforms)-1] != platform) {
			obs[i].Platforms = append(obs[i].Platforms, platform)
		}
		return true
	}
	add := func(o Observation, platform string, assessment *scan.SourceAssessment) {
		index[observationID{o.Type, o.Key}] = len(obs)
		if platform != "" {
			o.Platforms = []string{platform}
		}
		o.Assessment = assessment
		obs = append(obs, o)
	}

	for _, ri := range order {
		result := &r.Results[ri]
		for vi := range result.Vulnerabilities {
			v := &result.Vulnerabilities[vi]
			// The key is the one the data has (ObservationKey); taken from the finding
			// itself, no data is built for a finding another platform reported already.
			id := observationID{scan.FindingTypeVulnerability, v.Key()}
			if seen(id, result.Platform) {
				continue
			}
			o, ok, err := observeWithKey(Finding{Type: scan.FindingTypeVulnerability, Data: toLegacyVulnerabilityData(v)}, id.key)
			if err != nil {
				return nil, 0, fmt.Errorf("result %d: vulnerability %d: %w", ri, vi, err)
			}
			if !ok {
				skipped++
				continue
			}
			if v.PackageName == "" || v.CVE == "" {
				return nil, 0, fmt.Errorf("result %d: vulnerability %d has no key: package name %q, id %q", ri, vi, v.PackageName, v.CVE)
			}
			add(o, result.Platform, v.Assessment)
		}
		for fi := range result.Other {
			f := &result.Other[fi]
			if f.Type == "" {
				return nil, 0, fmt.Errorf("result %d: finding %d has no type", ri, fi)
			}
			var data map[string]any
			if err := json.Unmarshal(f.Data, &data); err != nil || data == nil {
				return nil, 0, errors.Join(fmt.Errorf("result %d: the data of finding %d of type %s is not a JSON object", ri, fi, f.Type), err)
			}
			o, ok, err := Observe(Finding{Type: f.Type, Data: data})
			if err != nil {
				return nil, 0, fmt.Errorf("result %d: finding %d: %w", ri, fi, err)
			}
			if !ok {
				skipped++
				continue
			}
			if seen(observationID{f.Type, o.Key}, result.Platform) {
				continue
			}
			add(o, result.Platform, f.Assessment)
		}
	}

	slices.SortFunc(obs, compareObservations)
	return obs, skipped, nil
}

// Observe returns the observation of one finding that does not come out of a scan
// report: a finding that is stored, or one that is uploaded in the shape odg-core
// stores. Its data is used as it is; platforms and assessment are left for the caller.
//
// It reports false for a finding no policy can ever categorise, which is therefore not
// kept: a vulnerability with neither "cvss_score" nor "severity", a licence with neither
// "severity" nor "license.name", a finding of any other type without "severity" (see
// FindingConfig.Categorise). Observations applies this very rule to the findings of a
// report and counts what it leaves out.
//
// It is an error when the finding has no type, no data or no key (ObservationKey).
func Observe(f Finding) (Observation, bool, error) {
	return observeWithKey(f, "")
}

// observeWithKey is Observe for a caller that may know the key of the finding already; an
// empty key is worked out from the data.
func observeWithKey(f Finding, key string) (Observation, bool, error) {
	switch {
	case f.Type == "":
		return Observation{}, false, errors.New("finding has no type")
	case f.Data == nil:
		return Observation{}, false, fmt.Errorf("finding of type %s has no data", f.Type)
	}
	if !isCategorisable(f.Type, f.Data) {
		return Observation{}, false, nil
	}
	if key == "" {
		var err error
		if key, err = ObservationKey(f.Type, f.Data); err != nil {
			return Observation{}, false, fmt.Errorf("finding of type %s: %w", f.Type, err)
		}
		if key == "" {
			return Observation{}, false, fmt.Errorf("finding of type %s has no key", f.Type)
		}
	}
	return Observation{Finding: f, Key: key}, true, nil
}

func compareObservations(a, b Observation) int {
	if c := cmp.Compare(a.Type, b.Type); c != 0 {
		return c
	}
	return cmp.Compare(a.Key, b.Key)
}

// noStrings is the empty list every vulnerability without aliases or URLs shares.
var noStrings = []any{}

// toLegacyVulnerabilityData returns the data of a vulnerability in the shape odg-core stores.
func toLegacyVulnerabilityData(v *scan.VulnerabilityFinding) map[string]any {
	data := make(map[string]any, 12)
	data[memberPackageName] = v.PackageName
	data[memberPackageVersion] = v.PackageVersion
	data[memberCVE] = v.CVE
	data[memberAliases] = toAnyList(v.Aliases)
	data[memberPURL] = nilIfEmpty(v.PURL)
	if v.CVSSScore != nil {
		data[memberCVSSScore] = *v.CVSSScore
	} else {
		data[memberCVSSScore] = nil
		data[memberSeverity] = v.Severity
	}
	data[memberCVSS] = nil
	if v.CVSSVector != "" {
		if cvss, err := ParseCVSSv3(v.CVSSVector); err == nil {
			data[memberCVSS] = cvss.toCVSSData()
		}
	}
	data["rating_source"] = nilIfEmpty(v.RatingSource)
	data["summary"] = nilIfEmpty(v.Summary)
	data["recommendation"] = nilIfEmpty(v.Recommendation)
	data["urls"] = toAnyList(v.URLs)
	return data
}

// nilIfEmpty returns s, or nil for a string that says nothing.
func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// toAnyList returns a list of strings as the list a JSON array decodes to.
func toAnyList(list []string) []any {
	if len(list) == 0 {
		return noStrings
	}
	out := make([]any, len(list))
	for i, s := range list {
		out[i] = s
	}
	return out
}

// ReportHash returns a hash over observations that is the same for the same findings and
// differs when anything changes that is recorded about them: SHA-256 over the
// observations ordered by type and key, each with its type, key, platforms, data and,
// of its assessment, status, comment, automated and updated_at. Neither the order of
// the observations nor the order of the members of their data matters.
//
// Two reports of one scanner for one artifact with equal hashes say the same.
func ReportHash(obs []Observation) [32]byte {
	if !slices.IsSortedFunc(obs, compareObservations) {
		obs = slices.Clone(obs)
		slices.SortStableFunc(obs, compareObservations)
	}
	hash := sha256.New()
	var w canonicalWriter
	for i := range obs {
		o := &obs[i]
		w.buf = w.buf[:0]
		w.writeString(string(o.Type))
		w.writeString(o.Key)
		w.writeCount(len(o.Platforms))
		for _, platform := range o.Platforms {
			w.writeString(platform)
		}
		w.writeValue(o.Data)
		if a := o.Assessment; a != nil {
			w.buf = append(w.buf, 'A')
			w.writeString(a.Status)
			w.writeString(a.Comment)
			w.writeValue(a.Automated)
			if a.UpdatedAt.IsZero() {
				w.writeValue(nil)
			} else {
				w.buf = append(w.buf, 'T')
				w.writeValue(float64(a.UpdatedAt.Unix()))
				w.writeValue(float64(a.UpdatedAt.Nanosecond()))
			}
		} else {
			w.writeValue(nil)
		}
		hash.Write(w.buf)
	}
	var sum [32]byte
	hash.Sum(sum[:0])
	return sum
}

// canonicalWriter writes values in a form that is the same for equal JSON values: every
// value is tagged with its kind, strings and lists carry their length, and the members
// of an object are written in the order of their names.
type canonicalWriter struct {
	buf []byte
	// names is scratch space for the member names of the objects being written.
	names []string
}

func (w *canonicalWriter) writeCount(n int) {
	w.buf = binary.AppendVarint(w.buf, int64(n))
}

func (w *canonicalWriter) writeString(s string) {
	w.buf = append(w.buf, 's')
	w.writeCount(len(s))
	w.buf = append(w.buf, s...)
}

func (w *canonicalWriter) writeValue(value any) {
	switch v := value.(type) {
	case nil:
		w.buf = append(w.buf, 'n')
	case bool:
		if v {
			w.buf = append(w.buf, 't')
		} else {
			w.buf = append(w.buf, 'f')
		}
	case string:
		w.writeString(v)
	case float64:
		w.buf = binary.BigEndian.AppendUint64(append(w.buf, 'd'), math.Float64bits(v))
	case []any:
		w.buf = append(w.buf, 'a')
		w.writeCount(len(v))
		for _, item := range v {
			w.writeValue(item)
		}
	case []string:
		w.buf = append(w.buf, 'a')
		w.writeCount(len(v))
		for _, item := range v {
			w.writeString(item)
		}
	case map[string]any:
		w.buf = append(w.buf, 'o')
		w.writeCount(len(v))
		base := len(w.names)
		for name := range v {
			w.names = append(w.names, name)
		}
		slices.Sort(w.names[base:])
		for i := base; i < base+len(v); i++ {
			w.writeString(w.names[i])
			w.writeValue(v[w.names[i]])
		}
		w.names = w.names[:base]
	default:
		if n, ok := toNumber(value); ok {
			w.writeValue(n)
			return
		}
		// Not something a JSON value decodes to. What it is written as in JSON, or why
		// it cannot be, still tells two such values apart.
		data, err := json.Marshal(value, runtime.JSONOptions)
		if err != nil {
			data = []byte(err.Error())
		}
		w.buf = append(w.buf, 'j')
		w.writeCount(len(data))
		w.buf = append(w.buf, data...)
	}
}
