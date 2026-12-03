package odgv2_test

import (
	"encoding/json/v2"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
)

// scannerContract is how the document refers to the scanner contract. oapi-codegen
// matches the file part of a reference literally against its import mapping, so every
// reference must spell it exactly like this.
const scannerContract = "../../../../../scan/service/openapi.yaml"

const (
	schemaPrefix    = "#/components/schemas/"
	parameterPrefix = "#/components/parameters/"
	responsePrefix  = "#/components/responses/"
)

// The built-in roles.
const (
	reader  = "reader"
	writer  = "writer"
	admin   = "admin"
	scanner = "scanner"
)

// operation is one row of the operation table of the plan.
type operation struct {
	id     string
	method string
	path   string
	// roles are the roles that permit the operation.
	roles []string
}

// operations are the operations the contract must have, no more and no fewer.
func operations() []operation {
	readers := []string{reader, writer, admin}
	writers := []string{writer, admin}
	return []operation{
		{"listScanPolicies", http.MethodGet, "/api/v2/scan-policies", readers},
		{"putScanPolicy", http.MethodPut, "/api/v2/scan-policies/{id}", writers},
		{"getScanPolicy", http.MethodGet, "/api/v2/scan-policies/{id}", readers},
		{"deleteScanPolicy", http.MethodDelete, "/api/v2/scan-policies/{id}", writers},
		{"exportScanPolicy", http.MethodGet, "/api/v2/scan-policies/{id}/export", readers},
		{"importVEX", http.MethodPost, "/api/v2/scan-policies/{id}/vex", writers},
		{"listResources", http.MethodGet, "/api/v2/resources", readers},
		{"getArtifactSbom", http.MethodGet, "/api/v2/artifacts/{digest}/sbom", readers},
		{"queryFindings", http.MethodPost, "/api/v2/findings/query", readers},
		{"proposeRescorings", http.MethodPost, "/api/v2/rescorings/proposals", readers},
		{"listRescorings", http.MethodGet, "/api/v2/rescorings", readers},
		{"createRescorings", http.MethodPost, "/api/v2/rescorings", writers},
		{"revokeRescoring", http.MethodDelete, "/api/v2/rescorings/{id}", writers},
		{"listScanTasks", http.MethodGet, "/api/v2/scan-tasks", readers},
		{"getScanTask", http.MethodGet, "/api/v2/scan-tasks/{id}", readers},
		{"triggerScans", http.MethodPost, "/api/v2/scan-tasks", writers},
		{"updateScanTask", http.MethodPatch, "/api/v2/scan-tasks/{id}", writers},
		{"retryScanTask", http.MethodPost, "/api/v2/scan-tasks/{id}/retry", writers},
		{"deleteScanTask", http.MethodDelete, "/api/v2/scan-tasks/{id}", writers},
		{"listScans", http.MethodGet, "/api/v2/scans", readers},
		{"getScanEvidence", http.MethodGet, "/api/v2/scans/{id}/evidence", readers},
		{"ingestScanReport", http.MethodPost, "/api/v2/scan-reports", []string{scanner, admin}},
		{"ingestSARIF", http.MethodPost, "/api/v2/scan-reports/sarif", []string{scanner, admin}},
		{"listScanners", http.MethodGet, "/api/v2/scanners", []string{reader, writer, admin, scanner}},
		{"listTriagePolicies", http.MethodGet, "/api/v2/triage-policies", readers},
		{"activateTriagePolicy", http.MethodPost, "/api/v2/triage-policies/{hash}/activate", []string{admin}},
		{"listEvents", http.MethodGet, "/api/v2/events", readers},
		{"listOperations", http.MethodGet, "/api/v2/operations", readers},
		{"getOperation", http.MethodGet, "/api/v2/operations/{id}", readers},
		{"listResourceReports", http.MethodGet, "/api/v2/resource-reports", readers},
		{"getResourceReport", http.MethodGet, "/api/v2/resource-reports/{policy_id}/{resource_id}", readers},
	}
}

