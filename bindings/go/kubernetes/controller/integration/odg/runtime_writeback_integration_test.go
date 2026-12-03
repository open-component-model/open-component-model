package odg_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/dispatch"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/server"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/telemetry"
	"ocm.software/open-component-model/bindings/go/scan"
	scanservice "ocm.software/open-component-model/bindings/go/scan/service"
	"ocm.software/open-component-model/bindings/go/triage"
)

const (
	// rtWriter is the scanner of the write-back tests: it scans content, and its source
	// keeps a triage state per finding that it can be asked to set. It has the name of
	// a source the built-in triage policy knows the statuses of.
	rtWriter = "blackduck"
	// rtOpen and rtDecided are the statuses of that source for a finding nobody
	// decided about and for one that every usage of its artifact rescored to NONE.
	rtOpen    = "NEW"
	rtDecided = "NOT_AFFECTED"
	// rtNeutral is the comment of a decision that more than one rescoring makes.
	rtNeutral = scan.WrittenAssessmentPrefix + " decided in Open Delivery Gear"
	// rtRetryBackoff is the base of the wait between two attempts of a task in these
	// tests: long enough that no test ever waits it out. A test that wants the next
	// attempt lets the time pass (rtWriting.due), or changes what is to be written.
	rtRetryBackoff = 10 * time.Minute
	// rtShortQuiet is for how long a test looks at something that must not happen
	// where it does so often.
	rtShortQuiet = 400 * time.Millisecond

	rtMetricWritebacks        = "ocm_system_ocm_k8s_toolkit_source_writebacks_total"
	rtMetricWritebacksPending = "ocm_system_ocm_k8s_toolkit_source_writebacks_pending"
	rtMetricTasks             = "ocm_system_ocm_k8s_toolkit_scan_tasks"
	rtMetricReleases          = "ocm_system_ocm_k8s_toolkit_scan_task_releases_total"
)

// rtWritebackEntry is a triage.config.ocm.software that proposes the built-in policy
// with decisions written back to the source of rtWriter: a finding that is rescored to
// NONE in every usage of its artifact is NOT_AFFECTED there.
func rtWritebackEntry() entry {
	return entry{"type": "triage.config.ocm.software/v1alpha1", "writeback": []any{entry{
		"source": rtWriter, "open": rtOpen, "statuses": entry{"NONE": rtDecided},
	}}}
}

// rtWritebackDispatcher are the waits of the dispatcher of the write-back tests: the
// short ones of every test, and a wait between two attempts that no test waits out.
func rtWritebackDispatcher() dispatch.Options {
	o := rtQuickDispatcher
	o.RetryBackoff = rtRetryBackoff
	return o
}

// rtState is the triage state a source holds for a finding.
type rtState struct{ status, comment string }

// rtDecision is one state a scanner was asked to write.
type rtDecision struct {
	cve string
	rtState
}

// rtWrite is one request to write states.
type rtWrite struct {
	resource  scan.Resource
	decisions []rtDecision
}

// rtAnswer answers a request to write states in place of the source.
type rtAnswer func(decisions []rtDecision) ([]scan.AssessmentResult, error)

// rtWriting is a scanner whose source keeps a triage state per finding and sets it when
// asked (scan.AssessmentWriter). It reports the same vulnerabilities for everything,
// each with the state its source holds, and remembers what it was asked to write.
type rtWriting struct {
	*rtStub

	state sync.Mutex
	// held is what the source holds, by the id of the vulnerability; without an entry
	// it holds the open state.
	held map[string]rtState
	// lost are the vulnerabilities the source has no finding for when it is asked to
	// write (it reports them all the same).
	lost map[string]bool
	// script answers the next requests in place of the source, one each.
	script []rtAnswer
	writes []rtWrite
	// taken is how many of the writes a test has looked at.
	taken int

	// refusing makes the service of the scanner answer that it writes nothing back,
	// although it declares that it does; refused counts those answers.
	refusing atomic.Bool
	refused  atomic.Int64
}

var _ scan.AssessmentWriter = (*rtWriting)(nil)

// rtNewWriting serves a scanner with the given name that reports the given
// vulnerabilities for everything, takes an inventory of content and writes triage
// states back.
func rtNewWriting(t *testing.T, name string, cves ...string) *rtWriting {
	t.Helper()
	w := &rtWriting{held: map[string]rtState{}, lost: map[string]bool{}}
	w.rtStub = &rtStub{
		capabilities: scan.Capabilities{
			Name: name, Version: "1.0.0", FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability}, Writeback: true,
		},
		inventory: true,
		findings: func(scan.Request, string) []scan.VulnerabilityFinding {
			w.state.Lock()
			defer w.state.Unlock()
			findings := make([]scan.VulnerabilityFinding, 0, len(cves))
			for _, cve := range cves {
				finding := rtCritical(cve)
				held := w.holds(cve)
				finding.Assessment = &scan.SourceAssessment{
					Status: held.status, Comment: held.comment, Raw: []byte(`{}`),
					// What was written through the scanner is told from what a person set.
					Automated: strings.HasPrefix(held.comment, scan.WrittenAssessmentPrefix),
				}
				findings = append(findings, finding)
			}
			return findings
		},
	}
	handler := scanservice.NewHandler(w, 64, t.TempDir(), scanservice.WithRouteMiddleware(telemetry.Route))
	served := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if w.refusing.Load() && r.Method == http.MethodPut && r.URL.Path == "/v1/assessments" {
			_, _ = io.Copy(io.Discard, r.Body)
			w.refused.Add(1)
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(rw, `{"error":{"code":"not_found","message":"the scanner writes no assessments back"}}`)
			return
		}
		handler.ServeHTTP(rw, r)
	}))
	t.Cleanup(served.Close)
	w.URL = served.URL
	return w
}

// holds returns what the source holds for a vulnerability. The caller holds the lock.
func (w *rtWriting) holds(cve string) rtState {
	if held, ok := w.held[cve]; ok {
		return held
	}
	return rtState{status: rtOpen}
}

