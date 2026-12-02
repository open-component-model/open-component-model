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
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
)

// legacyApp is the component of the tests of the legacy API.
const legacyApp = "example.org/app"

// Test_Integration_LegacyMetadata walks what a Python extension and the dashboard do
// with the legacy API, through the real service: an extension uploads findings and scan
// information, the dashboard reads them back, shows the compliance summary, asks for
// rescoring proposals and rescores, and both delete again.
func Test_Integration_LegacyMetadata(t *testing.T) {
	env := startAPI(t)
	archive := newLegacyArchive(t)
	archive.publish(legacyApp, "1.0.0", []string{"img"})
	env.legacyPutPolicy(legacyPolicy, "team", legacyApp, archive.specification())

	img := legacyArtefact(legacyApp, "1.0.0", "img", "1.0.0")
	summary := "/components/compliance-summary?" + url.Values{"component_name": {legacyApp}, "version": {"1.0.0"}}.Encode()
	proposals := "/rescore?" + url.Values{
		"componentName": {legacyApp}, "componentVersion": {"1.0.0"}, "artefactKind": {"resource"}, "artefactName": {"img"},
		"artefactVersion": {"1.0.0"}, "artefactType": {"ociImage"}, "artefactExtraId": {"{}"}, "type": {"finding/vulnerability"},
	}.Encode()
	// worst returns the entry of the compliance summary for vulnerabilities of the image.
	worst := func() map[string]any {
		t.Helper()
		answered := env.do("", http.MethodGet, summary, "")
		require.Equal(t, http.StatusOK, answered.Status, "%s", answered.Body)
		document := legacyDocument(t, answered.Body).(map[string]any)
		component := document["complianceSummary"].([]any)[0].(map[string]any)
		artefacts := component["artefacts"].([]any)
		require.Len(t, artefacts, 1)
		entries := artefacts[0].(map[string]any)["entries"].([]any)
		require.Len(t, entries, 1)
		assert.Equal(t, component["entries"], entries, "the component is as bad as its only artefact")
		return entries[0].(map[string]any)
	}

	t.Run("before anything is known the artefact was never scanned", func(t *testing.T) {
		assert.Equal(t, map[string]any{
			"type": "finding/vulnerability", "source": "trivy", "categorisation": "UNKNOWN", "value": -1.0, "scanStatus": "no_data",
		}, worst())
	})

	t.Run("an upload without entries does nothing", func(t *testing.T) {
		answered := env.do("", http.MethodPut, "/artefacts/metadata", `{"entries":[]}`)
		require.Equal(t, http.StatusOK, answered.Status, "%s", answered.Body)
		assert.Empty(t, answered.Body)
	})

	t.Run("findings, scan information and other metadata are uploaded", func(t *testing.T) {
		for range 2 {
			// Sent twice: an entry that is sent again replaces itself.
			answered := env.do("", http.MethodPut, "/artefacts/metadata", legacyFixture(t, "put_metadata.json"))
			require.Equal(t, http.StatusCreated, answered.Status, "%s", answered.Body)
			assert.Empty(t, answered.Body)
		}
		assert.EqualValues(t, 1, env.count("findings"))
		assert.EqualValues(t, 1, env.count("legacy_metadata"))
		assert.EqualValues(t, 1, env.count("resources"))
		assert.Equal(t, "upload", storetest.Value[string](t, env.db, `SELECT origin FROM resources`))
		assert.EqualValues(t, 2, storetest.Value[int64](t, env.db, `SELECT count(*) FROM events WHERE kind = 'metadata.put'`))
	})

	t.Run("they are read back in the envelope of odg-core", func(t *testing.T) {
		answered := env.legacyQuery("", []string{"finding/vulnerability", "meta/artefact_scan_info", "structure_info"}, img)
		legacyRequireFixture(t, "metadata_query.json", answered)

		// The dashboard asks for the artefacts of a component by name alone, too.
		byComponent := env.legacyQuery("", []string{"finding/vulnerability"}, `{"component_name":"`+legacyApp+`"}`)
		assert.Len(t, legacyEntries(t, byComponent), 1)
		other := env.legacyQuery("", []string{"finding/vulnerability"}, legacyArtefact(legacyApp, "1.0.0", "other", "1.0.0"))
		assert.Empty(t, legacyEntries(t, other))
		byDatasource := env.do("", http.MethodPost, "/artefacts/metadata/query?type=finding/vulnerability&datasource=trivy", `{"entries":[`+img+`]}`)
		assert.Empty(t, legacyEntries(t, byDatasource))
	})

	t.Run("the compliance summary shows the severity", func(t *testing.T) {
		legacyRequireFixture(t, "compliance_summary.json", env.do("", http.MethodGet, summary, ""))
	})

	t.Run("a rescoring is proposed with the severity of the scanner", func(t *testing.T) {
		legacyRequireFixture(t, "rescore_proposal.json", env.do("", http.MethodGet, proposals, ""))
	})

	t.Run("a rescoring for every version of the artefact is created", func(t *testing.T) {
		for range 2 {
			// Sent twice: a rescoring that is in force is not created again.
			answered := env.do("", http.MethodPost, "/rescore", legacyFixture(t, "post_rescore.json"))
			require.Equal(t, http.StatusCreated, answered.Status, "%s", answered.Body)
		}
		assert.EqualValues(t, 1, env.count("rescorings"))

		legacyRequireFixture(t, "metadata_query_rescorings.json", env.legacyQuery("", []string{"rescorings"}, img))
		legacyRequireFixture(t, "rescore_proposal_rescored.json", env.do("", http.MethodGet, proposals, ""))
		assert.Equal(t, map[string]any{
			"type": "finding/vulnerability", "source": "trivy", "categorisation": "CLEAN", "value": 0.0, "scanStatus": "ok",
		}, worst())
		// The finding is still listed, with the severity of its source: the dashboard
		// applies the rescoring itself.
		findings := legacyEntries(t, env.legacyQuery("", []string{"finding/vulnerability"}, img))
		require.Len(t, findings, 1)
	})

	t.Run("rescorings are narrowed by the type they refer to", func(t *testing.T) {
		query := func(referenced string) apiAnswer {
			return env.do("", http.MethodPost, "/artefacts/metadata/query?type=rescorings&referenced_type="+url.QueryEscape(referenced), `{"entries":[]}`)
		}
		assert.Len(t, legacyEntries(t, query("finding/vulnerability")), 1)
		assert.Empty(t, legacyEntries(t, query("finding/license")))
	})

	t.Run("deleting the rescoring revokes it", func(t *testing.T) {
		rescorings := legacyEntries(t, env.legacyQuery("", []string{"rescorings"}, img))
		require.Len(t, rescorings, 1)
		answered := env.do("", http.MethodDelete, "/artefacts/metadata", `{"entries":[`+string(rescorings[0])+`]}`)
		require.Equal(t, http.StatusNoContent, answered.Status, "%s", answered.Body)

		assert.Empty(t, legacyEntries(t, env.legacyQuery("", []string{"rescorings"}, img)))
		assert.EqualValues(t, 1, env.count("rescorings"), "a rescoring is revoked, never deleted")
		assert.EqualValues(t, 1, storetest.Value[int64](t, env.db, `SELECT count(*) FROM rescorings WHERE revoked_at IS NOT NULL`))
		assert.Equal(t, "CRITICAL", worst()["categorisation"])
	})

	t.Run("deleting the finding resolves it and keeps its row", func(t *testing.T) {
		findings := legacyEntries(t, env.legacyQuery("", []string{"finding/vulnerability"}, img))
		require.Len(t, findings, 1)
		for range 2 {
			answered := env.do("", http.MethodDelete, "/artefacts/metadata", `{"entries":[`+string(findings[0])+`]}`)
			require.Equal(t, http.StatusNoContent, answered.Status, "%s", answered.Body)
		}
		assert.Empty(t, legacyEntries(t, env.legacyQuery("", []string{"finding/vulnerability"}, img)))
		assert.EqualValues(t, 1, storetest.Value[int64](t, env.db, `SELECT count(*) FROM findings WHERE resolved_at IS NOT NULL`))
		assert.EqualValues(t, 1, storetest.Value[int64](t, env.db, `SELECT count(*) FROM events WHERE kind = 'finding.deleted'`))
		assert.Equal(t, "CLEAN", worst()["categorisation"], "the artefact was scanned and has nothing open")
	})

	t.Run("deleting other metadata marks it deleted", func(t *testing.T) {
		entries := legacyEntries(t, env.legacyQuery("", []string{"structure_info"}, img))
		require.Len(t, entries, 1)
		answered := env.do("", http.MethodDelete, "/artefacts/metadata", `{"entries":[`+string(entries[0])+`]}`)
		require.Equal(t, http.StatusNoContent, answered.Status, "%s", answered.Body)
		assert.Empty(t, legacyEntries(t, env.legacyQuery("", []string{"structure_info"}, img)))
		assert.EqualValues(t, 1, env.count("legacy_metadata"))
	})

	t.Run("what cannot be stored is refused before anything is written", func(t *testing.T) {
		events := env.count("events")
		entry := func(meta, data, more string) string {
			return `{"entries":[{"artefact":` + img + `,"meta":` + meta + `,"data":` + data + more + `}]}`
		}
		for name, body := range map[string]string{
			"an envelope member odg-core does not have": entry(`{"datasource":"bdba","type":"finding/vulnerability"}`, `{"severity":"LOW"}`, `,"id":"x"`),
			"a finding without severity":                entry(`{"datasource":"bdba","type":"finding/vulnerability"}`, `{"package_name":"a","package_version":"1","cve":"CVE-1"}`, ""),
			"a finding without what identifies it":      entry(`{"datasource":"bdba","type":"finding/vulnerability"}`, `{"severity":"LOW"}`, ""),
			"compliance snapshots":                      entry(`{"datasource":"bdba","type":"compliance/snapshots"}`, `{}`, ""),
			"an entry without datasource":               entry(`{"type":"finding/vulnerability"}`, `{}`, ""),
			"no document":                               `{"entries":`,
		} {
			answered := env.do("", http.MethodPut, "/artefacts/metadata", body)
			legacyRequireError(t, http.StatusBadRequest, answered, "")
			assert.NotEmpty(t, answered.Body, name)
		}
		assert.Equal(t, events, env.count("events"))
		wrongType := env.do("", http.MethodPost, "/rescore", entry(`{"datasource":"bdba","type":"finding/vulnerability"}`, `{"severity":"LOW"}`, ""))
		legacyRequireError(t, http.StatusBadRequest, wrongType, "rescoring.meta.type='finding/vulnerability'")
		unknownType := env.do("", http.MethodGet, "/rescore?"+url.Values{
			"componentName": {legacyApp}, "componentVersion": {"1.0.0"}, "artefactKind": {"resource"}, "artefactName": {"img"},
			"artefactVersion": {"1.0.0"}, "artefactType": {"ociImage"}, "type": {"finding/unheard-of"},
		}.Encode(), "")
		legacyRequireError(t, http.StatusNotFound, unknownType, `No configuration for finding type "finding/unheard-of" found`)
		missing := env.do("", http.MethodGet, "/rescore?componentName="+url.QueryEscape(legacyApp), "")
		legacyRequireError(t, http.StatusBadRequest, missing, "The componentVersion parameter is required.")
	})
}

