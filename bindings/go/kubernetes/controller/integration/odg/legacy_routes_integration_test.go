package odg_test

import (
	"encoding/json/v2"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/triage"
)

// Test_Integration_LegacyFeatures pins what GET /features tells the dashboard: the
// features the new model serves, with the configuration of the service, and as
// unavailable everything whose routes do not exist.
//
// The service of the tests runs with authentication turned off, and the requests carry
// no credentials: as odg-core with --shortcut-auth, the route is then served to
// everybody, with the same features as with authentication. odg-core has no feature
// that says how to log in (its dashboard reads that from /auth/configs), and none is
// reported here: the dashboard would not read it.
func Test_Integration_LegacyFeatures(t *testing.T) {
	env := startAPI(t)
	env.putPolicy(legacyPolicy, "team", legacyApp, odgv2.Origin{})
	env.putPolicy("team.other", "team", "example.org/other", odgv2.Origin{})

	answered := env.do("", http.MethodGet, "/features?profile=", "")
	legacyRequireFixture(t, "features.json", answered)
	env.as("everything", "reader:.*")
	authenticated := env.do("everything", http.MethodGet, "/features", "")
	assert.JSONEq(t, string(answered.Body), string(authenticated.Body), "with and without authentication the features are the same")

	var listed struct {
		Features []struct {
			Name        string `json:"name"`
			State       string `json:"state"`
			FindingCfgs []any  `json:"finding_cfgs"`
		} `json:"features"`
	}
	require.NoError(t, json.Unmarshal(answered.Body, &listed))
	active, err := env.store.ActiveTriagePolicy(t.Context())
	require.NoError(t, err)
	expected, err := triage.MarshalFeatures(active.Findings)
	require.NoError(t, err)
	for _, feature := range listed.Features {
		assert.NotEqual(t, "jokes-api", feature.Name, "the dashboard would send cookies to a third party")
		assert.NotContains(t, feature.Name, "auth", "no feature of odg-core is about authentication")
		if feature.Name == "finding-configurations" {
			assert.Equal(t, legacyDocument(t, expected), any(feature.FindingCfgs), "the finding configurations of the policy in force")
			// The dashboard computes with seconds: 30 days for a critical vulnerability.
			assert.Contains(t, string(answered.Body), `"allowed_processing_time":2592000`)
		}
	}
	assert.NotContains(t, string(answered.Body), "sbom", "the SBOM download of the dashboard stays hidden")

	legacyRequireFixture(t, "profiles.json", env.do("", http.MethodGet, "/profiles", ""))

	t.Run("a principal sees the repositories of its tenants", func(t *testing.T) {
		env.as("reader-x", "reader:x/.*")
		restricted := env.do("reader-x", http.MethodGet, "/features", "")
		require.Equal(t, http.StatusOK, restricted.Status)
		assert.Contains(t, string(restricted.Body), `"ocm_repository_cfgs":[]`)
	})

	t.Run("the parameter tenant selects whose repositories are listed", func(t *testing.T) {
		own := env.do("", http.MethodGet, "/features?tenant=team", "")
		assert.JSONEq(t, string(answered.Body), string(own.Body))
		other := env.do("", http.MethodGet, "/features?tenant=nobody", "")
		require.Equal(t, http.StatusOK, other.Status)
		assert.Contains(t, string(other.Body), `"ocm_repository_cfgs":[]`)
		legacyRequireError(t, http.StatusForbidden, env.do("reader-x", http.MethodGet, "/features?tenant=team", ""), `tenant "team"`)
	})
}