func (w *rtWriting) WriteAssessments(_ context.Context, resource scan.Resource, decisions []scan.AssessmentDecision) ([]scan.AssessmentResult, error) {
	asked := make([]rtDecision, len(decisions))
	for i, decision := range decisions {
		var finding struct {
			CVE string `json:"cve"`
		}
		if err := json.Unmarshal(decision.Data, &finding); err != nil || finding.CVE == "" {
			return nil, fmt.Errorf("decision %d names no vulnerability: %s", i, decision.Data)
		}
		asked[i] = rtDecision{cve: finding.CVE, rtState: rtState{status: decision.Status, comment: decision.Comment}}
	}
	w.state.Lock()
	defer w.state.Unlock()
	w.writes = append(w.writes, rtWrite{resource: resource, decisions: asked})
	if len(w.script) > 0 {
		answer := w.script[0]
		w.script = w.script[1:]
		return answer(asked)
	}
	results := make([]scan.AssessmentResult, len(asked))
	for i, decision := range asked {
		switch {
		case w.lost[decision.cve]:
			results[i] = scan.AssessmentResult{Outcome: scan.AssessmentNotFound, Message: "the source holds no such finding"}
		case w.holds(decision.cve) == decision.rtState:
			results[i] = scan.AssessmentResult{Outcome: scan.AssessmentUnchanged}
		default:
			w.held[decision.cve] = decision.rtState
			results[i] = scan.AssessmentResult{Outcome: scan.AssessmentWritten}
		}
	}
	return results, nil
}

// next makes the scanner answer its next requests to write with the given answers, one
// each, before its source answers again.
func (w *rtWriting) next(answers ...rtAnswer) {
	w.state.Lock()
	defer w.state.Unlock()
	w.script = append(w.script, answers...)
}

// rtRefusedStates answers that the source did not take any of the states.
func rtRefusedStates(message string) rtAnswer {
	return func(decisions []rtDecision) ([]scan.AssessmentResult, error) {
		results := make([]scan.AssessmentResult, len(decisions))
		for i := range results {
			results[i] = scan.AssessmentResult{Outcome: scan.AssessmentFailed, Message: message}
		}
		return results, nil
	}
}

// rtFailedRequest answers a request to write with an error.
func rtFailedRequest(err error) rtAnswer {
	return func([]rtDecision) ([]scan.AssessmentResult, error) { return nil, err }
}

// set makes the source hold a state that nobody wrote through the scanner: what a
// person does at the source.
func (w *rtWriting) set(cve, status, comment string) {
	w.state.Lock()
	defer w.state.Unlock()
	w.held[cve] = rtState{status: status, comment: comment}
}

// lose makes the source hold no finding for a vulnerability any more.
func (w *rtWriting) lose(cve string) {
	w.state.Lock()
	defer w.state.Unlock()
	w.lost[cve] = true
}

// asked returns how often the scanner was asked to write so far.
func (w *rtWriting) asked() int {
	w.state.Lock()
	defer w.state.Unlock()
	return len(w.writes)
}

// take waits until the scanner was asked to write the given number of times since the
// last call, and returns those requests.
func (w *rtWriting) take(t *testing.T, count int) []rtWrite {
	t.Helper()
	w.state.Lock()
	from := w.taken
	w.state.Unlock()
	eventually(t, func(c *assert.CollectT) {
		assert.GreaterOrEqual(c, w.asked(), from+count)
	}, "the scanner was not asked to write")
	w.state.Lock()
	defer w.state.Unlock()
	require.Len(t, w.writes, from+count, "the scanner was asked to write more often than that")
	w.taken = from + count
	return slices.Clone(w.writes[from:])
}

// quiet looks at the scanner for a while: it is not asked to write.
func (w *rtWriting) quiet(t *testing.T, why string) {
	t.Helper()
	before := w.asked()
	require.Never(t, func() bool { return w.asked() != before }, rtShortQuiet, 20*time.Millisecond, why)
	w.state.Lock()
	defer w.state.Unlock()
	require.Len(t, w.writes, w.taken, "a request to write nobody looked at")
}

// rtWritebackEnv is what the write-back tests work with: a database, a component whose
// one resource every scan policy of the tests selects, and the scanner that writes back.
type rtWritebackEnv struct {
	t      *testing.T
	db     *storetest.DB
	drive  rtStoreDriver
	source *rtWriting
	spec   odgv2.ScanPolicySpec
	digest string
	// running is the service that runs at present, api its API.
	running *service
	api     *odgv2.ClientWithResponses
}

func rtNewWritebackEnv(t *testing.T, cves ...string) *rtWritebackEnv {
	t.Helper()
	env := &rtWritebackEnv{t: t, db: storetest.New(t)}
	env.drive = rtStoreDriver{env.db}
	publisher, repository := rtNewArchivePublisher(t)
	published := publisher.component(rtAppComponent, "1.0.0").blob("img", "the image of 1.0.0", true)
	published.publish()
	env.digest = published.digestOf("img")
	env.spec = rtPolicySpec(repository, rtAppComponent, nil)
	env.source = rtNewWriting(t, rtWriter, cves...)
	return env
}

// start runs the service with every role, with the scanner as a scan.config.ocm.software
// entry that enables write-back or does not, and the given further entries.
func (env *rtWritebackEnv) start(writeback bool, entries ...entry) {
	env.t.Helper()
	entries = append(entries, rtScanEntry(nil, rtScannerEntry(rtWriter, env.source.URL, entry{"writeback": writeback})))
	env.running = rtStartScanning(env.t, env.db, rtQuickScheduler, rtWritebackDispatcher(), []string{"api", "scheduler", "dispatcher"}, entries...)
	api, err := odgv2.NewClientWithResponses(env.running.URL)
	require.NoError(env.t, err)
	env.api = api
	// The service has asked the scanner and recorded whether decisions are written
	// back through it.
	eventually(env.t, func(c *assert.CollectT) {
		recorded, err := env.db.Store.ScannerWriteback(context.WithoutCancel(env.t.Context()), rtWriter)
		require.NoError(c, err)
		assert.Equal(c, writeback, recorded)
	}, "whether decisions are written back through the scanner was not recorded")
}

