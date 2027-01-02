// SPDX-License-Identifier: Apache-2.0

package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash"
	"io"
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

// served is where Factory serves blobs from itself in a mode, which isn't
// StorageS3.
func (r *Registry) served(mode domain.StorageMode) domain.ServedContent {
	if mode == domain.StorageDB {
		return r.Database
	}
	return r.Local
}

var errStop = errors.New("stop")

// Start settles the storage mode, once before anything else. A database without
// one gets the mode wanted, if that is given and there are no blobs yet. Otherwise
// it keeps its blobs where they are: in object storage if that is configured,
// unless there are blobs on the disk, where only the local mode puts them.
func (r *Registry) Start(ctx context.Context, wanted domain.StorageMode) error {
	first := r.mode(domain.Settings{})
	if first == domain.StorageS3 && r.Local != nil {
		err := r.Local.Walk(ctx, func(domain.BlobKey, time.Time) error { return errStop })
		if errors.Is(err, errStop) {
			first = domain.StorageLocal
		} else if err != nil {
			return err
		}
	}
	if wanted != "" {
		there, err := r.Queue.Holdings(ctx)
		if err != nil {
			return err
		}
		if there.Total.Blobs == 0 {
			first = wanted
		}
	}
	mode, err := r.Queue.StartStorage(ctx, first)
	if err != nil {
		return err
	}
	if wanted != "" && mode != wanted {
		slog.Warn("storage-mode is only for a new database, and this one has another mode already", "storage_mode", mode, "ignored", wanted)
	}
	if mode.NeedsObjects() && r.Remote == nil {
		return fmt.Errorf("the storage mode is %q, but s3-endpoint is not set", mode)
	}
	if mode.NeedsDisk() && r.Local == nil {
		return fmt.Errorf("the storage mode is %q, but data-dir is not set", mode)
	}
	if err := r.checkKeys(ctx); err != nil {
		return err
	}
	if !mode.NeedsObjects() && r.Remote != nil {
		slog.Warn("object storage is configured, but no blobs are kept there: set storage_mode to use it", "storage_mode", mode)
	}
	return nil
}

