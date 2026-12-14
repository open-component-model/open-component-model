package repository_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	filesystemv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/filesystem/v1alpha1/spec"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/git/repository"
	"ocm.software/open-component-model/bindings/go/git/spec/access"
	v1 "ocm.software/open-component-model/bindings/go/git/spec/access/v1"
	testgit "ocm.software/open-component-model/bindings/go/internal/testutils/git"
	"ocm.software/open-component-model/bindings/go/runtime"
)

func TestResourceDigestPinning(t *testing.T) {
	r := require.New(t)

	fixture := newRepository(t)
	r.NoError(fixture.Git.Storer.SetReference(plumbing.NewHashReference("refs/heads/main", fixture.First)))

	dir := t.TempDir()
	repo := repository.NewResourceRepository(&filesystemv1alpha1.Config{TempFolder: &dir})
	original := &descriptor.Resource{Access: &v1.Git{Type: runtime.NewUnversionedType("git"), Repository: fixture.URL, Ref: "refs/heads/main"}}
	before := original.DeepCopy()
	pinned, err := repo.ProcessResourceDigest(t.Context(), original, nil)
	r.NoError(err)
	r.Equal(before, original)

	var spec v1.Git
	r.NoError(access.Scheme.Convert(pinned.Access, &spec))
	r.Equal(fixture.First.String(), spec.Commit)
	r.Equal("refs/heads/main", spec.Ref)
	r.Equal("SHA-256", pinned.Digest.HashAlgorithm)
	r.Equal("genericBlobDigest/v1", pinned.Digest.NormalisationAlgorithm)

	// Digest processing only hashes the archive and discards it again.
	files, err := os.ReadDir(dir)
	r.NoError(err)
	r.Empty(files)
	r.NoError(fixture.Git.Storer.SetReference(plumbing.NewHashReference("refs/heads/main", fixture.Second)))

	_, err = readResource(t.Context(), repo, pinned)
	r.NoError(err)

	verified, err := repo.ProcessResourceDigest(t.Context(), pinned, nil)
	r.NoError(err)
	r.Equal(pinned, verified)

	// Downloads stream the archive, so nothing is left behind.
	files, err = os.ReadDir(dir)
	r.NoError(err)
	r.Empty(files)
}

// A ref-only access without digest is pinned by DownloadResource, so a ref that moves
// before the blob is read does not change what it serves.
func TestDownloadResourcePinsRefOnDownload(t *testing.T) {
	r := require.New(t)
	fixture := newRepository(t)
	repo := repository.NewResourceRepository(&filesystemv1alpha1.Config{})

	atSecond, err := readResource(t.Context(), repo, &descriptor.Resource{Access: &v1.Git{
		Type: runtime.NewVersionedType(v1.Type, v1.Version), Repository: fixture.URL, Commit: fixture.Second.String(),
	}})
	r.NoError(err)

	b, err := repo.DownloadResource(t.Context(), &descriptor.Resource{Access: &v1.Git{
		Type: runtime.NewVersionedType(v1.Type, v1.Version), Repository: fixture.URL, Ref: "main",
	}}, nil)
	r.NoError(err)
	r.NoError(fixture.Git.Storer.SetReference(plumbing.NewHashReference("refs/heads/main", fixture.First)))

	rc, err := b.ReadCloser()
	r.NoError(err)
	data, err := io.ReadAll(rc)
	r.NoError(err)
	r.NoError(rc.Close())
	r.Equal(atSecond, data)
}

func TestDownloadResourceVerifiesWhileStreaming(t *testing.T) {
	r := require.New(t)

	fixture := newRepository(t)
	dir := t.TempDir()
	repo := repository.NewResourceRepository(&filesystemv1alpha1.Config{TempFolder: &dir})
	res := &descriptor.Resource{
		Access: &v1.Git{Type: runtime.NewUnversionedType("git"), Repository: fixture.URL, Commit: fixture.First.String()},
		Digest: &descriptor.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: "genericBlobDigest/v1", Value: digest.FromString("other").Encoded()},
	}

	_, err := readResource(t.Context(), repo, res)
	r.ErrorContains(err, "digest mismatch")

	files, err := os.ReadDir(dir)
	r.NoError(err)
	r.Empty(files)
}

