package store_test

import (
	"encoding/json/jsontext"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
)

func Test_Integration_UpsertResource(t *testing.T) {
	t.Parallel()

	t.Run("a new resource is stored with its artifact", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		r := scan.Resource{
			ComponentName: "example.org/app", ComponentVersion: "1.2.0",
			Name: "image", Version: "1.2.0", Type: "ociImage",
			ExtraIdentity: map[string]string{"architecture": "arm64", "version": "1.2.0"},
			Digest:        digest(1),
		}
		labels := jsontext.Value(`[{"name":"security.ocm.software/risk-profile","value":{"network_exposure":"public"}}]`)
		ref, err := db.Store.UpsertResource(ctx, "", r, store.OriginPolicy, repository, labels)
		require.NoError(t, err)
		require.NotNil(t, ref.ArtifactID)
		assert.True(t, ref.ArtifactChanged, "a new link to an artifact")

		got, err := db.Store.GetResource(ctx, ref.ID)
		require.NoError(t, err)
		want := r
		want.Kind = scan.KindResource
		assert.Equal(t, want, got.Resource)
		assert.Equal(t, ref.ArtifactID, got.ArtifactID)
		assert.Equal(t, store.OriginPolicy, got.Origin)
		assert.JSONEq(t, string(labels), string(got.Labels))
		assert.JSONEq(t, string(repository), string(got.Repository))
		assert.Equal(t, time.UTC, got.FirstSeenAt.Location())

		assert.Equal(t, r.LineageKey(), storetest.Value[string](t, db, `SELECT lineage_key FROM resources WHERE id = $1`, ref.ID))
		assert.Equal(t, scan.NormaliseExtraIdentity(r.ExtraIdentity, false),
			storetest.Value[string](t, db, `SELECT extra_identity_key FROM resources WHERE id = $1`, ref.ID))

		art, err := db.Store.GetArtifact(ctx, digest(1))
		require.NoError(t, err)
		assert.Equal(t, *ref.ArtifactID, art.ID)
		byID, err := db.Store.GetArtifactByID(ctx, art.ID)
		require.NoError(t, err)
		assert.Equal(t, art, byID)
		_, err = db.Store.GetArtifact(ctx, "sha256:unknown")
		require.ErrorIs(t, err, store.ErrNotFound)
	})

	t.Run("seeing a resource again refreshes it and keeps its identity", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		first := upsert(t, db, usage("1.0.0", "image", 1))
		db.Exec(t, `UPDATE resources SET first_seen_at = now() - interval '1 day', last_seen_at = now() - interval '1 day' WHERE id = $1`, first.ID)

		again, err := db.Store.UpsertResource(ctx, "", usage("1.0.0", "image", 1), store.OriginPolicy, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, first.ID, again.ID)
		assert.Equal(t, first.ArtifactID, again.ArtifactID)
		assert.False(t, again.ArtifactChanged)

		got, err := db.Store.GetResource(ctx, first.ID)
		require.NoError(t, err)
		assert.WithinDuration(t, db.Now(t), got.LastSeenAt, time.Minute)
		assert.WithinDuration(t, db.Now(t).Add(-24*time.Hour), got.FirstSeenAt, time.Minute)
		assert.JSONEq(t, string(repository), string(got.Repository), "a repository that is not given is kept")
		assert.JSONEq(t, `[]`, string(got.Labels))
		assert.EqualValues(t, 1, storetest.Value[int64](t, db, `SELECT count(*) FROM artifacts`))
	})

	t.Run("two usages of one artifact share it", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		a, b := upsert(t, db, usage("1.0.0", "base", 7)), upsert(t, db, usage("1.1.0", "base", 7))
		assert.NotEqual(t, a.ID, b.ID)
		assert.Equal(t, a.ArtifactID, b.ArtifactID)
		assert.True(t, b.ArtifactChanged)
	})

	t.Run("a new digest moves the resource to another artifact", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		before := upsert(t, db, usage("1.0.0", "image", 1))
		after := upsert(t, db, usage("1.0.0", "image", 2))
		assert.Equal(t, before.ID, after.ID)
		assert.NotEqual(t, before.ArtifactID, after.ArtifactID)
		assert.True(t, after.ArtifactChanged)
		assert.EqualValues(t, 2, storetest.Value[int64](t, db, `SELECT count(*) FROM artifacts`), "the old artifact stays")
	})

	t.Run("a resource without digest keeps the artifact it was linked to", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		ref := upsert(t, db, usage("1.0.0", "chart", 0))
		assert.Nil(t, ref.ArtifactID)
		assert.False(t, ref.ArtifactChanged)

		artifactID, changed, err := db.Store.LinkArtifact(ctx, ref.ID, digest(9), "application/vnd.oci.image.layout.v1+tar")
		require.NoError(t, err)
		assert.True(t, changed)

		again := upsert(t, db, usage("1.0.0", "chart", 0))
		require.NotNil(t, again.ArtifactID)
		assert.Equal(t, artifactID, *again.ArtifactID)
		assert.False(t, again.ArtifactChanged)

		_, changed, err = db.Store.LinkArtifact(ctx, ref.ID, digest(9), "")
		require.NoError(t, err)
		assert.False(t, changed, "linking to the artifact it has changes nothing")

		art, err := db.Store.GetArtifact(ctx, digest(9))
		require.NoError(t, err)
		assert.Equal(t, "application/vnd.oci.image.layout.v1+tar", art.MediaType)

		// The content changed: the next resolve links another artifact.
		moved, changed, err := db.Store.LinkArtifact(ctx, ref.ID, digest(10), "")
		require.NoError(t, err)
		assert.True(t, changed)
		assert.NotEqual(t, artifactID, moved)

		_, _, err = db.Store.LinkArtifact(ctx, ref.ID+1000, digest(9), "")
		require.ErrorIs(t, err, store.ErrNotFound)
		_, _, err = db.Store.LinkArtifact(ctx, ref.ID, "", "")
		require.Error(t, err)
	})

	t.Run("kinds are different resources with different lineages", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		resource := usage("1.0.0", "app", 0)
		source := resource
		source.Kind = scan.KindSource
		a, err := db.Store.UpsertResource(ctx, "", resource, store.OriginUpload, nil, nil)
		require.NoError(t, err)
		b, err := db.Store.UpsertResource(ctx, "", source, store.OriginUpload, nil, nil)
		require.NoError(t, err)
		assert.NotEqual(t, a.ID, b.ID)
		got, err := db.Store.GetResource(ctx, b.ID)
		require.NoError(t, err)
		assert.Equal(t, scan.KindSource, got.Kind)
		assert.Nil(t, got.Repository)
		assert.Equal(t, store.OriginUpload, got.Origin)

		bad := resource
		bad.Kind = "binary"
		_, err = db.Store.UpsertResource(ctx, "", bad, store.OriginUpload, nil, nil)
		require.Error(t, err)
	})

	t.Run("an uploaded resource a policy then selects becomes the policy's", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		uploaded, err := db.Store.UpsertResource(ctx, "", usage("1.0.0", "image", 0), store.OriginUpload, nil, nil)
		require.NoError(t, err)
		selected := upsert(t, db, usage("1.0.0", "image", 1))
		assert.Equal(t, uploaded.ID, selected.ID)
		got, err := db.Store.GetResource(ctx, uploaded.ID)
		require.NoError(t, err)
		assert.Equal(t, store.OriginPolicy, got.Origin)
		assert.NotNil(t, got.Repository)

		// A later upload for it does not take that back.
		_, err = db.Store.UpsertResource(ctx, "", usage("1.0.0", "image", 0), store.OriginUpload, nil, nil)
		require.NoError(t, err)
		got, err = db.Store.GetResource(ctx, uploaded.ID)
		require.NoError(t, err)
		assert.Equal(t, store.OriginPolicy, got.Origin)
		assert.Equal(t, digest(1), got.Digest)
	})

	t.Run("expansions that meet on a new artifact both link it", func(t *testing.T) {
		t.Parallel()
		db := storetest.New(t)
		ctx := t.Context()
		const workers = 12
		refs := make([]store.ResourceRef, workers)
		errs := make([]error, workers)
		var wg sync.WaitGroup
		var first atomic.Bool
		for i := range workers {
			wg.Go(func() {
				// Each in a transaction of its own, as an expansion has: the artifact row
				// of the first is invisible to the others, who wait for it. The first one
				// keeps its transaction open until they all do.
				errs[i] = db.Store.InTx(ctx, func(tx *store.Tx) error {
					ref, err := tx.UpsertResource(ctx, "", usage("1.0.0", fmt.Sprintf("image-%d", i), 5), store.OriginPolicy, repository, nil)
					refs[i] = ref
					if err == nil && first.CompareAndSwap(false, true) {
						err = waitBlocked(ctx, db, workers-1)
					}
					return err
				})
			})
		}
		wg.Wait()
		for i := range workers {
			require.NoError(t, errs[i])
			require.NotNil(t, refs[i].ArtifactID, "worker %d lost the artifact", i)
			assert.Equal(t, *refs[0].ArtifactID, *refs[i].ArtifactID)
		}
		assert.EqualValues(t, 1, storetest.Value[int64](t, db, `SELECT count(*) FROM artifacts`))
	})
}