// document is an OpenAPI document as the generic values its YAML decodes to.
type document map[string]any

func parseDocument(t *testing.T, data []byte) document {
	t.Helper()
	converted, err := yaml.YAMLToJSON(data)
	require.NoError(t, err, "the document is YAML")
	var doc document
	require.NoError(t, json.Unmarshal(converted, &doc))
	return doc
}

// contract is the document of this package.
func contract(t *testing.T) document {
	t.Helper()
	return parseDocument(t, odgv2.Spec)
}

func object(t *testing.T, value any, what string) map[string]any {
	t.Helper()
	m, ok := value.(map[string]any)
	require.Truef(t, ok, "%s is an object, got %T", what, value)
	return m
}

func (d document) components(t *testing.T, kind string) map[string]any {
	t.Helper()
	return object(t, object(t, d["components"], "components")[kind], "components."+kind)
}

func (d document) schema(t *testing.T, name string) map[string]any {
	t.Helper()
	schemas := d.components(t, "schemas")
	require.Containsf(t, schemas, name, "schema %s", name)
	return object(t, schemas[name], "schema "+name)
}

// described is an operation of the document.
type described struct {
	method string
	path   string
	// item is the path item the operation belongs to, op the operation itself.
	item map[string]any
	op   map[string]any
}

func (o described) String() string { return o.method + " " + o.path }

// parameters are the parameters of the operation and of its path, with references
// resolved.
func (o described) parameters(t *testing.T, d document) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, source := range []any{o.item["parameters"], o.op["parameters"]} {
		list, _ := source.([]any)
		for _, entry := range list {
			parameter := object(t, entry, o.String()+": parameter")
			if ref, ok := parameter["$ref"].(string); ok {
				name, local := strings.CutPrefix(ref, parameterPrefix)
				require.Truef(t, local, "%s: parameter reference %q", o, ref)
				parameter = object(t, d.components(t, "parameters")[name], "parameter "+name)
			}
			out = append(out, parameter)
		}
	}
	return out
}

// described returns the operations of the document, ordered by path and method.
func (d document) described(t *testing.T) []described {
	t.Helper()
	paths := object(t, d["paths"], "paths")
	var out []described
	for _, path := range slices.Sorted(maps.Keys(paths)) {
		item := object(t, paths[path], path)
		for _, key := range slices.Sorted(maps.Keys(item)) {
			switch key {
			case "get", "put", "post", "patch", "delete":
				out = append(out, described{
					method: strings.ToUpper(key), path: path,
					item: item, op: object(t, item[key], key+" "+path),
				})
			case "parameters":
			default:
				require.Failf(t, "unexpected member of a path", "%s: %s", path, key)
			}
		}
	}
	return out
}

// walk calls visit for every object in the value, with the path that leads to it.
func walk(value any, path string, visit func(path string, node map[string]any)) {
	switch v := value.(type) {
	case map[string]any:
		visit(path, v)
		for _, key := range slices.Sorted(maps.Keys(v)) {
			walk(v[key], path+"/"+key, visit)
		}
	case []any:
		for i, entry := range v {
			walk(entry, fmt.Sprintf("%s/%d", path, i), visit)
		}
	}
}

// reference returns what a schema refers to: the reference it is, or the single
// reference of its allOf (the way to give a referenced schema a description, a default
// or nullable in OpenAPI 3.0).
func reference(schema map[string]any) (string, bool) {
	if ref, ok := schema["$ref"].(string); ok {
		return ref, true
	}
	if all, ok := schema["allOf"].([]any); ok && len(all) == 1 {
		if inner, ok := all[0].(map[string]any); ok {
			ref, ok := inner["$ref"].(string)
			return ref, ok
		}
	}
	return "", false
}

