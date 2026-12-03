package scanpolicy

import (
	"bytes"
	"cmp"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"time"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// fakeService is the part of the Open Delivery Gear service the controller talks to,
// implemented on the generated server interface so that requests and answers have the
// shapes of the contract: bodies decoded strictly with encoding/json/v2, answers encoded
// with the options of the repository. An operation it does not implement panics.
//
// It behaves as the contract says where the controller depends on it: a put of what is
// stored changes nothing, a tenant never changes, a cluster UID is kept and another one
// refused, a changed spec counts the generation up and is expanded later, a summary
// revision is assigned whenever a summary, a last error or the expanded generation
// changes, a deleted policy is no longer listed, and the list is ordered by revision and
// paged. What the controller reads to publish reports (resource reports, findings,
// scanners) is in fake_reports_test.go.
type fakeService struct {
	odgv2.ServerInterface

	mu       sync.Mutex
	policies map[string]*odgv2.ScanPolicy
	revision int64
	// pageSize caps the size of a page below what a request asks for.
	pageSize int
	// failures are the errors put and delete answer for an id instead of doing anything.
	failures map[string]failed
	// unavailable makes every list fail.
	unavailable bool

	// afterList runs after a list was answered, while the fake is locked: what the
	// service does between two pages of a poll.
	afterList func(call listCall)

	puts    []putCall
	gets    []string
	deletes []string
	lists   []listCall

	// reporting is what the fake answers about resources, findings and scanners.
	reporting reporting
}

// failed is an error the fake is told to answer.
type failed struct {
	status int
	body   odgv2.Error
}

type putCall struct {
	ID      string
	Request odgv2.PutScanPolicyRequest
	At      time.Time
}

type listCall struct {
	OriginCluster string
	SinceRevision int64
	PageToken     string
}

// newFakeService starts the fake and returns it with a client of it. stop closes the
// server; it must run after everything that still calls it.
func newFakeService() (fake *fakeService, client odgv2.ClientWithResponsesInterface, stop func(), err error) {
	fake = &fakeService{policies: map[string]*odgv2.ScanPolicy{}, failures: map[string]failed{}, reporting: newReporting()}
	server := httptest.NewServer(odgv2.HandlerWithOptions(fake, odgv2.StdHTTPServerOptions{
		ErrorHandlerFunc: func(w http.ResponseWriter, _ *http.Request, err error) {
			answer(w, http.StatusBadRequest, failure(odgv2.ErrorCodeInvalidArgument, err.Error()))
		},
	}))
	client, err = odgv2.NewClientWithResponses(server.URL)
	if err != nil {
		server.Close()
		return nil, nil, nil, err
	}
	return fake, client, server.Close, nil
}

func failure(code odgv2.ErrorCode, message string) odgv2.Error {
	return odgv2.Error{Error: odgv2.ErrorDetail{Code: code, Message: message}}
}

func answer(w http.ResponseWriter, status int, value any) {
	data, err := json.Marshal(value, runtime.JSONOptions)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

// statusOf is the HTTP status the contract gives an error code.
func statusOf(code odgv2.ErrorCode) int {
	switch code {
	case odgv2.ErrorCodeInvalidArgument:
		return http.StatusBadRequest
	case odgv2.ErrorCodeUnauthenticated:
		return http.StatusUnauthorized
	case odgv2.ErrorCodePermissionDenied:
		return http.StatusForbidden
	case odgv2.ErrorCodeNotFound:
		return http.StatusNotFound
	case odgv2.ErrorCodeConflict:
		return http.StatusConflict
	case odgv2.ErrorCodeRepositoryNotAllowed:
		return http.StatusUnprocessableEntity
	default:
		return http.StatusInternalServerError
	}
}

func (f *fakeService) PutScanPolicy(w http.ResponseWriter, r *http.Request, id odgv2.ScanPolicyID) {
	var request odgv2.PutScanPolicyRequest
	if err := json.UnmarshalRead(r.Body, &request, json.RejectUnknownMembers(true)); err != nil {
		answer(w, http.StatusBadRequest, failure(odgv2.ErrorCodeInvalidArgument, err.Error()))
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.puts = append(f.puts, putCall{ID: id, Request: request, At: time.Now()})
	if failed, ok := f.failures[id]; ok {
		answer(w, failed.status, failed.body)
		return
	}

	now := time.Now().UTC()
	policy, ok := f.policies[id]
	switch {
	case !ok:
		policy = &odgv2.ScanPolicy{ID: id, Tenant: request.Tenant, Origin: request.Origin, Spec: request.Spec, Generation: 1, CreatedAt: now, UpdatedAt: now}
		f.policies[id] = policy
	case policy.Tenant != request.Tenant:
		answer(w, http.StatusConflict, failure(odgv2.ErrorCodeConflict, fmt.Sprintf("scan policy %s belongs to tenant %q", id, policy.Tenant)))
		return
	case policy.Origin.ClusterUID != "" && request.Origin.ClusterUID != "" && policy.Origin.ClusterUID != request.Origin.ClusterUID:
		answer(w, http.StatusConflict, failure(odgv2.ErrorCodeConflict, fmt.Sprintf("scan policy %s is mirrored from another cluster with the cluster id %q", id, policy.Origin.Cluster)))
		return
	default:
		// A put that names no cluster UID keeps the stored one.
		if request.Origin.ClusterUID == "" {
			request.Origin.ClusterUID = policy.Origin.ClusterUID
		}
		if policy.DeletedAt != nil || !samePut(policy, &request) {
			policy.Spec, policy.Origin, policy.DeletedAt = request.Spec, request.Origin, nil
			policy.Generation++
			policy.UpdatedAt = now
		}
	}
	answer(w, http.StatusOK, policy)
}

// samePut compares what a put changes in the one form the generated types give it.
func samePut(policy *odgv2.ScanPolicy, request *odgv2.PutScanPolicyRequest) bool {
	stored, err := json.Marshal(odgv2.PutScanPolicyRequest{Origin: policy.Origin, Spec: policy.Spec}, runtime.JSONOptions)
	if err != nil {
		return false
	}
	given, err := json.Marshal(odgv2.PutScanPolicyRequest{Origin: request.Origin, Spec: request.Spec}, runtime.JSONOptions)
	if err != nil {
		return false
	}
	return bytes.Equal(stored, given)
}

func (f *fakeService) GetScanPolicy(w http.ResponseWriter, _ *http.Request, id odgv2.ScanPolicyID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gets = append(f.gets, id)
	policy, ok := f.policies[id]
	if !ok {
		answer(w, http.StatusNotFound, failure(odgv2.ErrorCodeNotFound, "no scan policy "+id))
		return
	}
	answer(w, http.StatusOK, policy)
}

func (f *fakeService) DeleteScanPolicy(w http.ResponseWriter, _ *http.Request, id odgv2.ScanPolicyID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletes = append(f.deletes, id)
	if failed, ok := f.failures[id]; ok {
		answer(w, failed.status, failed.body)
		return
	}
	policy, ok := f.policies[id]
	if !ok {
		answer(w, http.StatusNotFound, failure(odgv2.ErrorCodeNotFound, "no scan policy "+id))
		return
	}
	if policy.DeletedAt == nil {
		policy.DeletedAt = new(time.Now().UTC())
	}
	w.WriteHeader(http.StatusNoContent)
}

func (f *fakeService) ListScanPolicies(w http.ResponseWriter, _ *http.Request, params odgv2.ListScanPoliciesParams) {
	f.mu.Lock()
	defer f.mu.Unlock()

	call := listCall{}
	if params.OriginCluster != nil {
		call.OriginCluster = *params.OriginCluster
	}
	if params.SinceRevision != nil {
		call.SinceRevision = *params.SinceRevision
	}
	if params.PageToken != nil {
		call.PageToken = *params.PageToken
	}
	f.lists = append(f.lists, call)
	if f.unavailable {
		answer(w, http.StatusInternalServerError, failure(odgv2.ErrorCodeInternal, "the database is away"))
		return
	}

	var matching []odgv2.ScanPolicy
	for _, policy := range f.policies {
		if policy.DeletedAt != nil || policy.SummaryRevision <= call.SinceRevision {
			continue
		}
		if params.OriginCluster != nil && policy.Origin.Cluster != call.OriginCluster {
			continue
		}
		matching = append(matching, *policy)
	}
	slices.SortFunc(matching, func(a, b odgv2.ScanPolicy) int {
		return cmp.Or(cmp.Compare(a.SummaryRevision, b.SummaryRevision), cmp.Compare(a.ID, b.ID))
	})

	// The token is the revision the page starts after: a page is cut by key, as the
	// service does, so that a policy that changes while it is listed is not lost.
	after := int64(-1)
	if call.PageToken != "" {
		parsed, err := strconv.ParseInt(call.PageToken, 10, 64)
		if err != nil {
			answer(w, http.StatusBadRequest, failure(odgv2.ErrorCodeInvalidArgument, "invalid page_token"))
			return
		}
		after = parsed
	}
	matching = slices.DeleteFunc(matching, func(policy odgv2.ScanPolicy) bool { return policy.SummaryRevision <= after })

	size := 50
	if params.PageSize != nil {
		size = *params.PageSize
	}
	if f.pageSize > 0 {
		size = min(size, f.pageSize)
	}
	list := odgv2.ScanPolicyList{Policies: []odgv2.ScanPolicy{}}
	if len(matching) > size {
		matching = matching[:size]
		list.NextPageToken = strconv.FormatInt(matching[size-1].SummaryRevision, 10)
	}
	list.Policies = append(list.Policies, matching...)
	answer(w, http.StatusOK, list)
	if f.afterList != nil {
		f.afterList(call)
	}
}

// change changes a stored policy as the scheduler of the service does, and assigns it
// the next summary revision.
func (f *fakeService) change(id string, change func(policy *odgv2.ScanPolicy)) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	policy, ok := f.policies[id]
	if !ok {
		panic("no scan policy " + id)
	}
	change(policy)
	f.revision++
	policy.SummaryRevision = f.revision
	return f.revision
}

// expanded returns a change that records a successful expansion with the given summary.
func expanded(summary odgv2.PolicySummary) func(policy *odgv2.ScanPolicy) {
	if summary.Findings == nil {
		summary.Findings = []odgv2.FindingSummary{}
	}
	if summary.Versions == nil {
		summary.Versions = []odgv2.VersionSummary{}
	}
	return func(policy *odgv2.ScanPolicy) {
		if policy.LastExpandedAt == nil {
			policy.LastExpandedAt = new(time.Now().UTC())
		}
		policy.LastError = ""
		policy.ExpandedGeneration = policy.Generation
		policy.SummaryGeneration = policy.Generation
		policy.Summary = &summary
	}
}

// resolved returns a change that records a successful expansion and no summary of it:
// the state between the end of an expansion and the summariser, in which the summary
// still counts what the spec before selected.
func resolved() func(policy *odgv2.ScanPolicy) {
	return func(policy *odgv2.ScanPolicy) {
		if policy.LastExpandedAt == nil {
			policy.LastExpandedAt = new(time.Now().UTC())
		}
		policy.LastError = ""
		policy.ExpandedGeneration = policy.Generation
	}
}

// add stores a policy as if another client had put it.
func (f *fakeService) add(policy odgv2.ScanPolicy) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revision++
	policy.SummaryRevision = f.revision
	f.policies[policy.ID] = &policy
}

// forget removes a policy without a trace, as if it had never been put.
func (f *fakeService) forget(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.policies, id)
}