func Test_Integration_ResourceReads(t *testing.T) {
	t.Parallel()
	db := storetest.New(t)
	ctx := t.Context()

	// Tenant team-a uses app 1.0.0: image (artifact 1), base (artifact 2), and app 1.1.0: image
	// (artifact 3), base (artifact 2). Tenant team-b uses app 1.1.0 as well: the same two
	// resources are usages of its own. lib 2.0.0: lib (artifact 4) is a usage of the empty
	// tenant that nobody selects, as is an upload for a source.
	putPolicy(t, db, "team-a.app", "team-a")
	putPolicy(t, db, "team-b.app", "team-b")
	image10, base10 := upsertIn(t, db, "team-a", usage("1.0.0", "image", 1)), upsertIn(t, db, "team-a", usage("1.0.0", "base", 2))
	image11, base11 := upsertIn(t, db, "team-a", usage("1.1.0", "image", 3)), upsertIn(t, db, "team-a", usage("1.1.0", "base", 2))
	image11B, base11B := upsertIn(t, db, "team-b", usage("1.1.0", "image", 3)), upsertIn(t, db, "team-b", usage("1.1.0", "base", 2))
	require.NotEqual(t, image11.ID, image11B.ID, "the same resource is one usage per tenant")
	require.Equal(t, *image11.ArtifactID, *image11B.ArtifactID, "of one artifact")
	lib := scan.Resource{ComponentName: "example.org/lib", ComponentVersion: "2.0.0", Name: "lib", Version: "2.0.0", Type: "blob", Digest: digest(4)}
	libRef := upsert(t, db, lib)
	src := scan.Resource{ComponentName: "example.org/app", ComponentVersion: "1.0.0", Name: "src", Version: "1.0.0", Type: "git", Kind: scan.KindSource}
	srcRef, err := db.Store.UpsertResource(ctx, "", src, store.OriginUpload, nil, nil)
	require.NoError(t, err)

	setResources(t, db, "team-a.app", image10.ID, base10.ID, image11.ID, base11.ID)
	setResources(t, db, "team-b.app", image11B.ID, base11B.ID)
	finished := db.Now(t).Add(-time.Hour).Truncate(time.Microsecond)
	scanned(t, db, *base10.ArtifactID, trivy, store.ScanSucceeded, finished)
	scanned(t, db, *base10.ArtifactID, grype, store.ScanFailed, finished)

	ids := func(resources []store.TrackedResource) []int64 {
		out := make([]int64, len(resources))
		for i, r := range resources {
			out[i] = r.ID
		}
		return out
	}
	list := func(t *testing.T, f store.ResourceFilter) []store.TrackedResource {
		t.Helper()
		resources, next, err := db.Store.ListResources(ctx, f, store.Page{})
		require.NoError(t, err)
		assert.Empty(t, next)
		return resources
	}
	all := store.AllTenants()

	t.Run("filters", func(t *testing.T) {
		assert.Equal(t, []int64{image10.ID, base10.ID, image11.ID, base11.ID, image11B.ID, base11B.ID, libRef.ID, srcRef.ID},
			ids(list(t, store.ResourceFilter{Visible: all})))
		assert.Equal(t, []int64{image11B.ID, base11B.ID}, ids(list(t, store.ResourceFilter{Visible: all, PolicyID: "team-b.app"})))
		assert.Equal(t, []int64{libRef.ID}, ids(list(t, store.ResourceFilter{Visible: all, ComponentName: "example.org/lib"})))
		assert.Equal(t, []int64{image11.ID, base11.ID, image11B.ID, base11B.ID},
			ids(list(t, store.ResourceFilter{Visible: all, ComponentName: "example.org/app", ComponentVersion: "1.1.0"})))
		assert.Equal(t, []int64{image10.ID, image11.ID, image11B.ID}, ids(list(t, store.ResourceFilter{Visible: all, Name: "image"})))
		assert.Equal(t, []int64{base10.ID, base11.ID, base11B.ID}, ids(list(t, store.ResourceFilter{Visible: all, Digest: digest(2)})),
			"the usages of one artifact, of every tenant")
		assert.Equal(t, []int64{srcRef.ID}, ids(list(t, store.ResourceFilter{Visible: all, Kind: scan.KindSource})))
		assert.Equal(t, []int64{libRef.ID}, ids(list(t, store.ResourceFilter{Visible: all, Type: "blob", Version: "2.0.0"})))
		assert.Equal(t, []int64{image10.ID, image11.ID, image11B.ID}, ids(list(t, store.ResourceFilter{Visible: all, LineageKey: usage("", "image", 0).LineageKey()})),
			"a lineage spans the versions and the tenants")
		none := ""
		assert.Len(t, list(t, store.ResourceFilter{Visible: all, ExtraIdentityKey: &none}), 8)
		arm := "architecture:arm64"
		assert.Empty(t, list(t, store.ResourceFilter{Visible: all, ExtraIdentityKey: &arm}))
	})

	t.Run("by tenant and by id", func(t *testing.T) {
		teamB, nobody, unknown := "team-b", "", "team-z"
		assert.Equal(t, []int64{image11B.ID, base11B.ID}, ids(list(t, store.ResourceFilter{Visible: all, Tenant: &teamB})))
		assert.Equal(t, []int64{libRef.ID, srcRef.ID}, ids(list(t, store.ResourceFilter{Visible: all, Tenant: &nobody})),
			"a pointer to the empty name selects the empty tenant")
		assert.Empty(t, list(t, store.ResourceFilter{Visible: all, Tenant: &unknown}))
		assert.Empty(t, list(t, store.ResourceFilter{Visible: store.OnlyTenants("team-a"), Tenant: &teamB}),
			"the tenant that is asked for must be visible")
		assert.Equal(t, []int64{base11B.ID}, ids(list(t, store.ResourceFilter{Visible: all, Tenant: &teamB, Name: "base"})))

		assert.Equal(t, []int64{image10.ID, base11B.ID}, ids(list(t, store.ResourceFilter{Visible: all, IDs: []int64{base11B.ID, image10.ID, 9999}})))
		assert.Equal(t, []int64{image10.ID}, ids(list(t, store.ResourceFilter{Visible: store.OnlyTenants("team-a"), IDs: []int64{base11B.ID, image10.ID}})),
			"an id of another tenant selects nothing")
		assert.Empty(t, list(t, store.ResourceFilter{Visible: all, IDs: []int64{}}), "an empty list of ids selects nothing")
		for _, r := range list(t, store.ResourceFilter{Visible: all}) {
			want := map[int64]string{image11B.ID: "team-b", base11B.ID: "team-b", libRef.ID: "", srcRef.ID: ""}
			tenant, other := want[r.ID]
			if !other {
				tenant = "team-a"
			}
			assert.Equal(t, tenant, r.Tenant, "resource %d", r.ID)
		}
	})

	t.Run("a resource comes with its policies and the scans of its artifact", func(t *testing.T) {
		got := list(t, store.ResourceFilter{Visible: all, Digest: digest(2)})
		require.Len(t, got, 3)
		assert.Equal(t, []string{"team-a.app"}, got[0].Policies)
		assert.Equal(t, []string{"team-a.app"}, got[1].Policies)
		assert.Equal(t, []string{"team-b.app"}, got[2].Policies, "the usage of a tenant is selected by policies of that tenant only")
		for _, r := range got {
			require.Len(t, r.LastScans, 2)
			assert.Equal(t, store.ArtifactScan{
				ArtifactID: *base10.ArtifactID, Scanner: grype, ScanID: 1, Status: store.ScanFailed, FinishedAt: finished,
				Platforms: []string{"linux/amd64"},
			}, r.LastScans[0])
			assert.Equal(t, trivy, r.LastScans[1].Scanner)
			assert.Equal(t, store.ScanSucceeded, r.LastScans[1].Status)
		}
		unscanned := list(t, store.ResourceFilter{Visible: all, ComponentName: "example.org/lib"})
		assert.Empty(t, unscanned[0].Policies)
		assert.Empty(t, unscanned[0].LastScans)
	})

	t.Run("tenants see their usages; uploads that name no tenant belong to the empty one", func(t *testing.T) {
		assert.Equal(t, []int64{image10.ID, base10.ID, image11.ID, base11.ID}, ids(list(t, store.ResourceFilter{Visible: store.OnlyTenants("team-a")})))
		teamB := list(t, store.ResourceFilter{Visible: store.OnlyTenants("team-b")})
		assert.Equal(t, []int64{image11B.ID, base11B.ID}, ids(teamB))
		assert.Equal(t, []string{"team-b.app"}, teamB[1].Policies)
		assert.Equal(t, []int64{libRef.ID, srcRef.ID}, ids(list(t, store.ResourceFilter{Visible: store.OnlyTenants("")})),
			"a usage of the empty tenant is seen with it, whether a policy selects it or not")
		assert.Empty(t, list(t, store.ResourceFilter{Visible: store.OnlyTenants("team-c")}))
		assert.Empty(t, list(t, store.ResourceFilter{}), "the zero value of Tenants sees nothing")
		assert.Len(t, list(t, store.ResourceFilter{Visible: store.OnlyTenants("team-b", "")}), 4)
	})

	t.Run("the tenants of an artifact, and a usage of it for whoever asks", func(t *testing.T) {
		tenants, err := db.Store.ArtifactTenants(ctx, *base11.ArtifactID)
		require.NoError(t, err)
		assert.Equal(t, []string{"team-a", "team-b"}, tenants)
		tenants, err = db.Store.ArtifactTenants(ctx, *image10.ArtifactID)
		require.NoError(t, err)
		assert.Equal(t, []string{"team-a"}, tenants)
		tenants, err = db.Store.ArtifactTenants(ctx, *libRef.ArtifactID)
		require.NoError(t, err)
		assert.Equal(t, []string{""}, tenants)
		tenants, err = db.Store.ArtifactTenants(ctx, 9999)
		require.NoError(t, err)
		assert.Empty(t, tenants, "an artifact nobody uses, or that does not exist")

		// The usage of base 1.0.0 was seen an hour ago: of team-a's two usages of artifact 2
		// the one of 1.1.0 is the one seen last.
		db.Exec(t, `UPDATE resources SET last_seen_at = now() - interval '1 hour' WHERE id = $1`, base10.ID)
		wanted := []int64{*libRef.ArtifactID, *base11.ArtifactID, *image10.ArtifactID, *base11.ArtifactID, 9999}
		usages := func(visible store.Tenants) []int64 {
			got, err := db.Store.VisibleUsages(ctx, wanted, visible)
			require.NoError(t, err)
			out := make([]int64, len(got))
			for i, r := range got {
				out[i] = r.ID
			}
			return out
		}
		assert.Equal(t, []int64{image10.ID, base11.ID}, usages(store.OnlyTenants("team-a")), "one usage per artifact, in the order of the artifacts")
		assert.Equal(t, []int64{base11B.ID}, usages(store.OnlyTenants("team-b")), "the usage of the tenant that asks, not that of another")
		assert.Equal(t, []int64{libRef.ID}, usages(store.OnlyTenants("")))
		assert.Empty(t, usages(store.OnlyTenants("team-c")))
		assert.Empty(t, usages(store.Tenants{}))
		assert.Len(t, usages(all), 3)
		none, err := db.Store.VisibleUsages(ctx, nil, all)
		require.NoError(t, err)
		assert.Empty(t, none)
		db.Exec(t, `UPDATE resources SET last_seen_at = now() WHERE id = $1`, base10.ID)
	})

	t.Run("a reference that ended changes nothing about who sees the usage", func(t *testing.T) {
		putPolicy(t, db, "team-c.old", "team-c")
		libC := upsertIn(t, db, "team-c", lib)
		setResources(t, db, "team-c.old", libC.ID)
		setResources(t, db, "team-c.old")
		got := list(t, store.ResourceFilter{Visible: store.OnlyTenants("team-c")})
		require.Equal(t, []int64{libC.ID}, ids(got))
		assert.Empty(t, got[0].Policies, "no policy selects it any more")
		assert.Equal(t, []int64{libRef.ID, srcRef.ID}, ids(list(t, store.ResourceFilter{Visible: store.OnlyTenants("")})))
		db.Exec(t, `UPDATE policy_resources SET ended_at = now() WHERE policy_id = 'team-b.app'`)
		assert.Equal(t, []int64{image11B.ID, base11B.ID}, ids(list(t, store.ResourceFilter{Visible: store.OnlyTenants("team-b")})))
	})

	t.Run("pages", func(t *testing.T) {
		var got []int64
		page := store.Page{Size: 4}
		for {
			resources, next, err := db.Store.ListResources(ctx, store.ResourceFilter{Visible: all, ComponentName: "example.org/app"}, page)
			require.NoError(t, err)
			got = append(got, ids(resources)...)
			if next == "" {
				break
			}
			page.Token = next
		}
		assert.Equal(t, []int64{image10.ID, base10.ID, image11.ID, base11.ID, image11B.ID, base11B.ID, srcRef.ID}, got)
	})

	t.Run("by id and by component version", func(t *testing.T) {
		some, err := db.Store.GetResources(ctx, []int64{base11.ID, image10.ID, 9999})
		require.NoError(t, err)
		require.Len(t, some, 2)
		assert.Equal(t, image10.ID, some[0].ID)
		_, err = db.Store.GetResource(ctx, 9999)
		require.ErrorIs(t, err, store.ErrNotFound)

		of, err := db.Store.ResourcesOfComponentVersions(ctx, []store.ComponentVersion{
			{Name: "example.org/app", Version: "1.1.0"}, {Name: "example.org/lib"},
		}, nil, store.OnlyTenants("team-a", ""))
		require.NoError(t, err)
		var names []string
		for _, r := range of {
			names = append(names, r.ComponentVersion+"/"+r.Name)
		}
		assert.Equal(t, []string{"1.1.0/image", "1.1.0/base", "2.0.0/lib"}, names)

		visible, err := db.Store.ResourcesOfComponentVersions(ctx, []store.ComponentVersion{{Name: "example.org/app"}}, nil, store.OnlyTenants("team-b"))
		require.NoError(t, err)
		assert.Len(t, visible, 2)
		teamB := "team-b"
		narrowed, err := db.Store.ResourcesOfComponentVersions(ctx, []store.ComponentVersion{{Name: "example.org/app"}}, &teamB, all)
		require.NoError(t, err)
		require.Len(t, narrowed, 2)
		assert.Equal(t, "team-b", narrowed[0].Tenant)
		hidden, err := db.Store.ResourcesOfComponentVersions(ctx, []store.ComponentVersion{{Name: "example.org/app"}}, &teamB, store.OnlyTenants("team-a"))
		require.NoError(t, err)
		assert.Empty(t, hidden)
	})

	t.Run("a usage to fetch the content of an artifact from", func(t *testing.T) {
		db.Exec(t, `UPDATE resources SET last_seen_at = now() - interval '1 hour' WHERE id <> $1 AND artifact_id = $2`, base10.ID, *base10.ArtifactID)
		got, err := db.Store.UsageFor(ctx, *base10.ArtifactID)
		require.NoError(t, err)
		assert.Equal(t, base10.ID, got.ID, "the usage seen last, of whichever tenant")
		assert.NotNil(t, got.Repository)

		// An artifact only uploads use has no usage to fetch from.
		uploadArtifact, _, err := db.Store.LinkArtifact(ctx, srcRef.ID, "upload:abc", "")
		require.NoError(t, err)
		_, err = db.Store.UsageFor(ctx, uploadArtifact)
		require.ErrorIs(t, err, store.ErrNotFound)
	})
}