// OCM v1 records the digest of a files-only archive for the legacy spellings, which v2
// cannot reproduce, so a mismatch on read names the legacy type. The archive is fetched
// only by the read, never up front. Git/v1 keeps its plain error.
func TestLegacyAccessDigestMismatchNamesType(t *testing.T) {
	fixture := newRepository(t)
	dir := t.TempDir()
	repo := repository.NewResourceRepository(&filesystemv1alpha1.Config{TempFolder: &dir})
	wrong := &descriptor.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: "genericBlobDigest/v1", Value: digest.FromString("other").Encoded()}

	for _, typ := range []runtime.Type{
		runtime.NewUnversionedType("git"),
		runtime.NewVersionedType("git", "v1alpha1"),
		runtime.NewVersionedType("Git", "v1alpha1"),
	} {
		t.Run(typ.String(), func(t *testing.T) {
			r := require.New(t)
			res := &descriptor.Resource{Access: &v1.Git{Type: typ, Repository: fixture.URL, Commit: fixture.First.String()}, Digest: wrong}

			_, err := repo.DownloadResource(t.Context(), res, nil)
			r.NoError(err)

			_, err = readResource(t.Context(), repo, res)
			r.ErrorContains(err, "digest mismatch")
			r.ErrorContains(err, "legacy git access type")
			r.ErrorContains(err, typ.String())

			_, err = repo.ProcessResourceDigest(t.Context(), res, nil)
			r.ErrorContains(err, "legacy git access type")
		})
	}

	// v2 also records digests for the legacy spellings. The code cannot tell such a digest
	// from a v1 one, so after the commit is repointed the error must not claim a v1 quirk
	// as fact: it keeps the plain mismatch and says the content may simply not match.
	t.Run("v2 recorded digest then repointed", func(t *testing.T) {
		r := require.New(t)
		res := &descriptor.Resource{Access: &v1.Git{Type: runtime.NewUnversionedType("git"), Repository: fixture.URL, Commit: fixture.First.String()}}
		pinned, err := repo.ProcessResourceDigest(t.Context(), res, nil)
		r.NoError(err)
		_, err = readResource(t.Context(), repo, pinned)
		r.NoError(err)

		pinned.Access = &v1.Git{Type: runtime.NewUnversionedType("git"), Repository: fixture.URL, Commit: fixture.Second.String()}
		for _, read := range []func() error{
			func() error { _, err := readResource(t.Context(), repo, pinned); return err },
			func() error { _, err := repo.ProcessResourceDigest(t.Context(), pinned, nil); return err },
		} {
			err := read()
			r.ErrorContains(err, "digest mismatch")
			r.ErrorContains(err, "if OCM v1 recorded its digest")
			r.ErrorContains(err, "otherwise the content does not match the recorded digest")
		}
	})

	for _, typ := range []runtime.Type{runtime.NewVersionedType("Git", "v1"), runtime.NewUnversionedType("Git")} {
		t.Run(typ.String(), func(t *testing.T) {
			r := require.New(t)
			res := &descriptor.Resource{Access: &v1.Git{Type: typ, Repository: fixture.URL, Commit: fixture.First.String()}, Digest: wrong}

			_, err := readResource(t.Context(), repo, res)
			r.ErrorContains(err, "digest mismatch")
			r.NotContains(err.Error(), "legacy")
		})
	}
}