// stop ends the service that runs.
func (env *rtWritebackEnv) stop() {
	env.t.Helper()
	require.NoError(env.t, env.running.shutdown())
}

// policy puts a scan policy of a tenant for the component and waits until its usage is
// linked and nothing is left to scan.
func (env *rtWritebackEnv) policy(tenant string) string {
	env.t.Helper()
	id := tenant + ".app"
	env.drive.putPolicy(env.t, id, tenant, env.spec)
	eventually(env.t, func(c *assert.CollectT) {
		linked, err := rtCountRows(env.db, `SELECT count(*) FROM resources WHERE tenant = $1 AND artifact_id IS NOT NULL`, tenant)
		require.NoError(c, err)
		assert.Equal(c, 1, linked)
	}, "the usage of "+tenant+" was not linked")
	env.settled()
	return id
}

// settled waits until no scan is left to do, the scan that reads back what was written
// included. Tasks that failed, and write-back tasks that wait for their next attempt,
// are left where they are.
func (env *rtWritebackEnv) settled() {
	env.t.Helper()
	eventually(env.t, func(c *assert.CollectT) {
		open, err := rtCountRows(env.db, `SELECT count(*) FROM scan_tasks WHERE state <> 'failed' AND NOT (kind = 'writeback' AND state = 'pending' AND not_before > now())`)
		require.NoError(c, err)
		assert.Zero(c, open)
	}, "the queue was not worked off")
}

// decide rescores a vulnerability of the resource to NONE: for the usages of one
// tenant, or with an empty tenant for those of every tenant. It returns the id of the
// rescoring.
func (env *rtWritebackEnv) decide(tenant, cve string, scope triage.Scope, comment string) string {
	env.t.Helper()
	created, err := env.db.Store.CreateRescoring(env.t.Context(), store.NewRescoring{
		Tenant: tenant, FindingType: scan.FindingTypeVulnerability,
		Selector: map[string]any{"package_name": "openssl", "cve": cve},
		Scope:    triage.ScopeFor(rtUsage("1.0.0", "img"), scope), Severity: "NONE", Comment: comment,
	})
	require.NoError(env.t, err)
	return created.ID
}

// own is the comment of a decision that one rescoring makes for every usage.
func rtOwnComment(rescoring, comment string) string {
	return scan.WrittenAssessmentPrefix + " rescoring " + rescoring + ": " + comment
}

// finding returns a vulnerability of the scanner as the API shows it in the usage of
// the first tenant.
func (env *rtWritebackEnv) finding(c *assert.CollectT, cve string) odgv2.Finding {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	answer, err := env.api.QueryFindingsWithResponse(ctx, odgv2.QueryFindingsRequest{PolicyID: "team-a.app", Datasources: []string{rtWriter}})
	require.NoError(c, err)
	require.Equal(c, http.StatusOK, answer.StatusCode(), "%s", answer.Body)
	for _, finding := range answer.JSON200.Findings {
		if strings.HasSuffix(finding.Key, "|"+cve) {
			return finding
		}
	}
	require.Fail(c, "the API shows no finding "+cve)
	return odgv2.Finding{}
}

// shown waits until the API shows what the source of a finding is to hold and what was
// written there, and what the source says about it, and returns the finding.
func (env *rtWritebackEnv) shown(cve, desired, written string, external rtState) odgv2.Finding {
	env.t.Helper()
	var finding odgv2.Finding
	eventually(env.t, func(c *assert.CollectT) {
		finding = env.finding(c, cve)
		require.NotNil(c, finding.SourceWriteback)
		assert.Equal(c, desired, finding.SourceWriteback.DesiredStatus)
		if written == "" {
			assert.Nil(c, finding.SourceWriteback.WrittenStatus)
			assert.Nil(c, finding.SourceWriteback.WrittenAt)
		} else {
			require.NotNil(c, finding.SourceWriteback.WrittenStatus)
			assert.Equal(c, written, *finding.SourceWriteback.WrittenStatus)
			assert.NotNil(c, finding.SourceWriteback.WrittenAt)
		}
		require.NotNil(c, finding.ExternalAssessment)
		assert.Equal(c, external.status, finding.ExternalAssessment.Status)
		assert.Equal(c, external.comment, finding.ExternalAssessment.Comment)
	}, "the API does not show the state of "+cve)
	return finding
}

// tasks returns the tasks of the write-back lane.
func (env *rtWritebackEnv) tasks() []store.Task {
	env.t.Helper()
	tasks, next, err := env.db.Store.ListTasks(env.t.Context(), store.TaskFilter{Visible: store.AllTenants(), Kind: store.TaskWriteback}, store.Page{Size: store.MaxPageSize})
	require.NoError(env.t, err)
	require.Empty(env.t, next)
	return tasks
}

// waiting waits until the one write-back task waits for its next attempt after the
// given number of attempts, and returns it.
func (env *rtWritebackEnv) waiting(attempts int) store.Task {
	env.t.Helper()
	var task store.Task
	eventually(env.t, func(c *assert.CollectT) {
		tasks, _, err := env.db.Store.ListTasks(context.WithoutCancel(env.t.Context()), store.TaskFilter{Visible: store.AllTenants(), Kind: store.TaskWriteback}, store.Page{})
		require.NoError(c, err)
		require.Len(c, tasks, 1)
		task = tasks[0]
		assert.Equal(c, store.TaskPending, task.State)
		assert.Equal(c, attempts, task.Attempts)
	}, "the write-back task does not wait for its next attempt")
	return task
}

// delay returns for how long the write-back task still waits, by the clock of the
// database.
func (env *rtWritebackEnv) delay() time.Duration {
	env.t.Helper()
	seconds := storetest.Value[float64](env.t, env.db, `SELECT EXTRACT(EPOCH FROM not_before - now())::float8 FROM scan_tasks WHERE kind = 'writeback'`)
	return time.Duration(seconds * float64(time.Second))
}