func Test_Integration_PolicyResources(t *testing.T) {
	t.Parallel()
	db := storetest.New(t)
	ctx := t.Context()

	put := func(id, tenant, namespace, name string) {
		_, _, err := db.Store.PutPolicy(ctx, store.PolicyInput{
			ID: id, Tenant: tenant, Spec: jsontext.Value(`{}`),
			Origin: store.PolicyOrigin{Cluster: "prod", Namespace: namespace, Name: name},
		})
		require.NoError(t, err)
	}
	// Two policies of tenant prod/a select the image, and so share its usage; the policy of
	// prod/b selects the same image, which is a usage of its own of the same artifact.
	put("prod.a.app", "prod/a", "a", "app")
	put("prod.a.tools", "prod/a", "a", "tools")
	put("prod.b.app", "prod/b", "b", "app")
	putPolicy(t, db, "api-made", "")
	image, chart := upsertIn(t, db, "prod/a", usage("1.0.0", "image", 1)), upsertIn(t, db, "prod/a", usage("1.0.0", "chart", 0))
	other := upsert(t, db, usage("1.0.0", "other", 2))
	imageB := upsertIn(t, db, "prod/b", usage("1.0.0", "image", 1))
	require.NotEqual(t, image.ID, imageB.ID)
	require.Equal(t, *image.ArtifactID, *imageB.ArtifactID)
	for id, resources := range map[string][]int64{
		"prod.a.app": {image.ID, chart.ID}, "prod.a.tools": {image.ID}, "prod.b.app": {imageB.ID}, "api-made": {other.ID},
	} {
		setResources(t, db, id, resources...)
	}
	scanned(t, db, *image.ArtifactID, trivy, store.ScanSucceeded, db.Now(t))
	match := enqueue(t, db, store.NewTask{Kind: store.TaskMatch, Scanner: trivy, ArtifactID: *image.ArtifactID})
	content := enqueue(t, db, store.NewTask{Kind: store.TaskContent, Scanner: grype, ArtifactID: *image.ArtifactID})
	resolve := enqueue(t, db, store.NewTask{Kind: store.TaskResolve, ResourceID: chart.ID})

	type key struct {
		policy   string
		resource int64
	}
	keys := func(refs []store.PolicyResource) []key {
		out := make([]key, len(refs))
		for i, ref := range refs {
			out[i] = key{ref.PolicyID, ref.ID}
		}
		return out
	}
	list := func(t *testing.T, f store.PolicyResourceFilter) []store.PolicyResource {
		t.Helper()
		refs, next, err := db.Store.ListPolicyResources(ctx, f, store.Page{})
		require.NoError(t, err)
		assert.Empty(t, next)
		return refs
	}
	all := store.AllTenants()

	t.Run("ordered by policy and resource, with the state of each resource", func(t *testing.T) {
		refs := list(t, store.PolicyResourceFilter{Visible: all})
		require.Equal(t, []key{
			{"api-made", other.ID}, {"prod.a.app", image.ID}, {"prod.a.app", chart.ID}, {"prod.a.tools", image.ID}, {"prod.b.app", imageB.ID},
		}, keys(refs))

		imageOfA := refs[1]
		assert.Equal(t, "prod/a", imageOfA.Tenant)
		assert.Equal(t, store.PolicyOrigin{Cluster: "prod", Namespace: "a", Name: "app"}, imageOfA.Origin)
		assert.Equal(t, "image", imageOfA.Name)
		assert.Equal(t, digest(1), imageOfA.Digest)
		assert.Equal(t, "prod/a", imageOfA.Resource.Tenant, "the usage is of the tenant of its policy")
		assert.Equal(t, []string{"prod.a.app", "prod.a.tools"}, imageOfA.Policies, "two policies of one tenant share the usage")
		require.Len(t, imageOfA.LastScans, 1)
		assert.Equal(t, trivy, imageOfA.LastScans[0].Scanner)
		require.Len(t, imageOfA.Tasks, 2, "the tasks of its artifact, of every scanner")
		assert.Equal(t, []int64{match.ID, content.ID}, []int64{imageOfA.Tasks[0].ID, imageOfA.Tasks[1].ID})

		chartOfA := refs[2]
		require.Len(t, chartOfA.Tasks, 1, "the task resolving its digest")
		assert.Equal(t, resolve.ID, chartOfA.Tasks[0].ID)
		assert.Empty(t, chartOfA.LastScans)
		assert.Empty(t, refs[0].Tasks)
	})

	t.Run("filters", func(t *testing.T) {
		assert.Equal(t, []key{{"prod.b.app", imageB.ID}}, keys(list(t, store.PolicyResourceFilter{Visible: all, PolicyID: "prod.b.app"})))
		assert.Len(t, list(t, store.PolicyResourceFilter{Visible: all, OriginCluster: "prod"}), 4)
		assert.Equal(t, []key{{"prod.a.app", image.ID}, {"prod.a.app", chart.ID}, {"prod.a.tools", image.ID}},
			keys(list(t, store.PolicyResourceFilter{Visible: all, OriginCluster: "prod", OriginNamespace: "a"})))
		assert.Len(t, list(t, store.PolicyResourceFilter{Visible: all, OriginCluster: "prod", OriginName: "app"}), 3)
		assert.Empty(t, list(t, store.PolicyResourceFilter{Visible: all, OriginCluster: "dev"}))

		tenantB := list(t, store.PolicyResourceFilter{Visible: store.OnlyTenants("prod/b")})
		require.Equal(t, []key{{"prod.b.app", imageB.ID}}, keys(tenantB))
		assert.Equal(t, []string{"prod.b.app"}, tenantB[0].Policies)
		assert.Len(t, tenantB[0].Tasks, 2, "the tasks of the artifact it shares with the other tenant")
		assert.Empty(t, list(t, store.PolicyResourceFilter{}))

		prodA, prodB, nobody := "prod/a", "prod/b", ""
		assert.Equal(t, []key{{"prod.b.app", imageB.ID}}, keys(list(t, store.PolicyResourceFilter{Visible: all, Tenant: &prodB})))
		assert.Len(t, list(t, store.PolicyResourceFilter{Visible: all, Tenant: &prodA}), 3)
		assert.Equal(t, []key{{"api-made", other.ID}}, keys(list(t, store.PolicyResourceFilter{Visible: all, Tenant: &nobody})))
		assert.Empty(t, list(t, store.PolicyResourceFilter{Visible: store.OnlyTenants("prod/b"), Tenant: &prodA}), "a tenant that is not visible")
		assert.Equal(t, []key{{"prod.a.tools", image.ID}},
			keys(list(t, store.PolicyResourceFilter{Visible: all, Tenant: &prodA, OriginCluster: "prod", OriginName: "tools"})))
	})

	t.Run("pages", func(t *testing.T) {
		var got []key
		page := store.Page{Size: 3}
		for {
			refs, next, err := db.Store.ListPolicyResources(ctx, store.PolicyResourceFilter{Visible: all}, page)
			require.NoError(t, err)
			got = append(got, keys(refs)...)
			if next == "" {
				break
			}
			page.Token = next
		}
		assert.Len(t, got, 5)
		assert.Equal(t, key{"prod.b.app", imageB.ID}, got[4])
	})

	t.Run("pages of every size are the list, within a policy and from one policy to the next", func(t *testing.T) {
		for _, f := range []store.PolicyResourceFilter{
			{Visible: all},
			{Visible: all, OriginCluster: "prod"},
			{Visible: all, PolicyID: "prod.a.app"},
			{Visible: store.OnlyTenants("prod/b", "")},
		} {
			want := keys(list(t, f))
			require.NotEmpty(t, want)
			for size := 1; size <= len(want); size++ {
				var got []key
				page := store.Page{Size: size}
				for {
					refs, next, err := db.Store.ListPolicyResources(ctx, f, page)
					require.NoError(t, err)
					require.LessOrEqual(t, len(refs), size)
					got = append(got, keys(refs)...)
					if next == "" {
						break
					}
					require.Len(t, refs, size, "a page before the last is full")
					page.Token = next
				}
				assert.Equal(t, want, got, "pages of %d", size)
			}
		}
	})

	t.Run("one reference", func(t *testing.T) {
		got, err := db.Store.GetPolicyResource(ctx, "prod.a.app", chart.ID, all)
		require.NoError(t, err)
		assert.Equal(t, "chart", got.Name)
		assert.Equal(t, "prod/a", got.Tenant)
		require.Len(t, got.Tasks, 1)

		_, err = db.Store.GetPolicyResource(ctx, "prod.b.app", chart.ID, all)
		require.ErrorIs(t, err, store.ErrNotFound, "no reference of that policy")
	})

	t.Run("one reference is seen with the tenant of its policy, which is the tenant of the usage", func(t *testing.T) {
		tenantA, tenantB := store.OnlyTenants("prod/a"), store.OnlyTenants("prod/b")

		got, err := db.Store.GetPolicyResource(ctx, "prod.a.app", image.ID, all)
		require.NoError(t, err)
		assert.Equal(t, []string{"prod.a.app", "prod.a.tools"}, got.Policies)

		got, err = db.Store.GetPolicyResource(ctx, "prod.a.app", image.ID, tenantA)
		require.NoError(t, err)
		assert.Equal(t, "prod/a", got.Tenant)
		assert.Equal(t, []string{"prod.a.app", "prod.a.tools"}, got.Policies, "the policy of the other tenant selects a usage of its own and is not named")
		assert.Len(t, got.Tasks, 2)
		assert.Len(t, got.LastScans, 1)

		got, err = db.Store.GetPolicyResource(ctx, "prod.b.app", imageB.ID, tenantB)
		require.NoError(t, err)
		assert.Equal(t, []string{"prod.b.app"}, got.Policies)
		assert.Equal(t, "prod/b", got.Resource.Tenant)
		assert.Len(t, got.LastScans, 1, "the scans of the artifact are those of every usage of it")

		// The usage of one tenant does not exist for the other, through whichever policy.
		_, err = db.Store.GetPolicyResource(ctx, "prod.a.app", image.ID, tenantB)
		require.ErrorIs(t, err, store.ErrNotFound)
		_, err = db.Store.GetPolicyResource(ctx, "prod.b.app", image.ID, all)
		require.ErrorIs(t, err, store.ErrNotFound, "a policy references the usage of its own tenant only")
		_, err = db.Store.GetPolicyResource(ctx, "prod.a.app", image.ID, store.OnlyTenants(""))
		require.ErrorIs(t, err, store.ErrNotFound)
		_, err = db.Store.GetPolicyResource(ctx, "prod.a.app", image.ID, store.Tenants{})
		require.ErrorIs(t, err, store.ErrNotFound, "the zero value sees nothing")
		got, err = db.Store.GetPolicyResource(ctx, "prod.a.app", image.ID, store.OnlyTenants("prod/a", "prod/b"))
		require.NoError(t, err)
		assert.Equal(t, []string{"prod.a.app", "prod.a.tools"}, got.Policies)
	})

	t.Run("ended references and deleted policies are not listed", func(t *testing.T) {
		setResources(t, db, "prod.a.app", image.ID)
		_, err := db.Store.GetPolicyResource(ctx, "prod.a.app", chart.ID, all)
		require.ErrorIs(t, err, store.ErrNotFound)

		_, err = db.Store.DeletePolicy(ctx, "prod.b.app")
		require.NoError(t, err)
		assert.Equal(t, []key{{"api-made", other.ID}, {"prod.a.app", image.ID}, {"prod.a.tools", image.ID}},
			keys(list(t, store.PolicyResourceFilter{Visible: all})))
	})
}

