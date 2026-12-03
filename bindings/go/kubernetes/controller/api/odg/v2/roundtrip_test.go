package odgv2_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// roundTrip decodes a document strictly into the generated type T, encodes it the way
// the service does and requires the same document back. It fails when the document has
// a member the type does not know, when an optional member that is absent is written,
// when a nullable member is left out instead of written as null, and when a value
// changes on the way.
func roundTrip[T any](t *testing.T, document []byte) {
	t.Helper()
	var value T
	require.NoError(t, json.Unmarshal(document, &value, json.RejectUnknownMembers(true)), "strict decode")
	encoded, err := json.Marshal(value, runtime.JSONOptions)
	require.NoError(t, err)
	require.JSONEq(t, string(document), string(encoded))
}

// shape is how a fixture relates to the schema it is an instance of.
type shape int

const (
	// full: every member a schema has is there and none is null, at every level.
	full shape = iota
	// minimal: exactly the required members are there, at every level; what may be
	// null is null and arrays are empty or hold minimal entries.
	minimal
)

// requireShape requires value to have the shape for the schema, at every level the
// document describes: objects of this document with their members, and the entries of
// arrays. Schemas of the scanner contract and raw JSON are not looked into.
func (d document) requireShape(t *testing.T, path string, schema map[string]any, value any, s shape) {
	t.Helper()
	if value == nil {
		require.Equalf(t, true, schema["nullable"], "%s: null only where the schema is nullable", path)
		require.Equalf(t, minimal, s, "%s: a full fixture has a value for everything", path)
		return
	}
	if ref, ok := reference(schema); ok {
		name, local := strings.CutPrefix(ref, schemaPrefix)
		if !local {
			return
		}
		schema = d.schema(t, name)
	}
	if _, raw := schema["x-go-type"]; raw {
		return
	}
	if enum, ok := schema["enum"]; ok {
		require.Containsf(t, enum, value, "%s", path)
	}

	switch schema["type"] {
	case "object":
		properties, ok := schema["properties"].(map[string]any)
		if !ok {
			return
		}
		members := object(t, value, path)
		want := slices.Sorted(maps.Keys(properties))
		if s == minimal {
			want = stringSet(t, schema["required"], path)
		}
		require.Equalf(t, want, slices.Sorted(maps.Keys(members)), "%s: members", path)
		for name, member := range members {
			d.requireShape(t, path+"."+name, object(t, properties[name], path+"."+name), member, s)
		}
	case "array":
		entries, ok := value.([]any)
		require.Truef(t, ok, "%s is an array", path)
		if s == full {
			require.NotEmptyf(t, entries, "%s: a full fixture has an entry", path)
		}
		for _, entry := range entries {
			d.requireShape(t, path+"[]", object(t, schema["items"], path+".items"), entry, s)
		}
	}
}