// due makes the write-back task due, as the passing of its delay would.
func (env *rtWritebackEnv) due() {
	env.t.Helper()
	env.db.Exec(env.t, `UPDATE scan_tasks SET not_before = now() - interval '1 minute' WHERE kind = 'writeback' AND state = 'pending'`)
}

// metric returns a sample of the service that runs, zero while there is none.
func (env *rtWritebackEnv) metric(name string, labels ...string) float64 {
	env.t.Helper()
	value, _ := env.running.rtMetric(name, labels...)
	return value
}

// scanners returns the scanner of the tests as the API lists it.
func (env *rtWritebackEnv) scanner() odgv2.Scanner {
	env.t.Helper()
	listed, err := env.api.ListScannersWithResponse(env.t.Context())
	require.NoError(env.t, err)
	require.Equal(env.t, http.StatusOK, listed.StatusCode(), "%s", listed.Body)
	require.Len(env.t, listed.JSON200.Scanners, 1)
	return listed.JSON200.Scanners[0]
}

// rereads returns how often the artifact was read again from the scanner because
// something had been written.
func (env *rtWritebackEnv) rereads() int {
	env.t.Helper()
	return rtCount(env.t, env.db, `SELECT count(*) FROM scans WHERE scanner = $1 AND kind = 'match' AND cause = $2 AND status = 'succeeded'`, rtWriter, store.CauseWriteback)
}