func Test_Integration_SBOMs(t *testing.T) {
	t.Parallel()
	db := storetest.New(t)
	ctx := t.Context()
	id := artifact(t, db, 1)
	cdx := func(name string) scan.SBOM {
		return scan.SBOM{Format: scan.SBOMFormatCycloneDX, Document: []byte(`{"bomFormat":"CycloneDX","metadata":{"component":{"name":"` + name + `"}}}`)}
	}

	none, err := db.Store.SBOMParts(ctx, id, trivy, store.SourceOCM)
	require.NoError(t, err)
	assert.Empty(t, none)

	require.NoError(t, db.Store.PutSBOM(ctx, id, trivy, "linux/arm64", cdx("arm64")))
	require.NoError(t, db.Store.PutSBOM(ctx, id, trivy, "linux/amd64", cdx("amd64")))
	require.NoError(t, db.Store.PutSBOM(ctx, id, store.SourceOCM, "", scan.SBOM{Format: scan.SBOMFormatSPDX, Document: []byte(`{"spdxVersion":"SPDX-2.3"}`)}))

	parts, err := db.Store.SBOMParts(ctx, id, trivy, store.SourceOCM)
	require.NoError(t, err)
	require.Len(t, parts, 2, "the first source that has any, never a mix")
	// A CycloneDX document comes with the number of its components: these have none.
	empty := 0
	assert.Equal(t, store.StoredSBOM{Source: trivy, Platform: "linux/amd64", Components: &empty, SBOM: cdx("amd64")}, parts[0])
	assert.Equal(t, store.StoredSBOM{Source: trivy, Platform: "linux/arm64", Components: &empty, SBOM: cdx("arm64")}, parts[1])

	// What is stored is what scan.NewSBOMPart takes.
	for _, part := range parts {
		_, err := scan.NewSBOMPart(part.Platform, part.SBOM)
		require.NoError(t, err)
	}

	preferred, err := db.Store.SBOMParts(ctx, id, store.SourceOCM, trivy)
	require.NoError(t, err)
	require.Len(t, preferred, 1)
	assert.Equal(t, scan.SBOMFormatSPDX, preferred[0].Format)
	assert.Empty(t, preferred[0].Platform)
	assert.Nil(t, preferred[0].Components, "the components of another format are not counted")

	fallback, err := db.Store.SBOMParts(ctx, id, grype, store.SourceOCM)
	require.NoError(t, err)
	require.Len(t, fallback, 1)
	assert.Equal(t, store.SourceOCM, fallback[0].Source)

	// A new scan replaces the document of a platform.
	require.NoError(t, db.Store.PutSBOM(ctx, id, trivy, "linux/amd64", cdx("amd64-again")))
	parts, err = db.Store.SBOMParts(ctx, id, trivy)
	require.NoError(t, err)
	require.Len(t, parts, 2)
	assert.Equal(t, cdx("amd64-again").Document, parts[0].Document)
	assert.Less(t, storetest.Value[int](t, db, `SELECT min(length(content)) FROM artifact_sboms`), 1000)
	assert.Equal(t, []byte{0x1f, 0x8b}, storetest.Value[[]byte](t, db, `SELECT substring(content from 1 for 2) FROM artifact_sboms LIMIT 1`),
		"documents are stored gzip-compressed")

	require.Error(t, db.Store.PutSBOM(ctx, id, trivy, "", scan.SBOM{Format: scan.SBOMFormatCycloneDX}), "a document is required")
	require.Error(t, db.Store.PutSBOM(ctx, id, "", "", cdx("x")), "a source is required")
	require.ErrorIs(t, db.Store.PutSBOM(ctx, id+1000, trivy, "", cdx("x")), store.ErrNotFound, "the artifact must exist")
}