// Test_Integration_LegacyComponents reads component versions through the legacy API
// from a repository the scan policies name.
func Test_Integration_LegacyComponents(t *testing.T) {
	env := startAPI(t)
	archive := newLegacyArchive(t)
	const lib = "example.org/lib"
	archive.publish(lib, "2.0.0", []string{"runtime"})
	archive.publish(legacyApp, "0.9.0", []string{"img"}, legacyReference{"example.org/gone", "9.9.9"})
	archive.publish(legacyApp, "1.0.0", []string{"img"})
	archive.publish(legacyApp, "1.1.0", []string{"img"}, legacyReference{lib, "2.0.0"})
	env.legacyPutPolicy(legacyPolicy, "team", legacyApp, archive.specification())

	get := func(path string, query url.Values) apiAnswer {
		return env.do("", http.MethodGet, path+"?"+query.Encode(), "")
	}
	app := func(more ...string) url.Values {
		query := url.Values{"component_name": {legacyApp}}
		for i := 0; i+1 < len(more); i += 2 {
			query.Set(more[i], more[i+1])
		}
		return query
	}

	t.Run("the descriptor of the greatest version, and of a named one", func(t *testing.T) {
		legacyRequireFixture(t, "component.json", get("/ocm/component", app("ocm_repo_url", "ignored.example.org", "raw", "false")))
		named := get("/ocm/component", app("version", "1.0.0"))
		require.Equal(t, http.StatusOK, named.Status, "%s", named.Body)
		assert.Contains(t, string(named.Body), `"version":"1.0.0"`)
		legacyRequireError(t, http.StatusNotFound, get("/ocm/component", app("version", "7.7.7")),
			`Component descriptor "example.org/app" in version "7.7.7" not found`)
		legacyRequireError(t, http.StatusNotFound, get("/ocm/component", url.Values{"component_name": {"example.org/unknown"}}),
			"component_name='example.org/unknown' not found")
		legacyRequireError(t, http.StatusBadRequest, get("/ocm/component", url.Values{}), "The component_name parameter is required.")
		legacyRequireError(t, http.StatusBadRequest, get("/ocm/component", app("raw", "perhaps")), "must be a boolean value")
	})

	t.Run("the versions, ascending", func(t *testing.T) {
		versions := func(query url.Values) string {
			answered := get("/ocm/component/versions", query)
			require.Equal(t, http.StatusOK, answered.Status, "%s", answered.Body)
			return string(answered.Body)
		}
		assert.JSONEq(t, `["0.9.0","1.0.0","1.1.0"]`, versions(app("version_filter", "releases_only")))
		assert.JSONEq(t, `["1.0.0","1.1.0"]`, versions(app("max", "2")))
		assert.JSONEq(t, `["0.9.0","1.0.0"]`, versions(app("version", "1.0.0")))
		assert.JSONEq(t, `["1.0.0"]`, versions(app("version", "1.0.0", "max", "1")))
		legacyRequireError(t, http.StatusBadRequest, get("/ocm/component/versions", app("max", "many")), "max")
	})

	t.Run("the dependencies, with the path to each", func(t *testing.T) {
		legacyRequireFixture(t, "dependencies_all.json", get("/ocm/component/dependencies", app("populate", "all")))
		legacyRequireFixture(t, "dependencies_references.json", get("/ocm/component/dependencies", app("populate", "componentReferences")))
		legacyRequireError(t, http.StatusBadRequest, get("/ocm/component/dependencies", app("populate", "everything")), "everything not implemented")
	})

	t.Run("a reference that cannot be resolved", func(t *testing.T) {
		legacyRequireError(t, http.StatusUnprocessableEntity, get("/ocm/component/dependencies", app("version", "0.9.0")), "example.org/gone")
		ignored := get("/ocm/component/dependencies", app("version", "0.9.0", "ignore_missing", "true", "populate", "componentReferences"))
		require.Equal(t, http.StatusOK, ignored.Status, "%s", ignored.Body)
		assert.JSONEq(t, `{"componentDependencies":[{"name":"example.org/app","version":"0.9.0","repositoryContexts":[],
			"comp_ref":[{"name":"example.org/app","version":"0.9.0","repositoryContexts":[]}]}]}`, string(ignored.Body))
	})

	t.Run("a component only another one references is read from where its resources were resolved", func(t *testing.T) {
		legacyRequireError(t, http.StatusNotFound, get("/ocm/component", url.Values{"component_name": {lib}}), "not found")
		env.legacyTrack(legacyPolicy, archive.specification(), apiResource(lib, "2.0.0", "runtime", "2.0.0", 5))
		answered := get("/ocm/component", url.Values{"component_name": {lib}})
		require.Equal(t, http.StatusOK, answered.Status, "%s", answered.Body)
		assert.Contains(t, string(answered.Body), `"name":"example.org/lib"`)
	})

	t.Run("the responsibles, of which there are none", func(t *testing.T) {
		legacyRequireFixture(t, "responsibles.json", get("/ocm/component/responsibles", app("version", "1.1.0", "artifact_name", "img")))
	})

	t.Run("the compliance summary follows the references as deep as asked", func(t *testing.T) {
		components := func(query url.Values) []string {
			answered := get("/components/compliance-summary", query)
			require.Equal(t, http.StatusOK, answered.Status, "%s", answered.Body)
			var summary struct {
				ComplianceSummary []struct {
					ComponentID struct {
						Name    string `json:"name"`
						Version string `json:"version"`
					} `json:"componentId"`
					Artefacts []struct {
						Entries []struct {
							Categorisation string `json:"categorisation"`
							ScanStatus     string `json:"scanStatus"`
						} `json:"entries"`
					} `json:"artefacts"`
				} `json:"complianceSummary"`
			}
			require.NoError(t, json.Unmarshal(answered.Body, &summary))
			var names []string
			for _, component := range summary.ComplianceSummary {
				names = append(names, component.ComponentID.Name+":"+component.ComponentID.Version)
				require.Len(t, component.Artefacts, 1)
				require.Len(t, component.Artefacts[0].Entries, 1)
				assert.Equal(t, "UNKNOWN", component.Artefacts[0].Entries[0].Categorisation, "nothing was scanned")
				assert.Equal(t, "no_data", component.Artefacts[0].Entries[0].ScanStatus)
			}
			return names
		}
		assert.Equal(t, []string{"example.org/app:1.1.0", "example.org/lib:2.0.0"}, components(app("version", "1.1.0")))
		assert.Equal(t, []string{"example.org/app:1.1.0", "example.org/lib:2.0.0"}, components(app("version", "greatest", "recursion_depth", "1", "profile", "x")))
		assert.Equal(t, []string{"example.org/app:1.1.0"}, components(app("version", "1.1.0", "recursion_depth", "0")))
		legacyRequireError(t, http.StatusUnprocessableEntity, get("/components/compliance-summary", app("version", "0.9.0")), "example.org/gone")
		legacyRequireError(t, http.StatusBadRequest, get("/components/compliance-summary", app()), "The version parameter is required.")
	})
}

