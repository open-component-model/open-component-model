package legacy

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	v2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/importer/legacymodel"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/service"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// noComponents is an access to component versions nothing may use.
type noComponents struct{}

func (noComponents) Versions(context.Context, []byte, string) ([]string, error) {
	return nil, errors.New("not expected")
}

func (noComponents) Descriptor(context.Context, []byte, string, string) (*descriptor.Descriptor, error) {
	return nil, errors.New("not expected")
}

func (noComponents) Closure(context.Context, []byte, string, string) ([]*descriptor.Descriptor, error) {
	return nil, errors.New("not expected")
}

// newTestAPI returns the legacy API on services that must not be reached: the tests of
// this file are about what a handler decides before it asks anybody.
func newTestAPI(t *testing.T, authDisabled bool) http.Handler {
	t.Helper()
	api, err := NewAPI(Options{
		Services:   &service.Services{},
		Store:      &store.Store{},
		Components: noComponents{},
		TriagePolicy: func(context.Context) (triage.Policy, error) {
			return triage.NewPolicy(triage.DefaultConfig(), nil)
		},
		AuthDisabled: authDisabled,
	})
	require.NoError(t, err)
	return api.Handler()
}

// call sends a request to a handler and returns the status, the content type and the
// body of the answer.
func call(t *testing.T, h http.Handler, method, target, body string, principal *auth.Principal) (int, string, string) {
	t.Helper()
	var content io.Reader
	if body != "" {
		content = strings.NewReader(body)
	}
	req := httptest.NewRequestWithContext(t.Context(), method, target, content)
	if principal != nil {
		req = req.WithContext(auth.WithPrincipal(req.Context(), *principal))
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	assert.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"), "%s %s", method, target)
	return rec.Code, rec.Header().Get("Content-Type"), rec.Body.String()
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	return string(content)
}

func TestNewAPINeedsWhatItIsBuiltFrom(t *testing.T) {
	policy := func(context.Context) (triage.Policy, error) { return triage.Policy{}, nil }
	complete := Options{Services: &service.Services{}, Store: &store.Store{}, Components: noComponents{}, TriagePolicy: policy}
	for name, change := range map[string]func(*Options){
		"services":   func(o *Options) { o.Services = nil },
		"store":      func(o *Options) { o.Store = nil },
		"components": func(o *Options) { o.Components = nil },
		"policy":     func(o *Options) { o.TriagePolicy = nil },
	} {
		options := complete
		change(&options)
		_, err := NewAPI(options)
		require.Error(t, err, name)
	}
	_, err := NewAPI(complete)
	require.NoError(t, err)
}

func TestRoutesThatNeedNoService(t *testing.T) {
	h := newTestAPI(t, true)

	for path, name := range map[string]string{PathProfiles: "profiles.json", PathComponentResp + "?component_name=x": "responsibles.json"} {
		status, contentType, body := call(t, h, http.MethodGet, path, "", nil)
		require.Equal(t, http.StatusOK, status, path)
		assert.Equal(t, "application/json", contentType)
		assert.JSONEq(t, fixture(t, name), body)
	}
}

func TestRequestsRefusedBeforeAnythingIsAsked(t *testing.T) {
	h := newTestAPI(t, true)
	const artefact = `{"component_name":"c","component_version":"1","artefact_kind":"resource",` +
		`"artefact":{"artefact_name":"a","artefact_version":"1","artefact_type":"ociImage","artefact_extra_id":{}}}`
	envelope := func(artefact, meta, data, more string) string {
		return `{"entries":[{"artefact":` + artefact + `,"meta":` + meta + `,"data":` + data + more + `}]}`
	}
	finding := `{"datasource":"bdba","type":"finding/vulnerability"}`

	for name, tc := range map[string]struct {
		method, target, body string
		status               int
		message              string
	}{
		"a required parameter is missing": {
			http.MethodGet, PathComponent, "", http.StatusBadRequest, "The component_name parameter is required.",
		},
		"a flag that is no boolean": {
			http.MethodGet, PathComponentDeps + "?component_name=c&ignore_missing=maybe", "", http.StatusBadRequest,
			"The value of the parameter ignore_missing must be a boolean value.",
		},
		"a recursion depth that is no number": {
			http.MethodGet, PathComplianceSummary + "?component_name=c&version=1&recursion_depth=deep", "", http.StatusBadRequest, "recursion_depth",
		},
		"a number of versions that is none": {
			http.MethodGet, PathComponentVersions + "?component_name=c&max=-1", "", http.StatusBadRequest, "max",
		},
		"a proposal without artefact": {
			http.MethodGet, PathRescore + "?componentName=c&componentVersion=1&artefactKind=resource", "", http.StatusBadRequest,
			"The artefactName parameter is required.",
		},
		"a proposal for a kind that is none": {
			http.MethodGet, PathRescore + "?componentName=c&componentVersion=1&artefactKind=thing&artefactName=a&artefactVersion=1&artefactType=t", "",
			http.StatusBadRequest, `artefact_kind "thing"`,
		},
		"a proposal with an extra identity that is no object": {
			http.MethodGet, PathRescore + "?componentName=c&componentVersion=1&artefactKind=resource&artefactName=a&artefactVersion=1&artefactType=t&artefactExtraId=x", "",
			http.StatusBadRequest, "artefactExtraId",
		},
		"an upload without body": {
			http.MethodPut, PathMetadata, "", http.StatusBadRequest, "a request body is required",
		},
		"an upload that is no JSON": {
			http.MethodPut, PathMetadata, `{"entries":[`, http.StatusBadRequest, "cannot be read",
		},
		"an envelope with a member odg-core does not have": {
			http.MethodPut, PathMetadata, envelope(artefact, finding, `{"severity":"LOW"}`, `,"id":"1"`), http.StatusBadRequest, "entries[0]",
		},
		"an entry without type": {
			http.MethodPut, PathMetadata, envelope(artefact, `{"datasource":"bdba"}`, `{}`, ""), http.StatusBadRequest, "meta.type and meta.datasource are required",
		},
		"an entry without artefact": {
			http.MethodPut, PathMetadata, `{"entries":[{"meta":` + finding + `,"data":{}}]}`, http.StatusBadRequest, "artefact and meta are required",
		},
		"a finding for an artefact that is not named": {
			http.MethodPut, PathMetadata, envelope(`{"component_name":"c","artefact":{"artefact_name":"a"}}`, finding, `{"severity":"LOW"}`, ""),
			http.StatusBadRequest, "needs component_name, artefact_name and artefact_type",
		},
		"a finding of an unknown kind of artefact": {
			http.MethodPut, PathMetadata, envelope(`{"component_name":"c","artefact_kind":"thing","artefact":{"artefact_name":"a"}}`, finding, `{}`, ""),
			http.StatusBadRequest, `unknown artefact kind: "thing"`,
		},
		"a finding whose data is no object": {
			http.MethodPut, PathMetadata, envelope(artefact, finding, `[1]`, ""), http.StatusBadRequest, "data is not a JSON object",
		},
		"a finding nothing can categorise": {
			http.MethodPut, PathMetadata, envelope(artefact, finding, `{"package_name":"p","package_version":"1","cve":"CVE-1"}`, ""),
			http.StatusBadRequest, "cannot be categorised",
		},
		"a finding with a date that is none": {
			http.MethodPut, PathMetadata, envelope(artefact, finding, `{"severity":"LOW","package_name":"p","package_version":"1","cve":"CVE-1"}`, `,"discovery_date":"soon"`),
			http.StatusBadRequest, "discovery_date",
		},
		"a compliance snapshot": {
			http.MethodPut, PathMetadata, envelope(artefact, `{"datasource":"x","type":"compliance/snapshots"}`, `{}`, ""),
			http.StatusBadRequest, "datatype not supported",
		},
		"a rescoring without finding": {
			http.MethodPut, PathMetadata, envelope(artefact, `{"datasource":"x","type":"rescorings"}`,
				`{"referenced_type":"finding/vulnerability","severity":"NONE"}`, ""),
			http.StatusBadRequest, "invalid finding selector",
		},
		"a rescoring with a processing time that is none": {
			http.MethodPost, PathRescore, envelope(artefact, `{"datasource":"x","type":"rescorings"}`,
				`{"finding":{"package_name":"p","cve":"CVE-1"},"referenced_type":"finding/vulnerability","severity":"NONE","allowed_processing_time":"soon"}`, ""),
			http.StatusBadRequest, "invalid allowed processing time",
		},
		"an entry that names another tenant than the request": {
			http.MethodPut, PathMetadata + "?tenant=team-a", envelope(artefact, finding, `{"severity":"LOW","package_name":"p","package_version":"1","cve":"CVE-1"}`, `,"tenant":"team-b"`),
			http.StatusBadRequest, `the entry names tenant "team-b", the parameter tenant names "team-a"`,
		},
		"an entry the service only keeps that names a tenant": {
			http.MethodPut, PathMetadata, envelope(artefact, `{"datasource":"bdba","type":"structure_info"}`, `{"package_name":"p"}`, `,"tenant":"team-a"`),
			http.StatusBadRequest, "belongs to no tenant",
		},
		"a rescoring that is none": {
			http.MethodPost, PathRescore, envelope(artefact, finding, `{}`, ""), http.StatusBadRequest, "rescoring.meta.type='finding/vulnerability'",
		},
		"a backlog item without scanner": {
			http.MethodPost, PathBacklogItems, `{"artefacts":[]}`, http.StatusBadRequest, "The service parameter is required.",
		},
		"a backlog item without priority": {
			http.MethodPost, PathBacklogItems + "?service=trivy&priority=none", `{"artefacts":[]}`, http.StatusBadRequest, "NONE",
		},
		"a backlog item with a priority nobody knows": {
			http.MethodPut, PathBacklogItems + "?name=trivy-1", `{"spec":{"priority":"URGENT"}}`, http.StatusBadRequest, "URGENT",
		},
		"a backlog item whose priority is missing": {
			http.MethodPut, PathBacklogItems + "?name=trivy-1", `{"spec":{}}`, http.StatusBadRequest, "spec.priority is required",
		},
		"a deletion that names no backlog item": {
			http.MethodDelete, PathBacklogItems, "", http.StatusBadRequest, "The name parameter is required.",
		},
		"a query whose entries are no artefacts": {
			http.MethodPost, PathMetadataQuery, `{"entries":"all"}`, http.StatusBadRequest, "cannot be read",
		},
		"a query for findings of nothing": {
			http.MethodPost, PathMetadataQuery + "?type=finding/vulnerability", `{"entries":[]}`, http.StatusBadRequest, "entries must name some",
		},
		"a query for findings of an artefact without name": {
			http.MethodPost, PathMetadataQuery + "?type=finding/vulnerability", `{"entries":[{}]}`, http.StatusBadRequest, "has to name a component or an artefact",
		},
		"a body that is too large": {
			http.MethodPut, PathMetadata, `{"entries":["` + strings.Repeat("x", maxBody) + `"]}`, http.StatusRequestEntityTooLarge, "larger than",
		},
	} {
		t.Run(name, func(t *testing.T) {
			status, contentType, body := call(t, h, tc.method, tc.target, tc.body, nil)
			assert.Equal(t, tc.status, status, body)
			assert.Equal(t, contentText, contentType, "an error is a plain text, as aiohttp answers one")
			assert.Contains(t, body, tc.message)
		})
	}

	t.Run("a route odg-core has and this service does not", func(t *testing.T) {
		for _, path := range []string{"/components/diff", "/dora/dora-metrics", "/ocm/artefacts/blob", "/artefacts/metadata/query-attributes"} {
			status, _, _ := call(t, h, http.MethodGet, path, "", nil)
			assert.Equal(t, http.StatusNotFound, status, path)
		}
		status, _, _ := call(t, h, http.MethodPatch, PathRescore, "", nil)
		assert.Equal(t, http.StatusMethodNotAllowed, status)
	})
}

func TestWhoMayAsk(t *testing.T) {
	const upload = `{"entries":[{"artefact":{"component_name":"c","artefact_kind":"resource","artefact":{"artefact_name":"a","artefact_type":"t"}},` +
		`"meta":{"datasource":"bdba","type":"finding/vulnerability"},"data":{"severity":"LOW","package_name":"p","package_version":"1","cve":"CVE-1"}}]}`
	principal := func(bindings ...string) *auth.Principal {
		p := auth.Principal{Subject: "somebody"}
		for _, spec := range bindings {
			role, pattern, _ := strings.Cut(spec, ":")
			binding, err := auth.NewBinding(role, pattern)
			require.NoError(t, err)
			p.Bindings = append(p.Bindings, binding)
		}
		return &p
	}

	t.Run("nobody, where requests are authenticated", func(t *testing.T) {
		h := newTestAPI(t, false)
		for _, route := range []struct{ method, path string }{
			{http.MethodGet, PathFeatures},
			{http.MethodGet, PathComponent},
			{http.MethodGet, PathComponentVersions},
			{http.MethodGet, PathComponentDeps},
			{http.MethodGet, PathComponentResp},
			{http.MethodGet, PathComplianceSummary},
			{http.MethodPost, PathMetadataQuery},
			{http.MethodPut, PathMetadata},
			{http.MethodDelete, PathMetadata},
			{http.MethodGet, PathRescore},
			{http.MethodPost, PathRescore},
			{http.MethodGet, PathServiceExtensions},
			{http.MethodGet, PathContainerStatuses},
			{http.MethodGet, PathBacklogItems},
			{http.MethodPost, PathBacklogItems},
			{http.MethodPut, PathBacklogItems},
			{http.MethodDelete, PathBacklogItems},
		} {
			status, contentType, body := call(t, h, route.method, route.path, "", nil)
			assert.Equal(t, http.StatusUnauthorized, status, "%s %s", route.method, route.path)
			assert.Equal(t, contentText, contentType)
			assert.Equal(t, unauthenticatedMessage, body)
		}
		status, _, _ := call(t, h, http.MethodGet, PathProfiles, "", nil)
		assert.Equal(t, http.StatusOK, status, "odg-core serves the profiles without authentication")
	})

	t.Run("uploads need a role that writes what belongs to no tenant", func(t *testing.T) {
		h := newTestAPI(t, false)
		for _, who := range []*auth.Principal{principal("reader:.*"), principal("writer:team/.*"), principal("scanner:.*"), principal()} {
			status, _, body := call(t, h, http.MethodPut, PathMetadata, upload, who)
			assert.Equal(t, http.StatusForbidden, status, body)
		}
	})

	t.Run("deleting needs a role that writes", func(t *testing.T) {
		h := newTestAPI(t, false)
		for _, who := range []*auth.Principal{principal("reader:.*"), principal("scanner:.*")} {
			status, _, body := call(t, h, http.MethodDelete, PathMetadata, `{"entries":[]}`, who)
			assert.Equal(t, http.StatusForbidden, status, body)
		}
		status, _, _ := call(t, h, http.MethodDelete, PathMetadata, `{"entries":[]}`, principal("writer:team/.*"))
		assert.Equal(t, http.StatusNoContent, status, "nothing to delete is nothing to refuse")
	})
}

func TestErrorsOfTheServicesKeepTheirStatus(t *testing.T) {
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	for status, err := range map[int]error{
		http.StatusBadRequest:          &service.Error{Kind: service.ErrInvalidArgument, Message: "bad"},
		http.StatusForbidden:           &service.Error{Kind: service.ErrPermissionDenied, Message: "bad"},
		http.StatusNotFound:            &service.Error{Kind: service.ErrNotFound, Message: "bad"},
		http.StatusConflict:            &service.Error{Kind: service.ErrConflict, Message: "bad"},
		http.StatusUnprocessableEntity: fmt.Errorf("wrapped: %w", failf(http.StatusUnprocessableEntity, "bad")),
	} {
		answered := errorAnswer(req, err)
		assert.Equal(t, status, answered.status)
		assert.Equal(t, "bad", string(answered.body))
	}
	internal := errorAnswer(req, errors.New("connection to odg-postgres:5432 refused"))
	assert.Equal(t, http.StatusInternalServerError, internal.status)
	assert.Equal(t, "500: Internal Server Error", string(internal.body), "what went wrong inside is for the log")
}

func TestTimesAsOdgCoreWritesThem(t *testing.T) {
	utc := func(year int, month time.Month, day, hour, minute, second, nanosecond int) time.Time {
		return time.Date(year, month, day, hour, minute, second, nanosecond, time.UTC)
	}
	assert.Equal(t, "2026-11-01T10:00:00.123456Z", *formatTime(utc(2026, 11, 1, 10, 0, 0, 123456789)))
	assert.Equal(t, "2026-11-01T10:00:00Z", *formatTime(time.Date(2026, 11, 1, 11, 0, 0, 0, time.FixedZone("CET", 3600))))
	assert.Equal(t, "2026-11-01", *formatDate(utc(2026, 11, 1, 23, 59, 0, 0)))
}

func decodeID(t *testing.T, document string) legacymodel.ComponentArtefactID {
	t.Helper()
	var id legacymodel.ComponentArtefactID
	require.NoError(t, json.Unmarshal([]byte(document), &id))
	return id
}

func TestAnArtefactIDSelectsResources(t *testing.T) {
	resource := scan.Resource{
		ComponentName: "example.org/app", ComponentVersion: "1.0.0", Name: "img", Version: "1.0.0", Type: "ociImage",
		ExtraIdentity: map[string]string{"architecture": "amd64", "version": "1.0.0"},
	}
	for document, selected := range map[string]bool{
		`{}`:                                   true,
		`{"component_name":"example.org/app"}`: true,
		`{"component_name":"example.org/app","component_version":null}`:                 true,
		`{"component_name":"example.org/other"}`:                                        false,
		`{"component_version":"1.0.0","artefact_kind":"resource"}`:                      true,
		`{"component_version":"2.0.0"}`:                                                 false,
		`{"artefact_kind":"artefact"}`:                                                  true,
		`{"artefact_kind":"source"}`:                                                    false,
		`{"artefact_kind":"nonsense"}`:                                                  false,
		`{"artefact":{"artefact_name":"img","artefact_type":"ociImage"}}`:               true,
		`{"artefact":{"artefact_name":"img","artefact_version":"1.1.0"}}`:               false,
		`{"artefact":{"artefact_type":"blob"}}`:                                         false,
		`{"artefact":{"artefact_extra_id":{}}}`:                                         true,
		`{"artefact":{"artefact_extra_id":{"architecture":"amd64"}}}`:                   true,
		`{"artefact":{"artefact_extra_id":{"architecture":"amd64","version":"0.9.0"}}}`: true,
		`{"artefact":{"artefact_extra_id":{"architecture":"arm64"}}}`:                   false,
	} {
		id := decodeID(t, document)
		assert.Equal(t, selected, selects(&id, &resource), document)
	}
}

func TestAResourceAsArtefactID(t *testing.T) {
	// ComponentArtefactId and LocalArtefactId of odg/model.py, encoded as mashumaro
	// encodes the dataclasses: every field, None as null.
	full := legacymodel.ArtefactOf(&scan.Resource{
		ComponentName: "example.org/app", ComponentVersion: "1.0.0", Name: "img", Version: "1.0.0", Type: "ociImage",
		ExtraIdentity: map[string]string{"architecture": "amd64"}, Kind: scan.KindSource,
	})
	document, err := marshal(full)
	require.NoError(t, err)
	assert.JSONEq(t, `{"component_name":"example.org/app","component_version":"1.0.0","artefact_kind":"source",
		"artefact":{"artefact_name":"img","artefact_type":"ociImage","artefact_version":"1.0.0","artefact_extra_id":{"architecture":"amd64"}},
		"references":[]}`, string(document))

	sparse, err := marshal(legacymodel.ArtefactOf(&scan.Resource{ComponentName: "example.org/app", Name: "img"}))
	require.NoError(t, err)
	assert.JSONEq(t, `{"component_name":"example.org/app","component_version":null,"artefact_kind":"resource",
		"artefact":{"artefact_name":"img","artefact_type":null,"artefact_version":null,"artefact_extra_id":{}},"references":[]}`, string(sparse))

	back, err := selectorOf(&full)
	require.NoError(t, err)
	assert.Equal(t, scan.KindSource, back.Kind)
	assert.Equal(t, map[string]string{"architecture": "amd64"}, back.ExtraIdentity)
}

func entryOf(t *testing.T, artefact, meta, data string) *legacymodel.Envelope {
	t.Helper()
	decoded, err := legacymodel.ReadEnvelope(jsontext.Value(`{"artefact":`+artefact+`,"meta":`+meta+`,"data":`+data+`}`), time.Now())
	require.NoError(t, err)
	return &decoded
}

func TestTheScopeOfARescoringIsSaidByWhatItsArtefactLeavesOut(t *testing.T) {
	const meta = `{"datasource":"delivery-dashboard","type":"rescorings"}`
	const decision = `"finding":{"package_name":"openssl","cve":"CVE-1"},"referenced_type":"finding/vulnerability","severity":"NONE"`
	const data = `{` + decision + `,"comment":"why","matching_rules":["custom-rescoring"],"user":{"username":"somebody"},` +
		`"allowed_processing_time":"864000s","due_date":"2027-01-31"}`
	for artefact, scope := range map[string]triage.Scope{
		`{"component_name":null,"artefact":{"artefact_name":null}}`: triage.ScopeGlobal,
		`{}`: triage.ScopeGlobal,
		`{"component_name":"c","component_version":null,"artefact":{"artefact_name":null}}`:                      triage.ScopeComponent,
		`{"component_name":"c","artefact":null}`:                                                                 triage.ScopeComponent,
		`{"component_name":"c","artefact_kind":"resource","artefact":{"artefact_name":"a","artefact_type":"t"}}`: triage.ScopeArtefact,
		`{"component_name":"c","component_version":"1","artefact":{"artefact_name":"a","artefact_version":"2"}}`: triage.ScopeSingle,
	} {
		rescoring, err := newRescoring(entryOf(t, artefact, meta, data))
		require.NoError(t, err, artefact)
		assert.Equal(t, scope, rescoring.Scope, artefact)
		assert.Equal(t, scope, scopeOf(&rescoring.NewRescoring).Scope, artefact)
		assert.Equal(t, scan.FindingTypeVulnerability, rescoring.FindingType)
		assert.Equal(t, map[string]any{"package_name": "openssl", "cve": "CVE-1"}, rescoring.Subject)
		assert.Equal(t, "NONE", rescoring.Severity)
		assert.Equal(t, "why", rescoring.Comment)
		assert.Nil(t, rescoring.named, "an entry that names no tenant leaves the tenant to the request")
		require.NotNil(t, rescoring.AllowedProcessingTime)
		assert.Equal(t, 240*time.Hour, *rescoring.AllowedProcessingTime)
		require.NotNil(t, rescoring.DueDate)
		assert.Equal(t, "2027-01-31", rescoring.DueDate.Format(time.DateOnly))
	}

	for more, check := range map[string]func(service.NewRescoring){
		`"allowed_processing_time":null,"due_date":null`: func(r service.NewRescoring) {
			assert.Nil(t, r.AllowedProcessingTime)
			assert.Nil(t, r.DueDate)
		},
		`"allowed_processing_time":"input","due_date":"2027-01-31T12:00:00"`: func(r service.NewRescoring) {
			assert.Nil(t, r.AllowedProcessingTime, "the deadline is given with the decision")
			assert.Equal(t, "2027-01-31T00:00:00Z", r.DueDate.Format(time.RFC3339))
		},
	} {
		rescoring, err := newRescoring(entryOf(t, `{}`, meta, `{`+decision+`,`+more+`}`))
		require.NoError(t, err, more)
		check(rescoring.NewRescoring)
	}
	_, err := newRescoring(entryOf(t, `{}`, meta, `{`+decision+`,"allowed_processing_time":30}`))
	require.Error(t, err, "odg-core writes a processing time as a string")

	t.Run("the tenant an entry names", func(t *testing.T) {
		named, err := legacymodel.ReadEnvelope(jsontext.Value(`{"artefact":{},"meta":`+meta+`,"data":`+data+`,"tenant":"team-a"}`), time.Now())
		require.NoError(t, err)
		rescoring, err := newRescoring(&named)
		require.NoError(t, err)
		require.NotNil(t, rescoring.named)
		assert.Equal(t, "team-a", *rescoring.named)
	})
}

// TestAnUploadIsTheEntryAnImportKeeps pins that an envelope a client uploads and the
// row of odg-core's table that holds the same entry are one entry to the service: the
// same id, the same coordinates, the same artefact document.
func TestAnUploadIsTheEntryAnImportKeeps(t *testing.T) {
	const artefact = `{"component_name":"example.org/app","component_version":"1.0.0","artefact_kind":"resource",` +
		`"artefact":{"artefact_name":"img","artefact_version":"1.0.0","artefact_type":"ociImage","artefact_extra_id":{"b":"2","a":"1"}},"references":[]}`
	const data = `{"package_name":"openssl","package_version":"1.1.1"}`
	row := legacymodel.Entry{
		ID: "0123456789abcdef0123456789abcdef", Type: "structure_info", Datasource: "bdba",
		ComponentName: "example.org/app", ComponentVersion: "1.0.0", ArtefactKind: "resource",
		ArtefactName: "img", ArtefactVersion: "1.0.0", ArtefactType: "ociImage",
		ExtraIdentity: jsontext.Value(`{"a":"1","b":"2"}`),
		Meta:          jsontext.Value(`{"datasource":"bdba","type":"structure_info","creation_date":"2026-01-01T10:00:00","last_update":"2026-01-01T10:00:00"}`),
		Data:          jsontext.Value(data),
	}
	imported, err := row.Kept()
	require.NoError(t, err)

	first, err := kept(entryOf(t, artefact, `{"datasource":"bdba","type":"structure_info","last_update":"2026-11-01T10:00:00"}`, data))
	require.NoError(t, err)
	assert.Len(t, first.ID, 64)
	assert.Equal(t, imported.ID, first.ID, "the upload replaces the imported entry")
	assert.JSONEq(t, string(imported.Artefact), string(first.Artefact))
	assert.Equal(t, imported.ExtraIdentityKey, first.ExtraIdentityKey)

	again, err := kept(entryOf(t, artefact, `{"datasource":"bdba","type":"structure_info"}`,
		`{"package_name":"openssl","package_version":"1.1.1","licenses":[{"name":"MIT"}]}`))
	require.NoError(t, err)
	other, err := kept(entryOf(t, artefact, `{"datasource":"bdba","type":"structure_info"}`,
		`{"package_name":"openssl","package_version":"3.0.0"}`))
	require.NoError(t, err)
	assert.Equal(t, first.ID, again.ID, "the same package again replaces the entry")
	assert.NotEqual(t, first.ID, other.ID)

	assert.Equal(t, "example.org/app", first.ComponentName)
	assert.Equal(t, "1.0.0", first.ComponentVersion)
	assert.Equal(t, "resource", first.ArtefactKind)
	assert.Equal(t, "img", first.ArtefactName)
	assert.Equal(t, "ociImage", first.ArtefactType)
	assert.Equal(t, "a:1_b:2", first.ExtraIdentityKey)
	var meta legacymodel.Metadata
	require.NoError(t, json.Unmarshal(first.Meta, &meta))
	require.NotNil(t, meta.LastUpdate)
	assert.Equal(t, "2026-11-01T10:00:00", *meta.LastUpdate, "what the entry says is kept")
	require.NotNil(t, meta.CreationDate, "what it does not say is the time of the upload, as in odg-core")

	responsibles, err := kept(entryOf(t, artefact, `{"datasource":"responsibles","type":"meta/responsibles"}`,
		`{"referenced_type":"finding/vulnerability"}`))
	require.NoError(t, err)
	assert.Equal(t, "finding/vulnerability", responsibles.ReferencedType)

	t.Run("and is answered in the envelope of odg-core", func(t *testing.T) {
		for _, stored := range []store.LegacyMetadata{first, {Artefact: imported.Artefact, Meta: imported.Meta, Data: imported.Data}} {
			envelope, err := legacymodel.StoredEnvelope(stored.Artefact, stored.Meta, stored.Data)
			require.NoError(t, err)
			document, err := marshal(envelope.Artefact)
			require.NoError(t, err)
			assert.JSONEq(t, artefact, string(document))
			assert.Empty(t, envelope.Tenant, "an entry the service only keeps belongs to no tenant")
			assert.JSONEq(t, "null", string(envelope.Meta.Responsibles))
		}
	})
}

func TestARescoringAsOdgCoreStoresOne(t *testing.T) {
	created := time.Date(2026, 11, 3, 9, 30, 0, 0, time.UTC)
	rescoring := store.Rescoring{
		Rescoring: triage.Rescoring{
			ID: "0b9d1c1e-3a52-4f0b-9f5e-1f2a3b4c5d6e", FindingType: scan.FindingTypeVulnerability,
			Scope: triage.RescoringScope{
				Scope: triage.ScopeSingle, ComponentName: "example.org/app", ComponentVersion: "1.0.0", ResourceName: "img",
				ResourceVersion: "1.0.0", Kind: scan.KindResource, ExtraIdentityKey: "architecture:amd64",
			},
			Severity: "NONE", Comment: "mitigated", AllowedProcessingTime: new(240 * time.Hour), Justification: triage.JustificationInlineMitigationsAlreadyExist,
			DueDate: new(time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC)), MatchingRules: []string{"custom-rescoring"}, CreatedAt: created,
		},
		Tenant:        "team-a",
		Origin:        store.RescoringVEX,
		ExtraIdentity: map[string]string{"architecture": "amd64"},
		Selector:      jsontext.Value(`{"package_name":"openssl","cve":"CVE-2024-0001"}`),
		Author:        jsontext.Value(`{"id":"7","issuer":"https://idp.example.org","subject":"sub-1","email":"jane@example.org","display_name":"Jane"}`),
	}
	envelope, err := rescoringEnvelope(&rescoring)
	require.NoError(t, err)
	document, err := marshal(envelope)
	require.NoError(t, err)
	// CustomRescoring in the ArtefactMetadata envelope (odg/model.py), with the id
	// rescore/artefacts.py patches in, and an OidcUser as its user; and the two members
	// odg-core does not have, justification and origin.
	assert.JSONEq(t, `{
		"id": "0b9d1c1e-3a52-4f0b-9f5e-1f2a3b4c5d6e",
		"artefact": {"component_name":"example.org/app","component_version":"1.0.0","artefact_kind":"resource",
			"artefact":{"artefact_name":"img","artefact_type":null,"artefact_version":"1.0.0","artefact_extra_id":{"architecture":"amd64"}},
			"references":[]},
		"meta": {"datasource":"delivery-dashboard","type":"rescorings","creation_date":"2026-11-03T09:30:00Z",
			"last_update":"2026-11-03T09:30:00Z","responsibles":null,"assignee_mode":null},
		"data": {"finding":{"package_name":"openssl","cve":"CVE-2024-0001"},"referenced_type":"finding/vulnerability","severity":"NONE",
			"user":{"username":"Jane","type":"oidc-user","issuer":"https://idp.example.org"},"matching_rules":["custom-rescoring"],
			"comment":"mitigated","allowed_processing_time":"864000s","due_date":"2027-01-31",
			"justification":"inline_mitigations_already_exist","origin":"vex"},
		"tenant": "team-a",
		"discovery_date": null,
		"allowed_processing_time": null
	}`, string(document))

	t.Run("a global rescoring names nothing", func(t *testing.T) {
		global := store.Rescoring{Rescoring: triage.Rescoring{Scope: triage.RescoringScope{Scope: triage.ScopeGlobal}, CreatedAt: created}}
		envelope, err := rescoringEnvelope(&global)
		require.NoError(t, err)
		artefact, err := marshal(envelope.Artefact)
		require.NoError(t, err)
		assert.JSONEq(t, `{"component_name":null,"component_version":null,"artefact_kind":null,
			"artefact":{"artefact_name":null,"artefact_type":null,"artefact_version":null,"artefact_extra_id":{}},"references":[]}`, string(artefact))
		assert.Contains(t, string(envelope.Data), `"matching_rules":[]`)
		assert.Contains(t, string(envelope.Data), `"comment":null`)
		assert.Contains(t, string(envelope.Data), `"justification":null`, "a rescoring without justification says so")
	})

	t.Run("the author as a user of odg-core", func(t *testing.T) {
		for author, user := range map[string]string{
			`{"id":"anonymous","subject":"anonymous","display_name":"anonymous"}`: `{"username":"anonymous","type":"user"}`,
			`{"id":"7","issuer":"https://idp","subject":"sub-1"}`:                 `{"username":"sub-1","type":"oidc-user","issuer":"https://idp"}`,
			`{"id":"7","email":"jane@example.org"}`:                               `{"username":"jane@example.org","type":"user"}`,
			`{}`:                                                                  `{"username":"","type":"user"}`,
			// What an import keeps is a user of odg-core already.
			`{"username":"jane","type":"github-user","github_hostname":"github.com"}`: `{"username":"jane","type":"github-user","github_hostname":"github.com"}`,
		} {
			converted, err := legacyUser(jsontext.Value(author))
			require.NoError(t, err)
			assert.JSONEq(t, user, string(converted), author)
		}
	})
}

