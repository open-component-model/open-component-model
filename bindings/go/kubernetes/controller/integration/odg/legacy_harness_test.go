package odg_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob/filesystem"
	"ocm.software/open-component-model/bindings/go/ctf"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/oci"
	ocictf "ocm.software/open-component-model/bindings/go/oci/ctf"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
)

// The harness of the tests of the legacy API. They run on the service of the tests of
// /api/v2 (startAPI) and send what the dashboard and odg-client send; answers are
// compared with the fixtures of the legacy package.

// legacyAny is what a fixture writes where a value differs from run to run (an instant
// of the database, an id): the answer must have a value there, whatever it is.
const legacyAny = "<any>"

// legacyPolicy is the id of the scan policy of tenant "team" most tests have: the name
// of the tenant, a dot and a name of one label, as the service asks of a policy that no
// cluster mirrors.
const legacyPolicy = "team.app"

// legacyFixtures is where the fixtures of the legacy package are, seen from this
// package.
var legacyFixtures = filepath.Join("..", "..", "internal", "odg", "legacy", "testdata")

// legacyFixture reads a fixture of the legacy package.
func legacyFixture(t *testing.T, name string) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(legacyFixtures, name))
	require.NoError(t, err)
	return string(content)
}

// legacyDocument decodes a JSON document.
func legacyDocument(t *testing.T, document []byte) any {
	t.Helper()
	var decoded any
	require.NoError(t, json.Unmarshal(document, &decoded), "no JSON document: %s", document)
	return decoded
}

// legacyEqual compares an answer with what a fixture expects of it, member by member:
// objects have the same members, arrays the same length and order, and a value the
// fixture writes as legacyAny is there and not null.
func legacyEqual(t *testing.T, expected, actual any, path string) bool {
	t.Helper()
	switch want := expected.(type) {
	case string:
		if want == legacyAny {
			return assert.NotNil(t, actual, "%s has no value", path)
		}
	case map[string]any:
		got, ok := actual.(map[string]any)
		if !assert.True(t, ok, "%s is %v, not an object", path, actual) {
			return false
		}
		equal := true
		for member, value := range want {
			if _, present := got[member]; !assert.True(t, present, "%s.%s is missing", path, member) {
				equal = false
				continue
			}
			equal = legacyEqual(t, value, got[member], path+"."+member) && equal
		}
		for member := range got {
			if _, known := want[member]; !known {
				equal = assert.Fail(t, "an unexpected member", "%s.%s = %v", path, member, got[member]) && equal
			}
		}
		return equal
	case []any:
		got, ok := actual.([]any)
		if !assert.True(t, ok, "%s is %v, not an array", path, actual) ||
			!assert.Len(t, got, len(want), "%s: %v", path, actual) {
			return false
		}
		equal := true
		for i := range want {
			equal = legacyEqual(t, want[i], got[i], fmt.Sprintf("%s[%d]", path, i)) && equal
		}
		return equal
	}
	return assert.Equal(t, expected, actual, path)
}

// legacyRequireFixture requires an answer to be what a fixture expects.
func legacyRequireFixture(t *testing.T, fixture string, answered apiAnswer) {
	t.Helper()
	require.Equal(t, http.StatusOK, answered.Status, "%s", answered.Body)
	require.Equal(t, "application/json", answered.Header.Get("Content-Type"))
	require.Equal(t, "nosniff", answered.Header.Get("X-Content-Type-Options"))
	expected := legacyDocument(t, []byte(legacyFixture(t, fixture)))
	require.True(t, legacyEqual(t, expected, legacyDocument(t, answered.Body), "$"), "the answer is not %s:\n%s", fixture, answered.Body)
}

// legacyRequireError requires an answer to be an error as odg-core answers one: the
// status and a plain text that says something.
func legacyRequireError(t *testing.T, status int, answered apiAnswer, contains string) {
	t.Helper()
	require.Equal(t, status, answered.Status, "%s", answered.Body)
	require.Equal(t, "text/plain; charset=utf-8", answered.Header.Get("Content-Type"))
	require.Contains(t, string(answered.Body), contains)
}

// legacyArtefact is the ComponentArtefactId of a resource of the tests, as a client
// sends it.
func legacyArtefact(component, componentVersion, name, version string) string {
	quote := func(s string) string {
		if s == "" {
			return "null"
		}
		return `"` + s + `"`
	}
	return `{"component_name":` + quote(component) + `,"component_version":` + quote(componentVersion) +
		`,"artefact_kind":"resource","artefact":{"artefact_name":` + quote(name) + `,"artefact_version":` + quote(version) +
		`,"artefact_type":"ociImage","artefact_extra_id":{}},"references":[]}`
}