// A digest excluded from verification (NO-DIGEST, EXCLUDE-FROM-SIGNATURE, either one alone)
// is not checked, so the legacy types download like Git/v1.
func TestDownloadResourceExcludedDigest(t *testing.T) {
	fixture := newRepository(t)
	dir := t.TempDir()
	repo := repository.NewResourceRepository(&filesystemv1alpha1.Config{TempFolder: &dir})

	for _, typ := range []runtime.Type{
		runtime.NewUnversionedType("git"),
		runtime.NewVersionedType("Git", "v1alpha1"),
		runtime.NewVersionedType("Git", "v1"),
	} {
		for name, d := range map[string]*descriptor.Digest{
			"NO-DIGEST and EXCLUDE-FROM-SIGNATURE": descriptor.NewExcludeFromSignatureDigest(),
			"NO-DIGEST":                            {HashAlgorithm: descriptor.NoDigest, Value: descriptor.NoDigest},
			"EXCLUDE-FROM-SIGNATURE":               {HashAlgorithm: "SHA-256", NormalisationAlgorithm: descriptor.ExcludeFromSignature, Value: descriptor.NoDigest},
			"empty":                                {},
		} {
			t.Run(typ.String()+" "+name, func(t *testing.T) {
				r := require.New(t)
				res := &descriptor.Resource{Access: &v1.Git{Type: typ, Repository: fixture.URL, Commit: fixture.First.String()}, Digest: d}

				data, err := readResource(t.Context(), repo, res)
				r.NoError(err)
				r.NotEmpty(data)
			})
		}
	}
}

// readResource downloads res and reads it to its end, which is when a download fails.
func readResource(ctx context.Context, repo *repository.ResourceRepository, res *descriptor.Resource) ([]byte, error) {
	b, err := repo.DownloadResource(ctx, res, nil)
	if err != nil {
		return nil, err
	}
	rc, err := b.ReadCloser()
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(rc)
	return data, errors.Join(err, rc.Close())
}

// TestResourceDigestLeavesRefUnchanged documents that digest processing pins the commit but
// records the ref as authored: it does not expand a short name or HEAD to a full ref, which
// could be ambiguous between a branch and a tag of the same name.
func TestResourceDigestLeavesRefUnchanged(t *testing.T) {
	fixture := newRepository(t)
	dir := t.TempDir()
	repo := repository.NewResourceRepository(&filesystemv1alpha1.Config{TempFolder: &dir})

	for _, tc := range []struct {
		name       string
		ref        string
		commit     plumbing.Hash
		wantCommit plumbing.Hash
	}{
		{name: "short branch", ref: "main", wantCommit: fixture.Second},
		{name: "short tag", ref: "annotated", wantCommit: fixture.First},
		{name: "short tag next to a pinned commit", ref: "annotated", commit: fixture.Second, wantCommit: fixture.Second},
		{name: "HEAD", ref: "HEAD", wantCommit: fixture.Second},
		{name: "full ref", ref: "refs/tags/annotated", wantCommit: fixture.First},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			gitAccess := &v1.Git{Type: runtime.NewVersionedType(v1.Type, v1.Version), Repository: fixture.URL, Ref: tc.ref}
			if !tc.commit.IsZero() {
				gitAccess.Commit = tc.commit.String()
			}
			pinned, err := repo.ProcessResourceDigest(t.Context(), &descriptor.Resource{Access: gitAccess}, nil)
			r.NoError(err)

			var spec v1.Git
			r.NoError(access.Scheme.Convert(pinned.Access, &spec))
			r.Equal(tc.ref, spec.Ref, "ref must be recorded as authored, not expanded")
			r.Equal(tc.wantCommit.String(), spec.Commit)
		})
	}
}