func TestTheFindingOfAProposal(t *testing.T) {
	policy, err := triage.NewPolicy(triage.DefaultConfig(), nil)
	require.NoError(t, err)
	reduce := func(findingType scan.FindingType, data string, versions ...string) string {
		var decoded map[string]any
		require.NoError(t, json.Unmarshal([]byte(data), &decoded))
		proposal := service.Proposal{FindingType: findingType, Finding: jsontext.Value(data), PackageVersions: versions, CurrentSeverity: "NONE"}
		document, err := marshal(reducedFinding(policy, &proposal, decoded))
		require.NoError(t, err)
		return string(document)
	}

	// VulnerabilityFinding of rescore/artefacts.py; the severity is the one of the score,
	// whatever is in force.
	assert.JSONEq(t, `{"severity":"HIGH","package_name":"zlib","package_versions":["1.2","1.3"],"cve":"CVE-1","cvss_score":7.5,"cvss_v3_score":7.5,
		"cvss":null,"rating_source":"nvd","summary":null,"recommendation":"update","urls":[],"filesystem_paths":[]}`,
		reduce(scan.FindingTypeVulnerability, `{"package_name":"zlib","package_version":"1.2","cve":"CVE-1","cvss_score":7.5,"rating_source":"nvd","recommendation":"update"}`, "1.2", "1.3"))
	// LicenseFinding
	assert.JSONEq(t, `{"severity":"BLOCKER","package_name":"readline","package_versions":[],"license":{"name":"GPL-3.0"},"filesystem_paths":[]}`,
		reduce(triage.FindingTypeLicense, `{"severity":"BLOCKER","package_name":"readline","package_version":null,"license":{"name":"GPL-3.0"}}`))
	// IPFinding
	assert.JSONEq(t, `{"severity":"MEDIUM","package_name":"p","package_versions":["1"],"licenses":[{"name":"X"}],
		"policy_violations":[{"name":"v","id":null,"url":null}],"labels":["a"]}`,
		reduce(triage.FindingTypeIP, `{"severity":"MEDIUM","package_name":"p","package_version":"1","license":{"name":"X"},
			"policy_violation":{"name":"v","id":null,"url":null},"labels":["a"],"host":"h","href":null}`, "1"))
	// Every other type: the data of the finding.
	assert.JSONEq(t, `{"severity":"HIGH","finding":{"filename":"f","malware":"m","content_digest":"d"}}`,
		reduce(triage.FindingTypeMalware, `{"severity":"HIGH","finding":{"filename":"f","malware":"m","content_digest":"d"}}`))
}

