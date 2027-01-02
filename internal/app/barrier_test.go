// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Work-Fort/Factory/internal/domain"
	"github.com/Work-Fort/Factory/internal/infra/blobfs"
	"github.com/Work-Fort/Factory/internal/infra/dbtest"
	"github.com/Work-Fort/Factory/internal/infra/sqlstore"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// gates stops a collection before the marking and in the sweep.
type gates struct {
	domain.GarbageStore
	domain.LocalContent
	marking, sweeping chan chan struct{} // nil: don't stop
	broken            atomic.Bool        // can't delete content
}

func stop(at chan chan struct{}) {
	if at != nil {
		goOn := make(chan struct{})
		at <- goOn
		<-goOn
	}
}

func (g *gates) Garbage(ctx context.Context, before time.Time, sweep bool) (domain.Garbage, error) {
	stop(g.marking)
	return g.GarbageStore.Garbage(ctx, before, sweep)
}

func (g *gates) Delete(ctx context.Context, key domain.BlobKey) error {
	stop(g.sweeping)
	if g.broken.Load() {
		return errors.New("the disk is away")
	}
	return g.LocalContent.Delete(ctx, key)
}

func (g *gates) DeleteRepository(ctx context.Context, ns domain.NamespaceID, repo domain.ImageRepoID) error {
	if g.broken.Load() {
		return errors.New("the disk is away")
	}
	return g.LocalContent.DeleteRepository(ctx, ns, repo)
}

type bench struct {
	*testing.T
	db       *sqlstore.Store
	gates    *gates
	registry *Registry
	control  *Control
	repo     domain.ImageRepository
	target   Target
	later    atomic.Int64
	me       domain.Caller
}

func eachBench(t *testing.T, test func(b *bench)) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, dsn string) {
		ctx := t.Context()
		db, err := sqlstore.Open(ctx, dsn)
		must(t, err)
		t.Cleanup(func() { _ = db.Close() })
		disk, err := blobfs.Open(filepath.Join(t.TempDir(), "data"))
		must(t, err)
		t.Cleanup(func() { _ = disk.Close() })
		b := &bench{T: t, db: db, gates: &gates{GarbageStore: db, LocalContent: disk},
			me: domain.Caller{Principal: domain.Principal{Type: domain.PrincipalUser, Name: "me"}}}
		now := func() time.Time { return time.Now().Add(time.Duration(b.later.Load())) }
		auth := NewAuthorizer(db, nil)
		b.registry = NewRegistry(Stores{Repos: db, Settings: db, Uploads: db, Blobs: db, Manifests: db, Removals: db, Trash: b.gates,
			Queue: db, Retention: db, Staging: disk, Local: b.gates, Database: db.Contents()}, auth, nil, now)
		b.control = NewControl(ControlStores{Namespaces: db, Repositories: db, Grants: db, Keys: db, Settings: db, Pins: db, Policies: db, Images: db},
			auth, b.registry, now, nil)
		n, err := db.CreateNamespace(ctx, domain.Namespace{Slug: "a"}, domain.Idempotency{})
		must(t, err)
		b.repo, err = db.CreateRepository(ctx, domain.ImageRepository{NamespaceID: n.ID, Name: "x"}, domain.Idempotency{})
		must(t, err)
		for _, c := range []domain.Capability{domain.CapAdmin, domain.CapGC} {
			_, err = db.CreateGrant(ctx, domain.Grant{Principal: b.me.Principal, Capability: c})
			must(t, err)
		}
		b.target = Target{b.repo, domain.RegistryClaims{Principal: b.me.Principal}}
		test(b)
	})
}

func sum(s string) domain.Digest {
	h := sha256.Sum256([]byte(s))
	return domain.Digest("sha256:" + hex.EncodeToString(h[:]))
}

func (b *bench) blob(content string) error {
	u, err := b.registry.StartUpload(b.Context(), b.target)
	if err != nil {
		return err
	}
	return b.registry.Finish(b.Context(), b.target, u.ID, nil, strings.NewReader(content), sum(content))
}