// Test_Integration_LegacyRescoreScope is the case of the plan's verification of the
// service: a rescoring created through the legacy API for {package_name, cve} with
// scope artefact changes exactly the usages of that resource name, in every version.
func Test_Integration_LegacyRescoreScope(t *testing.T) {
	env := startAPI(t)
	env.putPolicy(legacyPolicy, "team", legacyApp, odgv2.Origin{})
	env.expand(legacyPolicy, "",
		apiResource(legacyApp, "1.0.0", "img", "1.0.0", 1), apiResource(legacyApp, "1.1.0", "img", "1.1.0", 2),
		apiResource(legacyApp, "1.0.0", "base", "3.19", 3), apiResource(legacyApp, "1.1.0", "base", "3.19", 3),
	)
	for artifact := 1; artifact <= 3; artifact++ {
		env.commit("trivy", artifact, store.ScanKindContent, env.apiReport(scan.PlatformResult{
			Vulnerabilities: []scan.VulnerabilityFinding{apiVulnerability("CVE-2024-0001", 9.8)},
		}))
	}
	severities := func() map[string]string {
		t.Helper()
		effective := map[string]string{}
		for _, finding := range env.query(env.admin, odgv2.QueryFindingsRequest{PolicyID: legacyPolicy}) {
			effective[finding.Resource.Name+"@"+finding.Resource.ComponentVersion] = finding.EffectiveSeverity
		}
		return effective
	}
	require.Equal(t, map[string]string{
		"img@1.0.0": "CRITICAL", "img@1.1.0": "CRITICAL", "base@1.0.0": "CRITICAL", "base@1.1.0": "CRITICAL",
	}, severities())

	answered := env.do("", http.MethodPost, "/rescore", legacyFixture(t, "post_rescore.json"))
	require.Equal(t, http.StatusCreated, answered.Status, "%s", answered.Body)
	assert.Equal(t, map[string]string{
		"img@1.0.0": "NONE", "img@1.1.0": "NONE", "base@1.0.0": "CRITICAL", "base@1.1.0": "CRITICAL",
	}, severities())

	t.Run("the rescoring is listed for the artefact it applies to, and for no other", func(t *testing.T) {
		assert.Len(t, legacyEntries(t, env.legacyQuery("", []string{"rescorings"}, legacyArtefact(legacyApp, "1.1.0", "img", "1.1.0"))), 1)
		assert.Empty(t, legacyEntries(t, env.legacyQuery("", []string{"rescorings"}, legacyArtefact(legacyApp, "1.1.0", "base", "3.19"))))
	})

	t.Run("rescorings come in the order in which they decide", func(t *testing.T) {
		rescoring := func(component, version, severity string) string {
			artefact := legacyArtefact(component, "", "img", version)
			if component == "" {
				artefact = `{"component_name":null,"component_version":null,"artefact_kind":null,"artefact":null}`
			}
			return `{"entries":[{"artefact":` + artefact + `,"meta":{"datasource":"delivery-dashboard","type":"rescorings"},"data":{` +
				`"finding":{"package_name":"openssl","cve":"CVE-2024-0001"},"referenced_type":"finding/vulnerability","severity":"` + severity +
				`","comment":"a decision of the tests","allowed_processing_time":"864000s","due_date":null}}]}`
		}
		// A global one that is newer, and one for a single version that is newer still.
		for _, body := range []string{rescoring("", "", "LOW"), rescoring(legacyApp, "1.1.0", "MEDIUM")} {
			require.Equal(t, http.StatusCreated, env.do("", http.MethodPost, "/rescore", body).Status)
		}
		entries := legacyEntries(t, env.legacyQuery("", []string{"rescorings"}, legacyArtefact(legacyApp, "1.1.0", "img", "1.1.0")))
		var listed []string
		for _, entry := range entries {
			var envelope struct {
				Data struct {
					Severity              string  `json:"severity"`
					AllowedProcessingTime *string `json:"allowed_processing_time"`
				} `json:"data"`
			}
			require.NoError(t, json.Unmarshal(entry, &envelope))
			listed = append(listed, envelope.Data.Severity)
			if envelope.Data.Severity != "NONE" {
				require.NotNil(t, envelope.Data.AllowedProcessingTime)
				assert.Equal(t, "864000s", *envelope.Data.AllowedProcessingTime)
			}
		}
		assert.Equal(t, []string{"MEDIUM", "NONE", "LOW"}, listed, "single, artefact, global")
		assert.Equal(t, map[string]string{
			"img@1.0.0": "NONE", "img@1.1.0": "MEDIUM", "base@1.0.0": "LOW", "base@1.1.0": "LOW",
		}, severities())
		// The version the single rescoring is not for sees the other two.
		assert.Len(t, legacyEntries(t, env.legacyQuery("", []string{"rescorings"}, legacyArtefact(legacyApp, "1.0.0", "img", "1.0.0"))), 2)
	})
}

