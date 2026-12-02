package odg_test

import (
	"encoding/json/v2"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
)

// legacyTenantsOf returns the member tenant of every entry of an answer that is a list,
// in the order of the answer.
func legacyTenantsOf(t *testing.T, answered apiAnswer) []string {
	t.Helper()
	require.Equal(t, http.StatusOK, answered.Status, "%s", answered.Body)
	var entries []struct {
		Tenant *string `json:"tenant"`
	}
	require.NoError(t, json.Unmarshal(answered.Body, &entries), "%s", answered.Body)
	tenants := make([]string, 0, len(entries))
	for _, entry := range entries {
		require.NotNil(t, entry.Tenant, "every entry says whose it is: %s", answered.Body)
		tenants = append(tenants, *entry.Tenant)
	}
	return tenants
}

// legacyUpload is a request body that uploads one finding of a datasource for an
// artefact; more adds members to the envelope.
func legacyUpload(artefact, cve, more string) string {
	return `{"entries":[{"artefact":` + artefact + `,"meta":{"datasource":"bdba","type":"finding/vulnerability"},"data":{` +
		`"severity":"HIGH","package_name":"zlib","package_version":"1.3","cve":"` + cve + `","cvss_score":7.5}` + more + `}]}`
}

// legacyRescoring is a request body that asks for one rescoring of the vulnerability of
// the tests; artefact says where it applies.
func legacyRescoring(artefact, severity, comment string) string {
	return `{"entries":[{"artefact":` + artefact + `,"meta":{"datasource":"delivery-dashboard","type":"rescorings"},"data":{` +
		`"finding":{"package_name":"openssl","cve":"CVE-2024-0001"},"referenced_type":"finding/vulnerability","severity":"` + severity +
		`","comment":"` + comment + `","matching_rules":["custom-rescoring"]}}]}`
}

