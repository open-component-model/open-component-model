// Package fips140 runs the store with GODEBUG=fips140=only.
//
// Strict FIPS 140-3 mode panics on any non-approved algorithm, also deep inside
// dependencies. The PostgreSQL driver links MD5 for the md5 password method, so these
// tests prove two things: against a server that authenticates with SCRAM-SHA-256
// everything the store does works, and a server that asks for MD5 is refused with an
// error instead of a panic in a connection pool goroutine, which would kill the process.
// The mode is fixed per process, so the directive below applies to this package's test
// binary only.
//
//go:debug fips140=only
package fips140

import (
	"crypto/fips140"
	"crypto/rand"
	"encoding/hex"
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
)

func TestMain(m *testing.M) {
	storetest.Main(m)
}

func Test_Integration_StoreWithScramInStrictFIPSMode(t *testing.T) {
	db := storetest.New(t)
	require.True(t, fips140.Enforced(), "the test binary must run with fips140=only")
	ctx := t.Context()

	assert.Equal(t, "scram-sha-256", storetest.Value[string](t, db, `SHOW password_encryption`))
	assert.Equal(t, "SCRAM-SHA-256", storetest.Value[string](t, db,
		`SELECT left(rolpassword, 13) FROM pg_authid WHERE rolname = current_user`), "the login of the test is a SCRAM login")

	// The migration ran (on the template); a walk through what the store does with hashes,
	// random values and compression.
	applied, wanted, err := db.Store.SchemaVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, wanted, applied)
	require.NoError(t, db.Store.EnsurePartitions(ctx))

	user, err := db.Store.UpsertUser(ctx, store.UserLogin{Issuer: "https://idp.example.org", Subject: "alice"})
	require.NoError(t, err)
	assert.Len(t, user.ID, 36, "gen_random_uuid() of the server")

	ref, err := db.Store.UpsertResource(ctx, "", scan.Resource{
		ComponentName: "example.org/app", ComponentVersion: "1.0.0", Name: "image", Version: "1.0.0", Type: "ociImage",
		Digest: "sha256:4bf5122f344554c53bde2ebb8cd2b7e3d1600ad631c385a5d7cce23c7785459a",
	}, store.OriginPolicy, jsontext.Value(`{"type":"OCIRegistry"}`), nil)
	require.NoError(t, err)
	require.NotNil(t, ref.ArtifactID)
	require.NoError(t, db.Store.PutSBOM(ctx, *ref.ArtifactID, "trivy", "linux/amd64",
		scan.SBOM{Format: scan.SBOMFormatCycloneDX, Document: []byte(`{"bomFormat":"CycloneDX"}`)}))
	parts, err := db.Store.SBOMParts(ctx, *ref.ArtifactID, "trivy")
	require.NoError(t, err)
	require.Len(t, parts, 1)

	_, err = db.Store.Enqueue(ctx, store.NewTask{Kind: store.TaskContent, Scanner: "trivy", ArtifactID: *ref.ArtifactID, Priority: store.PriorityHigh})
	require.NoError(t, err)
	db.Settle(t)
	task, err := db.Store.Claim(ctx, "trivy", "worker", time.Minute, false)
	require.NoError(t, err)
	require.NotNil(t, task)
	require.NoError(t, db.Store.FinishTask(ctx, task.ID, task.Kind))

	ok, err := db.Store.TakeToken(ctx, "registry/example.org", 5, 2.5)
	require.NoError(t, err)
	assert.True(t, ok)
	require.NoError(t, db.Store.AppendEvent(ctx, store.Event{Kind: store.EventAuthLogin, Actor: user.ID}))
}

func Test_Integration_MD5ServerIsRefusedInStrictFIPSMode(t *testing.T) {
	if testing.Short() {
		t.Skip("needs a PostgreSQL container: skipped with -short")
	}
	require.True(t, fips140.Enforced(), "the test binary must run with fips140=only")
	ctx := t.Context()

	// A server whose pg_hba.conf asks for md5, with a role whose password is stored as MD5.
	server, err := storetest.Start(ctx, storetest.HostAuthMethod("md5"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = server.Stop() })
	cfg, err := server.EmptyDatabase(ctx)
	require.NoError(t, err)

	random := make([]byte, 16)
	_, err = rand.Read(random)
	require.NoError(t, err)
	legacy := cfg
	legacy.User, legacy.Password = "legacy", hex.EncodeToString(random)

	// The administrator's password is stored as SCRAM, which method md5 accepts: this login works.
	admin, err := storetest.OpenPool(ctx, cfg, 1)
	require.NoError(t, err)
	_, err = admin.Exec(ctx, `SET password_encryption = 'md5'; CREATE ROLE `+pgx.Identifier{legacy.User}.Sanitize()+
		` LOGIN PASSWORD '`+legacy.Password+`'`)
	require.NoError(t, err)
	var stored string
	require.NoError(t, admin.QueryRow(ctx, `SELECT left(rolpassword, 3) FROM pg_authid WHERE rolname = $1`, legacy.User).Scan(&stored))
	admin.Close()
	require.Equal(t, "md5", stored)

	// The store itself reaches that server with a SCRAM login ...
	s, err := store.Open(ctx, cfg, 2)
	require.NoError(t, err)
	s.Close()

	// ... and refuses the MD5 login with an error. Without the refusal the driver would
	// call crypto/md5, which panics in this mode.
	_, err = store.Open(ctx, legacy, 2)
	require.Error(t, err)
	assert.ErrorContains(t, err, "md5")
}
