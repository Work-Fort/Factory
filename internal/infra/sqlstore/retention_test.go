// SPDX-License-Identifier: Apache-2.0

package sqlstore_test

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Work-Fort/Factory/internal/domain"
	"github.com/Work-Fort/Factory/internal/infra/dbtest"
	"github.com/Work-Fort/Factory/internal/infra/sqlstore"
)

var asAdmin = domain.PinAuthority{Admin: true}

func stale(t *testing.T, err error, current int64) {
	t.Helper()
	var s *domain.StaleRevisionError
	if !errors.As(err, &s) || s.Current != current {
		t.Fatalf("got %v, want a stale revision and %d", err, current)
	}
}

// put stores an image with one blob of its own, or an index of children.
func put(t *testing.T, s *sqlstore.Store, repo domain.ImageRepoID, id, tag string, subject domain.Digest, children ...domain.Digest) domain.Digest {
	t.Helper()
	m := &domain.Manifest{Digest: digest(id), MediaType: domain.MediaOCIManifest, Subject: subject, Body: []byte(`{"schemaVersion":2}`), PushedBy: "user:a"}
	doc := map[string]any{"schemaVersion": 2}
	if len(children) > 0 {
		m.MediaType = domain.MediaOCIIndex
		for _, d := range children {
			m.Manifests = append(m.Manifests, domain.Descriptor{Digest: d})
		}
		doc["manifests"] = m.Manifests
	} else {
		b := domain.Blob{Digest: digest(id), Size: 10}
		must(t, addBlob(t, s, repo, b))
		m.Blobs = []domain.Descriptor{{Digest: b.Digest, Size: b.Size}}
		doc["config"] = m.Blobs[0]
	}
	var err error
	m.Body, err = json.Marshal(doc)
	must(t, err)
	must(t, s.PutManifest(t.Context(), repo, m, tag))
	return m.Digest
}

func TestPinRevisions(t *testing.T) {
	contract(t, func(t *testing.T, s *sqlstore.Store) {
		ctx := t.Context()
		r := repo(t, s, "a", "x")
		d, e := put(t, s, r.ID, "1", "", ""), put(t, s, r.ID, "2", "", "")
		pin := domain.Pin{RepoID: r.ID, Name: "p", Digest: d, Kind: domain.PinDeployed, UpdatedBy: "user:a"}
		idem := domain.Idempotency{Caller: "user:a", Route: "pins", Key: "k"}
		first, err := s.CreatePin(ctx, pin, idem, asAdmin)
		must(t, err)
		_, err = s.CreatePin(ctx, pin, domain.Idempotency{}, asAdmin)
		want(t, err, domain.ErrConflict)
		moved := pin
		moved.Digest, moved.Kind, moved.Note = e, domain.PinRollback, "n"
		_, err = s.UpdatePin(ctx, moved, nil, 2, asAdmin)
		stale(t, err, 1)
		got, err := s.UpdatePin(ctx, moved, nil, 1, asAdmin)
		must(t, err)
		if got.Revision != 2 || got.Digest != e || got.Note != "n" || !got.CreatedAt.Equal(first.CreatedAt) {
			t.Fatalf("moved: %+v", got)
		}
		stale(t, s.DeletePin(ctx, r.ID, "p", 1, asAdmin), 2)
		want(t, s.DeleteManifest(ctx, r.ID, e), domain.ErrProtected)
		must(t, s.DeletePin(ctx, r.ID, "p", 2, asAdmin))
		want(t, s.DeletePin(ctx, r.ID, "p", 2, asAdmin), domain.ErrPinNotFound)
		_, err = s.UpdatePin(ctx, moved, nil, 2, asAdmin)
		want(t, err, domain.ErrPinNotFound)

		// The first create again: its answer of then, and no pin.
		again, err := s.CreatePin(ctx, pin, idem, asAdmin)
		must(t, err)
		if again != first {
			t.Fatalf("a repeated create: %+v, not %+v", again, first)
		}
		_, err = s.CreatePin(ctx, moved, idem, asAdmin)
		want(t, err, domain.ErrIdempotencyMismatch)
		if pins, err := s.Pins(ctx, r.ID); err != nil || len(pins) != 0 {
			t.Fatalf("pins: %v %v", pins, err)
		}
		if got, err = s.CreatePin(ctx, pin, domain.Idempotency{}, asAdmin); err != nil || got.Revision != 3 {
			t.Fatalf("a new pin with an old name: %+v %v", got, err)
		}

		// Of many changes based on one revision, one works.
		var wg sync.WaitGroup
		var worked atomic.Int64
		for range 8 {
			wg.Go(func() {
				if _, err := s.UpdatePin(ctx, pin, nil, 3, asAdmin); err == nil {
					worked.Add(1)
				}
			})
		}
		wg.Wait()
		if worked.Load() != 1 {
			t.Fatalf("%d changes were based on revision 3", worked.Load())
		}
		pin.Digest = digest("9")
		_, err = s.UpdatePin(ctx, pin, nil, 4, asAdmin)
		want(t, err, domain.ErrManifestNotFound)
	})
}

