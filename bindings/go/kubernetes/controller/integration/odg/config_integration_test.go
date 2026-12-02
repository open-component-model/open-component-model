package odg_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
	scanservice "ocm.software/open-component-model/bindings/go/scan/service"
	"ocm.software/open-component-model/bindings/go/triage"
)

// tenDays is the processing time the changed policy of the tests gives a critical finding.
const tenDays = 10 * 24 * 60 * 60

// stricter changes the built-in finding configuration: a critical vulnerability is due
// after ten days.
func stricter(findings []triage.FindingConfig) {
	for i := range findings {
		for j := range findings[i].Categorisations {
			if findings[i].Categorisations[j].ID == "CRITICAL" {
				findings[i].Categorisations[j].AllowedProcessingTime = triage.APTSeconds(tenDays)
			}
		}
	}
}

// openStore opens the database of a test.
func openStore(t *testing.T, db store.ConnConfig) *store.Store {
	t.Helper()
	opened, err := store.Open(t.Context(), db, 4)
	require.NoError(t, err)
	t.Cleanup(opened.Close)
	return opened
}

// Test_Integration_Config pins how a process finds its database and its triage policy:
// the login comes from the credential graph, and the policy in force from the database,
// never from the configuration of whichever process started last.
func Test_Integration_Config(t *testing.T) {
	db := storetest.NewEmpty(t)

	t.Run("without credentials for the database a process does not start", func(t *testing.T) {
		config := configFile(t, odgEntry(db, "scheduler"), filesystemEntry(t))
		service := startService(t, newProbe().as(odgv1alpha1.RoleScheduler), config)
		err := service.ended()
		require.ErrorContains(t, err, "no credentials for PostgreSQL")
		require.ErrorContains(t, err, fmt.Sprintf(`{type: PostgreSQL/v1, hostname: %s, port: "%d", path: %s}`, db.Host, db.Port, db.Database),
			"the error names the identity the credentials are looked up by")

		_, err = odg(t, "--ocm-config", config, "migrate")
		require.ErrorContains(t, err, "no credentials for PostgreSQL")
	})

	t.Run("credentials for another database are none", func(t *testing.T) {
		other := db
		other.Database = "another"
		config := configFile(t, odgEntry(db, "scheduler"), credentialsEntry(other), filesystemEntry(t))
		_, err := odg(t, "--ocm-config", config, "migrate")
		require.ErrorContains(t, err, "no credentials for PostgreSQL")
	})

	t.Run("credentials without a user are none", func(t *testing.T) {
		nameless := db
		nameless.User = ""
		config := configFile(t, odgEntry(db, "scheduler"), credentialsEntry(nameless), filesystemEntry(t))
		_, err := odg(t, "--ocm-config", config, "migrate")
		require.ErrorContains(t, err, "no credentials for PostgreSQL")
		require.ErrorContains(t, err, "the credentials have no username")
	})

	t.Run("a login the database refuses is reported as that", func(t *testing.T) {
		wrong := db
		// Derived, so that no literal looks like a secret.
		sum := sha256.Sum256([]byte(db.Password))
		wrong.Password = hex.EncodeToString(sum[:8])
		config := configFile(t, odgEntry(db, "scheduler"), credentialsEntry(wrong), filesystemEntry(t))
		_, err := odg(t, "--ocm-config", config, "migrate")
		require.ErrorContains(t, err, "connecting to the database")
		require.NotContains(t, err.Error(), "no credentials for PostgreSQL")
		require.NotContains(t, err.Error(), wrong.Password)
	})

	config := configFile(t, serviceEntries(t, db, "scheduler")...)
	defaultHash := proposedHash(t, config)

	t.Run("with odg.config and credentials for the PostgreSQL identity a process opens the database", func(t *testing.T) {
		first := newProbe()
		service := startService(t, first.as(odgv1alpha1.RoleScheduler), config)
		service.waitReady()
		policy, err := first.rt().TriagePolicy(t.Context())
		require.NoError(t, err)
		require.Equal(t, defaultHash, policy.Hash)
		require.NoError(t, service.shutdown())
	})

	t.Run("the identity may be spelled without version, and later files win", func(t *testing.T) {
		credentials := credentialsEntry(db)
		credentials["consumers"].([]entry)[0]["identity"] = entry{
			"type": "PostgreSQL", "hostname": db.Host, "port": strconv.Itoa(db.Port), "path": db.Database,
		}
		elsewhere := db
		elsewhere.Database = "overridden_by_the_second_file"
		base := configFile(t, odgEntry(elsewhere, "scheduler"), filesystemEntry(t))
		override := configFile(t, entry{"type": "odg.config.ocm.software/v1alpha1", "database": entry{"name": db.Database}}, credentials)

		out, err := odg(t, "--ocm-config", base, "--ocm-config", override, "migrate")
		require.NoError(t, err)
		require.Contains(t, out, fmt.Sprintf("database %q on %s is at schema version", db.Database, db.Host))
	})

	t.Run("a process with a different triage.config does not change the policy in force, and says what to do", func(t *testing.T) {
		logs := captureLogs(t)
		first := startService(t, newProbe().as(odgv1alpha1.RoleScheduler), config)
		first.waitReady()

		changed := configFile(t, append(serviceEntries(t, db, "scheduler"), triageEntry(t, stricter))...)
		changedHash := proposedHash(t, changed)
		require.NotEqual(t, defaultHash, changedHash)

		part := newProbe()
		second := startService(t, part.as(odgv1alpha1.RoleScheduler), changed)
		second.waitReady()

		database := openStore(t, db)
		active, err := database.ActiveTriagePolicy(t.Context())
		require.NoError(t, err)
		require.Equal(t, defaultHash, active.Hash, "the policy in force is the one of the database")
		seen, err := part.rt().TriagePolicy(t.Context())
		require.NoError(t, err)
		require.Equal(t, defaultHash, seen.Hash, "which is what the second process works with, whatever its configuration proposes")

		hint := fmt.Sprintf(`triage.config proposes policy %s; active is %s; run \"odg triage-policy activate %s\" to apply`, changedHash, defaultHash, changedHash)
		require.Equal(t, 1, strings.Count(logs.String(), hint), "the hint is logged once per start:\n%s", logs.String())

		policies, err := database.ListTriagePolicies(t.Context())
		require.NoError(t, err)
		require.Len(t, policies, 2, "the proposal is stored, so that it can be activated")
		for _, policy := range policies {
			assert.Equal(t, policy.Hash == defaultHash, policy.Active, policy.Hash)
		}

		require.NoError(t, second.shutdown())
		require.NoError(t, first.shutdown())
	})
}

