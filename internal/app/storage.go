// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Work-Fort/Factory/internal/domain"
)

// mode is the storage mode in force. A database that has none yet is used as it
// was before there were modes.
func (r *Registry) mode(set domain.Settings) domain.StorageMode {
	switch {
	case set.StorageMode != "":
		return set.StorageMode
	case r.Remote != nil:
		return domain.StorageS3
	}
	return domain.StorageLocal
}

var errStop = errors.New("stop")

// Start settles the storage mode, once before anything else. A database without
// one keeps its blobs where they are: in object storage if that is configured,
// unless there are blobs on the disk, where only the local mode puts them.
func (r *Registry) Start(ctx context.Context) error {
	first := r.mode(domain.Settings{})
	if first == domain.StorageS3 {
		err := r.Local.Walk(ctx, func(domain.BlobKey, time.Time) error { return errStop })
		if errors.Is(err, errStop) {
			first = domain.StorageLocal
		} else if err != nil {
			return err
		}
	}
	mode, err := r.Queue.StartStorage(ctx, first)
	if err != nil {
		return err
	}
	if mode != domain.StorageLocal && r.Remote == nil {
		return fmt.Errorf("the storage mode is %q, but s3-endpoint is not set", mode)
	}
	if mode == domain.StorageLocal && r.Remote != nil {
		slog.Warn("object storage is configured, but blobs are only kept on the local disk: set storage_mode to use it")
	}
	return nil
}

// counts are what the metrics count, by result.
type counts struct {
	replicated, notReplicated, replicationsFenced atomic.Int64
	hydrated, notHydrated, hydrationsFenced       atomic.Int64
	incidents                                     atomic.Int64
}

// Results counts the ends of transfers.
type Results struct{ OK, Error, Fenced int64 }

// StorageStatus is how the copies in object storage stand.
type StorageStatus struct {
	Backlog      domain.Backlog
	OldestAge    time.Duration // 0 without a backlog
	Stalled      bool
	Replications Results
	Hydrations   Results
	// Incidents counts how often a blob was found missing that has no other copy.
	Incidents int64
}

// StorageStatus returns the status. With an error it has only the counts.
func (r *Registry) StorageStatus(ctx context.Context) (StorageStatus, error) {
	c := &r.counts
	out := StorageStatus{
		Replications: Results{c.replicated.Load(), c.notReplicated.Load(), c.replicationsFenced.Load()},
		Hydrations:   Results{c.hydrated.Load(), c.notHydrated.Load(), c.hydrationsFenced.Load()},
		Incidents:    c.incidents.Load(),
	}
	set, err := r.Settings.Settings(ctx)
	if err != nil {
		return out, err
	}
	if out.Backlog, err = r.Queue.Backlog(ctx); err != nil || out.Backlog.Blobs == 0 {
		return out, err
	}
	out.OldestAge = max(r.now().Sub(out.Backlog.Oldest), 0)
	out.Stalled = out.OldestAge >= set.ReplicationStallAge
	return out, nil
}

// incident reports that the only copy of a live blob is gone.
func (r *Registry) incident(key domain.BlobKey, what string, args ...any) {
	r.counts.incidents.Add(1)
	slog.Error("DURABILITY INCIDENT: "+what, append([]any{"namespace_id", key.NamespaceID, "image_repo_id", key.RepoID, "digest", key.Digest}, args...)...)
}

var errLost = errors.New("the content of the blob is lost")

// find reads a blob from the disk. It reports false if the blob is to be read
// from object storage instead. In the dual mode it also has it fetched then.
func find[T any](ctx context.Context, r *Registry, set domain.Settings, key domain.BlobKey, read func(context.Context, domain.BlobKey) (T, error)) (b domain.Blob, out T, here bool, err error) {
	if b, err = r.Blobs.Blob(ctx, key.RepoID, key.Digest); err != nil || r.mode(set) == domain.StorageS3 {
		return b, out, false, err
	}
	for {
		if out, err = read(ctx, key); !errors.Is(err, fs.ErrNotExist) {
			return b, out, err == nil, err
		}
		// Did it go because it was deleted, or pushed again meanwhile?
		was := b.Generation
		if b, err = r.Blobs.Blob(ctx, key.RepoID, key.Digest); err != nil {
			return b, out, false, err
		}
		if b.Generation == was {
			break
		}
	}
	if !b.RemoteSynced || r.Remote == nil {
		r.incident(key, "a blob is missing on the disk and was never replicated", "size", b.Size)
		return b, out, false, errLost
	}
	r.transfers.want(key, b.Generation)
	return b, out, false, nil
}