// Test_Integration_LegacyTenants walks the rules of the legacy API about tenants through
// the real service: two tenants select the same resource, which is one usage each of
// the same content, and principals of the one, of the other, of both and of every
// tenant read, upload, rescore and delete.
func Test_Integration_LegacyTenants(t *testing.T) {
	env := startAPI(t)
	const shared, onlyB = "example.org/shared", "example.org/only-b"
	archive := newLegacyArchive(t)
	archive.publish(shared, "1.0.0", []string{"img", "extra"})
	archive.publish(onlyB, "1.0.0", []string{"img"})
	env.legacyPutPolicy("a.shared", "a", shared, archive.specification())
	env.legacyPutPolicy("b.shared", "b", shared, archive.specification())
	env.legacyPutPolicy("b.only", "b", onlyB, archive.specification())
	env.legacyTrack("a.shared", archive.specification(), apiResource(shared, "1.0.0", "img", "1.0.0", 1))
	env.legacyTrack("b.shared", archive.specification(), apiResource(shared, "1.0.0", "img", "1.0.0", 1))
	env.legacyTrack("b.only", archive.specification(), apiResource(onlyB, "1.0.0", "img", "1.0.0", 2))
	for artifact := 1; artifact <= 2; artifact++ {
		env.commit("trivy", artifact, store.ScanKindContent, env.apiReport(scan.PlatformResult{
			Vulnerabilities: []scan.VulnerabilityFinding{apiVulnerability("CVE-2024-0001", 9.8)},
		}))
	}
	require.EqualValues(t, 3, env.count("resources"), "the resource two tenants select is a usage of each")
	require.EqualValues(t, 2, env.count("artifacts"), "of the same content")

	env.as("reader-a", "reader:a")
	env.as("writer-a", "writer:a")
	env.as("writer-b", "writer:b")
	env.as("writer-ab", "writer:a", "writer:b")
	env.as("writer-a-reader-b", "writer:a", "reader:b")
	env.as("writer-all", "writer:.*")

	img := legacyArtefact(shared, "1.0.0", "img", "1.0.0")
	extra := legacyArtefact(shared, "1.0.0", "extra", "1.0.0")
	other := legacyArtefact(onlyB, "1.0.0", "img", "1.0.0")
	readTypes := []string{"finding/vulnerability", "meta/artefact_scan_info"}
	query := func(principal, tenant string, types []string, artefacts ...string) apiAnswer {
		t.Helper()
		values := url.Values{"type": types}
		if tenant != "-" {
			values.Set("tenant", tenant)
		}
		return env.do(principal, http.MethodPost, "/artefacts/metadata/query?"+values.Encode(), `{"entries":[`+strings.Join(artefacts, ",")+`]}`)
	}
	// effective returns the effective severity of the scanner's finding in the usage each
	// tenant has of the shared image.
	effective := func() string {
		t.Helper()
		return storetest.Value[string](t, env.db, `
			SELECT string_agg(r.tenant || '=' || a.effective_severity, ' ' ORDER BY r.tenant)
			FROM assessments a JOIN resources r ON r.id = a.resource_id JOIN findings f ON f.id = a.finding_id
			WHERE r.component_name = $1 AND r.name = 'img' AND f.datasource = 'trivy'`, shared)
	}
	require.Equal(t, "a=CRITICAL b=CRITICAL", effective())

	t.Run("reads return the usages of every tenant the principal sees, each with its tenant", func(t *testing.T) {
		for principal, expected := range map[string][]string{
			"reader-a":  {"a", "a"},
			"writer-b":  {"b", "b"},
			"writer-ab": {"a", "a", "b", "b"},
			"":          {"a", "a", "b", "b"},
		} {
			tenants := legacyTenantsOf(t, query(principal, "-", readTypes, img))
			slices.Sort(tenants)
			assert.Equal(t, expected, tenants, "a finding and a scan per usage, as %q", principal)
		}
	})

	t.Run("the parameter tenant selects the usages of one tenant", func(t *testing.T) {
		assert.Equal(t, []string{"a", "a"}, legacyTenantsOf(t, query("writer-ab", "a", readTypes, img)))
		assert.Equal(t, []string{"b", "b"}, legacyTenantsOf(t, query("", "b", readTypes, img)))
		assert.Empty(t, legacyTenantsOf(t, query("writer-all", "", readTypes, img)), "nothing of the image belongs to no tenant")
		legacyRequireError(t, http.StatusForbidden, query("reader-a", "b", readTypes, img), `tenant "b"`)
		legacyRequireError(t, http.StatusForbidden, query("reader-a", "", readTypes, img), `tenant ""`)
	})

	t.Run("an upload goes to the tenant it names and needs a writing role for it", func(t *testing.T) {
		put := func(principal, tenant, body string) apiAnswer {
			path := "/artefacts/metadata"
			if tenant != "-" {
				path += "?tenant=" + url.QueryEscape(tenant)
			}
			return env.do(principal, http.MethodPut, path, body)
		}
		// Without a name the upload belongs to no tenant.
		for _, principal := range []string{"reader-a", "writer-a", "writer-ab"} {
			legacyRequireError(t, http.StatusForbidden, put(principal, "-", legacyUpload(extra, "CVE-2024-0100", "")), `tenant ""`)
		}
		legacyRequireError(t, http.StatusForbidden, put("reader-a", "a", legacyUpload(extra, "CVE-2024-0100", "")), `tenant "a"`)
		legacyRequireError(t, http.StatusForbidden, put("writer-a", "b", legacyUpload(extra, "CVE-2024-0100", "")), `tenant "b"`)
		legacyRequireError(t, http.StatusBadRequest, put("writer-ab", "a", legacyUpload(extra, "CVE-2024-0100", `,"tenant":"b"`)), "the parameter tenant names")
		require.EqualValues(t, 3, env.count("resources"), "nothing was written")

		// An artefact no policy of the tenant resolved: content of its own per tenant.
		require.Equal(t, http.StatusCreated, put("writer-a", "a", legacyUpload(extra, "CVE-2024-0100", "")).Status)
		require.Equal(t, http.StatusCreated, put("writer-a", "-", legacyUpload(extra, "CVE-2024-0100", `,"tenant":"a"`)).Status,
			"the entry names the tenant itself; sent again it replaces itself")
		require.Equal(t, http.StatusCreated, put("writer-b", "b", legacyUpload(extra, "CVE-2024-0200", "")).Status)
		require.Equal(t, http.StatusCreated, put("writer-all", "-", legacyUpload(extra, "CVE-2024-0300", "")).Status)
		assert.Equal(t, "=1 a=1 b=1", storetest.Value[string](t, env.db, `
			SELECT string_agg(tenant || '=' || n, ' ' ORDER BY tenant) FROM (
				SELECT r.tenant, count(DISTINCT r.artifact_id) AS n FROM resources r WHERE r.name = 'extra' GROUP BY r.tenant) u`))
		assert.EqualValues(t, 3, storetest.Value[int64](t, env.db, `SELECT count(DISTINCT artifact_id) FROM resources WHERE name = 'extra'`),
			"without a digest nothing says that two tenants mean the same content")
		for principal, cve := range map[string]string{"writer-a": "CVE-2024-0100", "writer-b": "CVE-2024-0200"} {
			entries := legacyEntries(t, query(principal, "-", []string{"finding/vulnerability"}, extra))
			require.Len(t, entries, 1, "each tenant sees the finding uploaded for it, as %s", principal)
			assert.Contains(t, string(entries[0]), cve)
		}
		ofAll := legacyTenantsOf(t, query("writer-all", "-", []string{"finding/vulnerability"}, extra))
		slices.Sort(ofAll)
		assert.Equal(t, []string{"", "a", "b"}, ofAll)
	})

	t.Run("an upload onto content other tenants use needs a writing role for each of them", func(t *testing.T) {
		upload := legacyUpload(img, "CVE-2024-0400", "")
		findings := env.count("findings")
		alone := env.do("writer-a", http.MethodPut, "/artefacts/metadata?tenant=a", upload)
		legacyRequireError(t, http.StatusForbidden, alone, "other tenants")
		assert.NotContains(t, string(alone.Body), `"b"`, "a tenant the principal cannot see is not named")
		seeing := env.do("writer-a-reader-b", http.MethodPut, "/artefacts/metadata?tenant=a", upload)
		legacyRequireError(t, http.StatusForbidden, seeing, `tenant "b"`)
		assert.Equal(t, findings, env.count("findings"), "nothing was written")

		require.Equal(t, http.StatusCreated, env.do("writer-ab", http.MethodPut, "/artefacts/metadata?tenant=a", upload).Status)
		assert.Equal(t, findings+1, env.count("findings"))
		// The finding is one of the content: both tenants have it.
		for _, principal := range []string{"writer-a", "writer-b"} {
			assert.Contains(t, string(query(principal, "-", []string{"finding/vulnerability"}, img).Body), "CVE-2024-0400", principal)
		}
	})

	scoped := `{"component_name":"` + shared + `","component_version":null,"artefact_kind":"resource","artefact":{"artefact_name":"img",` +
		`"artefact_version":null,"artefact_type":"ociImage","artefact_extra_id":{}},"references":[]}`
	const everywhere = `{"component_name":null,"component_version":null,"artefact_kind":null,"artefact":null}`

	t.Run("a rescoring belongs to the tenant that is named, or that follows from who asks", func(t *testing.T) {
		rescore := func(principal, tenant, body string) apiAnswer {
			path := "/rescore"
			if tenant != "-" {
				path += "?tenant=" + url.QueryEscape(tenant)
			}
			return env.do(principal, http.MethodPost, path, body)
		}
		tenantOf := func(comment string) string {
			return storetest.Value[string](t, env.db, `SELECT tenant FROM rescorings WHERE comment = $1`, comment)
		}
		legacyRequireError(t, http.StatusForbidden, rescore("reader-a", "-", legacyRescoring(scoped, "NONE", "as a reader")), "")
		legacyRequireError(t, http.StatusForbidden, rescore("writer-a", "b", legacyRescoring(scoped, "NONE", "for another tenant")), "")
		legacyRequireError(t, http.StatusForbidden, rescore("writer-a", "", legacyRescoring(scoped, "NONE", "for every tenant")), "")

		// The one tenant of the caller that has the artefact.
		require.Equal(t, http.StatusCreated, rescore("writer-a", "-", legacyRescoring(scoped, "NONE", "decided by a")).Status)
		assert.Equal(t, "a", tenantOf("decided by a"))
		assert.Equal(t, "a=NONE b=CRITICAL", effective(), "a tenant decides for its own view alone")

		// Two tenants of the caller have it: the request has to say which.
		both := rescore("writer-ab", "-", legacyRescoring(scoped, "MEDIUM", "decided by somebody of both"))
		legacyRequireError(t, http.StatusBadRequest, both, `the parameter tenant is required`)
		assert.Contains(t, string(both.Body), `"a", "b"`)
		require.Equal(t, http.StatusCreated, rescore("writer-ab", "b", legacyRescoring(scoped, "MEDIUM", "decided for b")).Status)
		assert.Equal(t, "b", tenantOf("decided for b"))
		assert.Equal(t, "a=NONE b=MEDIUM", effective())

		// Who may write what belongs to no tenant decides for every tenant, as in odg-core.
		require.Equal(t, http.StatusCreated, rescore("writer-all", "-", legacyRescoring(everywhere, "LOW", "decided for everybody")).Status)
		assert.Empty(t, tenantOf("decided for everybody"))
		assert.Equal(t, "a=NONE b=MEDIUM", effective(), "the narrower scope of the tenant's own rescoring decides first")
		// A tenant may decide for all of its usages.
		require.Equal(t, http.StatusCreated, rescore("writer-a", "a", legacyRescoring(everywhere, "HIGH", "everything of a")).Status)
		assert.Equal(t, "a", tenantOf("everything of a"))
		// With PUT /artefacts/metadata the rule is the same.
		put := env.do("writer-b", http.MethodPut, "/artefacts/metadata", legacyRescoring(everywhere, "HIGH", "everything of b"))
		require.Equal(t, http.StatusCreated, put.Status, "%s", put.Body)
		assert.Equal(t, "b", tenantOf("everything of b"))
	})

	rescorings := func(principal, tenant string, artefacts ...string) []string {
		t.Helper()
		var listed []string
		for _, entry := range legacyEntries(t, query(principal, tenant, []string{"rescorings"}, artefacts...)) {
			var envelope struct {
				Tenant string `json:"tenant"`
				Data   struct {
					Comment string `json:"comment"`
				} `json:"data"`
			}
			require.NoError(t, json.Unmarshal(entry, &envelope))
			listed = append(listed, envelope.Tenant+": "+envelope.Data.Comment)
		}
		slices.Sort(listed)
		return listed
	}

	t.Run("a rescoring is listed with a usage only when it applies to it", func(t *testing.T) {
		ofNobody, ofA, ofB := ": decided for everybody", []string{"a: decided by a", "a: everything of a"}, []string{"b: decided for b", "b: everything of b"}
		assert.Equal(t, append([]string{ofNobody}, ofA...), rescorings("writer-a", "-", img))
		assert.Equal(t, append([]string{ofNobody}, ofB...), rescorings("writer-b", "-", img))
		assert.Equal(t, slices.Concat([]string{ofNobody}, ofA, ofB), rescorings("writer-ab", "-", img), "each applies to the usage of its tenant")
		assert.Equal(t, append([]string{ofNobody}, ofA...), rescorings("writer-ab", "a", img))
		assert.Equal(t, append([]string{ofNobody}, ofB...), rescorings("", "b", img))
		assert.Equal(t, []string{ofNobody}, rescorings("writer-all", "", img))
		// Only tenant b has this artefact: what tenant a decided for everything of its
		// own is not listed for it, whoever asks.
		for _, principal := range []string{"writer-ab", "writer-all", ""} {
			assert.Equal(t, []string{ofNobody, "b: everything of b"}, rescorings(principal, "-", other), principal)
		}
	})

	summary := func(principal, tenant string) map[string]string {
		t.Helper()
		values := url.Values{"component_name": {shared}, "version": {"1.0.0"}}
		if tenant != "-" {
			values.Set("tenant", tenant)
		}
		answered := env.do(principal, http.MethodGet, "/components/compliance-summary?"+values.Encode(), "")
		require.Equal(t, http.StatusOK, answered.Status, "%s", answered.Body)
		var document struct {
			ComplianceSummary []struct {
				Entries []struct {
					Categorisation string `json:"categorisation"`
				} `json:"entries"`
				Artefacts []struct {
					Artefact struct {
						Artefact struct {
							Name string `json:"artefact_name"`
						} `json:"artefact"`
					} `json:"artefact"`
					Tenant  *string `json:"tenant"`
					Entries []struct {
						Categorisation string `json:"categorisation"`
					} `json:"entries"`
				} `json:"artefacts"`
			} `json:"complianceSummary"`
		}
		require.NoError(t, json.Unmarshal(answered.Body, &document))
		require.Len(t, document.ComplianceSummary, 1)
		require.Len(t, document.ComplianceSummary[0].Entries, 1)
		views := map[string]string{"component": document.ComplianceSummary[0].Entries[0].Categorisation}
		for _, artefact := range document.ComplianceSummary[0].Artefacts {
			if artefact.Artefact.Artefact.Name != "img" {
				continue
			}
			require.NotNil(t, artefact.Tenant)
			require.Len(t, artefact.Entries, 1)
			views[*artefact.Tenant] = artefact.Entries[0].Categorisation
		}
		return views
	}

	t.Run("the compliance summary shows each tenant its own view", func(t *testing.T) {
		// The image has the scanner's finding, rescored per tenant, and the uploaded one.
		assert.Equal(t, "HIGH", summary("writer-a", "-")["a"])
		assert.NotContains(t, summary("writer-a", "-"), "b")
		ofBoth := summary("writer-ab", "-")
		assert.Contains(t, ofBoth, "a")
		assert.Contains(t, ofBoth, "b")
		assert.Equal(t, summary("writer-a", "-")["a"], ofBoth["a"])
		assert.Equal(t, summary("writer-b", "-")["b"], ofBoth["b"])
		assert.Equal(t, summary("writer-b", "b"), summary("writer-ab", "b"), "the parameter selects one view")
		assert.NotContains(t, summary("writer-ab", "b"), "a")
		forbidden := env.do("writer-a", http.MethodGet, "/components/compliance-summary?"+url.Values{"component_name": {shared}, "version": {"1.0.0"}, "tenant": {"b"}}.Encode(), "")
		legacyRequireError(t, http.StatusForbidden, forbidden, `tenant "b"`)
		// The component routes read from the repository a policy of the tenant names.
		missing := env.do("writer-ab", http.MethodGet, "/ocm/component?"+url.Values{"component_name": {onlyB}, "tenant": {"a"}}.Encode(), "")
		legacyRequireError(t, http.StatusNotFound, missing, "not found")
		found := env.do("writer-ab", http.MethodGet, "/ocm/component?"+url.Values{"component_name": {onlyB}, "tenant": {"b"}}.Encode(), "")
		assert.Equal(t, http.StatusOK, found.Status, "%s", found.Body)
	})

	t.Run("rescorings are proposed for the usage of each tenant", func(t *testing.T) {
		proposals := func(principal, tenant string) apiAnswer {
			values := url.Values{
				"componentName": {shared}, "componentVersion": {"1.0.0"}, "artefactKind": {"resource"}, "artefactName": {"img"},
				"artefactVersion": {"1.0.0"}, "artefactType": {"ociImage"}, "artefactExtraId": {"{}"}, "type": {"finding/vulnerability"},
			}
			if tenant != "-" {
				values.Set("tenant", tenant)
			}
			return env.do(principal, http.MethodGet, "/rescore?"+values.Encode(), "")
		}
		// Two findings of the image: the scanner's and the uploaded one.
		assert.Equal(t, []string{"a", "a"}, legacyTenantsOf(t, proposals("writer-a", "-")))
		assert.Equal(t, []string{"a", "a", "b", "b"}, legacyTenantsOf(t, proposals("writer-ab", "-")))
		assert.Equal(t, []string{"b", "b"}, legacyTenantsOf(t, proposals("writer-ab", "b")))
		assert.Empty(t, legacyTenantsOf(t, proposals("writer-all", "")))
		legacyRequireError(t, http.StatusForbidden, proposals("writer-a", "b"), `tenant "b"`)
		// The rescorings a proposal names are those of its tenant, and those of none.
		ofA := string(proposals("writer-ab", "a").Body)
		assert.Contains(t, ofA, "decided by a")
		assert.Contains(t, ofA, "decided for everybody")
		assert.NotContains(t, ofA, "decided for b")
	})

	t.Run("scans are asked for the content, whoever uses it", func(t *testing.T) {
		const items = "/service-extensions/backlog-items"
		// The image is one usage per tenant: asked for by somebody of both, it is one scan.
		created := env.do("writer-ab", http.MethodPost, items+"?service=trivy", `{"artefacts":[`+img+`]}`)
		require.Equal(t, http.StatusCreated, created.Status, "%s", created.Body)
		assert.EqualValues(t, 1, env.count("scan_tasks"))
		again := env.do("writer-ab", http.MethodPost, items+"?service=trivy&tenant=b", `{"artefacts":[`+img+`]}`)
		require.Equal(t, http.StatusCreated, again.Status, "%s", again.Body)
		assert.EqualValues(t, 1, env.count("scan_tasks"))
		// The task is listed once, with the usage of who asks.
		assert.Equal(t, []string{"a"}, legacyTenantsOf(t, env.do("writer-a", http.MethodGet, items+"?service=trivy", "")))
		assert.Equal(t, []string{"b"}, legacyTenantsOf(t, env.do("writer-b", http.MethodGet, items+"?service=trivy", "")))
		assert.Equal(t, []string{"b"}, legacyTenantsOf(t, env.do("writer-ab", http.MethodGet, items+"?service=trivy&tenant=b", "")))
		assert.Len(t, legacyTenantsOf(t, env.do("writer-ab", http.MethodGet, items+"?service=trivy", "")), 1)
		legacyRequireError(t, http.StatusForbidden, env.do("writer-a", http.MethodPost, items+"?service=trivy&tenant=b", `{"artefacts":[`+img+`]}`), `tenant "b"`)
	})

	t.Run("deleting follows the same rules", func(t *testing.T) {
		remove := func(principal, body string) apiAnswer {
			return env.do(principal, http.MethodDelete, "/artefacts/metadata", `{"entries":[`+body+`]}`)
		}
		revoked := func() int64 {
			return storetest.Value[int64](t, env.db, `SELECT count(*) FROM rescorings WHERE revoked_at IS NOT NULL`)
		}
		// A rescoring as it was listed names its tenant.
		var ofB string
		for _, entry := range legacyEntries(t, query("writer-ab", "b", []string{"rescorings"}, img)) {
			if strings.Contains(string(entry), "decided for b") {
				ofB = string(entry)
			}
		}
		require.NotEmpty(t, ofB)
		legacyRequireError(t, http.StatusForbidden, remove("writer-a", ofB), `tenant "b"`)
		assert.EqualValues(t, 0, revoked())
		// Without a name it is looked for among what the caller may write: tenant a has
		// no such rescoring.
		unnamed := strings.TrimSuffix(strings.TrimPrefix(legacyRescoring(scoped, "MEDIUM", "decided for b"), `{"entries":[`), `]}`)
		require.Equal(t, http.StatusNoContent, remove("writer-a", unnamed).Status)
		assert.EqualValues(t, 0, revoked(), "an entry that names nothing the principal may write is ignored")
		require.Equal(t, http.StatusNoContent, remove("writer-b", unnamed).Status)
		assert.EqualValues(t, 1, revoked())
		assert.Equal(t, "a=NONE b=HIGH", effective(), "what tenant b decided for everything of its own counts again")

		// A finding belongs to the content: deleting it concerns every tenant that uses it.
		var finding string
		for _, entry := range legacyEntries(t, query("writer-a", "-", []string{"finding/vulnerability"}, img)) {
			if strings.Contains(string(entry), "CVE-2024-0400") {
				finding = string(entry)
			}
		}
		require.NotEmpty(t, finding)
		resolved := func() int64 {
			return storetest.Value[int64](t, env.db, `SELECT count(*) FROM findings WHERE resolved_at IS NOT NULL`)
		}
		alone := remove("writer-a", finding)
		legacyRequireError(t, http.StatusForbidden, alone, "other tenants")
		assert.NotContains(t, string(alone.Body), `"b"`)
		assert.EqualValues(t, 0, resolved())
		legacyRequireError(t, http.StatusForbidden, remove("writer-b", finding), `tenant "a"`)
		assert.EqualValues(t, 0, resolved())
		require.Equal(t, http.StatusNoContent, remove("writer-ab", finding).Status)
		assert.EqualValues(t, 1, resolved())

		// What a tenant uploaded for content of its own is its own to delete.
		own := legacyEntries(t, query("writer-a", "-", []string{"finding/vulnerability"}, extra))
		require.Len(t, own, 1)
		require.Equal(t, http.StatusNoContent, remove("writer-a", string(own[0])).Status)
		assert.EqualValues(t, 2, resolved())
		assert.Len(t, legacyEntries(t, query("writer-b", "-", []string{"finding/vulnerability"}, extra)), 1, "the finding of tenant b is untouched")
	})

	t.Run("what was changed is in the history of the tenant it was changed for", func(t *testing.T) {
		assert.Equal(t, ",a,b", storetest.Value[string](t, env.db,
			`SELECT string_agg(DISTINCT tenant, ',' ORDER BY tenant) FROM events WHERE kind = 'metadata.put'`))
	})

	// A tenant is named as the service names the tenants of scan policies: empty, one
	// DNS label, or two joined by '/'. Whoever may write for every tenant could
	// otherwise create a usage or a rescoring of a tenant no policy can ever have.
	t.Run("a name that is not the name of a tenant is refused before anything is created", func(t *testing.T) {
		counts := func() [3]int64 {
			return [3]int64{env.count("resources"), env.count("rescorings"), env.count("events")}
		}
		before := counts()
		for _, name := range []string{"Team-A", "a.b", "a/b/c", "a/", "/a", "a b", "-a", "a_b", strings.Repeat("a", 64), "ä"} {
			quoted := strconv.Quote(name)
			inParameter := "?tenant=" + url.QueryEscape(name)
			for what, answer := range map[string]apiAnswer{
				"an upload with the parameter":   env.do("writer-all", http.MethodPut, "/artefacts/metadata"+inParameter, legacyUpload(extra, "CVE-2024-0200", "")),
				"an upload with the member":      env.do("writer-all", http.MethodPut, "/artefacts/metadata", legacyUpload(extra, "CVE-2024-0200", `,"tenant":`+quoted)),
				"a rescoring with the parameter": env.do("writer-all", http.MethodPost, "/rescore"+inParameter, legacyRescoring(img, "NONE", "named wrongly")),
				"a rescoring with the member": env.do("writer-all", http.MethodPost, "/rescore",
					strings.Replace(legacyRescoring(img, "NONE", "named wrongly"), `"data":`, `"tenant":`+quoted+`,"data":`, 1)),
				"a read":   query("writer-all", name, readTypes, img),
				"a delete": env.do("writer-all", http.MethodDelete, "/artefacts/metadata"+inParameter, legacyUpload(extra, "CVE-2024-0200", "")),
			} {
				require.Equal(t, http.StatusBadRequest, answer.Status, "%s for tenant %q: %s", what, name, answer.Body)
				assert.Contains(t, string(answer.Body), "is not the name of a tenant", "%s for tenant %q", what, name)
			}
		}
		assert.Equal(t, before, counts(), "nothing was created or recorded")

		// A name of the form is taken, whether or not a policy has it yet.
		created := env.do("writer-all", http.MethodPut, "/artefacts/metadata?tenant="+url.QueryEscape("new/team"), legacyUpload(extra, "CVE-2024-0200", ""))
		require.Equal(t, http.StatusCreated, created.Status, "%s", created.Body)
		assert.EqualValues(t, 1, storetest.Value[int64](t, env.db, `SELECT count(*) FROM resources WHERE tenant = 'new/team'`))
	})
}
