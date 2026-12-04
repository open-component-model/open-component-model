package odg_test

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
	"ocm.software/open-component-model/bindings/go/triage/vex"
)

// together runs the functions at once and waits for all of them.
func together(fns ...func()) {
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, fn := range fns {
		wg.Go(func() {
			<-start
			fn()
		})
	}
	close(start)
	wg.Wait()
}

// Test_Integration_APIRescoringOnce pins that a rescoring which says what a rescoring in
// force says is not created again: what the answer of createRescorings says then (the
// rescoring in force, and its id in `existing`; the status is 201 as for every request
// that was taken), and that of requests for the same rescoring at the same time, through
// createRescorings and through the import of a VEX document, one creates it.
func Test_Integration_APIRescoringOnce(t *testing.T) {
	s := startAPIShared(t)
	ctx := t.Context()
	resource := odgv2.RescoringResource{ComponentName: apiSharedComponent, ComponentVersion: "1.0.0", Name: "img", Version: "1.0.0"}
	decision := func(comment string, change func(*odgv2.NewRescoring)) odgv2.NewRescoring {
		rescoring := odgv2.NewRescoring{
			Tenant: apiTenantA, FindingType: string(scan.FindingTypeVulnerability),
			Subject: []byte(`{"package_name":"openssl","cve":"` + apiCVE + `"}`),
			Scope:   odgv2.RescoringScopeSingle, Resource: resource, Severity: "NONE", Comment: comment,
			Justification: odgv2.JustificationVulnerableCodeNotPresent,
		}
		if change != nil {
			change(&rescoring)
		}
		return rescoring
	}
	// create asks for rescorings and returns how many of them the request created, and
	// the answer.
	create := func(t *testing.T, client *odgv2.ClientWithResponses, rescorings ...odgv2.NewRescoring) (int, odgv2.RescoringBatch) {
		t.Helper()
		resp, err := client.CreateRescoringsWithResponse(ctx, odgv2.CreateRescoringsRequest{Rescorings: rescorings})
		require.NoError(t, err)
		require.Equal(t, http.StatusCreated, resp.StatusCode(), "%s", resp.Body)
		require.Len(t, resp.JSON201.Rescorings, len(rescorings))
		// One id in existing per entry that was not created.
		return len(resp.JSON201.Rescorings) - len(resp.JSON201.Existing), *resp.JSON201
	}
	created := func() int64 {
		return storetest.Value[int64](t, s.db, `SELECT count(*) FROM events WHERE kind = $1`, store.EventRescoringCreated)
	}

	t.Run("the same rescoring again is the one in force", func(t *testing.T) {
		fresh, first := create(t, s.client("writer-a"), decision("the module is not built in", nil))
		require.Equal(t, 1, fresh)
		require.Len(t, first.Rescorings, 1)
		assert.Empty(t, first.Existing)
		assert.NotNil(t, first.Existing, "an empty list, not null")
		events := created()

		// By another principal: who asks makes no difference.
		fresh, again := create(t, s.client("writer-both"), decision("the module is not built in", nil))
		assert.Zero(t, fresh, "nothing was created")
		require.Len(t, again.Rescorings, 1)
		assert.Equal(t, []string{first.Rescorings[0].ID}, again.Existing)
		assert.Equal(t, first.Rescorings[0], again.Rescorings[0], "the rescoring in force, as it was created: its id, author and time")
		assert.EqualValues(t, 1, s.count("rescorings"))
		assert.Equal(t, events, created(), "and no event says otherwise")

		// The legacy route skips it as well, and before it comes to that: it knows no
		// justification, and takes a rescoring that differs in nothing else for the same.
		legacy := s.do("writer-a", http.MethodPost, "/rescore",
			legacyRescoring(legacyArtefact(apiSharedComponent, "1.0.0", "img", "1.0.0"), "NONE", "the module is not built in"))
		require.Equal(t, http.StatusCreated, legacy.Status, "%s", legacy.Body)
		assert.EqualValues(t, 1, s.count("rescorings"))
	})

	t.Run("a request of several says which of them were in force", func(t *testing.T) {
		before := s.count("rescorings")
		fresh, batch := create(t, s.client("writer-a"),
			decision("a new decision", nil),
			decision("the module is not built in", nil),
			decision("a new decision", nil),
			decision("the module is not built in", func(r *odgv2.NewRescoring) { r.Justification = "" }),
		)
		assert.Equal(t, 2, fresh, "two rescorings were created, one of them asked for twice")
		require.Len(t, batch.Rescorings, 4, "one per entry, in the order of the request")
		assert.Equal(t, "a new decision", batch.Rescorings[0].Comment)
		assert.Equal(t, batch.Rescorings[0].ID, batch.Rescorings[2].ID, "the second of two equal entries is the first")
		assert.Empty(t, batch.Rescorings[3].Justification, "a rescoring without the justification says something else")
		assert.NotEqual(t, batch.Rescorings[1].ID, batch.Rescorings[3].ID)
		assert.Equal(t, []string{batch.Rescorings[1].ID, batch.Rescorings[2].ID}, batch.Existing)
		assert.Equal(t, before+2, s.count("rescorings"))

		// A rescoring that is revoked is not in force: the same decision is made anew.
		s.revoke(batch.Rescorings[0].ID)
		fresh, anew := create(t, s.client("writer-a"), decision("a new decision", nil))
		assert.Equal(t, 1, fresh)
		assert.Empty(t, anew.Existing)
		assert.NotEqual(t, batch.Rescorings[0].ID, anew.Rescorings[0].ID)
		// What is refused is refused before anything is looked up.
		refused := s.do("writer-b", http.MethodPost, "/api/v2/rescorings",
			`{"rescorings":[{"tenant":"`+apiTenantA+`","finding_type":"finding/vulnerability","subject":{"package_name":"openssl","cve":"`+apiCVE+
				`"},"scope":"single","resource":{"component_name":"`+apiSharedComponent+`","component_version":"1.0.0","name":"img","version":"1.0.0"},`+
				`"severity":"NONE","comment":"the module is not built in","justification":"vulnerable_code_not_present"}]}`)
		assert.Equal(t, http.StatusForbidden, refused.Status, "a rescoring in force of a tenant the principal may not write is not handed out: %s", refused.Body)
	})

	t.Run("of requests at the same time, one creates", func(t *testing.T) {
		const requests, rounds = 4, 10
		clients := []*odgv2.ClientWithResponses{s.client("writer-a"), s.client("writer-both"), s.admin, s.client("writer-a")}
		for round := range rounds {
			made := make([]int, requests)
			batches := make([]odgv2.RescoringBatch, requests)
			fns := make([]func(), requests)
			for i := range requests {
				fns[i] = func() {
					made[i], batches[i] = create(t, clients[i], decision("at the same time, round "+strconv.Itoa(round), nil))
				}
			}
			before := s.count("rescorings")
			together(fns...)
			creating := 0
			for i := range requests {
				require.Len(t, batches[i].Rescorings, 1, "round %d", round)
				assert.Equal(t, batches[0].Rescorings[0].ID, batches[i].Rescorings[0].ID, "round %d: every request is answered with the one rescoring", round)
				if made[i] == 1 {
					creating++
					assert.Empty(t, batches[i].Existing, "round %d", round)
				} else {
					assert.Equal(t, []string{batches[0].Rescorings[0].ID}, batches[i].Existing, "round %d", round)
				}
			}
			assert.Equal(t, 1, creating, "round %d", round)
			require.Equal(t, before+1, s.count("rescorings"), "round %d", round)
		}
	})

	t.Run("of imports of one VEX document at the same time, one creates each rescoring", func(t *testing.T) {
		img := apiResource(apiSharedComponent, "1.0.0", "img", "1.0.0", 1)
		s.commit("trivy", 1, store.ScanKindMatch, s.twoCritical("a vulnerability of the tests"))
		product := vex.ProductFor(img)
		product.Subcomponents = []vex.Component{vex.PackageComponent("openssl", "1.1.1", "pkg:apk/alpine/openssl@1.1.1")}
		const imports, rounds = 3, 8
		for round := range rounds {
			statements := make([]vex.Statement, 0, 2)
			for _, cve := range []string{apiCVE, apiOtherCVE} {
				statements = append(statements, vex.Statement{
					Vulnerability: vex.Vulnerability{Name: cve}, Products: []vex.Product{product}, Status: vex.StatusNotAffected,
					Justification: triage.JustificationVulnerableCodeNotInExecutePath, ImpactStatement: "never called, round " + strconv.Itoa(round),
				})
			}
			document := apiOpenVEX(t, statements...)
			results := make([]odgv2.VEXImportResult, imports)
			fns := make([]func(), imports)
			for i := range imports {
				fns[i] = func() { results[i] = s.imported("writer-a", apiPolicyA, "", document) }
			}
			before := s.count("rescorings")
			together(fns...)
			createdBy, existingFor := 0, 0
			for i := range imports {
				createdBy += results[i].Created
				existingFor += results[i].Existing
				require.Len(t, results[i].Statements, 2, "round %d", round)
				for n, statement := range results[i].Statements {
					require.Len(t, statement.Rescorings, 1, "round %d", round)
					assert.Equal(t, results[0].Statements[n].Rescorings[0].ID, statement.Rescorings[0].ID, "round %d: one rescoring per statement, whoever created it", round)
				}
			}
			assert.Equal(t, 2, createdBy, "round %d: each of the two rescorings was created by one import", round)
			assert.Equal(t, 2*(imports-1), existingFor, "round %d: and found in force by the others", round)
			require.Equal(t, before+2, s.count("rescorings"), "round %d", round)
			// The words of a statement make no difference to whether it is in force: the
			// next round decides the same findings anew only when nothing decides them.
			again := s.imported("writer-a", apiPolicyA, "", strings.Replace(document, "never called, round", "not reachable, round", 2))
			assert.Zero(t, again.Created, "round %d", round)
			assert.Equal(t, 2, again.Existing, "round %d", round)
			for _, statement := range results[0].Statements {
				s.revoke(statement.Rescorings[0].ID)
			}
		}
	})
}