// minimalDocuments are instances with exactly the required members.
var minimalDocuments = map[string]string{
	"ScanPolicySpec": `{"repository":{"type":"OCIRepository/v1","baseUrl":"ghcr.io"},"component":"example.org/app"}`,
	"PolicySummary":  `{"resources":0,"artifacts":0,"scanned":0,"pending":0,"failed":0,"findings":[],"versions":[]}`,
	"Finding": `{"id":1,"resource_id":2,"resource":{"tenant":"","name":"image","type":"ociImage","kind":"resource"},"type":"finding/license",
		"datasource":"license","key":"zlib|1.3|Zlib","platforms":[],"state":"open","severity":"NONE","severity_value":0,
		"effective_severity":"NONE","effective_severity_value":0,"discovered_at":"2026-12-01","due_date":null,
		"rescoring_id":null,"external_assessment":null,"source_writeback":null,"triage_policy":"e747d12bc278",
		"first_seen_at":"2026-12-01T10:00:00Z","last_seen_at":"2026-12-01T10:00:00Z","resolved_at":null,"data":{}}`,
	"ResourceReport": `{"policy_id":"app","tenant":"","origin":{},"resource_id":2,
		"resource":{"id":2,"resource":{"tenant":"","name":"image","type":"ociImage","kind":"resource"},"policies":[],
			"last_scans":[{"scanner":"license","status":"skipped","finished_at":"2026-12-01T10:00:00Z","succeeded_at":null,"db_updated_at":null,"platforms":[]}],
			"summary":[],"first_seen_at":"2026-12-01T10:00:00Z","last_seen_at":"2026-12-01T10:00:00Z"},
		"tasks":[{"id":7,"kind":"resolve","scanner":"","state":"pending","attempts":0,"not_before":"2026-12-01T10:00:00Z"}],
		"open":0,"worst_severity":"CLEAN","worst_severity_value":0,"earliest_due_date":null,"revision":"0"}`,
	"Operation": `{"id":1,"kind":"rematch_wave","subject":"trivy","state":"pending","processed":0,"total":null,
		"actor":"system","created_at":"2026-12-01T10:00:00Z","started_at":null,"finished_at":null}`,
	"ScanPolicy": `{"id":"app","tenant":"","origin":{},"spec":{"repository":{"type":"OCIRepository/v1","baseUrl":"ghcr.io"},"component":"example.org/app"},
		"generation":1,"expanded_generation":0,"summary_generation":0,"last_expanded_at":null,"summary_revision":0,
		"created_at":"2026-12-01T10:00:00Z","updated_at":"2026-12-01T10:00:00Z","deleted_at":null}`,
	"Rescoring": `{"id":"00000000-0000-4000-8000-000000000001","tenant":"","finding_type":"finding/vulnerability",
		"subject":{"package_name":"openssl","cve":"CVE-2024-0001"},"scope":"global","resource":{},"severity":"NONE",
		"comment":"a test fixture","matching_rules":[],"triage_policy":"e747d12bc278","evidence":{},"author":{},
		"created_at":"2026-12-01T10:00:00Z","revoked_at":null,"origin":"manual"}`,
	"ScanTask": `{"id":1,"kind":"content","scanner":"trivy","mode":"binary","priority":"low","state":"pending","attempts":0,
		"rerun":false,"enqueued_at":"2026-12-01T10:00:00Z","not_before":"2026-12-01T10:00:00Z","lease_expires_at":null}`,
	"Event": `{"id":1,"at":"2026-12-01T10:00:00Z","kind":"triage_policy.activated","actor":"system","tenant":"","data":{}}`,
	"Scanner": `{"name":"trivy","endpoint":"http://odg-trivy-scanner:8080","push_only":false,"healthy":false,"version":"","db_updated_at":null,
		"finding_types":[],"change_feed":false,"writeback":false,"change_feed_checked_at":null,"checked_at":null,"succeeded_at":null,
		"pending":0,"running":0,"waiting":0,"failed":0}`,
	"Scan": `{"id":1,"digest":"upload:ab12","scanner":"bdba","kind":"upload","status":"succeeded","platforms":[],
		"db_updated_at":null,"started_at":"2026-12-01T10:00:00Z","finished_at":"2026-12-01T10:00:00Z","details":{},
		"evidence_digest":null,"evidence_scan_id":null}`,
	"QueryFindingsRequest": `{}`,
	"NewRescoring": `{"finding_type":"finding/vulnerability","subject":{"package_name":"openssl","cve":"CVE-2024-0001"},
		"scope":"global","severity":"NONE","comment":"a test fixture"}`,
}