func TestPathsAndDepthsOfAClosure(t *testing.T) {
	component := func(name string, references ...string) *v2.Component {
		c := &v2.Component{}
		c.Name, c.Version = name, "1"
		for _, reference := range references {
			r := v2.Reference{Component: reference}
			r.Version = "1"
			c.References = append(c.References, r)
		}
		return c
	}
	// root -> a -> c, root -> b -> c -> d, and "lost", which nothing references.
	components := []*v2.Component{component("root", "a", "b", "outside"), component("a", "c"), component("b", "c"), component("c", "d"), component("d", "root"), component("lost")}
	var names []string
	for _, path := range referencePaths(components) {
		var steps []string
		for _, step := range path {
			steps = append(steps, step.Name)
		}
		names = append(names, strings.Join(steps, ">"))
	}
	assert.Equal(t, []string{"root", "root>a", "root>b", "root>a>c", "root>a>c>d", "lost"}, names)
	assert.Empty(t, referencePaths(nil))

	closure := make([]*descriptor.Descriptor, 0, len(components))
	for _, c := range components {
		desc := &descriptor.Descriptor{}
		desc.Component.Name, desc.Component.Version = c.Name, c.Version
		for _, reference := range c.References {
			r := descriptor.Reference{Component: reference.Component}
			r.Version = reference.Version
			desc.Component.References = append(desc.Component.References, r)
		}
		closure = append(closure, desc)
	}
	assert.Equal(t, []int{0, 1, 1, 2, 3, -1}, depths(closure))
}