// legacyQuery asks for the metadata of artefacts.
func (e *apiEnv) legacyQuery(principal string, types []string, artefacts ...string) apiAnswer {
	e.t.Helper()
	query := url.Values{"type": types}
	return e.do(principal, http.MethodPost, "/artefacts/metadata/query?"+query.Encode(), `{"entries":[`+strings.Join(artefacts, ",")+`]}`)
}

// legacyEntries returns the entries of an answer of the metadata query.
func legacyEntries(t *testing.T, answered apiAnswer) []jsontext.Value {
	t.Helper()
	require.Equal(t, http.StatusOK, answered.Status, "%s", answered.Body)
	var entries []jsontext.Value
	require.NoError(t, json.Unmarshal(answered.Body, &entries), "%s", answered.Body)
	return entries
}

// legacyArchive is a component repository in a directory (a CTF) that a test fills.
type legacyArchive struct {
	t    *testing.T
	path string
	repo *oci.Repository
}

func newLegacyArchive(t *testing.T) *legacyArchive {
	t.Helper()
	path := t.TempDir()
	fs, err := filesystem.NewFS(path, os.O_RDWR)
	require.NoError(t, err)
	repo, err := oci.NewRepository(ocictf.WithCTF(ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))), oci.WithTempDir(t.TempDir()))
	require.NoError(t, err)
	return &legacyArchive{t: t, path: path, repo: repo}
}

// specification returns the repository specification of the archive.
func (a *legacyArchive) specification() string {
	return fmt.Sprintf(`{"type":"CommonTransportFormat/v1","filePath":%q}`, a.path)
}

// legacyReference names a component version another one references.
type legacyReference struct{ component, version string }

// publish stores a component version with images of the given names, each in the
// version of the component, and references to other component versions.
func (a *legacyArchive) publish(name, version string, images []string, references ...legacyReference) {
	a.t.Helper()
	desc := &descriptor.Descriptor{
		Meta: descriptor.Meta{Version: "v2"},
		Component: descriptor.Component{
			ComponentMeta: descriptor.ComponentMeta{ObjectMeta: descriptor.ObjectMeta{Name: name, Version: version}},
			Provider:      descriptor.Provider{Name: "example.org"},
		},
	}
	for _, image := range images {
		access := fmt.Sprintf(`{"type":"OCIImage/v1","imageReference":"registry.example.org/%s:%s"}`, image, version)
		desc.Component.Resources = append(desc.Component.Resources, descriptor.Resource{
			ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: image, Version: version}},
			Type:        "ociImage",
			Relation:    descriptor.ExternalRelation,
			Access:      &ocmruntime.Raw{Type: ocmruntime.NewVersionedType("OCIImage", "v1"), Data: []byte(access)},
		})
	}
	for _, reference := range references {
		desc.Component.References = append(desc.Component.References, descriptor.Reference{
			ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{
				Name: reference.component[strings.LastIndex(reference.component, "/")+1:], Version: reference.version,
			}},
			Component: reference.component,
		})
	}
	require.NoError(a.t, a.repo.AddComponentVersion(a.t.Context(), desc))
}

// legacyPutPolicy puts a scan policy for a component of a repository through the API.
func (e *apiEnv) legacyPutPolicy(id, tenant, component, repository string) {
	e.t.Helper()
	resp, err := e.admin.PutScanPolicyWithResponse(e.t.Context(), id, odgv2.PutScanPolicyRequest{
		Tenant: tenant,
		Spec:   odgv2.ScanPolicySpec{Repository: jsontext.Value(repository), Component: component},
	})
	require.NoError(e.t, err)
	require.Equal(e.t, http.StatusOK, resp.StatusCode(), "%s", resp.Body)
}

// legacyTrack records resources as resolved from a repository and selected by a policy,
// as an expansion of the policy does, and returns their ids.
func (e *apiEnv) legacyTrack(policyID, repository string, resources ...scan.Resource) []int64 {
	e.t.Helper()
	ctx := e.t.Context()
	policy, err := e.store.GetPolicy(ctx, policyID)
	require.NoError(e.t, err)
	ids := make([]int64, 0, len(resources))
	for _, resource := range resources {
		ref, err := e.store.UpsertResource(ctx, policy.Tenant, resource, store.OriginPolicy, jsontext.Value(repository), jsontext.Value("[]"))
		require.NoError(e.t, err)
		ids = append(ids, ref.ID)
	}
	require.NoError(e.t, e.store.InTx(ctx, func(tx *store.Tx) error {
		if _, _, err := tx.SetPolicyResources(ctx, policyID, policy.Generation, ids); err != nil {
			return err
		}
		_, err := tx.Reassess(ctx, store.AssessScope{ResourceIDs: ids, Cause: store.AssessLink})
		return err
	}))
	return ids
}