func manifestOf(layer string) string {
	return fmt.Sprintf(`{"schemaVersion":2,"config":{"mediaType":"application/vnd.oci.empty.v1+json","digest":%q,"size":%d},"layers":[]}`, sum(layer), len(layer))
}

func (b *bench) manifest(ref, layer string) error {
	_, err := b.registry.PutManifest(b.Context(), b.target, ref, domain.MediaOCIManifest, strings.NewReader(manifestOf(layer)))
	return err
}

func (b *bench) image(layer string) domain.Digest {
	b.Helper()
	must(b.T, b.blob(layer))
	d := sum(manifestOf(layer))
	must(b.T, b.manifest(string(d), layer))
	return d
}

func (b *bench) pin(name string, d domain.Digest) (domain.Pin, error) {
	_, p, err := b.control.CreatePin(b.Context(), b.me, domain.Pin{RepoID: b.repo.ID, Name: name, Digest: d, Kind: domain.PinRelease}, nil, rand.Text())
	return p, err
}

func (b *bench) revision(pin string) int64 {
	pins, _ := b.db.Pins(b.Context(), b.repo.ID)
	for _, p := range pins {
		if p.Name == pin {
			return p.Revision
		}
	}
	return 0
}

// whole checks that a manifest can be pulled with its layer.
func (b *bench) whole(d domain.Digest, layer string) error {
	ctx := context.WithoutCancel(b.Context())
	if _, err := b.db.Manifest(ctx, b.repo.ID, d); err != nil {
		return err
	}
	got, err := b.registry.Download(ctx, b.target, sum(layer))
	if err != nil {
		return err
	}
	return got.Content.Close()
}