// Test_Integration_Writeback runs the service with a scanner that writes triage
// decisions back to its source, end to end: the dispatcher of the binary works off the
// write-back lane against a scanner that is served through the handler of the scanner
// contract.
//
// It pins what reaches the source and when. A decision is written only when it holds
// for every usage of the artifact, of every tenant, and is taken back when it no
// longer does; it carries the comment of the rescoring only when one rescoring made
// it. What was written is read back, shown and in the history. Only a change of what
// the source is to hold is written: not what a person changed there. A finding the
// source does not hold is not tried again; a write that fails is, with a growing
// delay, a limited number of times, and at once when what is to be written changes.
// A scanner that is busy costs no attempt, one that stopped writing back ends the
// task. And nothing is sent through a scanner the configuration does not enable
// write-back for, until it does.
func Test_Integration_Writeback(t *testing.T) {
	const gone, flaky = "CVE-2024-0002", "CVE-2024-0003"
	logs := captureLogs(t)
	spans := rtRecordSpans(t)
	env := rtNewWritebackEnv(t, rtCVE, gone, flaky)
	source := env.source
	env.start(true, rtWritebackEntry())
	env.policy("team-a")
	env.policy("team-b")
	require.Equal(t, 1, source.scansOf(env.digest), "the artifact both tenants use is scanned once")
	assert.True(t, env.scanner().Writeback)
	// The counter of what the scanner was asked to write is there before anything
	// failed: the alert on failing write-backs watches how it grows.
	failed, counted := env.running.rtMetric(rtMetricWritebacks, "scanner", rtWriter, "result", "failed")
	assert.True(t, counted)
	assert.Zero(t, failed)

	var ofA, ofB string
	t.Run("the decision of one tenant is not written while another tenant uses the artifact", func(t *testing.T) {
		ofA = env.decide("team-a", rtCVE, triage.ScopeArtefact, "not reachable in the product of team-a")
		eventually(t, func(c *assert.CollectT) {
			assert.Equal(c, "NONE", env.finding(c, rtCVE).EffectiveSeverity, "the decision holds for the usage of the tenant")
		}, "the rescoring does not apply")
		env.shown(rtCVE, rtOpen, "", rtState{status: rtOpen})
		source.quiet(t, "the decision of one tenant reached the source")
		assert.Empty(t, env.tasks())
		assert.Zero(t, env.metric(rtMetricWritebacksPending, "scanner", rtWriter), "nothing is to be written")
	})

	t.Run("when every tenant decided the same it is written once, without what any of them said", func(t *testing.T) {
		ofB = env.decide("team-b", rtCVE, triage.ScopeArtefact, "not reachable in the product of team-b")
		written := source.take(t, 1)
		assert.Equal(t, scan.Resource{Digest: env.digest}, written[0].resource, "the artifact is named by its digest, by no usage of a tenant")
		assert.Equal(t, []rtDecision{{rtCVE, rtState{rtDecided, rtNeutral}}}, written[0].decisions)
		env.settled()

		// The artifact was read again, and the source reports what was written as set
		// by automation: it is shown, and decides nothing.
		assert.Equal(t, 1, env.rereads())
		finding := env.shown(rtCVE, rtDecided, rtDecided, rtState{rtDecided, rtNeutral})
		assert.True(t, finding.ExternalAssessment.Automated)
		assert.False(t, finding.ExternalAssessment.Applied)
		assert.Empty(t, finding.SourceWriteback.Error)
		assert.Equal(t, "NONE", finding.EffectiveSeverity)

		assert.Equal(t, 1, env.drive.events(t, store.EventSourceWritebackWritten))
		assert.InDelta(t, 1, env.metric(rtMetricWritebacks, "scanner", rtWriter, "result", "written"), 0)
		eventually(t, func(c *assert.CollectT) {
			pending, ok := env.running.rtMetric(rtMetricWritebacksPending, "scanner", rtWriter)
			assert.True(c, ok, "the source the policy writes to has a value")
			assert.Zero(c, pending)
		}, "the gauge of what is still to be written does not show nothing")
		assert.Empty(t, env.tasks())
		source.quiet(t, "what the source reports as written was written again")

		// The write is a span of its own kind, the scanner serves it in the trace of the
		// task, and the scan that reads back continues that trace.
		eventually(t, func(c *assert.CollectT) {
			recorded := spans()
			wrote := rtNamed(recorded, "odg.writeback_task")
			require.Len(c, wrote, 1)
			assert.Equal(c, "writeback", rtAttribute(wrote[0], "odg.task.kind"))
			assert.Equal(c, rtWriter, rtAttribute(wrote[0], "odg.scanner"))
			assert.Equal(c, env.digest, rtAttribute(wrote[0], "odg.artifact.digest"))
			assert.Equal(c, store.CauseWriteback, rtAttribute(wrote[0], "odg.task.cause"))
			assert.Equal(c, "1", rtAttribute(wrote[0], "odg.writeback.written"))
			trace := wrote[0].SpanContext.TraceID()

			served := rtNamed(recorded, "PUT /v1/assessments")
			require.Len(c, served, 1)
			assert.Equal(c, trace, served[0].SpanContext.TraceID())

			var reread []string
			for _, span := range rtNamed(recorded, "odg.scan_task") {
				if rtAttribute(span, "odg.task.cause") == store.CauseWriteback {
					reread = append(reread, span.SpanContext.TraceID().String())
				}
			}
			assert.Equal(c, []string{trace.String()}, reread)
		}, "the write-back is not traced")
	})

	t.Run("a third usage of the artifact that nobody decided about sets the decision back", func(t *testing.T) {
		env.policy("team-c")
		written := source.take(t, 1)
		assert.Equal(t, []rtDecision{{rtCVE, rtState{status: rtOpen}}}, written[0].decisions)
		env.settled()
		env.shown(rtCVE, rtOpen, rtOpen, rtState{status: rtOpen})
		assert.Equal(t, 2, env.rereads())
		assert.Equal(t, 2, env.drive.events(t, store.EventSourceWritebackWritten))
	})

	var wide string
	t.Run("one rescoring that decides every usage is written with what it says", func(t *testing.T) {
		env.drive.revoke(t, ofA)
		env.drive.revoke(t, ofB)
		source.quiet(t, "decisions that had not reached the source were taken back there")

		wide = env.decide("", rtCVE, triage.ScopeGlobal, "accepted by the security team")
		written := source.take(t, 1)
		assert.Equal(t, []rtDecision{{rtCVE, rtState{rtDecided, rtOwnComment(wide, "accepted by the security team")}}}, written[0].decisions)
		env.settled()
		env.shown(rtCVE, rtDecided, rtDecided, rtState{rtDecided, rtOwnComment(wide, "accepted by the security team")})
	})

	t.Run("a decision that is revoked is taken back at the source", func(t *testing.T) {
		env.drive.revoke(t, wide)
		written := source.take(t, 1)
		assert.Equal(t, []rtDecision{{rtCVE, rtState{status: rtOpen}}}, written[0].decisions)
		env.settled()
		env.shown(rtCVE, rtOpen, rtOpen, rtState{status: rtOpen})
	})

	t.Run("what a person changes at the source is shown and not written over", func(t *testing.T) {
		source.set(rtCVE, "IGNORED", "set by a person at the source")
		artifact := storetest.Value[int64](t, env.db, `SELECT id FROM artifacts WHERE digest = $1`, env.digest)
		rtMatch(t, env.db, rtWriter, artifact, store.PriorityHigh)
		env.settled()
		finding := env.shown(rtCVE, rtOpen, rtOpen, rtState{"IGNORED", "set by a person at the source"})
		assert.False(t, finding.ExternalAssessment.Automated)
		source.quiet(t, "the service wrote again because the source says something else than it wrote")
		assert.Empty(t, env.tasks())

		// Until what the service wants the source to hold changes.
		again := env.decide("", rtCVE, triage.ScopeGlobal, "accepted again")
		written := source.take(t, 1)
		assert.Equal(t, []rtDecision{{rtCVE, rtState{rtDecided, rtOwnComment(again, "accepted again")}}}, written[0].decisions)
		env.settled()
		wide = again
	})

	t.Run("a finding the source does not hold any more is recorded and not tried again", func(t *testing.T) {
		source.lose(gone)
		rereads := env.rereads()
		env.decide("", gone, triage.ScopeGlobal, "not used")
		written := source.take(t, 1)
		require.Len(t, written[0].decisions, 1, "only what changed is sent")
		assert.Equal(t, gone, written[0].decisions[0].cve)
		eventually(t, func(c *assert.CollectT) {
			finding := env.finding(c, gone)
			require.NotNil(c, finding.SourceWriteback)
			assert.Equal(c, rtDecided, finding.SourceWriteback.DesiredStatus)
			assert.Nil(c, finding.SourceWriteback.WrittenStatus)
			assert.Equal(c, "the source holds no such finding", finding.SourceWriteback.Error)
		}, "the API does not show that the source holds no such finding")
		env.settled()
		assert.Empty(t, env.tasks(), "the task ended")
		source.quiet(t, "a state for a finding the source does not hold was tried again")
		assert.Equal(t, rereads, env.rereads(), "nothing was written, so nothing is read again")
		assert.InDelta(t, 1, env.metric(rtMetricWritebacks, "scanner", rtWriter, "result", "not_found"), 0)
		assert.Zero(t, env.metric(rtMetricWritebacks, "scanner", rtWriter, "result", "failed"))
	})

	var first string
	t.Run("a scanner that is busy is asked again, and the attempt does not count", func(t *testing.T) {
		source.next(rtFailedRequest(fmt.Errorf("%w: the source limits its requests", scan.ErrBusy)))
		first = env.decide("", flaky, triage.ScopeGlobal, "first")
		written := source.take(t, 2)
		assert.Equal(t, written[0].decisions, written[1].decisions)
		assert.Equal(t, []rtDecision{{flaky, rtState{rtDecided, rtOwnComment(first, "first")}}}, written[1].decisions)
		env.settled()
		env.shown(flaky, rtDecided, rtDecided, rtState{rtDecided, rtOwnComment(first, "first")})
		assert.InDelta(t, 1, env.metric(rtMetricReleases, "scanner", rtWriter, "reason", telemetry.ReasonBusy), 0)
		assert.Zero(t, env.metric(rtMetricWritebacks, "scanner", rtWriter, "result", "failed"), "being busy is no failure")
	})

	t.Run("a write that fails is tried again later, each time after a longer wait", func(t *testing.T) {
		source.next(rtRefusedStates("the source refused the status"), rtFailedRequest(errors.New("the source is down")))
		env.drive.revoke(t, first)
		source.take(t, 1)

		// The source did not take the state: the task waits for its second attempt.
		task := env.waiting(1)
		assert.Contains(t, task.LastError, "1 of 1 states for artifact "+env.digest+" were not written: the source refused the status")
		assert.InDelta(t, (2 * rtRetryBackoff).Minutes(), env.delay().Minutes(), 5)
		eventually(t, func(c *assert.CollectT) {
			finding := env.finding(c, flaky)
			require.NotNil(c, finding.SourceWriteback)
			assert.Equal(c, rtOpen, finding.SourceWriteback.DesiredStatus)
			assert.Equal(c, "the source refused the status", finding.SourceWriteback.Error)
			require.NotNil(c, finding.SourceWriteback.WrittenStatus)
			assert.Equal(c, rtDecided, *finding.SourceWriteback.WrittenStatus, "the source holds what was written last")
		}, "the API does not show why the state is not written")
		assert.InDelta(t, 1, env.metric(rtMetricWritebacks, "scanner", rtWriter, "result", "failed"), 0)
		assert.InDelta(t, 1, env.metric(rtMetricReleases, "scanner", rtWriter, "reason", telemetry.ReasonError), 0)

		// A task of the write-back lane is a task of the queue, and no scan: the lists of
		// the scan work of the scanner and the summaries of the policies do not count it.
		t.Run("the task is no scan work", func(t *testing.T) {
			listed := env.scanner()
			assert.Zero(t, listed.Pending+listed.Running+listed.Waiting+listed.Failed, "the scanner has no scan to do")
			status, backlog, _ := env.running.get("/service-extensions/backlog-items?service=" + rtWriter)
			require.Equal(t, http.StatusOK, status, backlog)
			assert.JSONEq(t, `[]`, backlog, "the backlog of the scanner is its scans")
			kind := odgv2.TaskKindWriteback
			queued, err := env.api.ListScanTasksWithResponse(t.Context(), &odgv2.ListScanTasksParams{Kind: &kind})
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, queued.StatusCode(), "%s", queued.Body)
			require.Len(t, queued.JSON200.Tasks, 1, "the queue shows it to whoever asks for its kind")
			assert.Equal(t, odgv2.TaskCauseWriteback, queued.JSON200.Tasks[0].Cause)
			eventually(t, func(c *assert.CollectT) {
				assert.InDelta(c, 1, env.metric(rtMetricTasks, "kind", "writeback", "scanner", rtWriter, "state", "pending"), 0)
				assert.InDelta(c, 1, env.metric(rtMetricWritebacksPending, "scanner", rtWriter), 0)
				for _, id := range []string{"team-a.app", "team-b.app", "team-c.app"} {
					policy, summary := rtSummaryOf(c, env.db, id)
					assert.Nil(c, policy.SummaryDirtyAt)
					assert.Zero(c, summary.Pending, id)
					assert.Zero(c, summary.Failed, id)
					assert.Equal(c, 1, summary.Scanned, id)
				}
			}, "the write-back task is counted as a scan")
		})

		// The delay passes: the request fails as a whole, and the next wait is longer.
		env.due()
		source.take(t, 1)
		task = env.waiting(2)
		assert.Contains(t, task.LastError, "the source is down")
		assert.InDelta(t, (4 * rtRetryBackoff).Minutes(), env.delay().Minutes(), 5)
		eventually(t, func(c *assert.CollectT) {
			finding := env.finding(c, flaky)
			require.NotNil(c, finding.SourceWriteback)
			assert.Contains(c, finding.SourceWriteback.Error, "the source is down")
		}, "the API does not show why the state is not written")
		assert.InDelta(t, 2, env.metric(rtMetricWritebacks, "scanner", rtWriter, "result", "failed"), 0)

		// The third attempt is the last one a task has here, and it succeeds.
		env.due()
		written := source.take(t, 1)
		assert.Equal(t, []rtDecision{{flaky, rtState{status: rtOpen}}}, written[0].decisions)
		env.settled()
		assert.Empty(t, env.tasks())
		finding := env.shown(flaky, rtOpen, rtOpen, rtState{status: rtOpen})
		assert.Empty(t, finding.SourceWriteback.Error)
	})

	var second, closer string
	t.Run("a newer decision is written at once, whatever the task waits for", func(t *testing.T) {
		source.next(rtRefusedStates("the source refused the status"))
		second = env.decide("", flaky, triage.ScopeGlobal, "second")
		source.take(t, 1)
		env.waiting(1)
		require.Greater(t, env.delay(), rtRetryBackoff)

		// A rescoring that is closer to the resource decides in place of the other one.
		closer = env.decide("", flaky, triage.ScopeArtefact, "closer")
		written := source.take(t, 1)
		assert.Equal(t, []rtDecision{{flaky, rtState{rtDecided, rtOwnComment(closer, "closer")}}}, written[0].decisions)
		env.settled()
		assert.Empty(t, env.tasks())
		env.shown(flaky, rtDecided, rtDecided, rtState{rtDecided, rtOwnComment(closer, "closer")})
	})

	t.Run("after the last attempt the task stays failed with the reason, until what is to be written changes", func(t *testing.T) {
		down := rtFailedRequest(errors.New("the source is down"))
		source.next(down, down, down)
		env.drive.revoke(t, closer)
		for attempt := 1; attempt <= 2; attempt++ {
			source.take(t, 1)
			env.waiting(attempt)
			env.due()
		}
		written := source.take(t, 1)
		assert.Equal(t, []rtDecision{{flaky, rtState{rtDecided, rtOwnComment(second, "second")}}}, written[0].decisions)
		eventually(t, func(c *assert.CollectT) {
			tasks, _, err := env.db.Store.ListTasks(context.WithoutCancel(t.Context()), store.TaskFilter{Visible: store.AllTenants(), Kind: store.TaskWriteback}, store.Page{})
			require.NoError(c, err)
			require.Len(c, tasks, 1)
			assert.Equal(c, store.TaskFailed, tasks[0].State)
			assert.Equal(c, 3, tasks[0].Attempts)
			assert.Contains(c, tasks[0].LastError, "the source is down")
		}, "the write-back task did not fail for good")
		source.quiet(t, "a task that failed for good was tried again")
		assert.Zero(t, env.scanner().Failed, "no scan of the scanner failed")
		eventually(t, func(c *assert.CollectT) {
			assert.InDelta(c, 1, env.metric(rtMetricTasks, "kind", "writeback", "scanner", rtWriter, "state", "failed"), 0)
		}, "the gauge of the queue does not show the failed write-back task")

		env.drive.revoke(t, second)
		written = source.take(t, 1)
		assert.Equal(t, []rtDecision{{flaky, rtState{status: rtOpen}}}, written[0].decisions)
		env.settled()
		assert.Empty(t, env.tasks(), "the task started over and ended")
	})

	var refused string
	t.Run("a scanner that cannot write for the artifact fails the task at once", func(t *testing.T) {
		source.next(rtFailedRequest(fmt.Errorf("%w: the source knows no such artifact", scan.ErrUnsupported)))
		refused = env.decide("", flaky, triage.ScopeGlobal, "refused")
		source.take(t, 1)
		eventually(t, func(c *assert.CollectT) {
			tasks, _, err := env.db.Store.ListTasks(context.WithoutCancel(t.Context()), store.TaskFilter{Visible: store.AllTenants(), Kind: store.TaskWriteback}, store.Page{})
			require.NoError(c, err)
			require.Len(c, tasks, 1)
			assert.Equal(c, store.TaskFailed, tasks[0].State)
			assert.Equal(c, 1, tasks[0].Attempts)
			assert.Contains(c, tasks[0].LastError, "the scanner cannot write assessments for the artifact")
			assert.Contains(c, tasks[0].LastError, "the source knows no such artifact")
		}, "the write-back task did not fail at once")

		closer = env.decide("", flaky, triage.ScopeArtefact, "closer again")
		written := source.take(t, 1)
		assert.Equal(t, []rtDecision{{flaky, rtState{rtDecided, rtOwnComment(closer, "closer again")}}}, written[0].decisions)
		env.settled()
		assert.Empty(t, env.tasks())
	})

	t.Run("a scanner that stopped writing back ends its tasks, which is said once", func(t *testing.T) {
		failed := env.metric(rtMetricWritebacks, "scanner", rtWriter, "result", "failed")
		source.refusing.Store(true)
		for i, rescoring := range []string{closer, refused} {
			env.drive.revoke(t, rescoring)
			eventually(t, func(c *assert.CollectT) {
				assert.EqualValues(c, i+1, source.refused.Load())
				open, err := rtCountRows(env.db, `SELECT count(*) FROM scan_tasks WHERE kind = 'writeback'`)
				require.NoError(c, err)
				assert.Zero(c, open, "the task ended, and did not fail")
			}, "the write-back task of a scanner that writes nothing back did not end")
		}
		source.refusing.Store(false)
		source.quiet(t, "the scanner itself was asked")
		assert.InDelta(t, failed, env.metric(rtMetricWritebacks, "scanner", rtWriter, "result", "failed"), 0, "it is no failure")
		assert.Equal(t, 1, strings.Count(logs.String(), `level=WARN msg="a scanner that is to write triage decisions back says that it writes none`))

		// What was to be written stays pending.
		kept, err := env.db.Store.Writebacks(t.Context(), []int64{env.shown(flaky, rtOpen, rtDecided, rtState{rtDecided, rtOwnComment(closer, "closer again")}).ID})
		require.NoError(t, err)
		require.Len(t, kept, 1)
		assert.True(t, kept[0].Pending)
	})
	env.stop()

	t.Run("nothing is sent through a scanner the configuration does not enable write-back for", func(t *testing.T) {
		env.start(false, rtWritebackEntry())
		assert.False(t, env.scanner().Writeback)
		env.drive.revoke(t, wide)
		// What the source is to hold is worked out all the same.
		env.shown(rtCVE, rtOpen, rtDecided, rtState{rtDecided, rtOwnComment(wide, "accepted again")})
		source.quiet(t, "a decision was written through a scanner that is not enabled to write back")
		assert.Empty(t, env.tasks())
		eventually(t, func(c *assert.CollectT) {
			assert.InDelta(c, 2, env.metric(rtMetricWritebacksPending, "scanner", rtWriter), 0, "the two states that wait are counted")
		}, "the gauge of what is still to be written does not show what waits")
		env.stop()
	})

	t.Run("when write-back is enabled, what waited is written", func(t *testing.T) {
		env.start(true, rtWritebackEntry())
		written := source.take(t, 1)
		assert.Equal(t, scan.Resource{Digest: env.digest}, written[0].resource)
		assert.ElementsMatch(t, []rtDecision{{rtCVE, rtState{status: rtOpen}}, {flaky, rtState{status: rtOpen}}}, written[0].decisions,
			"the states of an artifact go into one request")
		env.settled()
		env.shown(rtCVE, rtOpen, rtOpen, rtState{status: rtOpen})
		env.shown(flaky, rtOpen, rtOpen, rtState{status: rtOpen})
		assert.Empty(t, env.tasks())
		eventually(t, func(c *assert.CollectT) {
			assert.Zero(c, env.metric(rtMetricWritebacksPending, "scanner", rtWriter))
		}, "the gauge of what is still to be written does not show nothing")
		source.quiet(t, "something was written twice")
	})
}