func (f *fakeService) fail(id string, code odgv2.ErrorCode, message string) {
	f.failWith(id, statusOf(code), code, message)
}

// failWith makes put and delete of an id answer an error with the given status.
func (f *fakeService) failWith(id string, status int, code odgv2.ErrorCode, message string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failures[id] = failed{status: status, body: failure(code, message)}
}

func (f *fakeService) heal(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.failures, id)
}

func (f *fakeService) setUnavailable(unavailable bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unavailable = unavailable
}

func (f *fakeService) setPageSize(size int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pageSize = size
}

// stored returns a copy of a stored policy.
func (f *fakeService) stored(id string) (odgv2.ScanPolicy, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	policy, ok := f.policies[id]
	if !ok {
		return odgv2.ScanPolicy{}, false
	}
	return *policy, true
}

// putsOf returns the puts of a policy in the order they arrived.
func (f *fakeService) putsOf(id string) []putCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var calls []putCall
	for _, call := range f.puts {
		if call.ID == id {
			calls = append(calls, call)
		}
	}
	return calls
}

// deletesOf returns how often a policy was asked to be deleted.
func (f *fakeService) deletesOf(id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, deleted := range f.deletes {
		if deleted == id {
			n++
		}
	}
	return n
}

// getsOf returns how often a policy was asked for.
func (f *fakeService) getsOf(id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, got := range f.gets {
		if got == id {
			n++
		}
	}
	return n
}

// bump assigns a stored policy the next summary revision. It is for hooks, which run
// while the fake is locked.
func (f *fakeService) bump(id string) int64 {
	f.revision++
	f.policies[id].SummaryRevision = f.revision
	return f.revision
}

// listed returns the list requests so far.
func (f *fakeService) listed() []listCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.lists)
}
