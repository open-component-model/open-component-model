package dispatch

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/service"
)

func TestWritebackChunks(t *testing.T) {
	states := func(count int, data string) []store.PendingWriteback {
		pending := make([]store.PendingWriteback, count)
		for i := range pending {
			pending[i] = store.PendingWriteback{FindingID: int64(i + 1), Data: []byte(data), Status: "NOT_AFFECTED", Comment: "[ODG] decided"}
		}
		return pending
	}
	sizes := func(chunks [][]store.PendingWriteback) []int {
		lengths := make([]int, len(chunks))
		for i := range chunks {
			lengths[i] = len(chunks[i])
		}
		return lengths
	}
	// A megabyte and a half of data per state: two of them weigh less than what goes
	// into a request, three weigh more.
	const heavy = 3 << 19
	require.Greater(t, 3*heavy, maxWritebackBytes)
	require.Less(t, 2*(heavy+1024), maxWritebackBytes)

	for name, tc := range map[string]struct {
		pending []store.PendingWriteback
		want    []int
	}{
		"nothing":                      {nil, []int{}},
		"one state":                    {states(1, `{}`), []int{1}},
		"as many as one request takes": {states(service.MaxAssessments, `{}`), []int{service.MaxAssessments}},
		"one more":                     {states(service.MaxAssessments+1, `{}`), []int{service.MaxAssessments, 1}},
		"several requests":             {states(2*service.MaxAssessments+7, `{}`), []int{service.MaxAssessments, service.MaxAssessments, 7}},
		"states that weigh much go into more requests": {states(7, strings.Repeat("x", heavy)), []int{2, 2, 2, 1}},
		"a state that weighs more than a request goes alone": {
			append(states(2, strings.Repeat("x", maxWritebackBytes)), states(2, `{}`)...), []int{1, 1, 2},
		},
	} {
		t.Run(name, func(t *testing.T) {
			chunks := writebackChunks(tc.pending)
			assert.Equal(t, tc.want, sizes(chunks))
			// Every state is in exactly one request, in the order it was read.
			next := int64(0)
			for _, chunk := range chunks {
				for i := range chunk {
					if chunk[i].FindingID == 1 {
						next = 0
					}
					next++
					assert.Equal(t, next, chunk[i].FindingID)
				}
			}
		})
	}
}

// What an error of a write-back means for its task, as far as classify decides it. That
// a scanner writes nothing back (scan.ErrUnsupported, the answer 404) is asked before:
// see settle.
func TestClassifyWriteback(t *testing.T) {
	answer := func(status int) error {
		return fmt.Errorf("write assessments back: %w", &service.Error{Status: status, Code: "x"})
	}
	for name, tc := range map[string]struct {
		err  error
		want disposition
	}{
		"the source did not take every state":            {fmt.Errorf("%w: 1 of 2 states", errStatesFailed), retry},
		"the scanner failed":                             {answer(http.StatusInternalServerError), retry},
		"the scanner is busy":                            {answer(http.StatusTooManyRequests), busy},
		"the scanner stopped being ready":                {answer(http.StatusServiceUnavailable), busy},
		"the scanner did not answer":                     {fmt.Errorf("write assessments back: %w", service.ErrNoAnswer), busy},
		"the scanner cannot write for the artifact":      {fmt.Errorf("%w: %w", errNotWritable, answer(http.StatusUnprocessableEntity)), permanent},
		"the outcomes could not be recorded":             {fmt.Errorf("recording what was written back: %w", assert.AnError), retry},
		"a scanner in the process that is not ready":     {fmt.Errorf("%w: not connected", scan.ErrNotReady), busy},
		"a scanner in the process whose source is busy":  {fmt.Errorf("%w: rate limited", scan.ErrBusy), busy},
		"the write did not finish in the scanner's time": {fmt.Errorf("the write did not finish: %w", assert.AnError), retry},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, classify(tc.err))
		})
	}
}

func TestScans(t *testing.T) {
	artifact, resource := int64(1), int64(2)
	for name, tc := range map[string]struct {
		task store.Task
		want bool
	}{
		"a content task":    {store.Task{Kind: store.TaskContent, ArtifactID: &artifact}, true},
		"a match task":      {store.Task{Kind: store.TaskMatch, ArtifactID: &artifact}, true},
		"a resolve task":    {store.Task{Kind: store.TaskResolve, ResourceID: &resource}, false},
		"a write-back task": {store.Task{Kind: store.TaskWriteback, ArtifactID: &artifact}, false},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, scans(&tc.task))
		})
	}
}
