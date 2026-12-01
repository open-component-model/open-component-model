package store_test

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// Reports are committed, usages linked, rescorings made and revoked and triage policies
// put in force, all at once. Afterwards every assessment is what assessing everything
// again would make it: nobody missed what another one had not committed yet, and nobody
// overwrote a newer assessment with what it read before.
func Test_Integration_ConcurrentAssessing(t *testing.T) {
	t.Parallel()
	const (
		artifacts = 6
		rounds    = 12
	)
	db := newTriageDB(t)
	// Every wait is bounded: a deadlock that PostgreSQL does not break fails the test
	// instead of hanging it.
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()

	var artifactIDs, resourceIDs []int64
	for n := 1; n <= artifacts; n++ {
		ref := upsert(t, db, usage("1.0.0", "img-"+strconv.Itoa(n), n))
		artifactIDs = append(artifactIDs, *ref.ArtifactID)
		resourceIDs = append(resourceIDs, ref.ID)
	}
	selected(t, db, "app", "team-a", resourceIDs...)
	strict := strictPolicy(t)
	_, err := db.Store.ProposeTriagePolicy(ctx, strict)
	require.NoError(t, err)

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		failures []error
	)
	run := func(name string, work func() error) {
		wg.Go(func() {
			if err := work(); err != nil {
				mu.Lock()
				failures = append(failures, fmt.Errorf("%s: %w", name, err))
				mu.Unlock()
				cancel()
			}
		})
	}

	// Scanners: the findings of every artifact change with each report.
	for i, artifactID := range artifactIDs {
		run("committing", func() error {
			for round := range rounds {
				findings := []scan.VulnerabilityFinding{vuln("openssl", "CVE-1", []float64{9.8, 7.5}[round%2]), vuln("zlib", "CVE-2", 5.0)}
				if (round+i)%3 == 0 {
					findings = append(findings[:1], vuln("curl", "CVE-3", 2.0))
				}
				_, err := db.Store.CommitScan(ctx, store.CommitScanParams{
					ArtifactID: artifactID, Scanner: trivy, Kind: store.ScanKindMatch, Report: reportOf(result("", findings...)),
					FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
				})
				if err != nil {
					return err
				}
			}
			return nil
		})
	}
	// The expansion: further versions of the resources turn out to be the same artifacts.
	linked := make([][]int64, artifacts)
	for i := range artifactIDs {
		run("linking", func() error {
			for round := range rounds {
				err := db.Store.InTx(ctx, func(tx *store.Tx) error {
					ref, err := tx.UpsertResource(ctx, usage("2."+strconv.Itoa(round)+".0", "img-"+strconv.Itoa(i+1), i+1), store.OriginPolicy, repository, nil)
					if err != nil {
						return err
					}
					linked[i] = append(linked[i], ref.ID)
					res, err := tx.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{ref.ID}, Cause: store.AssessLink})
					if err != nil {
						return err
					}
					return tx.MarkDirty(ctx, res.Resources)
				})
				if err != nil {
					return err
				}
			}
			return nil
		})
	}
	// A person: decides about the finding everybody has, and thinks again.
	run("rescoring", func() error {
		previous := ""
		for round := range rounds {
			created, err := db.Store.CreateRescoring(ctx, store.NewRescoring{
				FindingType: scan.FindingTypeVulnerability, Selector: map[string]any{"package_name": "openssl", "cve": "CVE-1"},
				Scope:    triage.ScopeFor(usage("1.0.0", "img-"+strconv.Itoa(round%artifacts+1), 0), []triage.Scope{triage.ScopeGlobal, triage.ScopeComponent, triage.ScopeArtefact}[round%3]),
				Severity: []string{"LOW", "MEDIUM", "NONE"}[round%3],
			})
			if err != nil {
				return err
			}
			if previous != "" && round%2 == 0 {
				if _, _, err := db.Store.RevokeRescoring(ctx, previous, "", ""); err != nil {
					return err
				}
			}
			previous = created.ID
		}
		return nil
	})
	// An administrator: puts the other policy in force, and the first one again.
	run("activating", func() error {
		for _, policy := range []triage.Policy{strict, defaultPolicy(t), strict} {
			if _, err := db.Store.ActivateTriagePolicy(ctx, policy.Hash, "admin", ""); err != nil {
				return err
			}
			operation, err := db.Store.ClaimOperation(ctx, []store.OperationKind{store.OperationTriagePolicyActivation}, "runner", lease)
			if err != nil {
				return err
			}
			if operation == nil {
				return fmt.Errorf("the activation of %s cannot be claimed", policy.Hash)
			}
			if err := db.Store.RunActivation(ctx, operation, store.ActivationOptions{}); err != nil {
				return err
			}
		}
		return nil
	})
	// The summariser reads while all that happens.
	run("summarising", func() error {
		for range rounds {
			if _, err := db.Store.PolicySummary(ctx, "app"); err != nil {
				return err
			}
			if _, _, err := db.Store.ListAssessments(ctx, store.AssessmentFilter{Visible: store.AllTenants(), PolicyID: "app"}, store.Page{}); err != nil {
				return err
			}
		}
		return nil
	})
	wg.Wait()
	require.Empty(t, failures)
	require.NoError(t, ctx.Err())
	require.Zero(t, db.Store.Retried(), "a transaction was the victim of a deadlock and was run again")

	for _, ids := range linked {
		resourceIDs = append(resourceIDs, ids...)
	}
	require.Len(t, resourceIDs, artifacts*(1+rounds))

	// Assessing everything again changes nothing.
	before := written(t, db, "assessments")
	res, err := db.Store.Reassess(ctx, store.AssessScope{ResourceIDs: resourceIDs, Cause: store.AssessLink})
	require.NoError(t, err)
	assert.Zero(t, res.Changed, "an assessment was not what the state of the database makes it")
	assert.Zero(t, res.Kept)
	var position store.Pair
	for {
		last, res, err := db.Store.ReassessAll(ctx, position, 500, store.AssessPolicy, "")
		require.NoError(t, err)
		assert.Zero(t, res.Changed)
		if res.Pairs < 500 {
			break
		}
		position = last
	}
	assert.Equal(t, before, written(t, db, "assessments"))

	// Every usage has an assessment for every open finding of its artifact, under the
	// policy in force.
	assert.Equal(t, 0, count(t, db, `
		SELECT count(*) FROM resources r JOIN findings f ON f.artifact_id = r.artifact_id
		WHERE f.resolved_at IS NULL AND NOT EXISTS (
			SELECT 1 FROM assessments a WHERE a.resource_id = r.id AND a.finding_id = f.id AND a.state = 'open')`))
	assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM assessments WHERE triage_policy <> $1`, strict.Hash))
	assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM assessments a JOIN findings f ON f.id = a.finding_id
		WHERE (a.state = 'resolved') <> (f.resolved_at IS NOT NULL)`))
	assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM operations WHERE state <> 'succeeded'`))
}
