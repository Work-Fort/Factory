// SPDX-License-Identifier: Apache-2.0

package app_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Factory/internal/app"
	"github.com/Work-Fort/Factory/internal/domain"
	"github.com/Work-Fort/Factory/internal/infra/blobfs"
	"github.com/Work-Fort/Factory/internal/infra/registryjwt"
	"github.com/Work-Fort/Factory/internal/infra/sqlstore"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// brokenContent can't delete repositories while broken.
type brokenContent struct {
	*blobfs.Store
	broken bool
}

func (b *brokenContent) DeleteRepository(ctx context.Context, ns domain.NamespaceID, repo domain.ImageRepoID) error {
	if b.broken {
		return errors.New("the disk is away")
	}
	return b.Store.DeleteRepository(ctx, ns, repo)
}

func TestCollectAndTidy(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	db, err := sqlstore.Open(ctx, filepath.Join(dir, "db"))
	must(t, err)
	defer db.Close() //nolint:errcheck // test cleanup
	disk, err := blobfs.Open(filepath.Join(dir, "data"))
	must(t, err)
	defer disk.Close() //nolint:errcheck // test cleanup
	content := &brokenContent{Store: disk}
	key, err := registryjwt.NewKey()
	must(t, err)
	var later time.Duration
	now := func() time.Time { return time.Now().Add(later) }
	tokens, err := registryjwt.New(db.FactoryID(), key, time.Now)
	must(t, err)
	auth := app.NewAuthorizer(db, nil)
	registry := app.NewRegistry(app.Stores{Repos: db, Settings: db, Uploads: db, Blobs: db, Manifests: db, Removals: db,
		Staging: disk, Content: content, Opener: disk}, auth, tokens, now)
	control := app.NewControl(app.ControlStores{Namespaces: db, Repositories: db, Grants: db, Keys: db, Settings: db}, auth, registry, now)

	n, err := db.CreateNamespace(ctx, domain.Namespace{Slug: "a"}, domain.Idempotency{})
	must(t, err)
	r, err := db.CreateRepository(ctx, domain.ImageRepository{NamespaceID: n.ID, Name: "x"}, domain.Idempotency{})
	must(t, err)
	me := domain.Caller{Principal: domain.Principal{Type: domain.PrincipalUser, Name: "me"}}
	for _, c := range []domain.Capability{domain.CapRead, domain.CapWrite, domain.CapAdmin, domain.CapGC} {
		_, err := db.CreateGrant(ctx, domain.Grant{Principal: me.Principal, Capability: c, NamespaceID: n.ID})
		must(t, err)
	}
	token, _, err := app.NewExchange(auth, db, db, tokens, time.Now).Token(ctx, me.Principal,
		[]app.Scope{{Name: "a/x", Actions: []domain.Action{domain.ActionPush}}})
	must(t, err)
	target, err := registry.Authorize(ctx, token, "a/x", domain.ActionPush)
	must(t, err)

	const helloDigest = domain.Digest("sha256:2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824")
	const emptyDigest = domain.Digest("sha256:44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a")
	for d, data := range map[domain.Digest]string{helloDigest: "hello", emptyDigest: "{}"} {
		u, err := registry.StartUpload(ctx, target)
		must(t, err)
		must(t, registry.Finish(ctx, target, u.ID, nil, strings.NewReader(data), d))
	}
	manifest := `{"schemaVersion":2,"config":{"mediaType":"application/vnd.oci.empty.v1+json","digest":"` + string(emptyDigest) + `","size":2},"layers":[]}`
	_, err = registry.PutManifest(ctx, target, "v1", domain.MediaOCIManifest, strings.NewReader(manifest))
	must(t, err)
	abandoned, err := registry.StartUpload(ctx, target)
	must(t, err)
	_, err = registry.Append(ctx, target, abandoned.ID, nil, strings.NewReader("half"))
	must(t, err)

	files := func() (names []string) {
		must(t, filepath.WalkDir(filepath.Join(dir, "data"), func(name string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				names = append(names, filepath.Base(name))
			}
			return err
		}))
		return names
	}
	collect := func(blobs int, bytes int64) {
		t.Helper()
		got, err := control.Collect(ctx, me, r.ID)
		must(t, err)
		if got.Blobs != blobs || got.Bytes != bytes {
			t.Fatalf("collected %+v", got)
		}
	}
	collect(0, 0)
	must(t, registry.Tidy(ctx))
	if got := files(); len(got) != 3 {
		t.Fatalf("too early: %v are left", got)
	}

	later = 25 * time.Hour
	collect(1, 5) // hello; the other blob has a manifest
	must(t, registry.Tidy(ctx))
	if got := files(); len(got) != 1 || got[0] != emptyDigest.Hex() {
		t.Fatalf("left: %v", got)
	}
	r, err = db.Repository(ctx, r.ID)
	must(t, err)
	if want := int64(2 + len(manifest)); r.UsedBytes != want {
		t.Errorf("%d bytes used, not %d", r.UsedBytes, want)
	}

	// Content that could not be deleted with its repository goes later.
	content.broken = true
	must(t, control.DeleteRepository(ctx, me, r.ID))
	if len(files()) != 1 {
		t.Fatal("the disk was not away")
	}
	content.broken = false
	must(t, registry.Tidy(ctx))
	if got := files(); len(got) != 0 {
		t.Errorf("left after the repository: %v", got)
	}
}