func TestSmallRules(t *testing.T) {
	t.Run("the URL of a repository", func(t *testing.T) {
		for specification, expected := range map[string]string{
			`{"type":"OCIRepository/v1","baseUrl":"ghcr.io","subPath":"acme/ocm"}`:   "ghcr.io/acme/ocm",
			`{"type":"oci","baseUrl":"https://registry.example.org/","subPath":"/"}`: "https://registry.example.org",
			`{"type":"OCI/v1","baseUrl":"registry.example.org"}`:                     "registry.example.org",
			`{"type":"CommonTransportFormat/v1","filePath":"/tmp/x"}`:                "",
			`not json`: "",
		} {
			assert.Equal(t, expected, repositoryURL(jsontext.Value(specification)), specification)
		}
	})

	t.Run("the priorities of the backlog", func(t *testing.T) {
		for name, expected := range map[string]store.Priority{
			"LOW": store.PriorityLow, "medium": store.PriorityMedium, "High": store.PriorityHigh, "CRITICAL": store.PriorityCritical,
		} {
			priority, err := backlogPriority(name)
			require.NoError(t, err)
			assert.Equal(t, expected, priority)
		}
		for _, name := range []string{"NONE", "none", "", "8"} {
			_, err := backlogPriority(name)
			require.Error(t, err, name)
		}
	})

	t.Run("the name of a backlog item", func(t *testing.T) {
		assert.Equal(t, "trivy-42", backlogName(&store.Task{ID: 42, Scanner: "trivy"}))
		for name, expected := range map[string]int64{"trivy-42": 42, "my-scanner-7": 7, "42": 42, "trivy": 0, "trivy-": 0, "trivy-x": 0, "trivy--3": 3} {
			id, ok := taskOf(name)
			assert.Equal(t, expected > 0, ok, name)
			if ok {
				assert.Equal(t, expected, id, name)
			}
		}
	})

	t.Run("the tasks that are items of a backlog", func(t *testing.T) {
		for kind, expected := range map[store.TaskKind]bool{
			store.TaskContent: true, store.TaskMatch: true, store.TaskResolve: true, store.TaskWriteback: false,
		} {
			assert.Equal(t, expected, backlogged(&store.Task{Kind: kind, Scanner: "blackduck"}), string(kind))
		}
	})

	t.Run("a principal restricted to a tenant", func(t *testing.T) {
		reader, err := auth.NewBinding("reader", "a/.*")
		require.NoError(t, err)
		admin, err := auth.NewBinding("admin", ".*")
		require.NoError(t, err)
		p := auth.Principal{Subject: "somebody", Bindings: []auth.Binding{reader, admin}}

		only, err := restricted(p, "a/x")
		require.NoError(t, err)
		require.Len(t, only.Bindings, 2)
		assert.Equal(t, "somebody", only.Subject)
		for _, binding := range only.Bindings {
			assert.True(t, binding.Matches("a/x"))
			assert.False(t, binding.Matches("a/y"))
			assert.False(t, binding.Matches(""))
			assert.False(t, binding.Matches("a/xx"))
		}
		none, err := restricted(p, "")
		require.NoError(t, err)
		require.Len(t, none.Bindings, 1, "only the administrator holds a role for what belongs to no tenant")
		assert.Equal(t, "admin", none.Bindings[0].Role())
		assert.True(t, none.Bindings[0].Matches(""))
		assert.False(t, none.Bindings[0].Matches("a/x"))
		// A name is taken as it is, never as a pattern.
		literal, err := restricted(p, "a/.*")
		require.NoError(t, err)
		for _, binding := range literal.Bindings {
			assert.False(t, binding.Matches("a/x"))
		}
		assert.Len(t, writing(p).Bindings, 1)
	})
}
