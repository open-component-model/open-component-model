package odg_test

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// rtNotAllowed is the reason the service gives for what it did not read for a tenant.
const rtNotAllowed = "location not allowed for the tenant"

// rtSummaryOf reads the policy with an id and its summary, in a condition that is
// waited for.
func rtSummaryOf(c *assert.CollectT, db *storetest.DB, id string) (*store.Policy, odgv2.PolicySummary) {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	policy, err := db.Store.GetPolicy(ctx, id)
	require.NoError(c, err)
	var summary odgv2.PolicySummary
	require.NoError(c, json.Unmarshal(policy.Summary, &summary))
	return policy, summary
}

// rtUsagesOf returns the ids of the usages a policy selects at present, in their order.
func rtUsagesOf(t *testing.T, db *storetest.DB, policy string) []int64 {
	t.Helper()
	return storetest.Value[[]int64](t, db, `
		SELECT COALESCE(array_agg(resource_id ORDER BY resource_id), '{}') FROM policy_resources WHERE policy_id = $1 AND ended_at IS NULL`, policy)
}

// Test_Integration_Tenants pins what tenants share and what each has of its own: two
// policies of two tenants that select the same component version have a usage each of
// every resource, with assessments and a summary of their own, while the artifact is
// one, is fetched and scanned once and is re-matched once. Two policies of one tenant
// share the usages.
func Test_Integration_Tenants(t *testing.T) {
	db := storetest.New(t)
	registry := rtStartRegistry(t)
	drive := rtStoreDriver{db}
	published := rtNewPublisher(t, registry).component(rtAppComponent, "1.0.0").
		blob("img", "the image of 1.0.0", true).blob("base", "the base of 1.0.0", true)
	published.publish()
	digests := []string{published.digestOf("img"), published.digestOf("base")}

	trivy := rtNewStub(t, "trivy")
	trivy.change(func(s *rtStub) {
		s.findings = rtEverywhere(rtCVE)
		s.capabilities.DBUpdatedAt = time.Date(2026, 11, 1, 6, 0, 0, 0, time.UTC)
	})
	rtStartScanning(t, db, rtQuickScheduler, rtQuickDispatcher, []string{"scheduler", "dispatcher"},
		rtScanEntry(nil, rtScannerEntry("trivy", trivy.URL, nil)), rtPlainHTTPEntry(registry.address))
	spec := rtPolicySpec(registry.specification(), rtAppComponent, nil)
	scans := func(t *testing.T, kind string, want int) {
		t.Helper()
		eventually(t, func(c *assert.CollectT) {
			done, err := rtCountRows(db, `SELECT count(*) FROM scans WHERE kind = $1 AND status = 'succeeded'`, kind)
			require.NoError(c, err)
			assert.Equal(c, want, done)
		}, "the artifacts were not scanned")
		rtQueueIsEmpty(t, db)
	}
	summarised := func(t *testing.T, id string, want odgv2.PolicySummary) *store.Policy {
		t.Helper()
		var policy *store.Policy
		eventually(t, func(c *assert.CollectT) {
			var summary odgv2.PolicySummary
			policy, summary = rtSummaryOf(c, db, id)
			assert.Nil(c, policy.SummaryDirtyAt)
			assert.Equal(c, want.Resources, summary.Resources)
			assert.Equal(c, want.Artifacts, summary.Artifacts)
			assert.Equal(c, want.Scanned, summary.Scanned)
			assert.Equal(c, want.Pending, summary.Pending)
			assert.Equal(c, want.Failed, summary.Failed)
			assert.Equal(c, want.Findings, summary.Findings)
		}, "the summary of policy "+id+" is not what was found")
		return policy
	}
	critical := []odgv2.FindingSummary{{Type: string(scan.FindingTypeVulnerability), Severity: "CRITICAL", Open: 2}}
	found := odgv2.PolicySummary{Resources: 2, Artifacts: 2, Scanned: 2, Findings: critical}

	// Both tenants ask at the same moment: their expansions and the scans overlap.
	drive.putPolicy(t, "team-a.app", "team-a", spec)
	drive.putPolicy(t, "team-b.app", "team-b", spec)
	scans(t, "content", 2)

	t.Run("each tenant has a usage of every resource; the artifact, its content and its scan are one", func(t *testing.T) {
		for _, tenant := range []string{"team-a", "team-b"} {
			assert.Equal(t, 2, rtCount(t, db, `SELECT count(*) FROM resources WHERE tenant = $1 AND artifact_id IS NOT NULL`, tenant), tenant)
		}
		assert.Equal(t, 4, rtCount(t, db, `SELECT count(*) FROM resources`))
		assert.Equal(t, 2, rtCount(t, db, `SELECT count(*) FROM artifacts`))
		assert.Equal(t, 2, rtCount(t, db, `SELECT count(DISTINCT artifact_id) FROM resources`))
		for _, digest := range digests {
			assert.Equal(t, 1, trivy.scansOf(digest), "the scanner was asked once about %s", digest)
			assert.Equal(t, 1, registry.fetched(strings.TrimPrefix(digest, "sha256:")), "the content of %s was fetched once", digest)
		}
		assert.Equal(t, 2, rtCount(t, db, `SELECT count(*) FROM scans`))
		assert.Equal(t, 2, rtCount(t, db, `SELECT count(*) FROM artifact_sboms`))
		assert.Equal(t, 2, rtCount(t, db, `SELECT count(*) FROM findings`), "a finding is a fact about the artifact")
		assert.Equal(t, 4, rtCount(t, db, `SELECT count(*) FROM assessments WHERE state = 'open'`), "and is assessed for every usage of it")
		assert.Empty(t, storetest.Value[[]int64](t, db, `
			SELECT COALESCE(array_agg(pr.resource_id), '{}') FROM policy_resources pr
			JOIN scan_policies p ON p.id = pr.policy_id JOIN resources r ON r.id = pr.resource_id WHERE r.tenant <> p.tenant`),
			"a policy selects usages of its own tenant only")
	})

	t.Run("each policy has the summary of its own usages", func(t *testing.T) {
		for _, id := range []string{"team-a.app", "team-b.app"} {
			summarised(t, id, found)
			findings := drive.findings(t, rtQuery{policy: id})
			require.Len(t, findings, 2, id)
			for _, f := range findings {
				assert.Equal(t, "CRITICAL", f.effective)
			}
		}
	})

	t.Run("a rescoring of one tenant changes the findings and the summary of that tenant alone", func(t *testing.T) {
		other := summarised(t, "team-b.app", found)
		_, err := db.Store.CreateRescoring(t.Context(), store.NewRescoring{
			Tenant: "team-a", FindingType: scan.FindingTypeVulnerability, Scope: triage.ScopeFor(rtUsage("1.0.0", "img"), triage.ScopeComponent),
			Selector: map[string]any{"package_name": "openssl", "cve": rtCVE}, Severity: "NONE", Comment: "decided by team-a",
		})
		require.NoError(t, err)

		summarised(t, "team-a.app", odgv2.PolicySummary{Resources: 2, Artifacts: 2, Scanned: 2, Findings: []odgv2.FindingSummary{
			{Type: string(scan.FindingTypeVulnerability), Severity: "CLEAN", Open: 0},
		}})
		for _, f := range drive.findings(t, rtQuery{policy: "team-a.app"}) {
			assert.Equal(t, "NONE", f.effective)
		}
		for _, f := range drive.findings(t, rtQuery{policy: "team-b.app"}) {
			assert.Equal(t, "CRITICAL", f.effective, "the decision of another tenant is none of its business")
		}
		after := summarised(t, "team-b.app", found)
		assert.Equal(t, other.SummaryRevision, after.SummaryRevision, "nothing changed for the other tenant: its clients are not woken")
	})

	t.Run("two policies of one tenant share the usages of that tenant", func(t *testing.T) {
		drive.putPolicy(t, "team-a.again", "team-a", spec)
		eventually(t, func(c *assert.CollectT) {
			policy, _ := rtSummaryOf(c, db, "team-a.again")
			assert.NotNil(c, policy.LastExpandedAt)
		}, "the second policy of the tenant was not expanded")
		rtQueueIsEmpty(t, db)
		assert.Equal(t, rtUsagesOf(t, db, "team-a.app"), rtUsagesOf(t, db, "team-a.again"))
		assert.Equal(t, 4, rtCount(t, db, `SELECT count(*) FROM resources`), "no usage was added")
		assert.Equal(t, 2, rtCount(t, db, `SELECT count(*) FROM scans`), "and nothing was scanned again")
		// The rescoring of the tenant is about its usages, whichever of its policies selects them.
		summarised(t, "team-a.again", odgv2.PolicySummary{Resources: 2, Artifacts: 2, Scanned: 2, Findings: []odgv2.FindingSummary{
			{Type: string(scan.FindingTypeVulnerability), Severity: "CLEAN", Open: 0},
		}})
	})

	t.Run("a wave re-matches an artifact once, and what it finds is assessed for every tenant", func(t *testing.T) {
		requests := registry.requests("")
		trivy.change(func(s *rtStub) {
			s.findings = rtEverywhere(rtCVE, "CVE-2026-0002")
			s.capabilities.DBUpdatedAt = time.Date(2026, 11, 2, 6, 0, 0, 0, time.UTC)
		})
		scans(t, "match", 2)
		for _, digest := range digests {
			assert.Equal(t, 2, trivy.scansOf(digest), "one content scan and one match of %s, however many usages it has", digest)
		}
		assert.Equal(t, requests, registry.requests(""), "a match needs nothing of the registry")
		assert.Equal(t, 4, rtCount(t, db, `SELECT count(*) FROM findings`))
		for _, id := range []string{"team-a.app", "team-b.app"} {
			assert.Len(t, drive.findings(t, rtQuery{policy: id}), 4, id)
		}
		summarised(t, "team-b.app", odgv2.PolicySummary{Resources: 2, Artifacts: 2, Scanned: 2, Findings: []odgv2.FindingSummary{
			{Type: string(scan.FindingTypeVulnerability), Severity: "CRITICAL", Open: 4},
		}})
		// The new finding is open for the tenant that rescored the other one.
		summarised(t, "team-a.app", odgv2.PolicySummary{Resources: 2, Artifacts: 2, Scanned: 2, Findings: []odgv2.FindingSummary{
			{Type: string(scan.FindingTypeVulnerability), Severity: "CRITICAL", Open: 2},
		}})
	})

	t.Run("a tenant that deletes its policy keeps what was found, and takes nothing from the others", func(t *testing.T) {
		assessments := rtCount(t, db, `SELECT count(*) FROM assessments`)
		drive.deletePolicy(t, "team-b.app")
		assert.Empty(t, rtUsagesOf(t, db, "team-b.app"))
		assert.Equal(t, 2, rtCount(t, db, `SELECT count(*) FROM resources WHERE tenant = 'team-b' AND artifact_id IS NOT NULL`), "its usages stay")
		assert.Equal(t, assessments, rtCount(t, db, `SELECT count(*) FROM assessments`))
		assert.Len(t, rtUsagesOf(t, db, "team-a.app"), 2)

		// The artifacts are still followed for the other tenant: the next wave reaches them.
		trivy.refresh(time.Date(2026, 11, 3, 6, 0, 0, 0, time.UTC))
		scans(t, "match", 4)
		// Put again, the policy finds its usages and their findings, and nothing is scanned.
		drive.putPolicy(t, "team-b.app", "team-b", spec)
		summarised(t, "team-b.app", odgv2.PolicySummary{Resources: 2, Artifacts: 2, Scanned: 2, Findings: []odgv2.FindingSummary{
			{Type: string(scan.FindingTypeVulnerability), Severity: "CRITICAL", Open: 4},
		}})
		rtQueueIsEmpty(t, db)
		assert.Equal(t, 6, rtCount(t, db, `SELECT count(*) FROM scans`))
		assert.Equal(t, 4, rtCount(t, db, `SELECT count(*) FROM resources`))
	})
}