// Test_Integration_WritebackNeedsAMapping pins that write-back costs nothing while the
// triage policy in force maps no decision for a source: a scanner that declares that it
// writes back, and that the configuration enables, is never asked to, and nothing is
// kept or queued for it.
func Test_Integration_WritebackNeedsAMapping(t *testing.T) {
	env := rtNewWritebackEnv(t, rtCVE)
	// The built-in triage policy: it writes no decisions back.
	env.start(true)
	env.policy("team-a")
	assert.True(t, env.scanner().Writeback, "the scanner writes back as far as it and the configuration go")

	env.decide("", rtCVE, triage.ScopeGlobal, "accepted by the security team")
	eventually(t, func(c *assert.CollectT) {
		finding := env.finding(c, rtCVE)
		assert.Equal(c, "NONE", finding.EffectiveSeverity)
		assert.Nil(c, finding.SourceWriteback, "the policy writes nothing back to the source")
	}, "the rescoring does not apply")
	env.source.quiet(t, "a decision was written although the triage policy maps none")
	assert.Zero(t, rtCount(t, env.db, `SELECT count(*) FROM source_writebacks`), "no state is kept")
	assert.Zero(t, rtCount(t, env.db, `SELECT count(*) FROM scan_tasks WHERE kind = 'writeback'`), "no task is queued")
	assert.Zero(t, rtCount(t, env.db, `SELECT count(*) FROM events WHERE kind = $1`, store.EventSourceWritebackWritten))
	_, counted := env.running.rtMetric(rtMetricWritebacksPending, "scanner", rtWriter)
	assert.False(t, counted, "nothing is counted for a source the policy does not write to")
	for _, result := range []string{"written", "unchanged", "not_found", "failed"} {
		assert.Zero(t, env.metric(rtMetricWritebacks, "scanner", rtWriter, "result", result), result)
	}
}