// TestRoundTrip pins which members of the main schemas are required, optional and
// nullable, and that the generated types carry them through encoding/json/v2 unchanged:
// a fixture with every member and one with only the required ones are checked against
// the document, decoded strictly, encoded and compared.
//
// A full fixture has every member a schema has, also where the service would never send
// them together (a task that resolves a resource has no digest).
func TestRoundTrip(t *testing.T) {
	doc := contract(t)
	tests := []struct {
		schema    string
		fixture   string
		roundTrip func(t *testing.T, document []byte)
	}{
		{"ScanPolicySpec", "scan_policy_spec.json", roundTrip[odgv2.ScanPolicySpec]},
		{"PolicySummary", "policy_summary.json", roundTrip[odgv2.PolicySummary]},
		{"Finding", "finding.json", roundTrip[odgv2.Finding]},
		{"ResourceReport", "resource_report.json", roundTrip[odgv2.ResourceReport]},
		{"Operation", "operation.json", roundTrip[odgv2.Operation]},
		{"ScanPolicy", "scan_policy.json", roundTrip[odgv2.ScanPolicy]},
		{"Rescoring", "rescoring.json", roundTrip[odgv2.Rescoring]},
		{"ScanTask", "scan_task.json", roundTrip[odgv2.ScanTask]},
		{"Event", "event.json", roundTrip[odgv2.Event]},
		{"Scanner", "scanner.json", roundTrip[odgv2.Scanner]},
		{"Scan", "scan.json", roundTrip[odgv2.Scan]},
		{"QueryFindingsRequest", "query_findings_request.json", roundTrip[odgv2.QueryFindingsRequest]},
		{"NewRescoring", "new_rescoring.json", roundTrip[odgv2.NewRescoring]},
	}
	for _, tt := range tests {
		schema := doc.schema(t, tt.schema)
		t.Run(tt.schema+"/every member", func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("testdata", tt.fixture))
			require.NoError(t, err)
			var value any
			require.NoError(t, json.Unmarshal(data, &value))
			doc.requireShape(t, tt.schema, schema, value, full)
			tt.roundTrip(t, data)
		})
		t.Run(tt.schema+"/required members only", func(t *testing.T) {
			data := []byte(minimalDocuments[tt.schema])
			require.NotEmpty(t, data)
			var value any
			require.NoError(t, json.Unmarshal(data, &value))
			doc.requireShape(t, tt.schema, schema, value, minimal)
			tt.roundTrip(t, data)
		})
	}
}