// seedFindings stores a few findings as an upload does, so that there is something an
// activation assesses again. It returns their number.
func seedFindings(t *testing.T, database *store.Store) int {
	t.Helper()
	ctx := t.Context()
	resource, err := database.UpsertUploadResource(ctx, "", scan.Resource{
		ComponentName: "example.org/app", ComponentVersion: "1.0.0", Name: "image", Type: "ociImage", Version: "1.0.0",
	}, store.OriginUpload)
	require.NoError(t, err)
	require.NotNil(t, resource.ArtifactID)

	var uploads []store.FindingUpload
	for i, score := range []float64{9.8, 9.1, 7.5} {
		uploads = append(uploads, store.FindingUpload{
			ArtifactID: *resource.ArtifactID,
			Datasource: "trivy",
			Type:       scan.FindingTypeVulnerability,
			Data: map[string]any{
				"package_name": "openssl", "package_version": "1.1.1", "cve": fmt.Sprintf("CVE-2024-%04d", i+1), "cvss_score": score,
			},
		})
	}
	refs, _, err := database.UpsertFindings(ctx, uploads, store.UpsertFindingsOptions{})
	require.NoError(t, err)
	for _, ref := range refs {
		require.True(t, ref.Opened)
	}
	return len(uploads)
}

// Test_Integration_Commands runs the commands of the binary that work on the database
// without running the service.
func Test_Integration_Commands(t *testing.T) {
	db := storetest.NewEmpty(t)
	config := configFile(t, serviceEntries(t, db, "scheduler")...)
	defaultHash := proposedHash(t, config)
	changed := configFile(t, append(serviceEntries(t, db, "scheduler"), triageEntry(t, stricter))...)
	changedHash := proposedHash(t, changed)

	t.Run("the triage policy commands need a migrated database and say so", func(t *testing.T) {
		_, err := odg(t, "--ocm-config", config, "triage-policy", "list")
		require.ErrorContains(t, err, `run "odg migrate"`)
		_, err = odg(t, "--ocm-config", config, "triage-policy", "activate", defaultHash)
		require.ErrorContains(t, err, `run "odg migrate"`)
	})

	t.Run("migrate brings the schema up to date, and does nothing the second time", func(t *testing.T) {
		out, err := odg(t, "--ocm-config", config, "migrate")
		require.NoError(t, err)
		require.Contains(t, out, fmt.Sprintf("database %q on %s is at schema version ", db.Database, db.Host))

		database := openStore(t, db)
		applied, wanted, err := database.SchemaVersion(t.Context())
		require.NoError(t, err)
		require.Equal(t, wanted, applied)
		pool, err := storetest.OpenPool(t.Context(), db, 2)
		require.NoError(t, err)
		t.Cleanup(pool.Close)
		count := func(sql string) (n int) {
			require.NoError(t, pool.QueryRow(t.Context(), sql).Scan(&n))
			return n
		}
		const partitions = `SELECT count(*) FROM pg_inherits WHERE inhparent IN ('scans'::regclass, 'events'::regclass)`
		migrations, tables := count(`SELECT count(*) FROM schema_migrations`), count(partitions)
		require.Equal(t, wanted, migrations)
		require.Equal(t, 8, tables, "a default partition and three months for each of the two history tables")

		again, err := odg(t, "--ocm-config", config, "migrate")
		require.NoError(t, err)
		require.Equal(t, out, again)
		require.Equal(t, migrations, count(`SELECT count(*) FROM schema_migrations`))
		require.Equal(t, tables, count(partitions))
	})

	t.Run("before a process ran, no policy is stored and the list says what the configuration proposes", func(t *testing.T) {
		out, err := odg(t, "--ocm-config", config, "triage-policy", "list")
		require.NoError(t, err)
		require.Contains(t, out, "HASH")
		require.Contains(t, out, fmt.Sprintf(`triage.config proposes policy %s, which is not stored yet; "odg triage-policy activate %s" stores it and puts it in force`, defaultHash, defaultHash))
	})

	// A process puts the first policy in force.
	service := startService(t, newProbe().as(odgv1alpha1.RoleScheduler), config)
	service.waitReady()
	require.NoError(t, service.shutdown())
	database := openStore(t, db)
	findings := seedFindings(t, database)

	// row returns the fields of the line of the list that is about the given policy.
	row := func(out, hash string) []string {
		for _, line := range strings.Split(out, "\n") {
			if strings.HasPrefix(line, hash) {
				return strings.Fields(line)
			}
		}
		require.FailNow(t, "the list has no line for policy "+hash, out)
		return nil
	}

	t.Run("the list shows the policy in force", func(t *testing.T) {
		out, err := odg(t, "--ocm-config", config, "triage-policy", "list")
		require.NoError(t, err)
		require.Equal(t, []string{"HASH", "CREATED", "ACTIVATED", "ACTIVE", "PROPOSED"}, strings.Fields(strings.SplitN(out, "\n", 2)[0]))
		fields := row(out, defaultHash)
		require.Len(t, fields, 5)
		require.NotEqual(t, "-", fields[2], "it was activated")
		require.Equal(t, []string{"yes", "yes"}, fields[3:], "it is in force and what this configuration proposes")
		require.NotContains(t, out, "not stored yet")

		// With another configuration the same database gives the same answer about
		// what is in force.
		out, err = odg(t, "--ocm-config", changed, "triage-policy", "list")
		require.NoError(t, err)
		require.Equal(t, []string{"yes", "no"}, row(out, defaultHash)[3:])
		require.Contains(t, out, "triage.config proposes policy "+changedHash+", which is not stored yet")
	})

	t.Run("a policy nobody proposed cannot be activated", func(t *testing.T) {
		unknown := strings.Repeat("0", 64)
		_, err := odg(t, "--ocm-config", config, "triage-policy", "activate", unknown)
		require.ErrorContains(t, err, "triage policy "+unknown+" is not stored")
		active, err := database.ActiveTriagePolicy(t.Context())
		require.NoError(t, err)
		require.Equal(t, defaultHash, active.Hash)
	})

	t.Run("activate puts a proposed policy in force and assesses everything again, with progress", func(t *testing.T) {
		logs := captureLogs(t)
		due := func() []string {
			pool, err := storetest.OpenPool(t.Context(), db, 2)
			require.NoError(t, err)
			defer pool.Close()
			rows, err := pool.Query(t.Context(), `SELECT (due_date - discovered_at)::text || ' days under ' || triage_policy FROM assessments ORDER BY finding_id`)
			require.NoError(t, err)
			defer rows.Close()
			var result []string
			for rows.Next() {
				var line string
				require.NoError(t, rows.Scan(&line))
				result = append(result, line)
			}
			require.NoError(t, rows.Err())
			return result
		}
		require.Equal(t, []string{"30 days under " + defaultHash, "30 days under " + defaultHash, "30 days under " + defaultHash}, due())

		// The configuration of the command proposes the policy: no process has to have
		// stored it before.
		out, err := odg(t, "--ocm-config", changed, "triage-policy", "activate", changedHash)
		require.NoError(t, err)
		require.Regexp(t, fmt.Sprintf(`^triage policy %s is in force: %d of %d assessments were made again \(operation \d+\)\n$`, changedHash, findings, findings), out)

		active, err := database.ActiveTriagePolicy(t.Context())
		require.NoError(t, err)
		require.Equal(t, changedHash, active.Hash)
		require.Equal(t, []string{"10 days under " + changedHash, "10 days under " + changedHash, "30 days under " + changedHash}, due(),
			"the two critical findings are due earlier, the high one as before, all under the new policy")

		require.Contains(t, logs.String(), `msg="triage policy activation created"`)
		require.Contains(t, logs.String(), fmt.Sprintf(`msg="triage policy activation" processed=%d total=%d`, findings, findings))

		operations, _, err := database.ListOperations(t.Context(), store.OperationFilter{Kinds: []store.OperationKind{store.OperationTriagePolicyActivation}}, store.Page{})
		require.NoError(t, err)
		require.Equal(t, store.OperationSucceeded, operations[0].State)
		require.Equal(t, changedHash, operations[0].Subject)
		require.EqualValues(t, findings, operations[0].Processed)

		list, err := odg(t, "--ocm-config", changed, "triage-policy", "list")
		require.NoError(t, err)
		require.Equal(t, []string{"yes", "yes"}, row(list, changedHash)[3:])
		require.Equal(t, []string{"no", "no"}, row(list, defaultHash)[3:])
	})

	t.Run("a process that starts afterwards keeps the policy that was activated", func(t *testing.T) {
		logs := captureLogs(t)
		part := newProbe()
		// Its configuration still proposes the first policy.
		service := startService(t, part.as(odgv1alpha1.RoleScheduler), config)
		service.waitReady()
		policy, err := part.rt().TriagePolicy(t.Context())
		require.NoError(t, err)
		require.Equal(t, changedHash, policy.Hash)
		require.Contains(t, logs.String(), "triage.config proposes policy "+defaultHash+"; active is "+changedHash)
		require.NoError(t, service.shutdown())
	})

	t.Run("an activation that was interrupted is continued by the next run", func(t *testing.T) {
		// What an interrupted run leaves behind: the operation, pending or with an
		// expired lease.
		operation, err := database.ActivateTriagePolicy(t.Context(), defaultHash, store.ActorSystem, "")
		require.NoError(t, err)

		_, err = odg(t, "--ocm-config", config, "triage-policy", "activate", changedHash)
		require.ErrorContains(t, err, fmt.Sprintf("triage policy %s is being activated (operation %d, pending): only one activation runs at a time", defaultHash, operation.ID))

		out, err := odg(t, "--ocm-config", config, "triage-policy", "activate", defaultHash)
		require.NoError(t, err)
		require.Contains(t, out, fmt.Sprintf("triage policy %s is in force: %d of %d assessments were made again (operation %d)", defaultHash, findings, findings, operation.ID))
		active, err := database.ActiveTriagePolicy(t.Context())
		require.NoError(t, err)
		require.Equal(t, defaultHash, active.Hash)
	})
}

