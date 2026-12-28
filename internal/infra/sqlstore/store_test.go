// SPDX-License-Identifier: Apache-2.0

package sqlstore_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Work-Fort/Factory/internal/domain"
	"github.com/Work-Fort/Factory/internal/infra/dbtest"
	"github.com/Work-Fort/Factory/internal/infra/sqlstore"
)

// The contract that both databases keep.
func contract(t *testing.T, test func(t *testing.T, s *sqlstore.Store)) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, db string) {
		s, err := sqlstore.Open(t.Context(), db)
		must(t, err)
		defer func() { must(t, s.Close()) }()
		test(t, s)
	})
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func want(t *testing.T, err, target error) {
	t.Helper()
	if !errors.Is(err, target) {
		t.Fatalf("got %v, want %v", err, target)
	}
}

func digest(c string) domain.Digest { return domain.Digest("sha256:" + strings.Repeat(c, 64)) }

func repo(t *testing.T, s *sqlstore.Store, slug, name string) domain.ImageRepository {
	t.Helper()
	n, err := s.CreateNamespace(t.Context(), domain.Namespace{Slug: slug}, domain.Idempotency{})
	must(t, err)
	r, err := s.CreateRepository(t.Context(), domain.ImageRepository{NamespaceID: n.ID, Name: name}, domain.Idempotency{})
	must(t, err)
	return r
}

// addBlob pushes a blob.
func addBlob(t *testing.T, s *sqlstore.Store, repo domain.ImageRepoID, b domain.Blob) error {
	t.Helper()
	u, err := s.CreateUpload(t.Context(), domain.Upload{RepoID: repo, Principal: "user:a"})
	must(t, err)
	if err := s.AdvanceUpload(t.Context(), u.ID, 0, b.Size); err != nil {
		must(t, s.DeleteUpload(t.Context(), u.ID))
		return err
	}
	u.Offset = b.Size
	return s.FinishUpload(t.Context(), u, b.Digest)
}

func used(t *testing.T, s *sqlstore.Store, id domain.ImageRepoID) int64 {
	t.Helper()
	r, err := s.Repository(t.Context(), id)
	must(t, err)
	return r.UsedBytes
}

func TestReopenKeepsTheInstance(t *testing.T) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, db string) {
		var ids, keys []string
		for range 2 {
			s, err := sqlstore.Open(t.Context(), db)
			must(t, err)
			must(t, s.Ping(t.Context()))
			key, err := s.SigningKey(t.Context(), func() (string, error) { return time.Now().String(), nil })
			must(t, err)
			ids, keys = append(ids, string(s.FactoryID())), append(keys, key)
			must(t, s.Close())
		}
		if ids[0] != ids[1] || !strings.HasPrefix(ids[0], "fac_") || keys[0] != keys[1] {
			t.Fatalf("the instance changed: %v", ids)
		}
	})
}

func TestNamesAndIdempotency(t *testing.T) {
	contract(t, func(t *testing.T, s *sqlstore.Store) {
		ctx := t.Context()
		idem := domain.Idempotency{Caller: "user:a", Key: "k"}
		first, err := s.CreateNamespace(ctx, domain.Namespace{Slug: "library"}, idem)
		must(t, err)
		again, err := s.CreateNamespace(ctx, domain.Namespace{Slug: "library"}, idem)
		must(t, err)
		if again.ID != first.ID {
			t.Fatal("a repeated create made another namespace")
		}
		_, err = s.CreateNamespace(ctx, domain.Namespace{Slug: "library", ProjectID: "p"}, idem)
		want(t, err, domain.ErrIdempotencyMismatch)
		_, err = s.CreateNamespace(ctx, domain.Namespace{Slug: "library"}, domain.Idempotency{Caller: "user:b", Key: "k"})
		want(t, err, domain.ErrConflict)

		r, err := s.CreateRepository(ctx, domain.ImageRepository{NamespaceID: first.ID, Name: "valkey"}, domain.Idempotency{})
		must(t, err)
		_, err = s.CreateRepository(ctx, domain.ImageRepository{NamespaceID: first.ID, Name: "valkey"}, domain.Idempotency{})
		want(t, err, domain.ErrConflict)
		_, err = s.CreateRepository(ctx, domain.ImageRepository{NamespaceID: "ns_none", Name: "x"}, domain.Idempotency{})
		want(t, err, domain.ErrNotFound)
		want(t, s.DeleteNamespace(ctx, first.ID), domain.ErrInUse)

		name := "valkey-old"
		_, err = s.UpdateRepository(ctx, r.ID, &name, nil)
		must(t, err)
		_, err = s.ResolveRepository(ctx, "library", "valkey")
		want(t, err, domain.ErrNotFound)
		found, err := s.ResolveRepository(ctx, "library", name)
		must(t, err)
		if found.ID != r.ID || found.FullName() != "library/valkey-old" {
			t.Fatalf("resolved %+v", found)
		}

		must(t, s.DeleteRepository(ctx, r.ID))
		want(t, s.DeleteRepository(ctx, r.ID), domain.ErrNotFound)
		left, err := s.Removals(ctx)
		must(t, err)
		if len(left) != 1 || left[0].RepoID != r.ID || left[0].NamespaceID != first.ID {
			t.Fatalf("removals: %+v", left)
		}
		must(t, s.RemovalDone(ctx, r.ID))
		must(t, s.DeleteNamespace(ctx, first.ID))
		// A late retry gets the answer of then, and doesn't bring it back.
		late, err := s.CreateNamespace(ctx, domain.Namespace{Slug: "library"}, idem)
		must(t, err)
		if late != first {
			t.Fatalf("a late retry: %+v", late)
		}
		_, err = s.Namespace(ctx, first.ID)
		want(t, err, domain.ErrNotFound)
	})
}