func TestTagPolicy(t *testing.T) {
	contract(t, func(t *testing.T, s *sqlstore.Store) {
		ctx := t.Context()
		r, other := repo(t, s, "a", "x"), repo(t, s, "b", "x")
		p, err := s.TagPolicy(ctx, r.ID)
		must(t, err)
		if p.Revision != 1 || len(p.Patterns) != 0 || !p.UpdatedAt.IsZero() {
			t.Fatalf("never set: %+v", p)
		}
		put(t, s, r.ID, "1", "v1", "")
		p, err = s.SetTagPolicy(ctx, r.ID, []string{"v*"}, 1)
		must(t, err)
		_, err = s.SetTagPolicy(ctx, r.ID, nil, 1)
		stale(t, err, 2)
		want(t, s.DeleteTag(ctx, r.ID, "v1"), domain.ErrProtected)
		want(t, s.DeleteTag(ctx, r.ID, "v2"), domain.ErrNotFound)
		want(t, s.DeleteRepository(ctx, r.ID), domain.ErrInUse)
		put(t, s, other.ID, "1", "v1", "")
		must(t, s.DeleteTag(ctx, other.ID, "v1")) // another repository's policy
		if p, err = s.SetTagPolicy(ctx, r.ID, nil, 2); err != nil || p.Revision != 3 || p.UpdatedAt.IsZero() {
			t.Fatalf("cleared: %+v %v", p, err)
		}
		must(t, s.DeleteTag(ctx, r.ID, "v1"))
		must(t, s.DeleteRepository(ctx, r.ID))
	})
}

func TestGarbage(t *testing.T) {
	contract(t, func(t *testing.T, s *sqlstore.Store) {
		ctx := t.Context()
		r, other := repo(t, s, "a", "x"), repo(t, s, "b", "x")
		future := time.Now().Add(time.Hour)
		child := put(t, s, r.ID, "1", "", "")
		index := put(t, s, r.ID, "2", "", "", child)
		signature := put(t, s, r.ID, "3", "", index) // refers to a pinned image
		put(t, s, r.ID, "4", "", child)              // so does this, to a child
		put(t, s, r.ID, "5", "", digest("e"))        // to nothing that is there
		put(t, s, r.ID, "6", "", "")
		put(t, s, other.ID, "6", "latest", "") // the same image, kept elsewhere
		must(t, addBlob(t, s, r.ID, domain.Blob{Digest: digest("a"), Size: 100}))
		_, err := s.CreatePin(ctx, domain.Pin{RepoID: r.ID, Name: "p", Digest: index, Kind: domain.PinDeployed}, domain.Idempotency{}, asAdmin)
		must(t, err)

		// While an upload is under way, blobs may be waiting for their manifest.
		u, err := s.CreateUpload(ctx, domain.Upload{NamespaceID: r.NamespaceID, RepoID: r.ID, Principal: "user:a"})
		must(t, err)
		find := func(before time.Time, sweep bool, manifests, blobs, bytes int64) {
			t.Helper()
			g, err := s.Garbage(ctx, before, sweep)
			must(t, err)
			if g.Manifests != manifests || g.Blobs != blobs || g.BlobBytes != bytes || g.PinnedDigests != 1 {
				t.Fatalf("found %+v", g)
			}
		}
		find(time.Now().Add(-time.Hour), true, 0, 0, 0) // all was pushed lately
		find(future, false, 2, 1, 10)                   // 5 with its blob, and 6 whose blob stays for the other
		must(t, s.DeleteUpload(ctx, u.ID))
		find(future, false, 2, 2, 110)
		before := used(t, s, r.ID)
		five, err := s.Manifest(ctx, r.ID, digest("5"))
		must(t, err)
		six, err := s.Manifest(ctx, r.ID, digest("6"))
		must(t, err)
		find(future, true, 2, 2, 110)
		if n := before - used(t, s, r.ID); n != int64(110+len(five.Body)+len(six.Body)) {
			t.Fatalf("%d bytes were given back", n)
		}
		find(future, true, 0, 0, 0)
		for _, d := range []domain.Digest{child, index, signature, digest("4")} {
			_, err := s.Manifest(ctx, r.ID, d)
			must(t, err)
		}
		left, err := s.BlobRemovals(ctx)
		must(t, err)
		if len(left) != 2 || left[0].NamespaceID != r.NamespaceID || left[1].Digest != digest("a") || left[1].Size != 100 {
			t.Fatalf("removals: %+v", left)
		}
		must(t, addBlob(t, s, r.ID, domain.Blob{Digest: digest("a"), Size: 100})) // pushed again
		pending, err := s.BlobRemovalPending(ctx, left[1].BlobKey)
		must(t, err)
		if pending {
			t.Fatal("a blob that is there again would be removed")
		}
		must(t, s.BlobRemovalDone(ctx, left[0].BlobKey))
		if left, err = s.BlobRemovals(ctx); err != nil || len(left) != 0 {
			t.Fatalf("removals: %+v %v", left, err)
		}
	})
}