func stringSet(t *testing.T, value any, what string) []string {
	t.Helper()
	if value == nil {
		return nil
	}
	list, ok := value.([]any)
	require.Truef(t, ok, "%s is a list, got %T", what, value)
	out := make([]string, len(list))
	for i, entry := range list {
		out[i], ok = entry.(string)
		require.Truef(t, ok, "%s[%d] is a string", what, i)
	}
	slices.Sort(out)
	return out
}

func TestDocumentIsOpenAPI303(t *testing.T) {
	doc := contract(t)
	require.Equal(t, "3.0.3", doc["openapi"], "oapi-codegen reads OpenAPI 3.0")
	require.Equal(t, "v2", object(t, doc["info"], "info")["version"])
}

// TestOperations: the document has exactly the operations of the plan, each with its
// method, its path and the roles that permit it.
func TestOperations(t *testing.T) {
	doc := contract(t)
	byRoute := map[string]described{}
	for _, op := range doc.described(t) {
		byRoute[op.String()] = op
	}

	for _, want := range operations() {
		t.Run(want.id, func(t *testing.T) {
			got, ok := byRoute[want.method+" "+want.path]
			require.Truef(t, ok, "the document has %s %s", want.method, want.path)
			require.Equal(t, want.id, got.op["operationId"])

			roles := slices.Clone(want.roles)
			slices.Sort(roles)
			require.Equal(t, roles, stringSet(t, got.op["x-odg-roles"], "x-odg-roles"))
			require.Equal(t, permitting(want.method, want.path), roles, "the roles follow the built-in permissions")

			description, _ := got.op["description"].(string)
			_, rules, found := strings.Cut(description, "Roles: ")
			require.True(t, found, "the description says who may call it")
			sentence, tenancy, found := strings.Cut(rules, ". Tenancy: ")
			require.True(t, found, "the description says how tenancy filters it")
			require.NotEmpty(t, strings.TrimSpace(tenancy))
			for _, role := range []string{reader, writer, admin, scanner} {
				require.Equalf(t, slices.Contains(roles, role), strings.Contains(sentence, "`"+role+"`"),
					"the description names role %s exactly when it permits the operation: %q", role, sentence)
			}
			require.NotEmpty(t, got.op["summary"])
		})
	}
	require.Len(t, byRoute, len(operations()), "the document has no other operation")
}

// permitting returns the roles whose built-in permissions cover a route (plan step 9
// and the tenant design): a reader may GET everything and POST the two operations that
// only read; a writer may do everything but what lies below /api/v2/triage-policies/
// and pushing reports, which writes what every tenant shares; an admin may do
// everything; a scanner may push reports and list scanners.
func permitting(method, path string) []string {
	var roles []string
	if method == http.MethodGet || path == "/api/v2/findings/query" || path == "/api/v2/rescorings/proposals" {
		roles = append(roles, reader)
	}
	pushes := path == "/api/v2/scan-reports" || path == "/api/v2/scan-reports/sarif"
	if !strings.HasPrefix(path, "/api/v2/triage-policies/") && !pushes {
		roles = append(roles, writer)
	}
	roles = append(roles, admin)
	if (method == http.MethodPost && pushes) || (method == http.MethodGet && path == "/api/v2/scanners") {
		roles = append(roles, scanner)
	}
	slices.Sort(roles)
	return roles
}

// recordingMux records the patterns the generated code registers.
type recordingMux struct {
	http.ServeMux

	patterns []string
}

func (m *recordingMux) HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request)) {
	m.patterns = append(m.patterns, pattern)
	m.ServeMux.HandleFunc(pattern, handler)
}

// TestGeneratedRoutes: the generated code is the one of this document. It registers the
// routes of the operation table, as patterns a per-route middleware can be keyed on.
func TestGeneratedRoutes(t *testing.T) {
	mux := &recordingMux{}
	odgv2.HandlerWithOptions(nil, odgv2.StdHTTPServerOptions{BaseRouter: mux})

	var want []string
	for _, op := range operations() {
		want = append(want, op.method+" "+op.path)
	}
	require.ElementsMatch(t, want, mux.patterns)
}