// checkKeys refuses to go on without a key that the settings or a blob need, also
// when the encryption was turned off since.
func (r *Registry) checkKeys(ctx context.Context) error {
	set, err := r.Settings.Settings(ctx)
	if err != nil {
		return err
	}
	if set.EncryptRemoteBlobs && r.Cipher == nil {
		return errors.New("encrypt_remote_blobs is on, but s3-encryption-key-file is not set")
	}
	needed, err := r.Queue.RemoteKeyIDs(ctx)
	if err != nil {
		return err
	}
	var missing []string
	for _, id := range needed {
		if r.Cipher == nil || !r.Cipher.HasKey(id) {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("blobs in object storage are encrypted with the keys %q, which s3-encryption-key-file doesn't have", missing)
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
	Holdings     domain.Holdings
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
	if out.Holdings, err = r.Queue.Holdings(ctx); err != nil {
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

// find reads a blob from the disk or the database. It reports false if the blob is
// to be read from object storage instead. In the dual mode it also has it fetched
// then.
func find[T any](ctx context.Context, r *Registry, set domain.Settings, key domain.BlobKey, read func(domain.ServedContent) (T, error)) (b domain.Blob, out T, here bool, err error) {
	if b, err = r.Blobs.Blob(ctx, key.RepoID, key.Digest); err != nil {
		return b, out, false, err
	}
	mode := r.mode(set)
	if mode == domain.StorageS3 {
		if !b.RemoteSynced() {
			r.incident(key, "a blob is missing in object storage", "size", b.Size)
			err = errLost
		}
		return b, out, false, err
	}
	for {
		if out, err = read(r.served(mode)); !errors.Is(err, fs.ErrNotExist) {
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
	if mode == domain.StorageDB {
		r.incident(key, "the bytes of a blob are missing in the database", "size", b.Size)
		return b, out, false, errLost
	}
	if !b.RemoteSynced() || r.Remote == nil {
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
	b, body, here, err := find(ctx, r, set, key, func(from domain.ServedContent) ([]byte, error) {
		return from.Read(ctx, key, limit)
	})
	if err != nil || here {
		return body, err
	}
	if b.Remote.Format == domain.RemotePlain {
		return r.Remote.Read(ctx, domain.RemoteKey{BlobKey: key, Object: b.Remote.Object}, limit)
	}
	err = r.latest(ctx, key, b.Generation, func(b domain.Blob) error {
		if b.Size > limit {
			return domain.ErrTooLarge
		}
		content, err := r.open(ctx, key, b.Remote)
		if err != nil {
			return err
		}
		var out bytes.Buffer
		err = verify(&out, content, key.Digest, b.Size)
		body = out.Bytes()
		return errors.Join(err, content.Close())
	})
	if err != nil {
		return nil, err
	}
	return body, nil
}

// decrypted reads the plain bytes of an encrypted object, and closes the object.
type decrypted struct {
	io.Reader
	io.Closer
}

// open reads the plain bytes of a copy in object storage. Only the encrypted ones
// are checked, and those not for their length and digest.
func (r *Registry) open(ctx context.Context, key domain.BlobKey, copy domain.RemoteCopy) (io.ReadCloser, error) {
	if copy.Format == domain.RemoteEncrypted && r.Cipher == nil {
		return nil, errors.New("there is no key ring to decrypt the blob with")
	}
	body, err := r.Remote.Get(ctx, domain.RemoteKey{BlobKey: key, Object: copy.Object})
	if err != nil || copy.Format != domain.RemoteEncrypted {
		return body, err
	}
	plain, err := r.Cipher.Decrypt(key, copy.KeyID, body)
	if err != nil {
		return nil, errors.Join(err, body.Close())
	}
	return decrypted{plain, body}, nil
}

// verify copies content to w, and fails with ErrDigestMismatch unless it is all of
// the blob d and nothing else.
func verify(w io.Writer, content io.Reader, d domain.Digest, size int64) error {
	hash := d.Hash()
	n, err := io.Copy(io.MultiWriter(w, hash), io.LimitReader(content, size+1))
	if err == nil && (n != size || !d.Fits(hash)) {
		err = domain.ErrDigestMismatch
	}
	return err
}

// latest runs do with the blob as it is on record, and once more if that failed
// while another copy took the place of the one it used.
func (r *Registry) latest(ctx context.Context, key domain.BlobKey, generation int64, do func(domain.Blob) error) error {
	b, err := r.current(ctx, key, generation)
	if err != nil {
		return err
	}
	for {
		failed := do(b)
		if failed == nil || ctx.Err() != nil {
			return failed
		}
		now, err := r.current(ctx, key, generation)
		if err != nil {
			return err
		}
		if now.Remote == b.Remote {
			return failed
		}
		b = now
	}
}

// Reconcile deletes bytes that belong to no blob: a process that ended between
// storing an upload and recording it left them. The client may still go on with
// such an upload while it lasts, so they stay as long.
func (r *Registry) Reconcile(ctx context.Context) error {
	set, err := r.Settings.Settings(ctx)
	if err != nil {
		return err
	}
	before := r.now().Add(-set.UploadTTL)
	if r.Local != nil {
		err = r.reconcile(ctx, r.Local, before)
	}
	if r.Database != nil {
		err = errors.Join(err, r.reconcile(ctx, r.Database, before), r.Database.Sweep(ctx))
	}
	return err
}

func (r *Registry) reconcile(ctx context.Context, content domain.ServedContent, before time.Time) error {
	return content.Walk(ctx, func(key domain.BlobKey, written time.Time) error {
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
		slog.Info("deleting content that belongs to no blob", "image_repo_id", key.RepoID, "digest", key.Digest)
		return content.Delete(ctx, key)
	})
}

// transferEvery is how often to look for replications whose next attempt is due.
const transferEvery = 2 * time.Second

// Transfer copies blobs between the disk and object storage until ctx ends, and
// returns when the last copy has stopped. No copy holds the barrier, or the lock
// of a repository while bytes are on their way.
func (r *Registry) Transfer(ctx context.Context) {
	if r.Remote == nil || r.Local == nil {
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
				_ = r.hydrate(t, generation) // it says itself what went wrong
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
	copy, err := r.upload(t.ctx, item)
	if errors.Is(err, errNotWaiting) {
		return true // the queue was read just before another transfer did this, or the settings changed
	}
	ctx := context.WithoutCancel(t.ctx) // what is done should be recorded
	if err == nil {
		err = r.Queue.MarkBlobReplicated(ctx, item.BlobKey, item.Generation, copy)
	}
	switch {
	case err == nil:
		r.counts.replicated.Add(1)
		r.retireReplaced(ctx, item.BlobKey)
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

// retireReplaced deletes the objects of a blob that its new copy took the place
// of. The caller holds its replication, so none of them is being written. What
// fails, Tidy tries again.
func (r *Registry) retireReplaced(ctx context.Context, key domain.BlobKey) {
	replaced, err := r.Trash.ObjectRemovalsOf(ctx, key)
	for _, m := range replaced {
		err = errors.Join(err, r.retireObject(ctx, m))
	}
	if err != nil {
		slog.Warn("a replaced copy of a blob is still in object storage", "image_repo_id", key.RepoID, "digest", key.Digest, "err", err)
	}
}

var errNotWaiting = errors.New("the blob doesn't wait for this")

// upload makes the copy that item asks for, and returns it. Until it is recorded,
// the copy that was there before is untouched.
func (r *Registry) upload(ctx context.Context, item domain.Replication) (to domain.RemoteCopy, err error) {
	b, err := r.current(ctx, item.BlobKey, item.Generation)
	if err != nil {
		return to, err
	}
	f, err := r.Local.Open(ctx, item.BlobKey)
	if errors.Is(err, fs.ErrNotExist) {
		if b, err = r.current(ctx, item.BlobKey, item.Generation); err != nil {
			return to, err // deleted, or pushed again
		}
		if !b.RemoteSynced() {
			r.incident(item.BlobKey, "a blob is missing on the disk before it was replicated", "size", item.Size)
			return to, errLost
		}
		if b.Remote.Format == item.Target {
			return b.Remote, nil // pushed again and lost again: object storage still has it
		}
		if err := r.bringBack(ctx, item); err != nil {
			return to, fmt.Errorf("fetch the blob to replace its copy: %w", err)
		}
		f, err = r.Local.Open(ctx, item.BlobKey)
	}
	if err != nil {
		return to, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()

	keyID := ""
	if item.Target == domain.RemoteEncrypted {
		if r.Cipher == nil {
			return to, errors.New("there is no key ring to encrypt the blob with")
		}
		keyID = r.Cipher.ActiveKeyID()
	}
	to, err = r.Queue.BeginReplication(ctx, item, keyID)
	if errors.Is(err, domain.ErrNotFound) {
		err = errNotWaiting
	}
	if err != nil {
		return to, err
	}
	var body io.Reader = f
	size := item.Size
	if to.Format == domain.RemoteEncrypted || b.RemoteSynced() {
		// Nobody could tell later that the disk had it wrong, or the good copy goes.
		body = &checked{f, item.Digest, item.Digest.Hash(), item.Size}
	}
	if to.Format == domain.RemoteEncrypted {
		if body, size, err = r.Cipher.Encrypt(item.BlobKey, item.Size, body); err != nil {
			return to, err
		}
	}
	putting, cancel := limitTransfer(ctx, size)
	defer cancel()
	if err := r.Remote.Put(putting, domain.RemoteKey{BlobKey: item.BlobKey, Object: to.Object}, size, body); err != nil {
		return to, err
	}
	if b.RemoteSynced() && b.Remote.Object != to.Object {
		err = r.readBack(ctx, item, to)
	}
	return to, err
}

// readBack checks a new copy as it is in object storage, since the one that it
// replaces will be deleted.
func (r *Registry) readBack(ctx context.Context, item domain.Replication, copy domain.RemoteCopy) error {
	ctx, cancel := limitTransfer(ctx, item.Size)
	defer cancel()
	content, err := r.open(ctx, item.BlobKey, copy)
	if err == nil {
		err = errors.Join(verify(io.Discard, content, item.Digest, item.Size), content.Close())
	}
	if err != nil {
		return fmt.Errorf("check the new copy: %w", err)
	}
	return nil
}

// bringBack fetches a blob to the disk within its replication.
func (r *Registry) bringBack(ctx context.Context, item domain.Replication) error {
	t := r.transfers.begin(ctx, item.BlobKey, hydration)
	if t == nil {
		return errors.New("it is being fetched already") // or deleted: the next attempt sees
	}
	defer r.transfers.end(t)
	return r.hydrate(t, item.Generation)
}

// checked reads size bytes, and holds the last of them back if they are not the
// blob: then who reads it can't take it for complete.
type checked struct {
	content io.Reader
	digest  domain.Digest
	hash    hash.Hash
	left    int64
}

func (c *checked) Read(p []byte) (int, error) {
	n, err := c.content.Read(p)
	_, _ = c.hash.Write(p[:n]) // never fails
	c.left -= int64(n)
	if c.left < 0 || c.left == 0 && n > 0 && !c.digest.Fits(c.hash) || c.left > 0 && err == io.EOF {
		return 0, fmt.Errorf("the disk has the blob wrong: %w", domain.ErrDigestMismatch)
	}
	return n, err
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
func (r *Registry) hydrate(t *transfer, generation int64) error {
	err := r.fetch(t.ctx, t.key, generation)
	switch {
	case err == nil:
		r.counts.hydrated.Add(1)
	case errors.Is(err, domain.ErrFenced), t.stopped():
		r.counts.hydrationsFenced.Add(1)
	case t.ctx.Err() != nil:
	default:
		r.counts.notHydrated.Add(1)
		if errors.Is(err, domain.ErrNotFound) || errors.Is(err, domain.ErrDigestMismatch) || errors.Is(err, domain.ErrCiphertext) {
			r.incident(t.key, "a blob is missing on the disk, and object storage doesn't have it as it was", "err", err)
			break
		}
		slog.Warn("could not fetch a blob", "image_repo_id", t.key.RepoID, "digest", t.key.Digest, "err", err) // the next pull tries again
	}
	return err
}

func (r *Registry) fetch(ctx context.Context, key domain.BlobKey, generation int64) error {
	return r.latest(ctx, key, generation, func(b domain.Blob) error { return r.fetchCopy(ctx, key, b) })
}

func (r *Registry) fetchCopy(ctx context.Context, key domain.BlobKey, b domain.Blob) error {
	if f, err := r.Local.Open(ctx, key); err == nil {
		return f.Close() // it is back already
	}
	ctx, cancel := limitTransfer(ctx, b.Size)
	defer cancel()
	body, err := r.open(ctx, key, b.Remote)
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
	if _, err = r.current(ctx, key, b.Generation); err == nil {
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

// Restore has every blob fetched that is missing on the disk and that object
// storage has, and says how many are.
func (r *Registry) Restore(ctx context.Context) (domain.Amount, error) {
	var out domain.Amount
	set, err := r.Settings.Settings(ctx)
	if err != nil {
		return out, err
	}
	if r.Remote == nil {
		return out, domain.Invalid("storage_mode", "there is no object storage to fetch blobs from")
	}
	switch r.mode(set) {
	case domain.StorageS3:
		return out, fmt.Errorf("object storage is %w for every pull: in the s3 mode the disk has no blobs", domain.ErrInUse)
	case domain.StorageDB:
		return out, fmt.Errorf("the database is %w for every pull: in the db mode the disk has no blobs", domain.ErrInUse)
	}
	stored, err := r.Queue.StoredBlobs(ctx)
	if err != nil {
		return out, err
	}
	for _, b := range stored {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		f, err := r.Local.Open(ctx, b.BlobKey)
		if err == nil {
			err = f.Close()
		} else if errors.Is(err, fs.ErrNotExist) {
			r.transfers.restore(b.BlobKey, b.Generation)
			out.Blobs++
			out.Bytes += b.Size
			err = nil
		}
		if err != nil {
			return out, err
		}
	}
	return out, nil
}
