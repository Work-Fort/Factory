// SPDX-License-Identifier: Apache-2.0

package sqlstore_test

import (
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Factory/internal/domain"
	"github.com/Work-Fort/Factory/internal/infra/sqlstore"
)

func TestReplicationQueue(t *testing.T) {
	contract(t, func(t *testing.T, s *sqlstore.Store) {
		ctx := t.Context()
		plain := domain.RemoteCopy{Format: domain.RemotePlain}
		r := repo(t, s, "a", "x")
		key := func(c string) domain.BlobKey {
			return domain.BlobKey{NamespaceID: r.NamespaceID, RepoID: r.ID, Digest: digest(c)}
		}
		push := func(c string, size int64) domain.Blob {
			t.Helper()
			must(t, addBlob(t, s, r.ID, domain.Blob{Digest: digest(c), Size: size}))
			b, err := s.Blob(ctx, r.ID, digest(c))
			must(t, err)
			return b
		}
		due := func(at time.Time, n int) []domain.Replication {
			t.Helper()
			got, err := s.Replications(ctx, at, 10)
			must(t, err)
			if len(got) != n {
				t.Fatalf("%d are due, not %d: %+v", len(got), n, got)
			}
			return got
		}
		mode, err := s.StartStorage(ctx, domain.StorageLocal)
		must(t, err)
		if again, err := s.StartStorage(ctx, domain.StorageS3); err != nil || mode != domain.StorageLocal || again != mode {
			t.Fatalf("mode %q, then %q, %v", mode, again, err)
		}
		push("a", 1)
		due(time.Now(), 0)
		set, err := s.Settings(ctx)
		must(t, err)
		set.StorageMode = domain.StorageS3
		want(t, s.SaveSettings(ctx, set), domain.ErrInUse)
		if now, _ := s.Settings(ctx); now.StorageMode != domain.StorageLocal {
			t.Fatalf("a refused mode was kept: %q", now.StorageMode)
		}
		set.StorageMode = domain.StorageDual
		must(t, s.SaveSettings(ctx, set))
		must(t, s.SaveSettings(ctx, set)) // changes nothing
		b := push("b", 2)
		if got, err := s.Backlog(ctx); err != nil || got.Blobs != 2 || got.Bytes != 3 || time.Since(got.Oldest) > time.Minute {
			t.Fatalf("backlog: %+v, %v", got, err)
		}
		first := due(time.Now(), 2)[0]
		if first.BlobKey != key("a") || first.Size != 1 || first.Attempts != 0 {
			t.Fatalf("first: %+v", first)
		}

		// A failure waits its turn, whatever the error says.
		later := time.Now().Add(time.Hour)
		must(t, s.ReplicationFailed(ctx, first, later, strings.Repeat("é\x00\xff", 1000)))
		due(time.Now(), 1)
		if got := due(later, 2)[0]; got.Attempts != 1 {
			t.Fatalf("after a failure: %+v", got)
		}
		again := push("a", 1) // resets that
		if got := due(time.Now(), 2)[0]; got.Attempts != 0 || got.Generation != again.Generation || got.Generation <= first.Generation {
			t.Fatalf("pushed again: %+v", got)
		}
		want(t, s.MarkBlobReplicated(ctx, key("a"), first.Generation, plain), domain.ErrFenced)
		must(t, s.MarkBlobReplicated(ctx, key("a"), again.Generation, plain))
		if got, _ := s.Blob(ctx, r.ID, digest("a")); !got.RemoteSynced() {
			t.Fatalf("blob: %+v", got)
		}

		// A deletion takes the blob off the queue and leaves a removal, which a
		// push takes back, with a higher generation.
		must(t, s.DeleteBlob(ctx, r.ID, digest("b")))
		due(later, 0)
		if left, err := s.BlobRemovals(ctx); err != nil || len(left) != 1 || left[0].BlobKey != key("b") || left[0].Size != 2 {
			t.Fatalf("removals: %+v, %v", left, err)
		}
		want(t, s.MarkBlobReplicated(ctx, key("b"), b.Generation, plain), domain.ErrFenced)
		if got := push("b", 2); got.Generation <= b.Generation || got.RemoteSynced() {
			t.Fatalf("pushed again: %+v after %+v", got, b)
		}
		if pending, err := s.BlobRemovalPending(ctx, key("b")); err != nil || pending {
			t.Fatalf("still to be removed: %v", err)
		}

		// The garbage collection and the repository take theirs along.
		if _, err := s.Garbage(ctx, time.Now().Add(time.Hour), true); err != nil {
			t.Fatal(err)
		}
		due(later, 0)
		push("c", 3)
		must(t, s.DeleteRepository(ctx, r.ID))
		due(later, 0)

		set.StorageMode = domain.StorageS3
		must(t, s.SaveSettings(ctx, set))
		r = repo(t, s, "b", "y")
		if got := push("d", 4); !got.RemoteSynced() {
			t.Fatalf("blob: %+v", got)
		}
		due(later, 0)
	})
}