// TestUnknownMembersAreRejected: a handler that decodes a request body strictly notices
// a member the contract does not have at every level, also inside the schemas of the
// scanner contract. What is passed on as raw JSON is not looked into.
func TestUnknownMembersAreRejected(t *testing.T) {
	strict := json.RejectUnknownMembers(true)
	tests := []struct {
		name     string
		document string
		target   any
		within   string
	}{
		{"top level", `{"spec":{"repository":{},"component":"c"},"owner":"me"}`, &odgv2.PutScanPolicyRequest{}, `"owner"`},
		{"in the spec", `{"spec":{"repository":{},"component":"c","platform":"linux/amd64"}}`, &odgv2.PutScanPolicyRequest{}, `"platform"`},
		{"in a selector", `{"spec":{"repository":{},"component":"c","versions":{"newest":1}}}`, &odgv2.PutScanPolicyRequest{}, `"newest"`},
		{"in the origin", `{"origin":{"uid":"1"},"spec":{"repository":{},"component":"c"}}`, &odgv2.PutScanPolicyRequest{}, `"uid"`},
		{"in a selector of resources", `{"resources":[{"name":"n","type":"t","labels":[]}]}`, &odgv2.TriggerScansRequest{}, `"labels"`},
		{"in a selector of resources of a query", `{"resources":[{"name":"n","type":"t","tenants":["a"]}]}`, &odgv2.QueryFindingsRequest{}, `"tenants"`},
		{"in a rescoring", `{"rescorings":[{"finding_type":"t","subject":{},"scope":"global","severity":"NONE","comment":"c","user":{}}]}`, &odgv2.CreateRescoringsRequest{}, `"user"`},
		{"in the resource of a rescoring", `{"rescorings":[{"finding_type":"t","subject":{},"scope":"single","resource":{"name":"n","labels":[]},"severity":"NONE","comment":"c"}]}`, &odgv2.CreateRescoringsRequest{}, `"labels"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := json.Unmarshal([]byte(tt.document), tt.target, strict)
			require.ErrorContains(t, err, "unknown object member name "+tt.within)
		})
	}

	t.Run("raw JSON is passed on as it is", func(t *testing.T) {
		var request odgv2.PutScanPolicyRequest
		document := `{"spec":{"repository":{"type":"OCIRepository/v1","baseUrl":"ghcr.io","anything":{"goes":[1,2]}},"component":"c"}}`
		require.NoError(t, json.Unmarshal([]byte(document), &request, strict))
		require.JSONEq(t, `{"type":"OCIRepository/v1","baseUrl":"ghcr.io","anything":{"goes":[1,2]}}`, string(request.Spec.Repository))
	})
}

// TestSpecHasOneNormalForm: specs that say the same are the same document once they
// went through the generated type, however a client spelled them: with empty members,
// in another order, or the way the generated client (encoding/json v1) writes a spec
// without selectors. A service that stores this form recognises a spec that is put
// again as unchanged. Members that are given stay, also with the value of their default:
// a client that wants "the default, whatever it becomes" leaves the member out.
func TestSpecHasOneNormalForm(t *testing.T) {
	const normal = `{"component":"example.org/app","repository":{"baseUrl":"ghcr.io","type":"OCIRepository/v1"}}`
	tests := []struct {
		name     string
		document string
		want     string
	}{
		{"the normal form", normal, normal},
		{"empty members", `{"repository":{"type":"OCIRepository/v1","baseUrl":"ghcr.io"},"component":"example.org/app",
			"versions":{},"resources":{"types":[],"names":[],"identities":[]},"scanners":[],"mode":"","interval":"","rescan_interval":""}`, normal},
		{"an empty list of versions", `{"repository":{"type":"OCIRepository/v1","baseUrl":"ghcr.io"},"component":"example.org/app",
			"versions":{"exact":[],"constraint":""}}`, normal},
		{
			"defaults that are given stay", `{"repository":{"type":"OCIRepository/v1","baseUrl":"ghcr.io"},"component":"example.org/app",
			"recursive":true,"suspend":false,"mode":"binary","rescan_interval":"0s","versions":{"latest":1}}`,
			`{"component":"example.org/app","mode":"binary","recursive":true,
			"repository":{"baseUrl":"ghcr.io","type":"OCIRepository/v1"},"rescan_interval":"0s","suspend":false,"versions":{"latest":1}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var spec odgv2.ScanPolicySpec
			require.NoError(t, json.Unmarshal([]byte(tt.document), &spec, json.RejectUnknownMembers(true)))
			encoded, err := json.Marshal(spec, runtime.JSONOptions)
			require.NoError(t, err)
			require.JSONEq(t, tt.want, string(encoded))
		})
	}

	t.Run("as the generated client writes it", func(t *testing.T) {
		// encoding/json v1 writes empty objects where encoding/json/v2 leaves them out.
		written, err := odgv2.NewPutScanPolicyRequest("http://odg", "app", odgv2.PutScanPolicyRequest{
			Spec: odgv2.ScanPolicySpec{
				Repository: jsontext.Value(`{"type":"OCIRepository/v1","baseUrl":"ghcr.io"}`),
				Component:  "example.org/app",
			},
		})
		require.NoError(t, err)
		var request odgv2.PutScanPolicyRequest
		require.NoError(t, json.UnmarshalRead(written.Body, &request, json.RejectUnknownMembers(true)))
		encoded, err := json.Marshal(request.Spec, runtime.JSONOptions)
		require.NoError(t, err)
		require.JSONEq(t, normal, string(encoded))
	})
}