// TestChangesDuringCollection has the changes of the contract arrive while a
// collection marks or sweeps. Each is refused at once, or waits and is then
// checked against what is left.
func TestChangesDuringCollection(t *testing.T) {
	type outcome struct {
		name  string
		run   func(b *bench) error
		after error // of having waited
	}
	appLayer, oldLayer := "layer-app", "layer-old"
	old, app := sum(manifestOf(oldLayer)), sum(manifestOf(appLayer))
	changes := []outcome{
		{"pin a swept image", func(b *bench) error { _, err := b.pin("p", old); return err }, domain.ErrManifestNotFound},
		{"pin a kept image", func(b *bench) error { _, err := b.pin("p", app); return err }, nil},
		{"move a pin to a swept image", func(b *bench) error {
			_, _, err := b.control.UpdatePin(b.Context(), b.me, domain.Pin{RepoID: b.repo.ID, Name: "keep", Digest: old, Kind: domain.PinRelease}, nil, b.revision("keep"))
			return err
		}, domain.ErrManifestNotFound},
		{"delete a pin", func(b *bench) error {
			_, err := b.control.DeletePin(b.Context(), b.me, b.repo.ID, "keep", b.revision("keep"))
			return err
		}, nil},
		{"set the tag policy", func(b *bench) error {
			p, err := b.db.TagPolicy(b.Context(), b.repo.ID)
			must(b.T, err)
			_, _, err = b.control.SetTagPolicy(b.Context(), b.me, b.repo.ID, []string{"v*"}, p.Revision)
			return err
		}, nil},
		{"publish on a swept layer", func(b *bench) error { return b.manifest("v1", oldLayer) }, domain.ErrManifestBlobUnknown},
		{"publish on a kept layer", func(b *bench) error { return b.manifest("v1", appLayer) }, nil},
		{"finish an upload of a swept layer", func(b *bench) error { return b.blob(oldLayer) }, nil},
		{"delete a swept manifest", func(b *bench) error { return b.registry.DeleteManifest(b.Context(), b.target, string(old)) }, domain.ErrNotFound},
		{"delete a swept blob", func(b *bench) error { return b.registry.DeleteBlob(b.Context(), b.target, sum(oldLayer)) }, domain.ErrNotFound},
		{"collect one repository", func(b *bench) error { _, err := b.registry.collect(b.Context(), b.repo); return err }, nil},
	}
	eachBench(t, func(b *bench) {
		for _, phase := range []string{"marking", "sweeping"} {
			for _, c := range changes {
				for _, waits := range []bool{false, true} {
					name := fmt.Sprintf("%s while %s, waiting: %v", c.name, phase, waits)
					b.later.Store(0)
					b.gates.marking, b.gates.sweeping = nil, nil
					if pins, _ := b.db.Pins(b.Context(), b.repo.ID); len(pins) > 0 {
						for _, p := range pins {
							must(b.T, b.db.DeletePin(b.Context(), b.repo.ID, p.Name, p.Revision, domain.PinAuthority{Admin: true}))
						}
					}
					if p, _ := b.db.TagPolicy(b.Context(), b.repo.ID); len(p.Patterns) > 0 {
						_, err := b.db.SetTagPolicy(b.Context(), b.repo.ID, nil, p.Revision)
						must(b.T, err)
					}
					_ = b.db.DeleteTag(b.Context(), b.repo.ID, "v1")
					b.image(appLayer)
					b.image(oldLayer)
					_, err := b.db.CreatePin(b.Context(), domain.Pin{RepoID: b.repo.ID, Name: "keep", Digest: app, Kind: domain.PinDeployed}, domain.Idempotency{}, domain.PinAuthority{Admin: true})
					must(b.T, err)
					b.later.Store(int64(48 * time.Hour))
					gate := make(chan chan struct{})
					if phase == "marking" {
						b.gates.marking = gate
					} else {
						b.gates.sweeping = gate
					}
					ended := make(chan error, 1)
					go func() {
						_, err := b.control.CollectAll(b.Context(), b.me, GCSweep)
						ended <- err
					}()
					goOn := <-gate // the barrier is closed now
					if !waits {
						b.registry.barrier.patience = 0
						if err := c.run(b); !errors.Is(err, domain.ErrCollecting) {
							b.Errorf("%s: got %v, want %v", name, err, domain.ErrCollecting)
						}
						if _, err := b.control.CollectAll(b.Context(), b.me, GCDryRun); !errors.Is(err, domain.ErrCollecting) {
							b.Errorf("a second collection: %v", err)
						}
						close(goOn)
					} else {
						b.registry.barrier.patience = time.Minute
						changed := make(chan error, 1)
						go func() { changed <- c.run(b) }()
						select {
						case err := <-changed:
							b.Errorf("%s: it didn't wait: %v", name, err)
							changed <- err
						case <-time.After(5 * time.Millisecond):
						}
						close(goOn)
						if err := <-changed; !errors.Is(err, c.after) || c.after == nil && err != nil {
							b.Errorf("%s: got %v, want %v", name, err, c.after)
						}
					}
					must(b.T, <-ended)
					if c.name != "delete a pin" || !waits {
						if err := b.whole(app, appLayer); err != nil {
							b.Errorf("%s: the pinned image is broken: %v", name, err)
						}
					}
				}
			}
		}
	})
}

// TestCollectionWaitsForChanges: one that has begun is finished first, and
// counts for the marking.
func TestCollectionWaitsForChanges(t *testing.T) {
	eachBench(t, func(b *bench) {
		d := b.image("old")
		b.later.Store(int64(48 * time.Hour))
		leave, err := b.registry.barrier.enter(b.Context())
		must(b.T, err)
		ended := make(chan error, 1)
		go func() {
			_, err := b.control.CollectAll(b.Context(), b.me, GCSweep)
			ended <- err
		}()
		for { // until the collection waits
			b.registry.barrier.mu.Lock()
			closed := b.registry.barrier.open != nil
			b.registry.barrier.mu.Unlock()
			if closed {
				break
			}
			time.Sleep(time.Millisecond)
		}
		_, err = b.db.CreatePin(b.Context(), domain.Pin{RepoID: b.repo.ID, Name: "p", Digest: d, Kind: domain.PinDeployed}, domain.Idempotency{}, domain.PinAuthority{Admin: true})
		must(b.T, err)
		leave()
		must(b.T, <-ended)
		must(b.T, b.whole(d, "old"))

		// One whose caller gives up while it waits holds nobody back.
		leave, err = b.registry.barrier.enter(b.Context())
		must(b.T, err)
		ctx, cancel := context.WithTimeout(b.Context(), 10*time.Millisecond)
		defer cancel()
		if _, err := b.control.CollectAll(ctx, b.me, GCSweep); err == nil {
			b.Error("it didn't wait")
		}
		leave()
		must(b.T, b.manifest("v1", "old"))
	})
}