// read returns a small blob, from wherever it is.
func (r *Registry) read(ctx context.Context, key domain.BlobKey, limit int64) ([]byte, error) {
	set, err := r.Settings.Settings(ctx)
	if err != nil {
		return nil, err
	}
	_, body, here, err := find(ctx, r, set, key, func(ctx context.Context, key domain.BlobKey) ([]byte, error) {
		return r.Local.Read(ctx, key, limit)
	})
	if err != nil || here {
		return body, err
	}
	return r.Remote.Read(ctx, key, limit)
}

// Reconcile deletes files that belong to no blob: a process that ended between
// storing an upload and recording it left them. The client may still go on with
// such an upload while it lasts, so its file stays as long.
func (r *Registry) Reconcile(ctx context.Context) error {
	set, err := r.Settings.Settings(ctx)
	if err != nil {
		return err
	}
	before := r.now().Add(-set.UploadTTL)
	return r.Local.Walk(ctx, func(key domain.BlobKey, written time.Time) error {
		if written.After(before) {
			return nil
		}
		if _, err := r.Blobs.Blob(ctx, key.RepoID, key.Digest); !errors.Is(err, domain.ErrNotFound) {
			return err
		}
		// Look again with the lock: it may be a push that is about to end.
		defer r.repos.alone(string(key.RepoID))()
		if _, err := r.Blobs.Blob(ctx, key.RepoID, key.Digest); !errors.Is(err, domain.ErrNotFound) {
			return err
		}
		slog.Info("deleting a file that belongs to no blob", "image_repo_id", key.RepoID, "digest", key.Digest)
		return r.Local.Delete(ctx, key)
	})
}

// transferEvery is how often to look for replications whose next attempt is due.
const transferEvery = 2 * time.Second

// Transfer copies blobs between the disk and object storage until ctx ends, and
// returns when the last copy has stopped. No copy holds the barrier, or the lock
// of a repository while bytes are on their way.
func (r *Registry) Transfer(ctx context.Context) {
	if r.Remote == nil {
		return
	}
	var under sync.WaitGroup
	defer under.Wait()
	ticker := time.NewTicker(transferEvery)
	defer ticker.Stop()
	for {
		if err := r.beginTransfers(ctx, &under); err != nil && ctx.Err() == nil {
			slog.Warn("could not read what to replicate", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-r.transfers.wake:
		}
	}
}

func (r *Registry) beginTransfers(ctx context.Context, under *sync.WaitGroup) error {
	set, err := r.Settings.Settings(ctx)
	if err != nil {
		return err
	}
	for r.transfers.count(hydration) < set.HydrationConcurrency {
		key, generation, ok := r.transfers.next()
		if !ok {
			break
		}
		if t := r.transfers.begin(ctx, key, hydration); t != nil {
			under.Go(func() {
				r.hydrate(t, generation)
				r.transfers.end(t)
				r.transfers.nudge()
			})
		}
	}
	running := r.transfers.count(replication)
	free := set.ReplicationConcurrency - running
	if r.mode(set) != domain.StorageDual || free <= 0 {
		return nil
	}
	due, err := r.Queue.Replications(ctx, r.now(), free+running) // those that run are still in the queue
	if err != nil {
		return err
	}
	for _, item := range due {
		if free == 0 {
			break
		}
		if t := r.transfers.begin(ctx, item.BlobKey, replication); t != nil {
			free--
			under.Go(func() {
				recorded := r.replicate(t, item)
				r.transfers.end(t)
				if recorded { // or it would be tried again at once
					r.transfers.nudge()
				}
			})
		}
	}
	return nil
}

// limitTransfer ends a transfer that hangs: it may take 5 minutes and what the
// blob needs at 256 KiB/s.
func limitTransfer(ctx context.Context, size int64) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, 5*time.Minute+time.Duration(size>>18)*time.Second)
}

const (
	firstRetry = time.Second
	lastRetry  = 5 * time.Minute
)

// retryAfter doubles the wait with each attempt that failed, and spreads it.
func retryAfter(attempts int) time.Duration {
	wait := min(firstRetry<<min(attempts, 20), lastRetry)
	return wait/2 + rand.N(wait/2+1)
}

