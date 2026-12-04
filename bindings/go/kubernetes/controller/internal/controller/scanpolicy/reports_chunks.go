package scanpolicy

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash"
	"maps"
	"math/bits"
	"slices"
	"strings"

	openreportsv1alpha1 "github.com/openreports/reports-api/apis/openreports.io/v1alpha1"
)

// propertyID is the property of a result that identifies it among the results of one
// resource: the id of the finding, or what names a scan state (see scanStateID). It is
// how the results of a report that is in the cluster are told apart.
const propertyID = "id"

// assign distributes the results of one resource over its reports.
//
// The rule keeps a change small. One Report holds at most limit results, and a resource
// with more has several, its chunks, numbered from 0:
//
//   - A result stays in the chunk it is in, for as long as it exists.
//   - A new result goes into the first chunk that has room, counted from chunk 0; a
//     chunk that does not exist yet has room.
//   - A chunk that holds more than limit results (the limit was lowered) keeps the
//     first limit of them; the others are placed like new results.
//   - Chunk 0 always exists, also without results. Every other chunk exists only while
//     it has results.
//
// So a new result changes exactly one chunk, a result that is gone or was triaged
// changes exactly the chunk it is in, and no result ever moves because of another one.
// Chunks are not compacted: after many results have gone, a resource may have more
// chunks than its results need, and new results fill them from the front.
//
// previous names, per chunk, the results that are in the cluster. wanted are the ids of
// the results the resource has now, in the order new ones are placed in. The result
// maps each chunk that is to exist to its ids, in no particular order.
func assign(previous map[int][]string, wanted []string, limit int) map[int][]string {
	open := make(map[string]struct{}, len(wanted))
	for _, id := range wanted {
		open[id] = struct{}{}
	}

	chunks := map[int][]string{0: nil}
	for _, index := range slices.Sorted(maps.Keys(previous)) {
		for _, id := range previous[index] {
			// A result that is in two chunks, which only a foreign hand makes, stays
			// in the first one.
			if _, ok := open[id]; !ok || len(chunks[index]) >= limit {
				continue
			}
			delete(open, id)
			chunks[index] = append(chunks[index], id)
		}
	}

	index := 0
	for _, id := range wanted {
		if _, ok := open[id]; !ok {
			continue
		}
		for len(chunks[index]) >= limit {
			index++
		}
		delete(open, id)
		chunks[index] = append(chunks[index], id)
	}
	return chunks
}

// digest is the content hash of a set: the sum of the SHA-256 hashes of its members,
// as a number of 256 bits. A sum does not depend on the order of the members, and the
// digest of a union of disjoint sets is the sum of their digests.
//
// That is what lets the reports of a resource be compared with what the service says
// now without reading them. The digest of a report is the sum over its results and
// over what else it says (see reportDigest), and it is written on the report as an
// annotation; the digests of all reports of a resource add up to a number that the
// results the resource has now either add up to as well, in which case nothing
// changed, or do not.
type digest [sha256.Size]byte

// add adds other to d: two numbers of 256 bits, most significant byte first, added in
// words of 64 bits from the least significant one up. What the sum has beyond 256 bits
// is dropped.
func (d *digest) add(other digest) {
	const word = 8
	var carry uint64
	for i := len(d) - word; i >= 0; i -= word {
		var sum uint64
		sum, carry = bits.Add64(binary.BigEndian.Uint64(d[i:]), binary.BigEndian.Uint64(other[i:]), carry)
		binary.BigEndian.PutUint64(d[i:], sum)
	}
}

func (d digest) String() string {
	return hex.EncodeToString(d[:])
}

// parseDigest reads what String wrote; ok is false for anything else.
func parseDigest(text string) (d digest, ok bool) {
	decoded, err := hex.DecodeString(text)
	if err != nil || len(decoded) != len(d) {
		return digest{}, false
	}
	copy(d[:], decoded)
	return d, true
}

// hasher writes values into a hash so that no two different sequences of values are
// written as the same bytes: a text is preceded by its length, and a number is written
// in a form that says where it ends.
type hasher struct {
	hash.Hash
}

func newHasher() hasher {
	return hasher{sha256.New()}
}

func (h hasher) text(values ...string) {
	var length [8]byte
	for _, value := range values {
		binary.BigEndian.PutUint64(length[:], uint64(len(value)))
		h.Write(length[:])
		h.Write([]byte(value))
	}
}

func (h hasher) pairs(values map[string]string) {
	h.number(int64(len(values)))
	for _, key := range slices.Sorted(maps.Keys(values)) {
		h.text(key, values[key])
	}
}