// Test_Integration_LegacyTenancy shows that the legacy API shows a principal what
// /api/v2 shows it: the resources of the tenants of its bindings, and what was uploaded
// only when a binding covers the empty tenant.
func Test_Integration_LegacyTenancy(t *testing.T) {
	env := startAPI(t)
	archive := newLegacyArchive(t)
	archive.publish("example.org/a", "1.0.0", []string{"img"})
	archive.publish("example.org/b", "1.0.0", []string{"img"})
	env.legacyPutPolicy("a.x.a", "a/x", "example.org/a", archive.specification())
	env.legacyPutPolicy("b.y.b", "b/y", "example.org/b", archive.specification())
	env.legacyTrack("a.x.a", archive.specification(), apiResource("example.org/a", "1.0.0", "img", "1.0.0", 1))
	env.legacyTrack("b.y.b", archive.specification(), apiResource("example.org/b", "1.0.0", "img", "1.0.0", 2))
	for artifact := 1; artifact <= 2; artifact++ {
		env.commit("trivy", artifact, store.ScanKindContent, env.apiReport(scan.PlatformResult{
			Vulnerabilities: []scan.VulnerabilityFinding{apiVulnerability("CVE-2024-0001", 9.8)},
		}))
	}
	// An extension uploaded findings for an artefact no policy tracks.
	require.Equal(t, http.StatusCreated, env.do("", http.MethodPut, "/artefacts/metadata", legacyFixture(t, "put_metadata.json")).Status)

	env.as("reader-a", "reader:a/.*")
	env.as("writer-a", "writer:a/.*")
	env.as("scanner", "scanner:.*")
	both := []string{legacyArtefact("example.org/a", "1.0.0", "img", "1.0.0"), legacyArtefact("example.org/b", "1.0.0", "img", "1.0.0")}
	uploaded := legacyArtefact(legacyApp, "1.0.0", "img", "1.0.0")
	types := []string{"finding/vulnerability", "meta/artefact_scan_info", "structure_info"}

	t.Run("the query returns what the tenants of the principal track", func(t *testing.T) {
		assert.Len(t, legacyEntries(t, env.legacyQuery("", types, both...)), 4, "a finding and a scan per artefact")
		entries := legacyEntries(t, env.legacyQuery("reader-a", types, both...))
		require.Len(t, entries, 2)
		for _, entry := range entries {
			assert.Contains(t, string(entry), `"component_name":"example.org/a"`)
		}
	})

	t.Run("uploads belong to no tenant", func(t *testing.T) {
		assert.Len(t, legacyEntries(t, env.legacyQuery("", types, uploaded)), 3)
		assert.Empty(t, legacyEntries(t, env.legacyQuery("reader-a", types, uploaded)))
		for _, principal := range []string{"reader-a", "writer-a"} {
			put := env.do(principal, http.MethodPut, "/artefacts/metadata", legacyFixture(t, "put_metadata.json"))
			legacyRequireError(t, http.StatusForbidden, put, "")
		}
		// A rescoring that names no tenant belongs to none when the caller may write
		// that, and else to the one tenant of the caller that has such an artefact:
		// tenant a/x has none.
		rescore := env.do("writer-a", http.MethodPost, "/rescore", legacyFixture(t, "post_rescore.json"))
		legacyRequireError(t, http.StatusBadRequest, rescore, "the parameter tenant is required")
		foreign := env.do("writer-a", http.MethodPost, "/rescore?tenant=b/y", legacyFixture(t, "post_rescore.json"))
		legacyRequireError(t, http.StatusForbidden, foreign, "")
		remove := env.do("reader-a", http.MethodDelete, "/artefacts/metadata", `{"entries":[]}`)
		legacyRequireError(t, http.StatusForbidden, remove, "")
	})

	t.Run("a finding of another tenant cannot be deleted", func(t *testing.T) {
		foreign := legacyEntries(t, env.legacyQuery("", []string{"finding/vulnerability"}, both[1]))
		require.Len(t, foreign, 1)
		// As it was listed the entry names its tenant, which the principal may not write.
		require.Contains(t, string(foreign[0]), `"tenant":"b/y"`)
		named := env.do("writer-a", http.MethodDelete, "/artefacts/metadata", `{"entries":[`+string(foreign[0])+`]}`)
		legacyRequireError(t, http.StatusForbidden, named, `tenant "b/y"`)
		// As odg-core's clients send it, it names none.
		unnamed := strings.Replace(string(foreign[0]), `,"tenant":"b/y"`, "", 1)
		answered := env.do("writer-a", http.MethodDelete, "/artefacts/metadata", `{"entries":[`+unnamed+`]}`)
		require.Equal(t, http.StatusNoContent, answered.Status, "an entry that names nothing the principal sees is ignored")
		assert.EqualValues(t, 0, storetest.Value[int64](t, env.db, `SELECT count(*) FROM findings WHERE resolved_at IS NOT NULL`))

		own := legacyEntries(t, env.legacyQuery("writer-a", []string{"finding/vulnerability"}, both[0]))
		require.Len(t, own, 1)
		require.Equal(t, http.StatusNoContent, env.do("writer-a", http.MethodDelete, "/artefacts/metadata", `{"entries":[`+string(own[0])+`]}`).Status)
		assert.EqualValues(t, 1, storetest.Value[int64](t, env.db, `SELECT count(*) FROM findings WHERE resolved_at IS NOT NULL`))
	})

	t.Run("the compliance summary and the component routes know the components of the tenants only", func(t *testing.T) {
		summary := func(principal, component string) apiAnswer {
			return env.do(principal, http.MethodGet, "/components/compliance-summary?"+url.Values{"component_name": {component}, "version": {"1.0.0"}}.Encode(), "")
		}
		require.Equal(t, http.StatusOK, summary("reader-a", "example.org/a").Status)
		legacyRequireError(t, http.StatusNotFound, summary("reader-a", "example.org/b"), "component_name='example.org/b' not found")
		require.Equal(t, http.StatusOK, summary("", "example.org/b").Status)
		component := env.do("reader-a", http.MethodGet, "/ocm/component?component_name="+url.QueryEscape("example.org/b"), "")
		legacyRequireError(t, http.StatusNotFound, component, "not found")
	})

	t.Run("a role that reads nothing is refused", func(t *testing.T) {
		legacyRequireError(t, http.StatusForbidden, env.legacyQuery("scanner", types, both...), "")
		legacyRequireError(t, http.StatusForbidden, env.do("scanner", http.MethodGet, "/service-extensions/backlog-items?service=trivy", ""), "")
		// What every role may read stays readable.
		assert.Equal(t, http.StatusOK, env.do("scanner", http.MethodGet, "/service-extensions", "").Status)
		assert.Equal(t, http.StatusOK, env.do("scanner", http.MethodGet, "/features", "").Status)
	})
}
