// SPDX-License-Identifier: Apache-2.0

package app

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Factory/internal/domain"
)

// eachDatabase has a registry that keeps blobs in its database, and has no disk.
func eachDatabase(t *testing.T, test func(b *bench)) {
	eachBench(t, func(b *bench) {
		b.registry.Local, b.registry.Staging = nil, nil
		must(b.T, b.registry.Start(b.Context(), domain.StorageDB))
		test(b)
	})
}

func (b *bench) inDatabase(content string) bool {
	_, err := b.registry.Database.Read(b.Context(), b.target.key(sum(content)), 1<<20)
	return err == nil
}

func TestDatabaseModeIsChosenOnce(t *testing.T) {
	eachBench(t, func(b *bench) {
		ctx := b.Context()
		mode := func(want domain.StorageMode) {
			b.Helper()
			s, err := b.db.Settings(ctx)
			must(b.T, err)
			if s.StorageMode != want {
				b.Errorf("the mode is %q, not %q", s.StorageMode, want)
			}
		}
		// Blobs from before there were modes stay where they are.
		must(b.T, b.blob("old"))
		must(b.T, b.registry.Start(ctx, domain.StorageDB))
		mode(domain.StorageLocal)
		must(b.T, b.read("old"))
		if err := b.setMode(domain.StorageDB); !errors.Is(err, domain.ErrInUse) {
			b.Errorf("left the blobs on the disk behind: %v", err)
		}
		must(b.T, b.registry.DeleteBlob(ctx, b.target, sum("old")))
		must(b.T, b.setMode(domain.StorageDB))

		// The disk isn't used, nor needed.
		b.registry.Local, b.registry.Staging = nil, nil
		must(b.T, b.registry.Start(ctx, domain.StorageLocal))
		mode(domain.StorageDB)
		must(b.T, b.blob("new"))
		must(b.T, b.read("new"))
		for _, m := range []domain.StorageMode{domain.StorageLocal, domain.StorageDual, domain.StorageS3} {
			if err := b.setMode(m); !errors.Is(err, domain.ErrInvalid) {
				b.Errorf("mode %q without its storage: %v", m, err)
			}
		}
		b.registry.Local = b.gates
		b.registry.Remote = &fakeRemote{objects: map[domain.RemoteKey][]byte{}}
		for _, m := range []domain.StorageMode{domain.StorageLocal, domain.StorageDual, domain.StorageS3} {
			if err := b.setMode(m); !errors.Is(err, domain.ErrInUse) {
				b.Errorf("mode %q left the blobs in the database behind: %v", m, err)
			}
		}
		if _, err := b.registry.Restore(ctx); !errors.Is(err, domain.ErrInUse) {
			b.Errorf("fetched blobs to a disk that isn't used: %v", err)
		}
		must(b.T, b.read("new"))
	})
}

// TestUploadsDoNotCrossTheDatabase but begin again when the mode has changed.
func TestUploadsDoNotCrossTheDatabase(t *testing.T) {
	eachBench(t, func(b *bench) {
		ctx := b.Context()
		must(b.T, b.registry.Start(ctx, ""))
		for _, to := range []domain.StorageMode{domain.StorageDB, domain.StorageLocal} {
			u, err := b.registry.StartUpload(ctx, b.target)
			must(b.T, err)
			_, err = b.registry.Append(ctx, b.target, u.ID, nil, strings.NewReader("half"))
			must(b.T, err)
			must(b.T, b.setMode(to))
			if err := b.registry.Finish(ctx, b.target, u.ID, nil, strings.NewReader(""), sum("half")); !errors.Is(err, domain.ErrNotFound) {
				b.Errorf("to %q: %v", to, err)
			}
		}
		if b.used() != 8 {
			b.Errorf("%d bytes used", b.used())
		}
		b.later.Store(int64(25 * time.Hour))
		must(b.T, b.registry.Tidy(ctx))
		b.noFiles()
		if b.used() != 0 {
			b.Errorf("%d bytes are still used", b.used())
		}
	})
}

// TestDatabaseCrashes ends the process between the bytes and their record.
func TestDatabaseCrashes(t *testing.T) {
	eachDatabase(t, func(b *bench) {
		ctx := b.Context()
		crash := &crashes{UploadStore: b.db}
		b.registry.Uploads = crash
		begin := func(content string) domain.Upload {
			b.Helper()
			u, err := b.registry.StartUpload(ctx, b.target)
			must(b.T, err)
			crash.broken.Store(true)
			if b.registry.Finish(ctx, b.target, u.ID, nil, strings.NewReader(content), sum(content)) == nil {
				b.Fatal("the process didn't end")
			}
			crash.broken.Store(false)
			must(b.T, b.registry.Reconcile(ctx)) // as at every start
			if !b.inDatabase(content) {
				b.Fatal("the bytes are not at their place")
			}
			return u
		}
		u := begin("first")
		if err := b.registry.Finish(ctx, b.target, u.ID, nil, strings.NewReader("more"), sum("firstmore")); err == nil {
			b.Error("changed the bytes of a blob")
		}
		must(b.T, b.registry.Finish(ctx, b.target, u.ID, nil, strings.NewReader(""), sum("first")))
		must(b.T, b.read("first"))
		begin("second")
		must(b.T, b.blob("second"))
		begin("third")
		b.later.Store(int64(25 * time.Hour))
		must(b.T, b.registry.Tidy(ctx))
		must(b.T, b.registry.Reconcile(ctx))
		if b.used() != 5+6 || b.inDatabase("third") {
			b.Errorf("%d bytes used, and what nobody recorded is there: %v", b.used(), b.inDatabase("third"))
		}
		must(b.T, b.read("first"))
		must(b.T, b.read("second"))
	})
}

// TestDatabaseLoss says so when the bytes of a blob are gone.
func TestDatabaseLoss(t *testing.T) {
	eachDatabase(t, func(b *bench) {
		must(b.T, b.blob("lost"))
		must(b.T, b.registry.Database.Delete(b.Context(), b.target.key(sum("lost"))))
		if _, err := b.registry.Download(b.Context(), b.target, sum("lost")); !errors.Is(err, errLost) {
			b.Errorf("download: %v", err)
		}
		if n := b.status().Incidents; n != 1 {
			b.Errorf("%d incidents", n)
		}
		must(b.T, b.blob("lost")) // pushing it again repairs it
		must(b.T, b.read("lost"))
	})
}
