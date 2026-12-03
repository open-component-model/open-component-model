package scanpolicy

import (
	"fmt"
	"maps"
	"slices"
	"testing"

	openreportsv1alpha1 "github.com/openreports/reports-api/apis/openreports.io/v1alpha1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ids returns the ids from..to, both included.
func ids(from, to int) []string {
	out := make([]string, 0, to-from+1)
	for i := from; i <= to; i++ {
		out = append(out, fmt.Sprintf("f%04d", i))
	}
	return out
}

// sizes returns the number of results per chunk.
func sizes(chunks map[int][]string) map[int]int {
	out := make(map[int]int, len(chunks))
	for chunk, members := range chunks {
		out[chunk] = len(members)
	}
	return out
}

// changed returns the chunks that differ between two assignments, sorted: the ones a
// publication writes or deletes.
func changed(before, after map[int][]string) []int {
	var out []int
	for chunk := range maps.Keys(after) {
		was, ok := before[chunk]
		if !ok || !sameMembers(was, after[chunk]) {
			out = append(out, chunk)
		}
	}
	for chunk := range maps.Keys(before) {
		if _, ok := after[chunk]; !ok {
			out = append(out, chunk)
		}
	}
	slices.Sort(out)
	return out
}

func sameMembers(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

func without(all []string, gone ...string) []string {
	return slices.DeleteFunc(slices.Clone(all), func(id string) bool { return slices.Contains(gone, id) })
}

func TestAssign(t *testing.T) {
	const limit = 500
	// 1200 results: two full chunks and one with 200.
	first := assign(nil, ids(1, 1200), limit)

	t.Run("fills chunk after chunk the first time", func(t *testing.T) {
		r := require.New(t)
		r.Equal(map[int]int{0: 500, 1: 500, 2: 200}, sizes(first))
		r.Equal(ids(1, 500), first[0], "in the order they were given")
		r.Equal(ids(1001, 1200), first[2])
	})

	t.Run("the same results stay where they are, in whatever order they come", func(t *testing.T) {
		wanted := ids(1, 1200)
		slices.Reverse(wanted)
		require.Empty(t, changed(first, assign(first, wanted, limit)))
	})

	tests := []struct {
		name string
		// wanted are the results after the change.
		wanted []string
		// wantChanged are the chunks that differ; wantSizes their sizes afterwards.
		wantChanged []int
		wantSizes   map[int]int
	}{
		{
			name:        "one new result changes exactly the first chunk with room",
			wanted:      append(ids(1, 1200), "new"),
			wantChanged: []int{2},
			wantSizes:   map[int]int{0: 500, 1: 500, 2: 201},
		},
		{
			name:        "one result less changes exactly its chunk",
			wanted:      without(ids(1, 1200), "f0700"),
			wantChanged: []int{1},
			wantSizes:   map[int]int{0: 500, 1: 499, 2: 200},
		},
		{
			name:        "one result less in chunk 0 moves nothing up",
			wanted:      without(ids(1, 1200), "f0001"),
			wantChanged: []int{0},
			wantSizes:   map[int]int{0: 499, 1: 500, 2: 200},
		},
		{
			name:        "a new result fills the gap another one left, and nothing else moves",
			wanted:      append(without(ids(1, 1200), "f0700"), "new"),
			wantChanged: []int{1},
			wantSizes:   map[int]int{0: 500, 1: 500, 2: 200},
		},
		{
			name:        "new results beyond the room of the last chunk open the next one",
			wanted:      append(ids(1, 1200), ids(2001, 2301)...),
			wantChanged: []int{2, 3},
			wantSizes:   map[int]int{0: 500, 1: 500, 2: 500, 3: 1},
		},
		{
			name:        "a chunk that lost every result is gone, the ones after it keep their number",
			wanted:      without(ids(1, 1200), ids(501, 1000)...),
			wantChanged: []int{1},
			wantSizes:   map[int]int{0: 500, 2: 200},
		},
		{
			name:        "chunk 0 stays without results",
			wanted:      nil,
			wantChanged: []int{0, 1, 2},
			wantSizes:   map[int]int{0: 0},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			after := assign(first, tc.wanted, limit)
			r.Equal(tc.wantChanged, changed(first, after))
			r.Equal(tc.wantSizes, sizes(after))

			var all []string
			for _, members := range after {
				all = append(all, members...)
			}
			r.True(sameMembers(tc.wanted, all), "every result is in exactly one chunk")
			r.Empty(changed(after, assign(after, tc.wanted, limit)), "assigning again changes nothing")
		})
	}

	t.Run("a gap is filled before a new chunk is opened", func(t *testing.T) {
		r := require.New(t)
		gap := assign(first, without(ids(1, 1200), ids(501, 1000)...), limit)
		after := assign(gap, append(without(ids(1, 1200), ids(501, 1000)...), ids(3001, 3003)...), limit)
		r.Equal(map[int]int{0: 500, 1: 3, 2: 200}, sizes(after))
		r.Equal([]int{1}, changed(gap, after))
	})

	t.Run("a lowered limit moves what is beyond it, and only that", func(t *testing.T) {
		r := require.New(t)
		after := assign(first, ids(1, 1200), 400)
		r.Equal(map[int]int{0: 400, 1: 400, 2: 400}, sizes(after))
		r.Equal(ids(1, 400), after[0], "what fits stays")
		r.Equal(ids(501, 900), after[1])
		r.Subset(after[2], ids(1001, 1200))
	})

	t.Run("a result that is in two chunks stays in the first", func(t *testing.T) {
		after := assign(map[int][]string{0: {"a", "b"}, 1: {"b", "c"}}, []string{"a", "b", "c"}, 10)
		require.Equal(t, map[int][]string{0: {"a", "b"}, 1: {"c"}}, after)
	})

	t.Run("a limit of one", func(t *testing.T) {
		require.Equal(t, map[int][]string{0: {"a"}, 1: {"b"}, 2: {"c"}}, assign(nil, []string{"a", "b", "c"}, 1))
	})
}

func result(id string) openreportsv1alpha1.ReportResult {
	return openreportsv1alpha1.ReportResult{
		Source: "trivy", Policy: "CVE-" + id, Rule: "lib@1.0.0", Category: "finding/vulnerability",
		Severity: severityHigh, Result: resultFail, Scored: true, Description: "an overflow",
		Timestamp:  metav1.Timestamp{Seconds: 1_700_000_000},
		Properties: map[string]string{propertyID: id, "severity": "HIGH"},
	}
}

func TestDigest(t *testing.T) {
	t.Run("a sum does not depend on the order, and carries", func(t *testing.T) {
		r := require.New(t)
		a, b, c := resultDigest(new(result("1"))), resultDigest(new(result("2"))), resultDigest(new(result("3")))
		var forward, backward digest
		for _, d := range []digest{a, b, c} {
			forward.add(d)
		}
		for _, d := range []digest{c, b, a} {
			backward.add(d)
		}
		r.Equal(forward, backward)
		r.NotEqual(a, forward)

		ones := digest{}
		for i := range ones {
			ones[i] = 0xff
		}
		one := digest{}
		one[len(one)-1] = 1
		ones.add(one)
		r.Equal(digest{}, ones, "the sum is a number of 256 bits")

		// A carry out of the least significant word arrives in the next one.
		low := digest{}
		for i := len(low) - 8; i < len(low); i++ {
			low[i] = 0xff
		}
		low.add(one)
		carried := digest{}
		carried[len(carried)-9] = 1
		r.Equal(carried, low)
	})

	t.Run("is written and read as text", func(t *testing.T) {
		r := require.New(t)
		d := resultDigest(new(result("1")))
		parsed, ok := parseDigest(d.String())
		r.True(ok)
		r.Equal(d, parsed)
		r.Len(d.String(), 64)
		for _, text := range []string{"", "xyz", d.String()[:62], d.String() + "00"} {
			_, ok := parseDigest(text)
			r.False(ok, text)
		}
	})

	t.Run("everything a result says is part of its digest", func(t *testing.T) {
		base := result("1")
		changes := map[string]func(r *openreportsv1alpha1.ReportResult){
			"source":    func(r *openreportsv1alpha1.ReportResult) { r.Source = "grype" },
			"policy":    func(r *openreportsv1alpha1.ReportResult) { r.Policy = "CVE-2" },
			"rule":      func(r *openreportsv1alpha1.ReportResult) { r.Rule = "lib@1.0.1" },
			"category":  func(r *openreportsv1alpha1.ReportResult) { r.Category = "finding/license" },
			"severity":  func(r *openreportsv1alpha1.ReportResult) { r.Severity = severityLow },
			"result":    func(r *openreportsv1alpha1.ReportResult) { r.Result = resultSkip },
			"scored":    func(r *openreportsv1alpha1.ReportResult) { r.Scored = false },
			"message":   func(r *openreportsv1alpha1.ReportResult) { r.Description = "another one" },
			"timestamp": func(r *openreportsv1alpha1.ReportResult) { r.Timestamp.Seconds++ },
			"property": func(r *openreportsv1alpha1.ReportResult) {
				r.Properties = map[string]string{propertyID: "1", "severity": "LOW"}
			},
			"added property": func(r *openreportsv1alpha1.ReportResult) {
				r.Properties = map[string]string{propertyID: "1", "severity": "HIGH", "due_date": "2026-12-24"}
			},
			// Two fields that are written one after the other must not run into each other.
			"moved boundary": func(r *openreportsv1alpha1.ReportResult) { r.Source, r.Policy = "triv", "yCVE-1" },
		}
		for name, change := range changes {
			t.Run(name, func(t *testing.T) {
				other := result("1")
				change(&other)
				require.NotEqual(t, resultDigest(&base), resultDigest(&other))
			})
		}
		same := result("1")
		require.Equal(t, resultDigest(&base), resultDigest(&same))
	})

	t.Run("the digest of a report is that of its frame and of its results, whatever their order", func(t *testing.T) {
		r := require.New(t)
		report := &openreportsv1alpha1.Report{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "team-a", Name: "app-7-0",
				Labels:      map[string]string{labelPolicy: "app", labelChunk: "0"},
				Annotations: map[string]string{annotationComponent: "example.org/app"},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "delivery.ocm.software/v1alpha1", Kind: "ScanPolicy", Name: "app", UID: "uid-1",
					Controller: new(true), BlockOwnerDeletion: new(true),
				}},
			},
			Source:        reportSource,
			Scope:         &corev1.ObjectReference{Kind: "Component", Namespace: "team-a", Name: "app"},
			Configuration: &openreportsv1alpha1.ReportConfiguration{Limits: openreportsv1alpha1.Limits{MaxResults: 500}},
			Summary:       openreportsv1alpha1.ReportSummary{Pass: 1, Fail: 2},
			Results:       []openreportsv1alpha1.ReportResult{result("1"), result("2")},
		}
		whole := reportDigest(report)

		sum := frameDigest(report)
		sum.add(resultDigest(new(result("2"))))
		sum.add(resultDigest(new(result("1"))))
		r.Equal(sum, whole)

		// The annotation that holds the digest is no part of it; the counts that follow
		// from the results are not either.
		report.Annotations[annotationDigest] = whole.String()
		report.Summary.Fail = 7
		r.Equal(whole, reportDigest(report))

		frames := map[string]func(report *openreportsv1alpha1.Report){
			"name":  func(report *openreportsv1alpha1.Report) { report.Name = "app-7-1" },
			"label": func(report *openreportsv1alpha1.Report) { report.Labels[labelChunk] = "1" },
			"annotation": func(report *openreportsv1alpha1.Report) {
				report.Annotations[annotationComponent] = "example.org/other"
			},
			"owner":    func(report *openreportsv1alpha1.Report) { report.OwnerReferences[0].UID = "uid-2" },
			"no owner": func(report *openreportsv1alpha1.Report) { report.OwnerReferences = nil },
			"scope":    func(report *openreportsv1alpha1.Report) { report.Scope.Name = "other" },
			"no scope": func(report *openreportsv1alpha1.Report) { report.Scope = nil },
			"limit":    func(report *openreportsv1alpha1.Report) { report.Configuration.Limits.MaxResults = 100 },
			"passed":   func(report *openreportsv1alpha1.Report) { report.Summary.Pass = 2 },
			"source":   func(report *openreportsv1alpha1.Report) { report.Source = "other" },
		}
		for name, change := range frames {
			t.Run(name, func(t *testing.T) {
				other := report.DeepCopy()
				change(other)
				require.NotEqual(t, whole, reportDigest(other))
			})
		}
	})
}