// TestNilRequiredArraysAreNull shows why a handler sets every required array before it
// answers: the encoding the repository uses writes a nil slice as null, which the
// contract rules out.
func TestNilRequiredArraysAreNull(t *testing.T) {
	encoded, err := json.Marshal(odgv2.ScanPolicyList{}, runtime.JSONOptions)
	require.NoError(t, err)
	require.JSONEq(t, `{"policies":null,"next_page_token":""}`, string(encoded))

	encoded, err = json.Marshal(odgv2.ScanPolicyList{Policies: []odgv2.ScanPolicy{}}, runtime.JSONOptions)
	require.NoError(t, err)
	require.JSONEq(t, `{"policies":[],"next_page_token":""}`, string(encoded))
}

// TestEnums: every enum a handler has to check has a Valid method that knows exactly the
// values of the document.
func TestEnums(t *testing.T) {
	doc := contract(t)
	tests := []struct {
		schema string
		valid  func(value string) bool
	}{
		{"ScanMode", func(v string) bool { return odgv2.ScanMode(v).Valid() }},
		{"Priority", func(v string) bool { return odgv2.Priority(v).Valid() }},
		{"TaskKind", func(v string) bool { return odgv2.TaskKind(v).Valid() }},
		{"TaskState", func(v string) bool { return odgv2.TaskState(v).Valid() }},
		{"TaskCause", func(v string) bool { return odgv2.TaskCause(v).Valid() }},
		{"ScanKind", func(v string) bool { return odgv2.ScanKind(v).Valid() }},
		{"ScanStatus", func(v string) bool { return odgv2.ScanStatus(v).Valid() }},
		{"OperationKind", func(v string) bool { return odgv2.OperationKind(v).Valid() }},
		{"OperationState", func(v string) bool { return odgv2.OperationState(v).Valid() }},
		{"RescoringScope", func(v string) bool { return odgv2.RescoringScope(v).Valid() }},
		{"AssessmentState", func(v string) bool { return odgv2.AssessmentState(v).Valid() }},
		{"ExternalMeaning", func(v string) bool { return odgv2.ExternalMeaning(v).Valid() }},
		{"ExportFormat", func(v string) bool { return odgv2.ExportFormat(v).Valid() }},
		{"VEXOutcome", func(v string) bool { return odgv2.VEXOutcome(v).Valid() }},
		{"Justification", func(v string) bool { return odgv2.Justification(v).Valid() }},
		{"RescoringOrigin", func(v string) bool { return odgv2.RescoringOrigin(v).Valid() }},
		{"ErrorCode", func(v string) bool { return odgv2.ErrorCode(v).Valid() }},
		{"Role", func(v string) bool { return odgv2.Role(v).Valid() }},
		{"ResourceKind", func(v string) bool { return odgv2.ResourceKind(v).Valid() }},
	}

	checked := map[string]bool{}
	for _, tt := range tests {
		t.Run(tt.schema, func(t *testing.T) {
			values := stringSet(t, doc.schema(t, tt.schema)["enum"], tt.schema)
			require.NotEmpty(t, values)
			for _, value := range values {
				require.Truef(t, tt.valid(value), "%q is valid", value)
				require.Falsef(t, tt.valid(strings.ToUpper(value)), "%q is not", strings.ToUpper(value))
			}
			require.False(t, tt.valid(""), "the empty string is no value")
			require.False(t, tt.valid("bogus"))
		})
		checked[tt.schema] = true
	}

	// No enum of the document is forgotten above.
	for name, value := range doc.components(t, "schemas") {
		if _, ok := object(t, value, name)["enum"]; ok {
			require.Truef(t, checked[name], "enum %s is checked", name)
		}
	}
	t.Run("the kind of artefact of a rescoring", func(t *testing.T) {
		require.True(t, odgv2.RescoringResourceKindSource.Valid())
		require.False(t, odgv2.RescoringResourceKind("").Valid(), "a handler reads the absent kind as resource before it checks")
	})
}