// Test_Integration_LegacyBacklog drives the scan queue through the backlog routes of
// odg-core and lists the scanners as its extensions.
func Test_Integration_LegacyBacklog(t *testing.T) {
	env := startAPI(t)
	env.putPolicy(legacyPolicy, "team", legacyApp, odgv2.Origin{})
	env.expand(legacyPolicy, "", apiResource(legacyApp, "1.0.0", "img", "1.0.0", 1))
	img := legacyArtefact(legacyApp, "1.0.0", "img", "1.0.0")
	const items = "/service-extensions/backlog-items"

	t.Run("the scanners are the extensions", func(t *testing.T) {
		names := env.do("", http.MethodGet, "/service-extensions", "")
		require.Equal(t, http.StatusOK, names.Status)
		assert.JSONEq(t, `["trivy"]`, string(names.Body))
		statuses := env.do("", http.MethodGet, "/service-extensions/container-statuses?service=trivy", "")
		require.Equal(t, http.StatusOK, statuses.Status)
		assert.JSONEq(t, `[{"name":"trivy","ready":true,"state":{"running":{}}}]`, string(statuses.Body))
		none := env.do("", http.MethodGet, "/service-extensions/container-statuses?service=bdba", "")
		assert.JSONEq(t, `[]`, string(none.Body))
	})

	name := func() string {
		t.Helper()
		answered := env.do("", http.MethodGet, items+"?service=trivy", "")
		require.Equal(t, http.StatusOK, answered.Status, "%s", answered.Body)
		var listed []struct {
			Metadata struct {
				UID  string `json:"uid"`
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				Priority int `json:"priority"`
			} `json:"spec"`
		}
		require.NoError(t, json.Unmarshal(answered.Body, &listed))
		require.Len(t, listed, 1)
		assert.Equal(t, "trivy-"+listed[0].Metadata.UID, listed[0].Metadata.Name)
		return listed[0].Metadata.Name + "/" + string(rune('0'+listed[0].Spec.Priority))
	}

	t.Run("a scan is asked for, listed, raised and removed", func(t *testing.T) {
		empty := env.do("", http.MethodGet, items+"?service=trivy", "")
		assert.JSONEq(t, `[]`, string(empty.Body))

		created := env.do("", http.MethodPost, items+"?service=trivy&priority=HIGH", `{"artefacts":[`+img+`]}`)
		require.Equal(t, http.StatusCreated, created.Status, "%s", created.Body)
		assert.Empty(t, created.Body)
		legacyRequireFixture(t, "backlog_items.json", env.do("", http.MethodGet, items+"?service=trivy", ""))
		assert.EqualValues(t, 1, env.count("scan_tasks"))
		item, _, _ := strings.Cut(name(), "/")

		for _, spec := range []string{`{"spec":{"priority":8}}`, `{"spec":{"priority":"CRITICAL","timestamp":"2026-11-01T10:00:00Z"}}`} {
			updated := env.do("", http.MethodPut, items+"?name="+item, spec)
			require.Equal(t, http.StatusNoContent, updated.Status, "%s", updated.Body)
			assert.Equal(t, item+"/8", name())
		}
		// Without priority the dashboard asks with the highest; the task is the same.
		again := env.do("", http.MethodPost, items+"?service=trivy", `{"artefacts":[`+img+`]}`)
		require.Equal(t, http.StatusCreated, again.Status, "%s", again.Body)
		assert.EqualValues(t, 1, env.count("scan_tasks"))

		for _, gone := range []string{item, item, "trivy-999999", "nonsense"} {
			removed := env.do("", http.MethodDelete, items+"?name="+gone, "")
			require.Equal(t, http.StatusNoContent, removed.Status, "%s", removed.Body)
		}
		assert.EqualValues(t, 0, env.count("scan_tasks"))
		ignored := env.do("", http.MethodPut, items+"?name="+item, `{"spec":{"priority":2}}`)
		assert.Equal(t, http.StatusNoContent, ignored.Status, "an item that is gone is ignored")
	})

	t.Run("what cannot be asked for", func(t *testing.T) {
		legacyRequireError(t, http.StatusBadRequest, env.do("", http.MethodPost, items+"?service=trivy&priority=NONE", `{"artefacts":[`+img+`]}`), "NONE")
		legacyRequireError(t, http.StatusBadRequest, env.do("", http.MethodPost, items+"?service=trivy&priority=urgent", `{"artefacts":[`+img+`]}`), "urgent")
		legacyRequireError(t, http.StatusBadRequest, env.do("", http.MethodPost, items+"?service=bdba", `{"artefacts":[`+img+`]}`), "bdba")
		legacyRequireError(t, http.StatusBadRequest, env.do("", http.MethodPost, items, `{"artefacts":[`+img+`]}`), "The service parameter is required.")
		legacyRequireError(t, http.StatusBadRequest, env.do("", http.MethodGet, items, ""), "The service parameter is required.")
		legacyRequireError(t, http.StatusBadRequest, env.do("", http.MethodPut, items+"?name=trivy-1", `{"spec":{"priority":3}}`), "priority")
		uncovered := env.do("", http.MethodPost, items+"?service=trivy", `{"artefacts":[`+legacyArtefact(legacyApp, "1.0.0", "other", "1.0.0")+`]}`)
		legacyRequireError(t, http.StatusConflict, uncovered, "not covered by a scan policy")
		assert.EqualValues(t, 0, env.count("scan_tasks"))
	})
}