// Test_Integration_WritebackIsNoScan pins that the task of a scanner's write-back lane
// is not taken for a scan of the artifact: a scanner that reads the SBOMs of the
// scanner that writes back does not wait for it.
func Test_Integration_WritebackIsNoScan(t *testing.T) {
	const reader = "reader"
	db := storetest.New(t)
	ctx := t.Context()
	require.NoError(t, db.Store.EnsurePartitions(ctx))
	policy, err := server.ProposedTriagePolicy(loadConfig(t, configFile(t, rtWritebackEntry())))
	require.NoError(t, err)
	_, err = db.Store.EnsureTriagePolicy(ctx, policy, "a test")
	require.NoError(t, err)

	// An artifact the scanner that writes back has scanned without taking an inventory,
	// with a decision that is to be written, and a write that keeps failing: the
	// write-back task stays in the queue.
	res := scan.Resource{ComponentName: rtAppComponent, ComponentVersion: "1.0.0", Name: "img", Version: "1.0.0", Type: "blob", Digest: fmt.Sprintf("sha256:%064x", 1)}
	ref, err := db.Store.UpsertResource(ctx, rtTenant, res, store.OriginPolicy, []byte(rtAnyRepository), nil)
	require.NoError(t, err)
	require.NotNil(t, ref.ArtifactID)
	_, err = db.Store.CommitScan(ctx, store.CommitScanParams{
		ArtifactID: *ref.ArtifactID, Scanner: rtWriter, Kind: store.ScanKindContent,
		Report:       &scan.Report{Target: scan.TargetKindFile, Results: []scan.PlatformResult{{Vulnerabilities: []scan.VulnerabilityFinding{rtCritical(rtCVE)}}}},
		FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
	})
	require.NoError(t, err)
	source := rtNewWriting(t, rtWriter, rtCVE)
	source.next(rtRefusedStates("the source refused the status"))
	other := rtNewStub(t, reader)

	rtStartScanning(t, db, rtQuickScheduler, rtWritebackDispatcher(), []string{"dispatcher"},
		rtScanEntry(nil,
			rtScannerEntry(rtWriter, source.URL, entry{"writeback": true}),
			rtScannerEntry(reader, other.URL, entry{"sbomFrom": rtWriter})),
		rtWritebackEntry())
	eventually(t, func(c *assert.CollectT) {
		recorded, err := db.Store.ScannerWriteback(context.WithoutCancel(ctx), rtWriter)
		require.NoError(c, err)
		assert.True(c, recorded)
	}, "that decisions are written back through the scanner was not recorded")
	_, err = db.Store.CreateRescoring(ctx, store.NewRescoring{
		FindingType: scan.FindingTypeVulnerability, Selector: map[string]any{"package_name": "openssl", "cve": rtCVE},
		Scope: triage.ScopeFor(res, triage.ScopeGlobal), Severity: "NONE", Comment: "accepted",
	})
	require.NoError(t, err)
	source.take(t, 1)
	eventually(t, func(c *assert.CollectT) {
		waiting, err := rtCountRows(db, `SELECT count(*) FROM scan_tasks WHERE kind = 'writeback' AND scanner = $1 AND state = 'pending' AND not_before > now()`, rtWriter)
		require.NoError(c, err)
		assert.Equal(c, 1, waiting)
	}, "the write-back task does not wait for its next attempt")

	// The other scanner is to read the SBOMs of the artifact. There are none, and no
	// scan that would store any is on its way: the scan is skipped, and not put off.
	rtMatch(t, db, reader, *ref.ArtifactID, store.PriorityHigh)
	eventually(t, func(c *assert.CollectT) {
		skipped, err := rtCountRows(db, `SELECT count(*) FROM scans WHERE scanner = $1 AND status = 'skipped' AND error LIKE '%no sbom available%'`, reader)
		require.NoError(c, err)
		assert.Equal(c, 1, skipped)
		left, err := rtCountRows(db, `SELECT count(*) FROM scan_tasks WHERE scanner = $1`, reader)
		require.NoError(c, err)
		assert.Zero(c, left)
	}, "the scanner that reads sboms waits for a write-back task as if it were a scan")
	assert.Empty(t, other.seen(), "the scanner had nothing to read")
	assert.Equal(t, 1, rtCount(t, db, `SELECT count(*) FROM scan_tasks WHERE kind = 'writeback' AND scanner = $1`, rtWriter), "the write-back task is still there")
}