func TestGrantsAndKeys(t *testing.T) {
	contract(t, func(t *testing.T, s *sqlstore.Store) {
		ctx := t.Context()
		r := repo(t, s, "a", "x")
		alice := domain.Principal{Type: domain.PrincipalUser, Name: "alice"}
		g, err := s.CreateGrant(ctx, domain.Grant{Principal: alice, Capability: domain.CapRead, RepoID: r.ID, CreatedBy: "t"})
		must(t, err)
		if g.NamespaceID != r.NamespaceID {
			t.Fatal("the grant is not in the repository's namespace")
		}
		_, err = s.CreateGrant(ctx, domain.Grant{Principal: alice, Capability: domain.CapRead, RepoID: r.ID})
		want(t, err, domain.ErrConflict)
		if _, err = s.CreateGrant(ctx, domain.Grant{Principal: alice, Capability: domain.CapRead}); err == nil {
			t.Fatal("the database took a grant to read everything")
		}
		k, err := s.CreateKey(ctx, domain.APIKey{Name: "ci", CreatedBy: "t"}, "hash")
		must(t, err)
		_, err = s.CreateGrant(ctx, domain.Grant{Principal: k.Principal, Capability: domain.CapWrite, NamespaceID: r.NamespaceID})
		must(t, err)
		both, err := s.GrantsOf(ctx, []domain.Principal{alice, k.Principal})
		must(t, err)
		if len(both) != 2 {
			t.Fatalf("grants: %+v", both)
		}
		found, err := s.KeyByHash(ctx, "hash")
		must(t, err)
		if found.Principal != k.Principal || !found.ExpiresAt.IsZero() {
			t.Fatalf("key: %+v", found)
		}
		must(t, s.DeleteKey(ctx, k.ID))
		_, err = s.KeyByHash(ctx, "hash")
		want(t, err, domain.ErrNotFound)
		must(t, s.DeleteRepository(ctx, r.ID)) // the grant goes with it
		rest, err := s.Grants(ctx)
		must(t, err)
		if len(rest) != 0 {
			t.Fatalf("left: %+v", rest)
		}
		for i, wantImport := range []bool{true, false} {
			did, err := s.ImportBootstrapAdmins(ctx, []domain.Principal{alice})
			must(t, err)
			if did != wantImport {
				t.Fatalf("import %d: %v", i, did)
			}
		}
	})
}

func TestUploadsAndQuotas(t *testing.T) {
	contract(t, func(t *testing.T, s *sqlstore.Store) {
		ctx := t.Context()
		r := repo(t, s, "a", "x")
		set := domain.DefaultSettings()
		set.RepositoryQuotaBytes = 100
		must(t, s.SaveSettings(ctx, set))
		got, err := s.Settings(ctx)
		must(t, err)
		if got != set {
			t.Fatalf("settings: %+v", got)
		}

		up := func() domain.Upload {
			u, err := s.CreateUpload(ctx, domain.Upload{NamespaceID: r.NamespaceID, RepoID: r.ID, Principal: "user:a"})
			must(t, err)
			return u
		}
		u := up()
		must(t, s.AdvanceUpload(ctx, u.ID, 0, 60))
		want(t, s.AdvanceUpload(ctx, u.ID, 0, 10), domain.ErrOffset)
		want(t, s.AdvanceUpload(ctx, u.ID, 60, 101), domain.ErrQuotaExceeded)
		u, err = s.Upload(ctx, r.ID, u.ID)
		must(t, err)
		must(t, s.FinishUpload(ctx, u, digest("a")))
		want(t, s.FinishUpload(ctx, u, digest("a")), domain.ErrNotFound)

		// The same blob again is not counted twice.
		again := up()
		must(t, s.AdvanceUpload(ctx, again.ID, 0, 40))
		again.Offset = 40
		must(t, s.FinishUpload(ctx, again, digest("a")))
		if n := used(t, s, r.ID); n != 60 {
			t.Fatalf("%d bytes used", n)
		}
		want(t, addBlob(t, s, r.ID, domain.Blob{Digest: digest("b"), Size: 41}), domain.ErrQuotaExceeded)

		// Many at once can't get past the quota together.
		var wg sync.WaitGroup
		for range 10 {
			u := up()
			wg.Go(func() { _ = s.AdvanceUpload(context.WithoutCancel(ctx), u.ID, 0, 9) })
		}
		wg.Wait()
		if n := used(t, s, r.ID); n != 60+4*9 {
			t.Fatalf("%d bytes used after a race for 40", n)
		}
		stale, err := s.StaleUploads(ctx, time.Now().Add(time.Hour))
		must(t, err)
		for _, u := range stale {
			must(t, s.DeleteUpload(ctx, u.ID))
		}
		if n := used(t, s, r.ID); n != 60 || len(stale) != 10 {
			t.Fatalf("%d bytes used after dropping %d uploads", n, len(stale))
		}
	})
}