func TestResourceDigestVerification(t *testing.T) {
	r := require.New(t)
	fixture := newRepository(t)
	dir := t.TempDir()
	repo := repository.NewResourceRepository(&filesystemv1alpha1.Config{TempFolder: &dir})
	res := &descriptor.Resource{Access: &v1.Git{
		Type: runtime.NewVersionedType("Git", "v1"), Repository: fixture.URL, Commit: fixture.First.String(),
	}}

	compressed, err := readResource(t.Context(), repo, res)
	r.NoError(err)
	checksum := digest.FromBytes(compressed)

	generated, err := repo.ProcessResourceDigest(t.Context(), res, nil)
	r.NoError(err)
	r.Equal(&descriptor.Digest{
		HashAlgorithm: "SHA-256", NormalisationAlgorithm: "genericBlobDigest/v1", Value: checksum.Encoded(),
	}, generated.Digest)

	for _, tc := range []struct {
		name, value, hashAlgorithm, normalisation, wantErr, wantDownloadErr string
	}{
		{name: "compressed digest", value: checksum.Encoded()},
		{name: "wrong digest", value: strings.Repeat("0", 64), wantErr: "digest mismatch", wantDownloadErr: "digest mismatch"},
		{name: "unsupported hash", value: checksum.Encoded(), hashAlgorithm: "SHA-512", wantErr: "unsupported git hash algorithm", wantDownloadErr: "invalid digest"},
		{name: "unsupported normalisation", value: checksum.Encoded(), normalisation: "other", wantErr: "unsupported git normalisation", wantDownloadErr: "unsupported normalisation algorithm"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			preset := res.DeepCopy()
			preset.Digest = generated.Digest.DeepCopy()
			preset.Digest.Value = tc.value
			if tc.hashAlgorithm != "" {
				preset.Digest.HashAlgorithm = tc.hashAlgorithm
			}
			if tc.normalisation != "" {
				preset.Digest.NormalisationAlgorithm = tc.normalisation
			}
			before := preset.DeepCopy()

			_, downloadErr := readResource(t.Context(), repo, preset)
			processed, processErr := repo.ProcessResourceDigest(t.Context(), preset, nil)
			if tc.wantDownloadErr == "" {
				r.NoError(downloadErr)
			} else {
				r.ErrorContains(downloadErr, tc.wantDownloadErr)
			}
			if tc.wantErr == "" {
				r.NoError(processErr)
				r.Equal(preset.Digest, processed.Digest)
			} else {
				r.ErrorContains(processErr, tc.wantErr)
				r.Nil(processed)
			}
			r.Equal(before, preset)
		})
	}
}

func TestResourceDigestMovesURLFragmentIntoFields(t *testing.T) {
	fixture := newRepository(t)
	for _, tc := range []struct {
		name, fragment, wantRef string
	}{
		{name: "branch", fragment: "branch=main", wantRef: "refs/heads/main"},
		{name: "commit", fragment: "commit=" + fixture.First.String()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			repo := repository.NewResourceRepository(nil)
			res := &descriptor.Resource{Access: &v1.Git{
				Type: runtime.NewVersionedType("Git", "v1"), Repository: fixture.URL + "#" + tc.fragment,
			}}

			pinned, err := repo.ProcessResourceDigest(t.Context(), res, nil)
			r.NoError(err)

			var spec v1.Git
			r.NoError(access.Scheme.Convert(pinned.Access, &spec))
			r.Equal(fixture.URL, spec.Repository)
			r.Equal(tc.wantRef, spec.Ref)
			r.NotEmpty(spec.Commit)
		})
	}
}

func TestResourceDigestKeepsPinnedCommit(t *testing.T) {
	r := require.New(t)

	fixture := newRepository(t)
	tag, err := fixture.Git.Reference("refs/tags/annotated", false)
	r.NoError(err)

	// The annotated tag object peels to fixture.First, but the pinned value is kept.
	res := &descriptor.Resource{Access: &v1.Git{Type: runtime.NewUnversionedType("git"), Repository: fixture.URL, Commit: tag.Hash().String()}}
	tempDir := t.TempDir()
	pinned, err := repository.NewResourceRepository(&filesystemv1alpha1.Config{TempFolder: &tempDir}).ProcessResourceDigest(t.Context(), res, nil)
	r.NoError(err)

	var spec v1.Git
	r.NoError(access.Scheme.Convert(pinned.Access, &spec))
	r.Equal(tag.Hash().String(), spec.Commit)
}