// Test_Integration_LegacyNotProvided pins that the routes of odg-core the new model
// does not serve answer 404, and that a route answers 405 for a method it does not have.
func Test_Integration_LegacyNotProvided(t *testing.T) {
	env := startAPI(t)
	for _, path := range []string{
		"/components/diff", "/components/sbom", "/components/upgrade-prs", "/components/tests", "/ocm/artefacts/blob", "/blob",
		"/cache", "/dora/dora-metrics", "/delivery/sprint-infos", "/delivery/sprint-infos/current",
		"/special-component/current-dependencies", "/service-extensions/runtime-artefacts", "/artefacts/metadata/query-attributes",
	} {
		answered := env.do("", http.MethodGet, path, "")
		assert.Equal(t, http.StatusNotFound, answered.Status, "GET %s: %s", path, answered.Body)
	}
	search := env.do("", http.MethodPost, "/artefacts/metadata/query/by-search-expression", `{}`)
	assert.Contains(t, []int{http.StatusNotFound, http.StatusMethodNotAllowed}, search.Status)
	// A GET for a path that only has other methods falls to the dashboard, which has no
	// such page.
	assert.Equal(t, http.StatusNotFound, env.do("", http.MethodGet, "/artefacts/metadata/query", "").Status)
	assert.Equal(t, http.StatusMethodNotAllowed, env.do("", http.MethodDelete, "/rescore", "").Status)
	assert.EqualValues(t, 0, storetest.Value[int64](t, env.db, `SELECT count(*) FROM events WHERE kind LIKE 'metadata.%'`))
}