func TestManifests(t *testing.T) {
	contract(t, func(t *testing.T, s *sqlstore.Store) {
		ctx := t.Context()
		r, other := repo(t, s, "a", "x"), repo(t, s, "b", "x")
		m := &domain.Manifest{Digest: digest("1"), MediaType: domain.MediaOCIManifest, Body: []byte(`{}`),
			Blobs: []domain.Descriptor{{Digest: digest("a"), Size: 5}, {Digest: digest("a"), Size: 5}}, Annotations: map[string]string{"k": "v"}}
		want(t, s.PutManifest(ctx, r.ID, m, "v1"), domain.ErrManifestBlobUnknown)
		must(t, addBlob(t, s, other.ID, domain.Blob{Digest: digest("a"), Size: 5}))
		want(t, s.PutManifest(ctx, r.ID, m, "v1"), domain.ErrManifestBlobUnknown) // another repository's doesn't count
		must(t, addBlob(t, s, r.ID, domain.Blob{Digest: digest("a"), Size: 5}))
		must(t, addBlob(t, s, r.ID, domain.Blob{Digest: digest("b"), Size: 7}))
		for _, tag := range []string{"v1", "B", "a", "v1"} {
			must(t, s.PutManifest(ctx, r.ID, m, tag))
		}
		got, err := s.ManifestByTag(ctx, r.ID, "v1")
		must(t, err)
		if got.Digest != m.Digest || string(got.Body) != "{}" || got.Annotations["k"] != "v" {
			t.Fatalf("manifest: %+v", got)
		}
		_, err = s.Manifest(ctx, other.ID, m.Digest)
		want(t, err, domain.ErrNotFound)
		tags, err := s.Tags(ctx, r.ID, "", 10)
		must(t, err)
		if !slices.Equal(tags, []string{"B", "a", "v1"}) {
			t.Fatalf("tags: %v", tags)
		}
		tags, err = s.Tags(ctx, r.ID, "B", 1)
		must(t, err)
		if !slices.Equal(tags, []string{"a"}) {
			t.Fatalf("second page: %v", tags)
		}

		signature := &domain.Manifest{Digest: digest("2"), MediaType: domain.MediaOCIManifest, Body: []byte(`{ }`), Subject: m.Digest}
		must(t, s.PutManifest(ctx, r.ID, signature, ""))
		refs, err := s.Referrers(ctx, r.ID, m.Digest)
		must(t, err)
		if len(refs) != 1 || refs[0].Digest != signature.Digest {
			t.Fatalf("referrers: %+v", refs)
		}

		want(t, s.DeleteBlob(ctx, r.ID, digest("a")), domain.ErrInUse)
		unused, err := s.UnusedBlobs(ctx, r.ID, time.Now().Add(time.Hour))
		must(t, err)
		if len(unused) != 1 || unused[0].Digest != digest("b") {
			t.Fatalf("unused: %+v", unused)
		}
		must(t, s.DeleteTag(ctx, r.ID, "a"))
		want(t, s.DeleteTag(ctx, r.ID, "a"), domain.ErrNotFound)
		must(t, s.DeleteManifest(ctx, r.ID, m.Digest))
		_, err = s.ManifestByTag(ctx, r.ID, "v1")
		want(t, err, domain.ErrNotFound)
		must(t, s.DeleteBlob(ctx, r.ID, digest("a")))
		if n := used(t, s, r.ID); n != 7+3 {
			t.Fatalf("%d bytes used", n)
		}
	})
}