func TestSortResults(t *testing.T) {
	entry := func(outcome openreportsv1alpha1.Result, severity openreportsv1alpha1.ResultSeverity, source, policy, id string) openreportsv1alpha1.ReportResult {
		return openreportsv1alpha1.ReportResult{Result: outcome, Severity: severity, Source: source, Policy: policy, Properties: map[string]string{propertyID: id}}
	}
	sorted := []openreportsv1alpha1.ReportResult{
		entry(resultError, severityHigh, "trivy", "scan", "scan:trivy"),
		entry(resultFail, severityCritical, "trivy", "CVE-2", "2"),
		entry(resultFail, severityHigh, "grype", "CVE-1", "5"),
		entry(resultFail, severityHigh, "trivy", "CVE-1", "1"),
		entry(resultFail, severityHigh, "trivy", "CVE-1", "3"),
		entry(resultFail, severityLow, "trivy", "CVE-0", "4"),
		entry(resultSkip, severityInfo, "trivy", "CVE-9", "6"),
	}
	shuffled := []openreportsv1alpha1.ReportResult{sorted[5], sorted[2], sorted[6], sorted[4], sorted[0], sorted[3], sorted[1]}
	sortResults(shuffled)
	require.Equal(t, sorted, shuffled)

	require.Equal(t, openreportsv1alpha1.ReportSummary{Pass: 2, Fail: 5, Skip: 1, Error: 1}, summarise(sorted, 2))
}