func TestLocalAccessRejected(t *testing.T) {
	r := require.New(t)
	fixture := newRepository(t)
	repo := repository.NewResourceRepository(nil)

	for _, path := range []string{fixture.Path, "file://" + fixture.Path} {
		res := &descriptor.Resource{Access: &v1.Git{
			Type:       runtime.NewVersionedType(v1.Type, v1.Version),
			Repository: path,
			Ref:        "refs/heads/main",
		}}
		_, err := repo.ProcessResourceDigest(t.Context(), res, nil)
		r.ErrorContains(err, "local git repository",
			"ProcessResourceDigest must reject local repository %q", path)
		_, err = repo.DownloadResource(t.Context(), res, nil)
		r.ErrorContains(err, "local git repository",
			"DownloadResource must reject local repository %q", path)
	}
}

func TestInvalidResource(t *testing.T) {
	r := require.New(t)

	repo := repository.NewResourceRepository(nil)
	for _, res := range []*descriptor.Resource{nil, {}, {Access: &runtime.Raw{Type: runtime.NewUnversionedType("wrong")}}} {
		_, err := repo.DownloadResource(t.Context(), res, nil)
		r.Error(err)

		_, err = repo.GetResourceCredentialConsumerIdentity(t.Context(), res)
		r.Error(err)

		_, err = repo.ProcessResourceDigest(t.Context(), res, nil)
		r.Error(err)
	}

	_, err := repo.UploadResource(t.Context(), nil, nil, nil)
	r.ErrorContains(err, "resource is required")
	r.Same(access.Scheme, repo.GetResourceRepositoryScheme())
}

type repositoryFixture struct {
	Path          string
	URL           string
	Git           *git.Repository
	First, Second plumbing.Hash
}

// newRepository creates a bare repository with two commits on main and an
// annotated tag on the first. The wrapper needs a moving branch to pin and a
// tag object to peel; ref resolution and archive contents are covered in
// internal/download.
func newRepository(t *testing.T) repositoryFixture {
	t.Helper()

	r := require.New(t)

	signature := &object.Signature{
		Name:  "OCM fixture",
		Email: "fixture@example.invalid",
		When:  time.Unix(1700000000, 0).UTC(),
	}

	work := t.TempDir()
	repo, err := git.PlainInit(work, false)
	r.NoError(err)
	// go-git reads the global Git config; a host commit.gpgSign or tag.gpgSign must not sign fixtures.
	cfg, err := repo.Config()
	r.NoError(err)
	cfg.Commit.GpgSign = config.OptBoolFalse
	r.NoError(repo.SetConfig(cfg))
	r.NoError(repo.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, "refs/heads/main")))

	tree, err := repo.Worktree()
	r.NoError(err)

	commit := func(content string) plumbing.Hash {
		r.NoError(os.WriteFile(filepath.Join(work, "README.md"), []byte(content), 0o600))

		_, err := tree.Add("README.md")
		r.NoError(err)

		hash, err := tree.Commit(content, &git.CommitOptions{Author: signature})
		r.NoError(err)

		return hash
	}

	first := commit("first\n")
	second := commit("second\n")

	path := filepath.Join(t.TempDir(), "fixture.git")
	bare, err := git.PlainClone(path, &git.CloneOptions{URL: work, Bare: true})
	r.NoError(err)
	bareCfg, err := bare.Config()
	r.NoError(err)
	bareCfg.Tag.GpgSign = config.OptBoolFalse
	r.NoError(bare.SetConfig(bareCfg))

	_, err = bare.CreateTag("annotated", first, &git.CreateTagOptions{Tagger: signature, Message: "release\n"})
	r.NoError(err)

	return repositoryFixture{Path: path, URL: testgit.Serve(t, path), Git: bare, First: first, Second: second}
}