// TestPushesRaceCollections: whatever was answered with success is whole.
func TestPushesRaceCollections(t *testing.T) {
	eachBench(t, func(b *bench) {
		b.later.Store(int64(48 * time.Hour)) // no grace helps
		var wg, collector sync.WaitGroup
		done := make(chan struct{})
		var runs atomic.Int64
		collector.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				if _, err := b.control.CollectAll(b.Context(), b.me, GCSweep); err != nil {
					b.Errorf("collect: %v", err)
					return
				}
				runs.Add(1)
			}
		})
		var kept atomic.Int64
		for w := range 4 {
			wg.Go(func() {
				for i := range 12 {
					layer := fmt.Sprintf("layer %d", (w+i)%5) // shared by the workers
					d := sum(manifestOf(layer))
					tag := fmt.Sprintf("t%d-%d", w, i)
					if err := b.blob(layer); err != nil {
						b.Errorf("upload: %v", err)
					}
					err := b.manifest(tag, layer)
					if errors.Is(err, domain.ErrManifestBlobUnknown) {
						continue // swept in between, and said so
					}
					if err == nil {
						err = b.whole(d, layer)
					}
					if err != nil {
						b.Errorf("a tagged image: %v", err)
						continue
					}
					kept.Add(1)
					if _, err := b.pin(tag, d); err != nil {
						b.Errorf("pin: %v", err)
					}
					if err := b.registry.DeleteManifest(b.Context(), b.target, tag); err != nil {
						b.Errorf("untag: %v", err)
					}
					if err := b.whole(d, layer); err != nil {
						b.Errorf("a pinned image: %v", err)
					}
					if _, err := b.control.DeletePin(b.Context(), b.me, b.repo.ID, tag, b.revision(tag)); err != nil {
						b.Errorf("unpin: %v", err)
					}
				}
			})
		}
		wg.Wait()
		close(done)
		collector.Wait()
		if kept.Load() == 0 || runs.Load() < 2 {
			b.Errorf("%d images outlived %d collections: nothing was raced", kept.Load(), runs.Load())
		}
	})
}

// TestContentThatCouldNotBeDeleted goes later, unless it was pushed again.
func TestContentThatCouldNotBeDeleted(t *testing.T) {
	eachBench(t, func(b *bench) {
		ctx := b.Context()
		b.image("one")
		b.image("two")
		b.later.Store(int64(48 * time.Hour))
		b.gates.broken.Store(true)
		out, err := b.control.CollectAll(ctx, b.me, GCSweep)
		must(b.T, err)
		if out.Found.Blobs != 2 || out.Deleted.Blobs != 0 || out.Deleted.BlobBytes != 0 || out.Deleted.Manifests != 2 {
			b.Errorf("collected %+v", out)
		}
		b.gates.broken.Store(false)
		b.later.Store(0)
		again := b.image("one")
		must(b.T, b.registry.Tidy(ctx))
		must(b.T, b.whole(again, "one"))
		left, err := b.db.BlobRemovals(ctx)
		must(b.T, err)
		key := b.target.key(sum("two"))
		if _, err := b.registry.Local.Open(ctx, key); err == nil || len(left) != 0 {
			b.Errorf("the bytes are still there: %v", left)
		}
	})
}