// TestUpgrade fills a database of the first version, whose indexes and grants
// must work after the migration.
func TestUpgrade(t *testing.T) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, dsn string) {
		ctx := t.Context()
		driver, dir := "sqlite", "sqlite"
		if sqlstore.IsPostgres(dsn) {
			driver, dir = "pgx", "postgres"
		}
		db, err := sql.Open(driver, dsn)
		must(t, err)
		db.SetMaxOpenConns(1)
		first, err := os.ReadFile("migrations/" + dir + "/001_init.sql")
		must(t, err)
		up, _, _ := strings.Cut(string(first), "-- +goose Down")
		child, index := digest("1"), digest("2")
		for _, q := range []string{up,
			`CREATE TABLE goose_db_version (id INTEGER PRIMARY KEY` + map[string]string{"sqlite": " AUTOINCREMENT", "pgx": " GENERATED BY DEFAULT AS IDENTITY"}[driver] +
				`, version_id BIGINT NOT NULL, is_applied ` + map[string]string{"sqlite": "INTEGER", "pgx": "BOOLEAN"}[driver] + ` NOT NULL, tstamp TIMESTAMP DEFAULT CURRENT_TIMESTAMP)`,
			`INSERT INTO goose_db_version (version_id, is_applied) VALUES (0, true), (1, true)`,
			`INSERT INTO namespaces (id, slug, created_at) VALUES ('ns_1', 'a', 1)`,
			`INSERT INTO repositories (id, namespace_id, name, created_at) VALUES ('img_1', 'ns_1', 'x', 1)`,
			`INSERT INTO grants VALUES ('grt_1', 'user:a', 'registry:read', 'ns_1', 'img_1', 't', 1), ('grt_2', 'user:b', 'registry:admin', NULL, NULL, 't', 1)`,
			`INSERT INTO blobs VALUES ('img_1', '` + string(child) + `', 5, 1)`,
			fmt.Sprintf(`INSERT INTO manifests (repo_id, digest, media_type, annotations, body, created_at) VALUES
				('img_1', '%s', '%s', 'null', '{"schemaVersion":2,"config":{"digest":"%s","size":5}}', 1),
				('img_1', '%s', '%s', 'null', '{"schemaVersion":2,"manifests":[{"digest":"%s","size":1}]}', 1)`,
				child, domain.MediaOCIManifest, child, index, domain.MediaOCIIndex, child),
			`INSERT INTO manifest_blobs VALUES ('img_1', '` + string(child) + `', '` + string(child) + `')`,
			`INSERT INTO tags VALUES ('img_1', 'latest', '` + string(index) + `')`,
		} {
			if _, err := db.ExecContext(ctx, q); err != nil {
				t.Fatalf("%v in %s", err, q)
			}
		}
		must(t, db.Close())

		s, err := sqlstore.Open(ctx, dsn)
		must(t, err)
		defer func() { must(t, s.Close()) }()
		if set, err := s.Settings(ctx); err != nil || set.StorageMode != "" {
			t.Fatalf("a mode was chosen: %+v, %v", set, err)
		}
		if b, err := s.Blob(ctx, "img_1", child); err != nil || b.RemoteSynced() || b.Generation != 0 {
			t.Fatalf("blob: %+v, %v", b, err)
		}
		grants, err := s.Grants(ctx)
		must(t, err)
		if len(grants) != 2 || grants[0].RepoID != "img_1" || !grants[1].Service() {
			t.Fatalf("grants: %+v", grants)
		}
		g, err := s.Garbage(ctx, time.Now(), true)
		must(t, err)
		if g.Manifests != 0 || g.Blobs != 0 {
			t.Fatalf("a tagged index lost %+v", g)
		}
		_, err = s.SetTagPolicy(ctx, "img_1", []string{"*"}, 1)
		must(t, err)
		want(t, s.DeleteManifest(ctx, "img_1", child), domain.ErrProtected)
		i, err := s.Image(ctx, "img_1", index)
		must(t, err)
		if len(i.Platforms) != 1 || i.Platforms[0].Size == 0 || len(i.Tags) != 1 || !i.Tags[0].UpdatedAt.IsZero() {
			t.Fatalf("image: %+v", i)
		}
	})
}