// Test_Integration_AllowList pins what the repositories a tenant is allowed
// (odg.config.ocm.software, tenants) mean for what the service reads for it: a resource
// whose content is elsewhere is recorded and not linked to its artifact, whoever else
// had that artifact scanned; a repository that is not allowed ends the expansion; a
// tenant without restriction reads everything, archives included; and content is only
// ever fetched through a usage whose tenant may read it.
func Test_Integration_AllowList(t *testing.T) {
	db := storetest.New(t)
	registry := rtStartRegistry(t)
	drive := rtStoreDriver{db}
	platform := rtPlatformImage{os: "linux", architecture: "amd64"}
	openRef, openIndex := rtPushImage(t, registry, "open/app", "1.0.0", platform)
	secretRef, secretIndex := rtPushImage(t, registry, "secret/app", "1.0.0", platform)
	hiddenRef, hiddenIndex := rtPushImage(t, registry, "secret/hidden", "1.0.0", platform)
	publisher := rtNewPublisher(t, registry)
	published := publisher.component(rtAppComponent, "1.0.0").
		image("open", openRef, openIndex).image("secret", secretRef, secretIndex).blob("notes", "release notes", true)
	published.publish()
	publisher.component("example.org/hidden", "1.0.0").image("hidden", hiddenRef, hiddenIndex).publish()
	publisher.component("example.org/loose", "1.0.0").blob("data", "content the descriptor names no digest of", false).publish()
	archived, archive := rtNewArchivePublisher(t)
	archived.component("example.org/archived", "1.0.0").blob("file", "content of an archive", true).publish()

	trivy := rtNewStub(t, "trivy")
	trivy.change(func(s *rtStub) { s.findings = rtEverywhere(rtCVE) })
	rtStartScanningFor(t, db, rtQuickScheduler, rtQuickDispatcher, []string{"scheduler", "dispatcher"},
		[]entry{
			// May read the component repository and the open images.
			rtTenantEntry("team-a", registry.address+"/components", registry.address+"/open"),
			// May read everything of this registry, and nothing else.
			rtTenantEntry("team-b", registry.address),
			// May read the images, and not the component repository.
			rtTenantEntry("team-d", registry.address+"/open", registry.address+"/secret"),
			// team-c has no entry: it is not restricted.
		},
		rtScanEntry(nil, rtScannerEntry("trivy", trivy.URL, nil)), rtPlainHTTPEntry(registry.address))
	spec := rtPolicySpec(registry.specification(), rtAppComponent, nil)

	scans := func(t *testing.T, want int) {
		t.Helper()
		eventually(t, func(c *assert.CollectT) {
			done, err := rtCountRows(db, `SELECT count(*) FROM scans WHERE status = 'succeeded'`)
			require.NoError(c, err)
			assert.Equal(c, want, done)
		}, "the artifacts were not scanned")
		rtQueueIsEmpty(t, db)
	}
	// linked returns the names of the usages of a tenant that are linked to an artifact,
	// and of those that are not.
	usages := func(t *testing.T, tenant string, linked bool) []string {
		t.Helper()
		return storetest.Value[[]string](t, db, `
			SELECT COALESCE(array_agg(name ORDER BY name), '{}') FROM resources WHERE tenant = $1 AND (artifact_id IS NOT NULL) = $2`, tenant, linked)
	}
	artifactOf := func(t *testing.T, digest string) int64 {
		t.Helper()
		return storetest.Value[int64](t, db, `SELECT id FROM artifacts WHERE digest = $1`, digest)
	}
	secretDigest := published.digestOf("secret")

	t.Run("a tenant that is allowed everything it selects has all of it scanned", func(t *testing.T) {
		drive.putPolicy(t, "team-b.app", "team-b", spec)
		scans(t, 3)
		assert.Equal(t, []string{"notes", "open", "secret"}, usages(t, "team-b", true))
		assert.Len(t, drive.findings(t, rtQuery{policy: "team-b.app"}), 3)
		eventually(t, func(c *assert.CollectT) {
			policy, summary := rtSummaryOf(c, db, "team-b.app")
			assert.Empty(c, policy.LastError)
			assert.NotNil(c, policy.LastExpandedAt)
			assert.Equal(c, 3, summary.Scanned)
			assert.Zero(c, summary.Failed)
		}, "the policy of the tenant was not expanded and summarised")
	})

	t.Run("a resource whose content the tenant may not read is recorded and not linked, though another tenant had the artifact scanned", func(t *testing.T) {
		asked := registry.requests("secret/")
		drive.putPolicy(t, "team-a.app", "team-a", spec)
		var policy *store.Policy
		eventually(t, func(c *assert.CollectT) {
			var summary odgv2.PolicySummary
			policy, summary = rtSummaryOf(c, db, "team-a.app")
			assert.Equal(c, policy.Generation, policy.ExpandedGeneration)
			assert.Equal(c, policy.Generation, policy.SummaryGeneration, "the summary is that of the spec that was expanded")
			assert.Nil(c, policy.SummaryDirtyAt)
			assert.Equal(c, 3, summary.Resources, "the policy selects it, so it is one of its resources")
			assert.Equal(c, 2, summary.Artifacts)
			assert.Equal(c, 2, summary.Scanned)
			assert.Zero(c, summary.Pending)
			assert.Equal(c, 1, summary.Failed, "and counts as one that is not going to be scanned")
			assert.Equal(c, []odgv2.FindingSummary{{Type: string(scan.FindingTypeVulnerability), Severity: "CRITICAL", Open: 2}}, summary.Findings)
		}, "the policy of the restricted tenant was not expanded and summarised")
		rtQueueIsEmpty(t, db)

		// The expansion did all there was to do: it has not failed, and it says per usage
		// what it did not link and why.
		assert.Empty(t, policy.LastError, "leaving a usage out is no failure of the expansion")
		assert.NotNil(t, policy.LastExpandedAt)
		assert.Zero(t, policy.ExpansionFailures)
		assert.Equal(t, rtNotAllowed+`: resource "secret" of `+rtAppComponent+`:1.0.0 is read from `+registry.address+`/secret/app`,
			storetest.Value[string](t, db, `SELECT link_error FROM resources WHERE tenant = 'team-a' AND name = 'secret'`),
			"the usage says why it is not linked")
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM resources WHERE link_error <> '' AND NOT (tenant = 'team-a' AND name = 'secret')`))
		assert.Equal(t, []string{"notes", "open"}, usages(t, "team-a", true))
		assert.Equal(t, []string{"secret"}, usages(t, "team-a", false))
		assert.Len(t, rtUsagesOf(t, db, "team-a.app"), 3)

		// Nothing of the artifact reaches the tenant: no findings, and no usage that
		// would show it the scans or the SBOM of the artifact.
		found := drive.findings(t, rtQuery{policy: "team-a.app"})
		require.Len(t, found, 2)
		for _, f := range found {
			assert.NotEqual(t, "secret", f.resource)
		}
		assert.Zero(t, rtCount(t, db, `
			SELECT count(*) FROM assessments a JOIN resources r ON r.id = a.resource_id WHERE r.tenant = 'team-a' AND r.name = 'secret'`))
		assert.Equal(t, 1, rtCount(t, db, `SELECT count(*) FROM artifact_sboms WHERE artifact_id = $1`, artifactOf(t, secretDigest)),
			"the SBOM of the artifact is there, for those who may read it")
		seen, err := db.Store.VisibleUsages(t.Context(), []int64{artifactOf(t, secretDigest)}, store.OnlyTenants("team-a"))
		require.NoError(t, err)
		assert.Empty(t, seen, "the tenant has no usage of the artifact: what belongs to the artifact is not shown to it")
		listed, _, err := db.Store.ListScans(t.Context(), store.ScanFilter{Visible: store.OnlyTenants("team-a"), Digest: secretDigest}, store.Page{})
		require.NoError(t, err)
		assert.Empty(t, listed)

		// And nothing was done because of it: no task, no scan, no request for the content.
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM scan_tasks`))
		assert.Equal(t, 3, rtCount(t, db, `SELECT count(*) FROM scans`))
		assert.Len(t, trivy.seen(), 3)
		assert.Equal(t, asked, registry.requests("secret/"))

		// The next expansion says the same, and does not wake those who follow the policy.
		rtExpandNow(t, db, "team-a.app")
		eventually(t, func(c *assert.CollectT) {
			again, _ := rtSummaryOf(c, db, "team-a.app")
			assert.True(c, again.NextExpandAt.After(db.Now(t).Add(time.Minute)))
			assert.Nil(c, again.SummaryDirtyAt)
			assert.Equal(c, policy.LastError, again.LastError)
			assert.Equal(c, policy.SummaryRevision, again.SummaryRevision)
		}, "the policy was not expanded again")
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM scan_tasks`))
	})

	t.Run("a tenant without restriction reads everything", func(t *testing.T) {
		drive.putPolicy(t, "team-c.app", "team-c", spec)
		eventually(t, func(c *assert.CollectT) {
			policy, summary := rtSummaryOf(c, db, "team-c.app")
			assert.NotNil(c, policy.LastExpandedAt)
			assert.Empty(c, policy.LastError)
			assert.Equal(c, 3, summary.Scanned)
			assert.Zero(c, summary.Failed)
		}, "the policy of the tenant without restriction was not expanded")
		assert.Equal(t, []string{"notes", "open", "secret"}, usages(t, "team-c", true))
		assert.Len(t, drive.findings(t, rtQuery{policy: "team-c.app"}), 3)
		assert.Equal(t, 3, rtCount(t, db, `SELECT count(*) FROM scans`), "what is scanned already is not scanned for another tenant")
	})

	t.Run("a repository the tenant may not read ends the expansion before anything is read", func(t *testing.T) {
		drive.putPolicy(t, "team-d.app", "team-d", spec)
		eventually(t, func(c *assert.CollectT) {
			policy, _ := rtSummaryOf(c, db, "team-d.app")
			assert.Equal(c, rtNotAllowed+": the repository is read from "+registry.address+"/components", policy.LastError)
			assert.Positive(c, policy.ExpansionFailures)
			assert.Nil(c, policy.LastExpandedAt)
			assert.Equal(c, policy.Generation, policy.ExpandedGeneration)
		}, "the expansion did not end with the reason")
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM resources WHERE tenant = 'team-d'`))
		assert.Empty(t, rtUsagesOf(t, db, "team-d.app"))
	})

	t.Run("an archive has no location: a restricted tenant may not read it, another one may", func(t *testing.T) {
		drive.putPolicy(t, "team-a.archived", "team-a", rtPolicySpec(archive, "example.org/archived", nil))
		eventually(t, func(c *assert.CollectT) {
			policy, _ := rtSummaryOf(c, db, "team-a.archived")
			assert.Contains(c, policy.LastError, rtNotAllowed+": the repository: no location")
			assert.Nil(c, policy.LastExpandedAt)
		}, "the expansion of an archive for a restricted tenant did not end with the reason")
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM resources WHERE component_name = 'example.org/archived'`))

		drive.putPolicy(t, "team-c.archived", "team-c", rtPolicySpec(archive, "example.org/archived", nil))
		scans(t, 4)
		assert.Len(t, drive.findings(t, rtQuery{policy: "team-c.archived"}), 1)
		policy, err := db.Store.GetPolicy(t.Context(), "team-c.archived")
		require.NoError(t, err)
		assert.Empty(t, policy.LastError)
	})

	t.Run("content is fetched through a usage whose tenant may read it, and not at all without one", func(t *testing.T) {
		// A usage of the restricted tenant that is linked all the same, as one that was
		// linked before the tenant was restricted: it is the usage of the artifact that
		// was seen last.
		linkedBefore := func(t *testing.T, component, name, digest string) int64 {
			t.Helper()
			ref, err := db.Store.UpsertResource(t.Context(), "team-a", scan.Resource{
				ComponentName: component, ComponentVersion: "1.0.0", Name: name, Version: "1.0.0", Type: "ociImage", Digest: digest,
			}, store.OriginPolicy, registry.specification(), nil)
			require.NoError(t, err)
			require.NotNil(t, ref.ArtifactID)
			return *ref.ArtifactID
		}
		content := func(t *testing.T, artifact int64) {
			t.Helper()
			_, err := db.Store.Enqueue(t.Context(), store.NewTask{
				Kind: store.TaskContent, Scanner: "trivy", ArtifactID: artifact, Priority: store.PriorityHigh, Cause: store.CauseTrigger,
			})
			require.NoError(t, err)
		}

		// Only the restricted tenant uses this artifact: nothing may be fetched.
		hidden := linkedBefore(t, "example.org/hidden", "hidden", scan.DigestString(rtSHA256Digest("ociArtifactDigest/v1", hiddenIndex.Digest.Encoded())))
		asked := registry.requests("secret/hidden")
		content(t, hidden)
		eventually(t, func(c *assert.CollectT) {
			skipped, err := rtCountRows(db, `SELECT count(*) FROM scans WHERE artifact_id = $1 AND status = 'skipped' AND error LIKE $2`, hidden, rtNotAllowed+"%")
			require.NoError(c, err)
			assert.Equal(c, 1, skipped)
		}, "the scan of content no tenant may read was not skipped with the reason")
		rtQueueIsEmpty(t, db)
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM scan_tasks`))
		assert.Equal(t, asked, registry.requests("secret/hidden"), "nothing of the image was asked of the registry")
		assert.Zero(t, trivy.scansOf("sha256:"+hiddenIndex.Digest.Encoded()))

		// Other tenants use this artifact and may read it: the content is fetched through
		// one of their usages.
		secret := linkedBefore(t, rtAppComponent, "secret", secretDigest)
		before := trivy.scansOf(secretDigest)
		content(t, secret)
		eventually(t, func(c *assert.CollectT) {
			done, err := rtCountRows(db, `SELECT count(*) FROM scans WHERE artifact_id = $1 AND status = 'succeeded'`, secret)
			require.NoError(c, err)
			assert.Equal(c, 2, done)
		}, "the content was not scanned through the usage of a tenant that may read it")
		rtQueueIsEmpty(t, db)
		assert.Equal(t, before+1, trivy.scansOf(secretDigest))
		assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM scans WHERE artifact_id = $1 AND status <> 'succeeded'`, secret))
	})

	t.Run("a resource without digest is not fetched for a tenant that may not read it, and says why", func(t *testing.T) {
		usage := scan.Resource{ComponentName: "example.org/loose", ComponentVersion: "1.0.0", Name: "data", Version: "1.0.0", Type: "blob"}
		// What the task that finds out the digest comes to is what an expansion comes
		// to: the usage says why it is not linked, and nothing failed.
		refused := func(t *testing.T, resource int64) {
			t.Helper()
			task, err := db.Store.Enqueue(t.Context(), store.NewTask{
				Kind: store.TaskResolve, ResourceID: resource, Priority: store.PriorityMedium, Cause: store.CauseResolve,
			})
			require.NoError(t, err)
			eventually(t, func(c *assert.CollectT) {
				_, err := db.Store.GetTask(t.Context(), task.ID)
				require.ErrorIs(c, err, store.ErrNotFound, "the task ended")
				current, err := db.Store.GetResource(t.Context(), resource)
				require.NoError(c, err)
				assert.Contains(c, current.LinkError, rtNotAllowed)
				assert.Nil(c, current.ArtifactID, "the resource is not linked")
				assert.Empty(c, current.Digest)
			}, "the task did not end with the reason on the resource")
			assert.Zero(t, rtCount(t, db, `SELECT count(*) FROM scan_tasks WHERE resource_id = $1`, resource), "no task is left, failed or other")
		}

		ref, err := db.Store.UpsertResource(t.Context(), "team-d", usage, store.OriginPolicy, registry.specification(), nil)
		require.NoError(t, err)
		refused(t, ref.ID)
		assert.Equal(t, []string{"data"}, usages(t, "team-d", false), "the resource is not linked")

		// A usage that was linked before the tenant was restricted loses the link.
		usage.Digest = "sha256:" + strings.Repeat("5d", 32)
		linked, err := db.Store.UpsertResource(t.Context(), "team-d", usage, store.OriginPolicy, registry.specification(), nil)
		require.NoError(t, err)
		require.Equal(t, ref.ID, linked.ID)
		require.NotNil(t, linked.ArtifactID)
		refused(t, ref.ID)
		assert.Equal(t, []string{"data"}, usages(t, "team-d", false), "the resource is not linked any more")
	})
}

// Test_Integration_AllowListTightened pins what happens to a tenant that was scanned
// while it was allowed to read a registry, when the configuration of the service is
// changed so that it no longer is: with the next expansion of its policy the usage
// loses its link to the artifact, and with the link the findings and the SBOMs of the
// artifact. The tenant is told why, per usage; another tenant that uses the same
// artifact notices nothing; nothing is deleted, and the history says what happened.
// Everything is read through /api/v2, as the tenants themselves read it.
func Test_Integration_AllowListTightened(t *testing.T) {
	db := storetest.New(t)
	registry := rtStartRegistry(t)
	platform := rtPlatformImage{os: "linux", architecture: "amd64"}
	openRef, openIndex := rtPushImage(t, registry, "open/app", "1.0.0", platform)
	secretRef, secretIndex := rtPushImage(t, registry, "secret/app", "1.0.0", platform)
	published := rtNewPublisher(t, registry).component(rtAppComponent, "1.0.0").
		image("open", openRef, openIndex).image("secret", secretRef, secretIndex)
	published.publish()
	secretDigest := published.digestOf("secret")
	trivy := rtNewStub(t, "trivy")
	trivy.change(func(s *rtStub) { s.findings = rtEverywhere(rtCVE) })

	// start runs a service with every role, the given allow-list, and principals of the
	// two tenants.
	start := func(t *testing.T, tenants ...entry) *apiEnv {
		t.Helper()
		env := &apiEnv{t: t, db: db, store: db.Store, principals: map[string]auth.Principal{}}
		entries := serviceEntries(t, db.Config, "api", "scheduler", "dispatcher")
		for _, configured := range entries {
			if configured["type"] == "odg.config.ocm.software/v1alpha1" {
				configured["tenants"] = tenants
			}
		}
		entries = append(entries, rtScanEntry(nil, rtScannerEntry("trivy", trivy.URL, nil)), rtPlainHTTPEntry(registry.address))
		env.service = startService(t, append(rtComponents(rtQuickScheduler, rtQuickDispatcher), env.principalsComponent()), configFile(t, entries...))
		env.service.waitReady()
		env.admin = env.client("")
		env.as("reader-a", "reader:team-a")
		env.as("reader-b", "reader:team-b")
		return env
	}
	type view struct {
		policy    odgv2.ScanPolicy
		findings  []odgv2.Finding
		resources []odgv2.TrackedResource
		sbom      int
	}
	// seen reads what a tenant sees of its policy: the findings, the usages, and whether
	// it is given the SBOM of the artifact both tenants use.
	seen := func(env *apiEnv, principal, tenant string) (view, error) {
		var v view
		for _, read := range []struct {
			method, path, body string
			into               func(body []byte) error
		}{
			{http.MethodGet, "/api/v2/scan-policies/" + tenant + ".app", "", func(body []byte) error { return json.Unmarshal(body, &v.policy) }},
			{http.MethodPost, "/api/v2/findings/query", `{"policy_id":"` + tenant + `.app"}`, func(body []byte) error {
				var list odgv2.FindingList
				err := json.Unmarshal(body, &list)
				v.findings = list.Findings
				return err
			}},
			{http.MethodGet, "/api/v2/resources?policy_id=" + tenant + ".app", "", func(body []byte) error {
				var list odgv2.ResourceList
				err := json.Unmarshal(body, &list)
				v.resources = list.Resources
				return err
			}},
		} {
			answer := env.do(principal, read.method, read.path, read.body)
			if answer.Status != http.StatusOK {
				return v, fmt.Errorf("%s %s: %d %s", read.method, read.path, answer.Status, answer.Body)
			}
			if err := read.into(answer.Body); err != nil {
				return v, fmt.Errorf("%s %s: %w", read.method, read.path, err)
			}
		}
		v.sbom = env.do(principal, http.MethodGet, "/api/v2/artifacts/"+secretDigest+"/sbom", "").Status
		return v, nil
	}
	named := func(resources []odgv2.TrackedResource, name string) odgv2.TrackedResource {
		for _, resource := range resources {
			if resource.Resource.Name == name {
				return resource
			}
		}
		return odgv2.TrackedResource{}
	}
	spec, err := json.Marshal(rtPolicySpec(registry.specification(), rtAppComponent, nil), ocmruntime.JSONOptions)
	require.NoError(t, err)

	// While both tenants may read the registry, both have everything scanned.
	env := start(t, rtTenantEntry("team-a", registry.address), rtTenantEntry("team-b", registry.address))
	for _, tenant := range []string{"team-a", "team-b"} {
		put := env.do("", http.MethodPut, "/api/v2/scan-policies/"+tenant+".app", `{"tenant":"`+tenant+`","spec":`+string(spec)+`}`)
		require.Equal(t, http.StatusOK, put.Status, "%s", put.Body)
	}
	var before, others view
	eventually(t, func(c *assert.CollectT) {
		var err error
		before, err = seen(env, "reader-a", "team-a")
		require.NoError(c, err)
		others, err = seen(env, "reader-b", "team-b")
		require.NoError(c, err)
		for _, v := range []view{before, others} {
			require.NotNil(c, v.policy.Summary)
			assert.Equal(c, v.policy.Generation, v.policy.SummaryGeneration)
			assert.Equal(c, 2, v.policy.Summary.Scanned)
			assert.Zero(c, v.policy.Summary.Pending)
			assert.Len(c, v.findings, 2)
			assert.Equal(c, http.StatusOK, v.sbom)
		}
	}, "the two tenants were not scanned")
	rtQueueIsEmpty(t, db)
	require.Equal(t, secretDigest, named(before.resources, "secret").Resource.Digest)
	require.Empty(t, named(before.resources, "secret").LinkError)
	require.Len(t, named(before.resources, "secret").LastScans, 1)
	scans := rtCount(t, db, `SELECT count(*) FROM scans`)
	rows := func() [4]int {
		return [4]int{
			rtCount(t, db, `SELECT count(*) FROM findings`), rtCount(t, db, `SELECT count(*) FROM assessments`),
			rtCount(t, db, `SELECT count(*) FROM artifact_sboms`), rtCount(t, db, `SELECT count(*) FROM resources`),
		}
	}
	kept := rows()
	events := rtCount(t, db, `SELECT count(*) FROM events`)
	require.NoError(t, env.service.shutdown())

	// The configuration is tightened: team-a may read the component repository and the
	// open images, and no longer the secret ones. The service is started with it.
	env = start(t,
		rtTenantEntry("team-a", registry.address+"/components", registry.address+"/open"),
		rtTenantEntry("team-b", registry.address))
	still, err := seen(env, "reader-a", "team-a")
	require.NoError(t, err)
	assert.Len(t, still.findings, 2, "nothing changes before the policy is expanded again")
	rtExpandNow(t, db, "team-a.app")

	var after view
	eventually(t, func(c *assert.CollectT) {
		var err error
		after, err = seen(env, "reader-a", "team-a")
		require.NoError(c, err)
		assert.Greater(c, after.policy.SummaryRevision, before.policy.SummaryRevision)
		require.NotNil(c, after.policy.Summary)
		assert.Equal(c, 1, after.policy.Summary.Failed)
		assert.Len(c, after.findings, 1)
	}, "the tightened allow-list did not take the link away")
	rtQueueIsEmpty(t, db)

	// The tenant sees no finding and no SBOM of the artifact, and why.
	require.Len(t, after.findings, 1)
	assert.Equal(t, "open", after.findings[0].Resource.Name)
	assert.Equal(t, http.StatusNotFound, after.sbom, "the SBOM of the artifact is no longer the tenant's to read")
	secret := named(after.resources, "secret")
	assert.Empty(t, secret.Resource.Digest)
	assert.Empty(t, secret.LastScans)
	assert.Empty(t, secret.Summary)
	assert.Equal(t, rtNotAllowed+`: resource "secret" of `+rtAppComponent+`:1.0.0 is read from `+registry.address+`/secret/app`, secret.LinkError)
	assert.Empty(t, named(after.resources, "open").LinkError)
	assert.Equal(t, published.digestOf("open"), named(after.resources, "open").Resource.Digest)
	listed := env.do("reader-a", http.MethodGet, "/api/v2/scans?digest="+secretDigest, "")
	require.Equal(t, http.StatusOK, listed.Status, "%s", listed.Body)
	assert.Empty(t, apiDecoded[odgv2.ScanList](t, listed.Body).Scans, "nor are its scans")
	reports := env.do("reader-a", http.MethodGet, "/api/v2/resource-reports?policy_id=team-a.app", "")
	require.Equal(t, http.StatusOK, reports.Status, "%s", reports.Body)
	for _, report := range apiDecoded[odgv2.ResourceReportList](t, reports.Body).Reports {
		if report.Resource.Resource.Name == "secret" {
			assert.Equal(t, secret.LinkError, report.Resource.LinkError, "the report of the usage says why as well")
			assert.Zero(t, report.Open)
			assert.Empty(t, report.Tasks)
		}
	}

	// The expansion has not failed, and the summary counts what is left.
	assert.Empty(t, after.policy.LastError)
	assert.Equal(t, after.policy.Generation, after.policy.ExpandedGeneration)
	assert.Equal(t, 2, after.policy.Summary.Resources, "the policy still selects the resource")
	assert.Equal(t, 1, after.policy.Summary.Artifacts)
	assert.Equal(t, 1, after.policy.Summary.Scanned)
	assert.Equal(t, []odgv2.FindingSummary{{Type: string(scan.FindingTypeVulnerability), Severity: "CRITICAL", Open: 1}}, after.policy.Summary.Findings)

	// The other tenant is unaffected, and nothing was scanned or fetched because of it.
	unaffected, err := seen(env, "reader-b", "team-b")
	require.NoError(t, err)
	assert.Len(t, unaffected.findings, 2)
	assert.Equal(t, http.StatusOK, unaffected.sbom)
	assert.Equal(t, others.policy.SummaryRevision, unaffected.policy.SummaryRevision, "nothing it is shown changed")
	assert.Equal(t, secretDigest, named(unaffected.resources, "secret").Resource.Digest)
	assert.Equal(t, scans, rtCount(t, db, `SELECT count(*) FROM scans`))

	// Nothing is deleted, and the history remains: the assessment the tenant had is
	// resolved, the event that ended it is the tenant's to read, and so is what it was
	// shown before.
	assert.Equal(t, kept, rows(), "no row of what was found is gone")
	assert.Equal(t, 1, rtCount(t, db, `
		SELECT count(*) FROM assessments a JOIN resources r ON r.id = a.resource_id
		WHERE r.tenant = 'team-a' AND r.name = 'secret' AND a.state = 'resolved'`))
	assert.Greater(t, rtCount(t, db, `SELECT count(*) FROM events`), events)
	history := env.do("reader-a", http.MethodGet, "/api/v2/events?kind=assessment.changed&resource_id="+strconv.FormatInt(secret.ID, 10), "")
	require.Equal(t, http.StatusOK, history.Status, "%s", history.Body)
	changes := apiDecoded[odgv2.EventList](t, history.Body).Events
	require.Len(t, changes, 2, "the assessment that was made, and the one that ended it")
	changes = apiLatestFirst(changes, func(event odgv2.Event) int64 { return event.ID })
	said := func(event odgv2.Event) map[string]any {
		var data map[string]any
		require.NoError(t, json.Unmarshal(event.Data, &data))
		return data
	}
	assert.Equal(t, "resolved", said(changes[0])["state"])
	assert.Equal(t, "link", said(changes[0])["cause"])
	assert.Equal(t, "open", said(changes[1])["state"])
	assert.Equal(t, "scan", said(changes[1])["cause"])

	// The next expansion says the same and wakes nobody. That it ran shows in when the
	// policy is due next: far beyond the lease of an expansion in progress.
	expandedAgain := func(c *assert.CollectT) {
		done, err := rtCountRows(db, `
			SELECT count(*) FROM scan_policies p
			WHERE p.id = 'team-a.app' AND p.next_expand_at > now() + interval '10 minutes'
			  AND NOT EXISTS (SELECT 1 FROM summary_marks m WHERE m.policy_id = p.id AND m.dirty_at IS NOT NULL)`)
		require.NoError(c, err)
		assert.Equal(c, 1, done)
	}
	rtExpandNow(t, db, "team-a.app")
	eventually(t, expandedAgain, "the policy was not expanded again")
	again, err := seen(env, "reader-a", "team-a")
	require.NoError(t, err)
	assert.Equal(t, after.policy.SummaryRevision, again.policy.SummaryRevision)
	assert.Empty(t, again.policy.LastError)
	assert.Len(t, again.findings, 1)

	// When the tenant is allowed again, the link and the findings come back.
	require.NoError(t, env.service.shutdown())
	env = start(t, rtTenantEntry("team-a", registry.address), rtTenantEntry("team-b", registry.address))
	rtExpandNow(t, db, "team-a.app")
	eventually(t, func(c *assert.CollectT) {
		back, err := seen(env, "reader-a", "team-a")
		require.NoError(c, err)
		assert.Len(c, back.findings, 2)
		assert.Equal(c, http.StatusOK, back.sbom)
		assert.Empty(c, named(back.resources, "secret").LinkError)
		require.NotNil(c, back.policy.Summary)
		assert.Zero(c, back.policy.Summary.Failed)
	}, "the usage was not linked again")
	assert.Equal(t, scans, rtCount(t, db, `SELECT count(*) FROM scans`), "what is scanned is not scanned again for it")
}