// Test_Integration_ConfigScannerTrust pins that a process reaches a scanner that serves
// TLS with a certificate no public authority signed exactly when its
// http.config.ocm.software names that certificate for the host of the scanner: the
// connections to scanners are configured where every other outbound connection is.
func Test_Integration_ConfigScannerTrust(t *testing.T) {
	db := storetest.New(t)
	scanner := httptest.NewTLSServer(scanservice.NewHandler(apiStub{capabilities: scan.Capabilities{
		Name: "trivy", Version: "1.0.0", FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
	}}, 1, t.TempDir()))
	t.Cleanup(scanner.Close)
	authority := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(authority, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: scanner.Certificate().Raw}), 0o600))
	configured := entry{"type": "scan.config.ocm.software/v1alpha1", "scanners": []entry{{"name": "trivy", "endpoint": scanner.URL}}}
	trusting := entry{"type": "http.config.ocm.software/v1alpha1", "hosts": entry{
		strings.TrimPrefix(scanner.URL, "https://"): entry{"rootCAsPEMFile": authority},
	}}

	// asked starts a process, which asks every scanner what it scans before it is
	// ready, and returns what became of that.
	asked := func(t *testing.T, entries ...entry) (healthy bool, failure string) {
		t.Helper()
		part := newProbe()
		started := startService(t, part.as(odgv1alpha1.RoleScheduler),
			configFile(t, append(serviceEntries(t, db.Config, "scheduler"), entries...)...))
		started.waitReady()
		status, ok := part.rt().Scanners.Status("trivy")
		require.True(t, ok)
		require.NoError(t, started.shutdown())
		return status.Healthy, status.LastError
	}

	t.Run("without an entry for its host the certificate of the scanner is not trusted", func(t *testing.T) {
		healthy, failure := asked(t, configured)
		require.False(t, healthy)
		require.Contains(t, failure, "certificate")
	})

	t.Run("with the certificate named for its host the scanner is reached", func(t *testing.T) {
		healthy, failure := asked(t, configured, trusting)
		require.True(t, healthy, failure)
	})
}