func (h hasher) number(values ...int64) {
	var encoded [binary.MaxVarintLen64]byte
	for _, value := range values {
		h.Write(encoded[:binary.PutVarint(encoded[:], value)])
	}
}

func (h hasher) digest() digest {
	var d digest
	h.Sum(d[:0])
	return d
}

// resultDigest is the digest of one result: everything the controller writes of it.
func resultDigest(result *openreportsv1alpha1.ReportResult) digest {
	h := newHasher()
	h.text("result", result.Source, result.Policy, result.Rule, result.Category,
		string(result.Severity), string(result.Result), result.Description)
	h.number(result.Timestamp.Seconds, int64(result.Timestamp.Nanos), boolNumber(result.Scored))
	h.pairs(result.Properties)
	return h.digest()
}

func boolNumber(value bool) int64 {
	if value {
		return 1
	}
	return 0
}

// reportDigest is the digest of a report as the controller writes it: the sum of the
// digests of its results and of the digest of everything else it says, its frame.
func reportDigest(report *openreportsv1alpha1.Report) digest {
	sum := frameDigest(report)
	for i := range report.Results {
		sum.add(resultDigest(&report.Results[i]))
	}
	return sum
}

// frameDigest is the digest of what a report says beside its results: its name, labels
// and annotations, its owners, its source and scope, the limit it was written with, and
// the results it counts as passed, which are no results of their own. The counts of the
// other outcomes follow from the results. Three annotations are left out, the
// controller's own notes about a report: its digest, and the marks of chunk 0, which
// change when the report does not: the revision it was published for and the number of
// reports of its resource.
func frameDigest(report *openreportsv1alpha1.Report) digest {
	h := newHasher()
	h.text("report", report.Namespace, report.Name, report.Source)
	h.pairs(report.Labels)
	annotations := maps.Clone(report.Annotations)
	delete(annotations, annotationDigest)
	delete(annotations, annotationRevision)
	delete(annotations, annotationReports)
	h.pairs(annotations)
	h.number(int64(len(report.OwnerReferences)))
	for _, owner := range report.OwnerReferences {
		h.text(owner.APIVersion, owner.Kind, owner.Name, string(owner.UID))
		h.number(boolNumber(owner.Controller != nil && *owner.Controller), boolNumber(owner.BlockOwnerDeletion != nil && *owner.BlockOwnerDeletion))
	}
	if scope := report.Scope; scope != nil {
		h.text("scope", scope.APIVersion, scope.Kind, scope.Namespace, scope.Name, string(scope.UID))
	}
	if configuration := report.Configuration; configuration != nil {
		h.number(int64(configuration.Limits.MaxResults))
	}
	h.number(int64(report.Summary.Pass))
	return h.digest()
}

// The results of a report are in one order, so that a report with the same results is
// the same report: what could not be found out first, then what is to be done, worst
// first, then what was triaged away, and within that by what they are about.
func sortResults(results []openreportsv1alpha1.ReportResult) {
	slices.SortFunc(results, func(a, b openreportsv1alpha1.ReportResult) int {
		if order := outcomeOrder(a.Result) - outcomeOrder(b.Result); order != 0 {
			return order
		}
		if order := severityOrder(a.Severity) - severityOrder(b.Severity); order != 0 {
			return order
		}
		for _, pair := range [][2]string{
			{a.Source, b.Source},
			{a.Category, b.Category},
			{a.Policy, b.Policy},
			{a.Rule, b.Rule},
			{a.Properties[propertyID], b.Properties[propertyID]},
		} {
			if order := strings.Compare(pair[0], pair[1]); order != 0 {
				return order
			}
		}
		return 0
	})
}

func outcomeOrder(result openreportsv1alpha1.Result) int {
	switch result {
	case resultError:
		return 0
	case resultFail:
		return 1
	case resultSkip:
		return 2
	default:
		return 3
	}
}

func severityOrder(severity openreportsv1alpha1.ResultSeverity) int {
	switch severity {
	case severityCritical:
		return 0
	case severityHigh:
		return 1
	case severityMedium:
		return 2
	case severityLow:
		return 3
	default:
		return 4
	}
}

// summarise counts the results of a report. passed is what the report counts as passed
// without a result of its own.
func summarise(results []openreportsv1alpha1.ReportResult, passed int) openreportsv1alpha1.ReportSummary {
	summary := openreportsv1alpha1.ReportSummary{Pass: passed}
	for i := range results {
		switch results[i].Result {
		case resultPass:
			summary.Pass++
		case resultFail:
			summary.Fail++
		case resultSkip:
			summary.Skip++
		case resultError:
			summary.Error++
		}
	}
	return summary
}