// replicate copies a blob to object storage. It reports whether the outcome was
// recorded.
func (r *Registry) replicate(t *transfer, item domain.Replication) (recorded bool) {
	// The blob may have gone since the queue was read. From here on, whoever
	// deletes it stops this transfer first.
	b, err := r.current(t.ctx, item.BlobKey, item.Generation)
	if err == nil && b.RemoteSynced {
		return true // the queue was read just before another transfer did this
	}
	if err == nil {
		err = r.upload(t.ctx, item)
	}
	ctx := context.WithoutCancel(t.ctx) // what is done should be recorded
	if err == nil {
		err = r.Queue.MarkBlobReplicated(ctx, item.BlobKey, item.Generation)
	}
	switch {
	case err == nil:
		r.counts.replicated.Add(1)
		return true
	case errors.Is(err, domain.ErrFenced), t.stopped():
		r.counts.replicationsFenced.Add(1)
		return true
	case t.ctx.Err() != nil:
		return true // the process ends, and the next one goes on
	}
	r.counts.notReplicated.Add(1)
	wait := retryAfter(item.Attempts)
	slog.Warn("could not replicate a blob", "image_repo_id", item.RepoID, "digest", item.Digest, "attempts", item.Attempts+1, "retry_in", wait.String(), "err", err)
	if err := r.Queue.ReplicationFailed(ctx, item, r.now().Add(wait), err.Error()); err != nil {
		slog.Warn("could not record a failed replication", "err", err)
		return false
	}
	return true
}

func (r *Registry) upload(ctx context.Context, item domain.Replication) (err error) {
	f, err := r.Local.Open(ctx, item.BlobKey)
	if errors.Is(err, fs.ErrNotExist) {
		if _, err := r.current(ctx, item.BlobKey, item.Generation); err != nil {
			return err // deleted, or pushed again
		}
		r.incident(item.BlobKey, "a blob is missing on the disk before it was replicated", "size", item.Size)
		return errLost
	}
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	ctx, cancel := limitTransfer(ctx, item.Size)
	defer cancel()
	return r.Remote.Put(ctx, item.BlobKey, item.Size, f)
}

// current returns the blob, or fails with ErrFenced unless it is there at that
// generation.
func (r *Registry) current(ctx context.Context, key domain.BlobKey, generation int64) (domain.Blob, error) {
	b, err := r.Blobs.Blob(ctx, key.RepoID, key.Digest)
	if errors.Is(err, domain.ErrNotFound) || err == nil && b.Generation != generation {
		return b, domain.ErrFenced
	}
	return b, err
}

// hydrate brings a blob back to the disk.
func (r *Registry) hydrate(t *transfer, generation int64) {
	err := r.fetch(t.ctx, t.key, generation)
	switch {
	case err == nil:
		r.counts.hydrated.Add(1)
	case errors.Is(err, domain.ErrFenced), t.stopped():
		r.counts.hydrationsFenced.Add(1)
	case t.ctx.Err() != nil:
	default:
		r.counts.notHydrated.Add(1)
		if errors.Is(err, domain.ErrNotFound) || errors.Is(err, domain.ErrDigestMismatch) {
			r.incident(t.key, "a blob is missing on the disk, and object storage doesn't have it as it was", "err", err)
			return
		}
		slog.Warn("could not fetch a blob", "image_repo_id", t.key.RepoID, "digest", t.key.Digest, "err", err) // the next pull tries again
	}
}

func (r *Registry) fetch(ctx context.Context, key domain.BlobKey, generation int64) (err error) {
	b, err := r.current(ctx, key, generation)
	if err != nil {
		return err
	}
	if f, err := r.Local.Open(ctx, key); err == nil {
		return f.Close() // it is back already
	}
	ctx, cancel := limitTransfer(ctx, b.Size)
	defer cancel()
	body, err := r.Remote.Get(ctx, key)
	if err != nil {
		return err
	}
	staged, err := r.Local.Stage(ctx, key, b.Size, body)
	_ = body.Close() // it was only read
	if err != nil {
		return err
	}
	// Whoever deletes the blob waits for this transfer before taking the lock.
	defer r.repos.shared(string(key.RepoID))()
	if _, err = r.current(ctx, key, generation); err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return errors.Join(err, staged.Discard())
	}
	if err := staged.Publish(); err != nil {
		return errors.Join(err, staged.Discard())
	}
	return nil
}