func Test_Integration_ExternalSourceReads(t *testing.T) {
	t.Parallel()
	db := storetest.New(t)
	ctx := t.Context()
	const blackduck = "blackduck"
	putPolicy(t, db, "p", "")

	// 1: tracked, scanned by blackduck a day ago; 2: tracked, scanned an hour ago;
	// 3: tracked, scanned by trivy only; 4: scanned by blackduck, not tracked;
	// 5: tracked, scanned by blackduck two days ago, and a scan failed a minute ago;
	// 6: tracked, and every scan by blackduck failed.
	refs := make(map[int]store.ResourceRef)
	for n := 1; n <= 6; n++ {
		refs[n] = upsert(t, db, usage("1.0.0", fmt.Sprintf("image-%d", n), n))
	}
	setResources(t, db, "p", refs[1].ID, refs[2].ID, refs[3].ID, refs[5].ID, refs[6].ID)
	now := db.Now(t)
	scanned(t, db, *refs[1].ArtifactID, blackduck, store.ScanSucceeded, now.Add(-24*time.Hour))
	scanned(t, db, *refs[2].ArtifactID, blackduck, store.ScanSucceeded, now.Add(-time.Hour))
	scanned(t, db, *refs[3].ArtifactID, trivy, store.ScanSucceeded, now.Add(-48*time.Hour))
	scanned(t, db, *refs[4].ArtifactID, blackduck, store.ScanSucceeded, now.Add(-48*time.Hour))
	scanned(t, db, *refs[5].ArtifactID, blackduck, store.ScanSucceeded, now.Add(-48*time.Hour))
	scanned(t, db, *refs[5].ArtifactID, blackduck, store.ScanFailed, now.Add(-time.Minute))
	scanned(t, db, *refs[6].ArtifactID, blackduck, store.ScanFailed, now.Add(-time.Minute))

	tracked, err := db.Store.TrackedDigests(ctx, blackduck, []string{digest(1), digest(2), digest(3), digest(4), "sha256:unknown"})
	require.NoError(t, err)
	assert.Equal(t, []int64{*refs[1].ArtifactID, *refs[2].ArtifactID}, tracked,
		"not what the scanner never scanned, not what no policy selects, not what ODG does not know")
	none, err := db.Store.TrackedDigests(ctx, blackduck, nil)
	require.NoError(t, err)
	assert.Empty(t, none)

	// What counts is the last success: the scan of 5 that failed a minute ago does not
	// make it fresh, and 6, which never succeeded, is stale whatever the age asked for.
	for olderThan, want := range map[time.Duration]int64{
		30 * time.Minute: 4, // 1, 2, 5, 6
		12 * time.Hour:   3, // 1, 5, 6
		36 * time.Hour:   2, // 5, 6
		72 * time.Hour:   1, // 6
	} {
		stale, err := db.Store.StaleScans(ctx, blackduck, olderThan)
		require.NoError(t, err)
		assert.Equal(t, want, stale, "not scanned successfully within %s", olderThan)
	}
	stale, err := db.Store.StaleScans(ctx, trivy, 72*time.Hour)
	require.NoError(t, err)
	assert.Zero(t, stale)

	scans, err := db.Store.ArtifactScans(ctx, []int64{*refs[1].ArtifactID, *refs[3].ArtifactID})
	require.NoError(t, err)
	require.Len(t, scans, 2)
	assert.Equal(t, blackduck, scans[0].Scanner)
	assert.Equal(t, trivy, scans[1].Scanner)
	assert.Nil(t, scans[0].DBUpdatedAt)
	assert.Nil(t, scans[0].ReportHash)
}
