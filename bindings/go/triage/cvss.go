package triage

import (
	"errors"
	"fmt"
	"strings"
)

// cvssMetric indexes the base metrics of a CVSS v3 vector.
type cvssMetric uint8

const (
	metricAV cvssMetric = iota
	metricAC
	metricPR
	metricUI
	metricS
	metricC
	metricI
	metricA
	metricCount
)

// cvssMetrics describes the base metrics in the order a vector is written in.
var cvssMetrics = [metricCount]struct {
	name   string
	member string
	values string
}{
	metricAV: {"AV", "access_vector", "NALP"},
	metricAC: {"AC", "attack_complexity", "LH"},
	metricPR: {"PR", "privileges_required", "NLH"},
	metricUI: {"UI", "user_interaction", "NR"},
	metricS:  {"S", "scope", "UC"},
	metricC:  {"C", "confidentiality", "NLH"},
	metricI:  {"I", "integrity", "NLH"},
	metricA:  {"A", "availability", "NLH"},
}

// CVSSv3 is the base metrics of a CVSS v3.x vector. Every member is the letter the vector
// gives the metric, for example "N" for a network attack vector.
//
// Its JSON form is the object odg-core stores as the "cvss" member of a vulnerability.
type CVSSv3 struct {
	// AccessVector is AV: N, A, L or P.
	AccessVector string `json:"access_vector"`
	// AttackComplexity is AC: L or H.
	AttackComplexity string `json:"attack_complexity"`
	// UserInteraction is UI: N or R.
	UserInteraction string `json:"user_interaction"`
	// PrivilegesRequired is PR: N, L or H.
	PrivilegesRequired string `json:"privileges_required"`
	// Scope is S: U or C.
	Scope string `json:"scope"`
	// Confidentiality is C: N, L or H.
	Confidentiality string `json:"confidentiality"`
	// Integrity is I: N, L or H.
	Integrity string `json:"integrity"`
	// Availability is A: N, L or H.
	Availability string `json:"availability"`
}

// metricOf returns the member of v holding the given metric.
func metricOf(v *CVSSv3, m cvssMetric) *string {
	switch m {
	case metricAV:
		return &v.AccessVector
	case metricAC:
		return &v.AttackComplexity
	case metricPR:
		return &v.PrivilegesRequired
	case metricUI:
		return &v.UserInteraction
	case metricS:
		return &v.Scope
	case metricC:
		return &v.Confidentiality
	case metricI:
		return &v.Integrity
	default:
		return &v.Availability
	}
}

// metricLetter returns the one-letter string of a metric value without referring to the vector
// it was read from.
func metricLetter(b byte) string {
	const letters = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	return letters[b-'A' : b-'A'+1]
}

// ParseCVSSv3 parses a CVSS v3 vector such as "AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H", with
// or without its "CVSS:3.x/" prefix. Every base metric has to be present with a value
// the specification defines; temporal and environmental metrics are ignored. When a
// metric is given twice the last one counts.
func ParseCVSSv3(vector string) (CVSSv3, error) {
	var parsed CVSSv3
	rest := vector
	if strings.HasPrefix(rest, "CVSS:") {
		version, metrics, _ := strings.Cut(rest, "/")
		if !strings.HasPrefix(version, "CVSS:3") {
			return CVSSv3{}, fmt.Errorf("invalid CVSS v3 vector %q: it is a vector of another version", vector)
		}
		rest = metrics
	}
	for rest != "" {
		var part string
		part, rest, _ = strings.Cut(rest, "/")
		name, value, ok := strings.Cut(part, ":")
		if !ok {
			return CVSSv3{}, fmt.Errorf("invalid CVSS v3 vector %q: %q is not of the form metric:value", vector, part)
		}
		for m := range metricCount {
			if cvssMetrics[m].name != name {
				continue
			}
			if len(value) != 1 || strings.IndexByte(cvssMetrics[m].values, value[0]) < 0 {
				return CVSSv3{}, fmt.Errorf("invalid CVSS v3 vector %q: %q is not a value of %s", vector, value, name)
			}
			*metricOf(&parsed, m) = metricLetter(value[0])
			break
		}
	}
	for m := range metricCount {
		if *metricOf(&parsed, m) == "" {
			return CVSSv3{}, fmt.Errorf("invalid CVSS v3 vector %q: %s is missing", vector, cvssMetrics[m].name)
		}
	}
	return parsed, nil
}

// Validate reports whether every base metric has a value the specification defines.
func (v CVSSv3) Validate() error {
	for m := range metricCount {
		value := *metricOf(&v, m)
		if len(value) != 1 || strings.IndexByte(cvssMetrics[m].values, value[0]) < 0 {
			return fmt.Errorf("invalid CVSS v3 metric %s: %q", cvssMetrics[m].name, value)
		}
	}
	return nil
}

// String returns the vector without a "CVSS:3.x/" prefix:
// "AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H".
func (v CVSSv3) String() string {
	var b strings.Builder
	b.Grow(len("AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H"))
	for m := range metricCount {
		if m > 0 {
			b.WriteByte('/')
		}
		b.WriteString(cvssMetrics[m].name)
		b.WriteByte(':')
		b.WriteString(*metricOf(&v, m))
	}
	return b.String()
}

// toCVSSData returns v as the "cvss" member of the data of a vulnerability.
func (v CVSSv3) toCVSSData() map[string]any {
	data := make(map[string]any, metricCount)
	for m := range metricCount {
		data[cvssMetrics[m].member] = *metricOf(&v, m)
	}
	return data
}

// errNoCVSS says that the data of a vulnerability carries no CVSS v3 metrics.
var errNoCVSS = errors.New("no cvss")

// CVSSv3FromData returns the CVSS v3 base metrics stored in the data of a vulnerability,
// its "cvss" member. It reports false when the vulnerability has none, or one that is
// not complete.
func CVSSv3FromData(data map[string]any) (CVSSv3, bool) {
	parsed, err := cvssFromData(data)
	return parsed, err == nil
}

func cvssFromData(data map[string]any) (CVSSv3, error) {
	members, ok := data[memberCVSS].(map[string]any)
	if !ok {
		return CVSSv3{}, errNoCVSS
	}
	var parsed CVSSv3
	for m := range metricCount {
		value, _ := members[cvssMetrics[m].member].(string)
		*metricOf(&parsed, m) = value
	}
	if err := parsed.Validate(); err != nil {
		return CVSSv3{}, err
	}
	return parsed, nil
}