// TestRoles: the Role schema lists the built-in roles, and no operation names another.
func TestRoles(t *testing.T) {
	doc := contract(t)
	roles := stringSet(t, doc.schema(t, "Role")["enum"], "Role.enum")
	require.Equal(t, []string{admin, reader, scanner, writer}, roles)
	for _, op := range doc.described(t) {
		for _, role := range stringSet(t, op.op["x-odg-roles"], "x-odg-roles") {
			require.Containsf(t, roles, role, "%s", op)
		}
	}
}

// TestReferences: every reference resolves. A reference into the scanner contract uses
// exactly the spelling the import mapping of oapi-codegen.yaml has, and names a schema
// that contract defines.
func TestReferences(t *testing.T) {
	doc := contract(t)

	// Read the way the reference says, relative to this directory.
	data, err := os.ReadFile(scannerContract)
	require.NoError(t, err, "the relative path of the references leads to the scanner contract")
	scannerSchemas := parseDocument(t, data).components(t, "schemas")

	config, err := os.ReadFile("oapi-codegen.yaml")
	require.NoError(t, err)
	require.Contains(t, string(config), "\n  "+scannerContract+": ocm.software/open-component-model/bindings/go/scan/service/v1\n",
		"the import mapping has the same spelling")

	external := map[string]int{}
	walk(map[string]any(doc), "", func(path string, node map[string]any) {
		ref, ok := node["$ref"]
		if !ok {
			return
		}
		target, ok := ref.(string)
		require.Truef(t, ok, "%s: $ref is a string", path)
		require.Lenf(t, node, 1, "%s: a reference has no other member (OpenAPI 3.0 ignores them)", path)

		if name, ok := strings.CutPrefix(target, scannerContract+schemaPrefix); ok {
			require.Containsf(t, scannerSchemas, name, "%s: the scanner contract defines %s", path, name)
			external[name]++
			return
		}
		require.NotContainsf(t, target, "openapi.yaml", "%s: %q must be spelled %s#…", path, target, scannerContract)
		for prefix, kind := range map[string]string{schemaPrefix: "schemas", parameterPrefix: "parameters", responsePrefix: "responses"} {
			if name, ok := strings.CutPrefix(target, prefix); ok {
				require.Containsf(t, doc.components(t, kind), name, "%s: %s", path, target)
				return
			}
		}
		require.Failf(t, "unknown kind of reference", "%s: %q", path, target)
	})
	require.Zero(t, external["Resource"], "a resource is the one of this document, which says whose it is")
	require.Positive(t, external["ScanReport"], "a pushed report is the one of the scanner contract")
}

// TestResourceIsTheOneOfTheScannerContractWithItsTenant: what the service returns as a
// resource has the members a scanner is given plus the tenant, under the same names, so
// that the two never drift apart; a selector has the same members, none of them added.
func TestResourceIsTheOneOfTheScannerContractWithItsTenant(t *testing.T) {
	data, err := os.ReadFile(scannerContract)
	require.NoError(t, err)
	members := func(d document, schema string) []string {
		return slices.Sorted(maps.Keys(object(t, d.schema(t, schema)["properties"], schema)))
	}
	want := append(members(parseDocument(t, data), "Resource"), "tenant")
	slices.Sort(want)

	doc := contract(t)
	require.Equal(t, want, members(doc, "Resource"))
	require.Equal(t, want, members(doc, "UsageSelector"))
	require.Equal(t, []string{"kind", "name", "tenant", "type"}, stringSet(t, doc.schema(t, "Resource")["required"], "Resource.required"))
	require.Equal(t, []string{"name", "type"}, stringSet(t, doc.schema(t, "UsageSelector")["required"], "UsageSelector.required"))
}

