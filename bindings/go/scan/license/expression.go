package license

import (
	"iter"
	"strings"
)

// What an SBOM writes where it has no licence to name. SPDX defines the two values for
// its licence fields; producers converting from SPDX carry them into CycloneDX.
const (
	noAssertion = "NOASSERTION"
	none        = "NONE"
)

// parentheses are replaced by spaces: they group, and do not belong to a name.
var parentheses = strings.NewReplacer("(", " ", ")", " ")

// licenses returns the licences an SPDX licence expression names: what stands between
// its operators AND, OR and WITH, written in any case, once the parentheses are gone.
// The exception of a WITH is named like a licence.
//
// What a producer writes as the id or the name of a single licence is read the same
// way. Names are returned as written, with single spaces between their words; the
// values that stand for "no licence named" are left out.
func licenses(expression string) iter.Seq[string] {
	return func(yield func(string) bool) {
		// Most licences are one id.
		if !strings.ContainsAny(expression, " \t\r\n()") {
			if !operator(expression) && names(expression) {
				yield(expression)
			}
			return
		}

		var name []string
		flush := func() bool {
			if len(name) == 0 {
				return true
			}
			license := strings.Join(name, " ")
			name = name[:0]
			return !names(license) || yield(license)
		}
		for word := range strings.FieldsSeq(parentheses.Replace(expression)) {
			if !operator(word) {
				name = append(name, word)
				continue
			}
			if !flush() {
				return
			}
		}
		flush()
	}
}

// operator reports whether word is an operator of a licence expression.
func operator(word string) bool {
	return strings.EqualFold(word, "AND") || strings.EqualFold(word, "OR") || strings.EqualFold(word, "WITH")
}

// names reports whether license names a licence.
func names(license string) bool {
	return license != "" && license != noAssertion && license != none
}