// TestSchemaRules pins the rules the generated code and strict decoding depend on.
func TestSchemaRules(t *testing.T) {
	doc := contract(t)
	walk(map[string]any(doc), "", func(path string, node map[string]any) {
		// A union type gets a generated UnmarshalJSON that strict decoding cannot look
		// into, and pulls encoding/json v1 into the generated file.
		require.NotContainsf(t, node, "oneOf", "%s", path)
		require.NotContainsf(t, node, "anyOf", "%s", path)

		if all, ok := node["allOf"]; ok {
			_, single := reference(node)
			require.Truef(t, single, "%s: allOf wraps exactly one reference, got %v", path, all)
			require.NotContainsf(t, node, "properties", "%s: allOf does not extend", path)
		}

		_, isSchema := node["type"].(string)
		if !isSchema {
			return
		}
		switch node["type"] {
		case "object":
			// Both together also get a generated UnmarshalJSON.
			if _, ok := node["properties"]; ok {
				require.NotContainsf(t, node, "additionalProperties", "%s: an object has members or is a map, not both", path)
			}
			properties, _ := node["properties"].(map[string]any)
			for _, name := range stringSet(t, node["required"], path+"/required") {
				require.Containsf(t, properties, name, "%s: required member %s is defined", path, name)
				member := object(t, properties[name], path+"/"+name)
				if member["type"] == "array" {
					require.NotContainsf(t, member, "nullable", "%s: required array %s is never null", path, name)
				}
			}
		case "number":
			require.Equalf(t, "double", node["format"], "%s: a number without format is a float32", path)
		case "array":
			require.Containsf(t, node, "items", "%s", path)
			require.NotContainsf(t, node, "nullable", "%s: an array is absent or there, never null", path)
		}
		if _, raw := node["x-go-type"]; raw {
			require.Equalf(t, "jsontext.Value", node["x-go-type"], "%s", path)
			require.Equalf(t, map[string]any{"path": "encoding/json/jsontext"}, node["x-go-type-import"], "%s", path)
			require.Equalf(t, true, node["additionalProperties"], "%s: raw JSON is documented as a free-form object", path)
		}
	})
}

// TestEnvelopes: every request and every answer is a named schema (an inline one becomes
// an anonymous struct in the generated client), and every operation declares the errors
// that can always happen.
func TestEnvelopes(t *testing.T) {
	doc := contract(t)
	jsonSchema := func(t *testing.T, holder any, what string) string {
		t.Helper()
		content := object(t, object(t, holder, what)["content"], what+": content")
		require.Lenf(t, content, 1, "%s: one media type", what)
		schema := object(t, object(t, content["application/json"], what+": application/json")["schema"], what+": schema")
		ref, ok := schema["$ref"].(string)
		require.Truef(t, ok, "%s: the schema is a reference", what)
		name, ok := strings.CutPrefix(ref, schemaPrefix)
		require.Truef(t, ok, "%s: the schema is one of this document, got %q", what, ref)
		return name
	}

	for _, op := range doc.described(t) {
		t.Run(fmt.Sprint(op.op["operationId"]), func(t *testing.T) {
			// A document of a standard format is no envelope of this contract: it has the
			// media types of its format and is passed on as raw JSON.
			id := fmt.Sprint(op.op["operationId"])
			if body, ok := op.op["requestBody"]; ok && id != "importVEX" && id != "ingestSARIF" {
				require.Equal(t, true, object(t, body, "requestBody")["required"])
				name := jsonSchema(t, body, "requestBody")
				require.Truef(t, strings.HasSuffix(name, "Request"), "the request schema %s is named …Request", name)
				require.Equal(t, "object", doc.schema(t, name)["type"])
			}

			responses := object(t, op.op["responses"], "responses")
			successes := 0
			for _, status := range slices.Sorted(maps.Keys(responses)) {
				response := object(t, responses[status], status)
				if status[0] != '2' {
					ref, _ := response["$ref"].(string)
					require.Equalf(t, responsePrefix+errorResponse(status), ref, "%s is the shared error answer", status)
					continue
				}
				successes++
				require.NotEmptyf(t, response["description"], "%s has a description", status)
				if _, ok := response["content"]; !ok {
					require.Containsf(t, []string{"202", "204"}, status, "%s has a body", status)
					continue
				}
				if id == "exportScanPolicy" {
					continue
				}
				name := jsonSchema(t, response, status)
				// oapi-codegen names the answer of the generated client <Operation>Response.
				require.Falsef(t, strings.HasSuffix(name, "Response"), "the answer schema %s does not collide with the generated client", name)
				properties, _ := doc.schema(t, name)["properties"].(map[string]any)
				if _, paged := properties["next_page_token"]; paged {
					require.Contains(t, stringSet(t, doc.schema(t, name)["required"], name), "next_page_token")
					requirePaging(t, doc, op)
				}
			}
			require.Equal(t, 1, successes, "one successful answer")

			// Authentication, authorisation and failure of the service can meet every request.
			require.Contains(t, responses, "401")
			require.Contains(t, responses, "403")
			require.Contains(t, responses, "500")
			if _, hasBody := op.op["requestBody"]; hasBody || hasCheckedParameter(t, doc, op) {
				require.Contains(t, responses, "400", "a request that can be malformed can be answered 400")
			}
		})
	}

	for name, value := range doc.components(t, "responses") {
		require.Equalf(t, "Error", jsonSchema(t, value, "response "+name), "response %s", name)
	}
}

func errorResponse(status string) string {
	return map[string]string{
		"400": "InvalidArgument", "401": "Unauthenticated", "403": "PermissionDenied",
		"404": "NotFound", "409": "Conflict", "422": "RepositoryNotAllowed", "429": "Busy", "500": "Internal",
	}[status]
}

// hasCheckedParameter reports whether the operation has a parameter that can be wrong:
// one in the query, or one in the path that is not just any string.
func hasCheckedParameter(t *testing.T, doc document, op described) bool {
	t.Helper()
	for _, parameter := range op.parameters(t, doc) {
		schema := object(t, parameter["schema"], "parameter schema")
		if parameter["in"] == "query" || schema["type"] != "string" || schema["pattern"] != nil {
			return true
		}
	}
	return false
}

// requirePaging requires the paging members of a list: the shared query parameters, or,
// for a list that is asked for with a body, the same members in the body.
func requirePaging(t *testing.T, doc document, op described) {
	t.Helper()
	if _, ok := op.op["requestBody"]; ok {
		request := object(t, doc.schema(t, "QueryFindingsRequest")["properties"], "QueryFindingsRequest")
		require.Equal(t, object(t, doc.components(t, "parameters")["PageSize"], "PageSize")["schema"], request["page_size"],
			"paging in a body has the bounds of the query parameter")
		require.Contains(t, request, "page_token")
		return
	}
	var names []string
	for _, parameter := range op.parameters(t, doc) {
		names = append(names, fmt.Sprint(parameter["name"]))
	}
	require.Contains(t, names, "page_size", "%s", op)
	require.Contains(t, names, "page_token", "%s", op)
}

// TestSecurity: both ways to authenticate are documented and apply to every operation.
func TestSecurity(t *testing.T) {
	doc := contract(t)
	schemes := doc.components(t, "securitySchemes")
	require.Equal(t, "bearer", object(t, schemes["bearer"], "bearer")["scheme"])
	session := object(t, schemes["session"], "session")
	require.Equal(t, "cookie", session["in"])
	require.Equal(t, "bearer_token", session["name"], "the session cookie of the auth package")

	require.Equal(t, []any{map[string]any{"bearer": []any{}}, map[string]any{"session": []any{}}}, doc["security"])
	for _, op := range doc.described(t) {
		require.NotContainsf(t, op.op, "security", "%s: no operation is exempt", op)
	}
}
