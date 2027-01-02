// SPDX-License-Identifier: Apache-2.0

package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Work-Fort/Factory/internal/domain"
)

// fakeRemote is object storage in memory.
type fakeRemote struct {
	mu      sync.Mutex
	objects map[domain.RemoteKey][]byte

	down     atomic.Bool                                           // nothing can be stored
	stuck    atomic.Bool                                           // nothing can be deleted
	put, get atomic.Pointer[func(context.Context, domain.BlobKey)] // called while a transfer is under way
	late     atomic.Bool                                           // stores also what the client gave up on
	puts     atomic.Int64
	gets     atomic.Int64
}

var errAway = errors.New("object storage is away")

func (f *fakeRemote) Put(ctx context.Context, key domain.RemoteKey, size int64, r io.Reader) error {
	f.puts.Add(1)
	body, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if int64(len(body)) != size {
		return io.ErrUnexpectedEOF
	}
	if hook := f.put.Load(); hook != nil {
		(*hook)(ctx, key.BlobKey)
	}
	if f.down.Load() {
		return errAway
	}
	if err := ctx.Err(); err != nil && !f.late.Load() {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[key] = body
	return ctx.Err()
}

// set and has are about the plain path.
func (f *fakeRemote) set(key domain.BlobKey, body []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[domain.RemoteKey{BlobKey: key}] = body
}

func (f *fakeRemote) has(key domain.BlobKey) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.objects[domain.RemoteKey{BlobKey: key}]
	return ok
}

func (f *fakeRemote) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.objects)
}

func (f *fakeRemote) Get(ctx context.Context, key domain.RemoteKey) (io.ReadCloser, error) {
	f.gets.Add(1)
	if hook := f.get.Load(); hook != nil {
		(*hook)(ctx, key.BlobKey)
	}
	body, err := f.Read(ctx, key, 0)
	return io.NopCloser(bytes.NewReader(body)), err
}

func (f *fakeRemote) Read(ctx context.Context, key domain.RemoteKey, _ int64) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, ok := f.objects[key]
	if !ok {
		return nil, domain.ErrNotFound
	}
	return body, ctx.Err()
}

func (f *fakeRemote) Delete(_ context.Context, key domain.RemoteKey) error {
	if f.stuck.Load() {
		return errAway
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.objects, key)
	return nil
}

func (f *fakeRemote) DeleteRepository(_ context.Context, _ domain.NamespaceID, repo domain.ImageRepoID) error {
	if f.stuck.Load() {
		return errAway
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for key := range f.objects {
		if key.RepoID == repo {
			delete(f.objects, key)
		}
	}
	return nil
}

func (f *fakeRemote) Append(context.Context, domain.Upload, io.Reader) (int64, error) {
	return 0, errors.New("an upload went to object storage")
}

func (f *fakeRemote) Discard(context.Context, domain.Upload) error { return nil }

func (f *fakeRemote) OpenUpload(context.Context, domain.Upload) (io.ReadCloser, error) {
	return nil, errors.New("there are no uploads in object storage")
}

func (f *fakeRemote) Commit(context.Context, domain.Upload, domain.BlobKey) error {
	return errors.New("a push went straight to object storage")
}

func (f *fakeRemote) Copy(context.Context, domain.RemoteKey, domain.BlobKey) error {
	return errors.New("a mount went to object storage")
}

func (f *fakeRemote) SignedURL(_ context.Context, key domain.RemoteKey, _ time.Duration) (string, error) {
	return "https://storage.example/" + string(key.Digest) + key.Object, nil
}

// hold makes a hook that stops there until the transfer is cancelled or the test
// lets it go on.
func hold(at *atomic.Pointer[func(context.Context, domain.BlobKey)]) (arrived chan domain.BlobKey, goOn func()) {
	arrived, open := make(chan domain.BlobKey, 100), make(chan struct{})
	hook := func(ctx context.Context, key domain.BlobKey) {
		arrived <- key
		select {
		case <-open:
		case <-ctx.Done():
		}
	}
	at.Store(&hook)
	return arrived, sync.OnceFunc(func() { at.Store(nil); close(open) })
}

func (b *bench) setMode(mode domain.StorageMode) error {
	_, err := b.control.ChangeSettings(b.Context(), b.me, func(s domain.Settings) (domain.Settings, error) {
		s.StorageMode = mode
		return s, nil
	})
	return err
}

// transfer runs the transfers until the end of the test, or stop.
func (b *bench) transfer() (stop func()) {
	ctx, cancel := context.WithCancel(b.Context())
	ended := make(chan struct{})
	go func() { b.registry.Transfer(ctx); close(ended) }()
	stop = func() { cancel(); <-ended }
	b.Cleanup(stop)
	return stop
}

func (b *bench) until(what string, ok func() bool) {
	b.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			b.Fatal("never happened: " + what)
		}
	}
}

func (b *bench) status() StorageStatus {
	b.Helper()
	s, err := b.registry.StorageStatus(context.WithoutCancel(b.Context()))
	must(b.T, err)
	return s
}

// synced waits until everything is replicated, and counted: a replication leaves
// the backlog before it is counted, and ends after that.
func (b *bench) synced() {
	b.Helper()
	b.until("caught up", func() bool { return b.status().Backlog.Blobs == 0 && b.registry.transfers.count(replication) == 0 })
}

// hydrated waits until no blob is being fetched. Until then, another pull of the
// same blob asks for nothing.
func (b *bench) hydrated() {
	b.Helper()
	b.until("no hydration", func() bool { return b.registry.transfers.count(hydration) == 0 })
}

func (b *bench) onDisk(key domain.BlobKey) bool {
	f, err := b.registry.Local.Open(b.Context(), key)
	if err == nil {
		_ = f.Close()
	}
	return err == nil
}

// lose deletes a blob's file behind Factory's back.
func (b *bench) lose(content string) {
	b.Helper()
	must(b.T, b.gates.LocalContent.Delete(b.Context(), b.target.key(sum(content))))
}

func (b *bench) used() int64 {
	b.Helper()
	r, err := b.db.Repository(b.Context(), b.repo.ID)
	must(b.T, err)
	return r.UsedBytes
}

func (b *bench) removals() int {
	b.Helper()
	blobs, err := b.db.BlobRemovals(b.Context())
	must(b.T, err)
	repos, err := b.db.Removals(b.Context())
	must(b.T, err)
	return len(blobs) + len(repos)
}

// eachDual runs test with both storages in use.
func eachDual(t *testing.T, test func(b *bench, remote *fakeRemote)) {
	eachBench(t, func(b *bench) {
		remote := &fakeRemote{objects: map[domain.RemoteKey][]byte{}}
		b.registry.Remote = remote
		must(b.T, b.registry.Start(b.Context(), ""))
		must(b.T, b.setMode(domain.StorageDual))
		test(b, remote)
	})
}

// TestLossBeforeReplication must be loud, and no redirect to an object that
// doesn't exist.
func TestLossBeforeReplication(t *testing.T) {
	eachDual(t, func(b *bench, remote *fakeRemote) {
		ctx := b.Context()
		must(b.T, b.blob("only copy"))
		b.lose("only copy")
		got, err := b.registry.Download(ctx, b.target, sum("only copy"))
		if err == nil || errors.Is(err, domain.ErrNotFound) || got.URL != "" {
			b.Fatalf("download: %+v, %v", got, err)
		}
		if n := b.status().Incidents; n != 1 {
			b.Fatalf("%d incidents", n)
		}
		if _, err := b.registry.read(ctx, b.target.key(sum("only copy")), 100); err == nil || b.status().Incidents != 2 {
			b.Fatalf("read: %v", err)
		}
		// The replication finds it too, and doesn't call it done.
		b.transfer()
		b.until("the replication fails", func() bool { return b.status().Replications.Error > 0 })
		if s := b.status(); s.Incidents < 3 || s.Backlog.Blobs != 1 || remote.count() != 0 {
			b.Fatalf("status: %+v", s)
		}
		// Pushing it again repairs it.
		must(b.T, b.blob("only copy"))
		b.synced()
		must(b.T, b.read("only copy"))
		// A blob that is deleted is just not there.
		must(b.T, b.registry.DeleteBlob(ctx, b.target, sum("only copy")))
		before := b.status().Incidents
		if _, err := b.registry.Download(ctx, b.target, sum("only copy")); !errors.Is(err, domain.ErrNotFound) || b.status().Incidents != before {
			b.Errorf("download of a deleted blob: %v", err)
		}
	})
}

// read pulls a blob from the disk.
func (b *bench) read(content string) error {
	got, err := b.registry.Download(b.Context(), b.target, sum(content))
	if err != nil {
		return err
	}
	if got.Content == nil {
		return errors.New("a redirect to " + got.URL)
	}
	defer got.Content.Close() //nolint:errcheck // only read
	body, err := io.ReadAll(got.Content)
	if err == nil && string(body) != content {
		err = errors.New("read " + string(body))
	}
	return err
}

// TestSlowReplicationIsFenced has a blob deleted and pushed again while its first
// replication is still under way.
func TestSlowReplicationIsFenced(t *testing.T) {
	eachDual(t, func(b *bench, remote *fakeRemote) {
		ctx := b.Context()
		key := b.target.key(sum("x"))
		remote.late.Store(true)
		arrived, goOn := hold(&remote.put)
		defer goOn()
		b.transfer()

		must(b.T, b.blob("x"))
		<-arrived
		first, err := b.db.Blob(ctx, b.repo.ID, key.Digest)
		must(b.T, err)
		must(b.T, b.registry.DeleteBlob(ctx, b.target, key.Digest))
		if remote.has(key) || b.onDisk(key) {
			b.Fatal("the upload that was cut off brought the blob back")
		}
		if b.removals() != 1 { // the object storage could still be working on it
			b.Error("the removal isn't done again")
		}
		must(b.T, b.registry.Tidy(ctx))
		if b.removals() != 0 || b.status().Replications.Fenced != 1 {
			b.Errorf("status: %+v", b.status())
		}

		must(b.T, b.blob("x"))
		<-arrived
		second, err := b.db.Blob(ctx, b.repo.ID, key.Digest)
		must(b.T, err)
		if second.Generation <= first.Generation {
			b.Errorf("generation %d after %d", second.Generation, first.Generation)
		}
		// Pushed over it, without a deletion: the upload under way doesn't count.
		must(b.T, b.blob("x"))
		if err := b.db.MarkBlobReplicated(ctx, key, second.Generation, domain.RemoteCopy{Format: domain.RemotePlain}); !errors.Is(err, domain.ErrFenced) {
			b.Errorf("an old generation was marked: %v", err)
		}
		if got, _ := b.db.Blob(ctx, b.repo.ID, key.Digest); got.RemoteSynced() || b.status().Backlog.Blobs != 1 {
			b.Errorf("the new push counts as replicated: %+v", got)
		}
		goOn()
		b.synced()
		got, err := b.db.Blob(ctx, b.repo.ID, key.Digest)
		must(b.T, err)
		if !got.RemoteSynced() || !remote.has(key) || b.status().Replications != (Results{OK: 1, Fenced: 2}) {
			b.Errorf("blob %+v, status %+v", got, b.status())
		}
	})
}

// TestRepositoryGoesDuringTransfers in both directions, and leaves nothing.
func TestRepositoryGoesDuringTransfers(t *testing.T) {
	eachDual(t, func(b *bench, remote *fakeRemote) {
		ctx := b.Context()
		b.transfer()
		must(b.T, b.blob("back"))
		b.synced()
		b.lose("back")
		remote.late.Store(true)
		putting, putOn := hold(&remote.put)
		defer putOn()
		getting, getOn := hold(&remote.get)
		defer getOn()
		if got, err := b.registry.Download(ctx, b.target, sum("back")); err != nil || got.URL == "" {
			b.Fatalf("download: %+v, %v", got, err)
		}
		must(b.T, b.blob("out"))
		<-putting
		<-getting

		must(b.T, b.control.DeleteRepository(ctx, b.me, b.repo.ID))
		if n := b.registry.transfers.count(replication) + b.registry.transfers.count(hydration); n != 0 {
			b.Errorf("%d transfers go on", n)
		}
		must(b.T, b.registry.Tidy(ctx))
		if s := b.status(); remote.count() != 0 || s.Backlog.Blobs != 0 || s.Replications.Fenced != 1 || s.Hydrations.Fenced != 1 || b.removals() != 0 {
			b.Errorf("%d objects are left, status %+v", remote.count(), s)
		}
		b.noFiles()
	})
}

func (b *bench) noFiles() {
	b.Helper()
	must(b.T, b.registry.Local.Walk(b.Context(), func(key domain.BlobKey, _ time.Time) error {
		b.Errorf("%s is still on the disk", key.Digest)
		return nil
	}))
}

// TestHydrationIsChecked against the digest, the size and the generation.
func TestHydrationIsChecked(t *testing.T) {
	eachDual(t, func(b *bench, remote *fakeRemote) {
		ctx := b.Context()
		key := b.target.key(sum("good"))
		b.transfer()
		must(b.T, b.blob("good"))
		b.synced()
		pull := func() {
			b.Helper()
			if got, err := b.registry.Download(ctx, b.target, key.Digest); err != nil || got.URL == "" {
				b.Fatalf("download: %+v, %v", got, err)
			}
		}
		b.lose("good")
		for i, bad := range []string{"evil", "goo", "good and more"} {
			remote.set(key, []byte(bad))
			pull()
			b.until("refused", func() bool { return b.status().Hydrations.Error == int64(i+1) })
			b.hydrated()
			if b.onDisk(key) {
				b.Fatalf("took %q", bad)
			}
		}
		remote.set(key, []byte("good"))

		// However often it is pulled meanwhile, it is fetched once.
		remote.gets.Store(0)
		getting, goOn := hold(&remote.get)
		pull()
		<-getting
		for range 5 {
			pull()
		}
		goOn()
		b.until("fetched", func() bool { return b.onDisk(key) })
		must(b.T, b.read("good"))
		b.hydrated()
		if n := remote.gets.Load(); n != 1 {
			b.Errorf("fetched %d times", n)
		}

		// Pushed again meanwhile: what was fetched belongs to the past.
		b.lose("good")
		getting, goOn = hold(&remote.get)
		pull()
		<-getting
		must(b.T, b.blob("good"))
		b.lose("good")
		b.until("replicated or failed", func() bool { s := b.status(); return s.Backlog.Blobs == 0 || s.Replications.Error > 0 })
		goOn()
		b.until("fenced", func() bool { return b.status().Hydrations.Fenced == 1 })
		if b.onDisk(key) {
			b.Error("an old generation was published")
		}
	})
}

// crashes loses the record of finished uploads while broken.
type crashes struct {
	domain.UploadStore
	broken atomic.Bool
}

func (c *crashes) FinishUpload(ctx context.Context, u domain.Upload, d domain.Digest) error {
	if c.broken.Load() {
		return errors.New("the process ended")
	}
	return c.UploadStore.FinishUpload(ctx, u, d)
}

// TestCrashBeforeTheRecord ends the process when the bytes of a push are at their
// place, and nobody knows it yet.
func TestCrashBeforeTheRecord(t *testing.T) {
	eachDual(t, func(b *bench, remote *fakeRemote) {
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
			if !b.onDisk(b.target.key(sum(content))) {
				b.Fatal("the bytes are not at their place")
			}
			must(b.T, b.registry.Reconcile(ctx)) // as at every start
			return u
		}
		// The client asks where it was, and ends the upload.
		u := begin("first")
		offset := int64(5)
		if err := b.registry.Finish(ctx, b.target, u.ID, nil, strings.NewReader("more"), sum("firstmore")); err == nil {
			b.Error("went on with bytes that are gone")
		}
		if err := b.registry.Finish(ctx, b.target, u.ID, &offset, strings.NewReader(""), sum("other")); err == nil {
			b.Error("took the upload for another blob")
		}
		must(b.T, b.registry.Finish(ctx, b.target, u.ID, &offset, strings.NewReader(""), sum("first")))
		must(b.T, b.read("first"))
		if b.status().Backlog.Blobs != 1 || b.used() != 5 {
			b.Errorf("backlog %+v, %d bytes used", b.status().Backlog, b.used())
		}
		// Or it starts over.
		begin("second")
		must(b.T, b.blob("second"))
		must(b.T, b.read("second"))
		// Or it never comes back.
		begin("third")
		if b.used() != 5+6+6+5 {
			b.Errorf("%d bytes used", b.used())
		}
		b.later.Store(int64(25 * time.Hour))
		must(b.T, b.registry.Tidy(ctx))
		must(b.T, b.registry.Reconcile(ctx))
		if b.used() != 5+6 || b.onDisk(b.target.key(sum("third"))) {
			b.Errorf("%d bytes used, and the file is there: %v", b.used(), b.onDisk(b.target.key(sum("third"))))
		}
		must(b.T, b.read("first"))
		must(b.T, b.read("second"))
		b.transfer()
		b.synced()
		if remote.count() != 2 {
			b.Errorf("%d objects", remote.count())
		}
	})
}

// copies fails to copy while broken.
type copies struct {
	domain.LocalContent
	broken atomic.Bool
}

func (c *copies) Copy(ctx context.Context, from, to domain.BlobKey) error {
	if c.broken.Load() {
		return errors.New("the disk is full")
	}
	return c.LocalContent.Copy(ctx, from, to)
}

// TestMountIsDurableFirst and needs nothing of its source afterwards.
func TestMountIsDurableFirst(t *testing.T) {
	eachDual(t, func(b *bench, remote *fakeRemote) {
		ctx := b.Context()
		disk := &copies{LocalContent: b.registry.Local}
		b.registry.Local = disk
		source := b.target
		repo, err := b.db.CreateRepository(ctx, domain.ImageRepository{NamespaceID: b.repo.NamespaceID, Name: "y"}, domain.Idempotency{})
		must(b.T, err)
		for _, c := range []domain.Capability{domain.CapRead, domain.CapWrite} {
			_, err = b.db.CreateGrant(ctx, domain.Grant{Principal: b.me.Principal, Capability: c, NamespaceID: repo.NamespaceID})
			must(b.T, err)
		}
		target := Target{repo, domain.RegistryClaims{Principal: b.me.Principal, Access: []domain.Access{
			{NamespaceID: b.repo.NamespaceID, RepoID: b.repo.ID, Actions: []domain.Action{domain.ActionPull}}}}}
		used := func() int64 {
			r, err := b.db.Repository(ctx, repo.ID)
			must(b.T, err)
			return r.UsedBytes
		}
		must(b.T, b.blob("shared"))

		disk.broken.Store(true)
		if ok, err := b.registry.Mount(ctx, target, "a/x", sum("shared")); ok || err == nil {
			b.Fatalf("mounted without a copy: %v", err)
		}
		if _, err := b.db.Blob(ctx, repo.ID, sum("shared")); !errors.Is(err, domain.ErrNotFound) || used() != 0 {
			b.Errorf("the failed mount left a record (%v) or %d bytes", err, used())
		}
		disk.broken.Store(false)

		// The process ends after the copy.
		crash := &crashes{UploadStore: b.db}
		crash.broken.Store(true)
		b.registry.Uploads = crash
		if ok, err := b.registry.Mount(ctx, target, "a/x", sum("shared")); ok || err == nil {
			b.Fatalf("mounted without a record: %v", err)
		}
		if _, err := b.db.Blob(ctx, repo.ID, sum("shared")); !errors.Is(err, domain.ErrNotFound) || used() != 0 {
			b.Errorf("the mount that was cut off left a record (%v) or %d bytes", err, used())
		}
		crash.broken.Store(false)

		ok, err := b.registry.Mount(ctx, target, "a/x", sum("shared"))
		if err != nil || !ok || used() != 6 {
			b.Fatalf("mount: %v %v, %d bytes used", ok, err, used())
		}
		// Again it costs nothing.
		if ok, err := b.registry.Mount(ctx, target, "a/x", sum("shared")); err != nil || !ok || used() != 6 {
			b.Fatalf("mount: %v %v, %d bytes used", ok, err, used())
		}
		// The source goes before anything was replicated.
		must(b.T, b.registry.DeleteBlob(ctx, source, sum("shared")))
		b.transfer()
		b.synced()
		if !remote.has(target.key(sum("shared"))) || remote.count() != 1 {
			b.Errorf("%d objects", remote.count())
		}
		// Without the bytes of the source at hand, the client uploads.
		must(b.T, b.blob("away"))
		b.synced()
		b.lose("away")
		if ok, err := b.registry.Mount(ctx, target, "a/x", sum("away")); ok || err != nil || used() != 6 {
			b.Errorf("mount of a blob that isn't on the disk: %v %v, %d bytes used", ok, err, used())
		}
	})
}

func TestStorageModes(t *testing.T) {
	eachBench(t, func(b *bench) {
		ctx := b.Context()
		must(b.T, b.registry.Start(ctx, ""))
		must(b.T, b.blob("old"))
		s, err := b.control.Settings(ctx, b.me)
		must(b.T, err)
		if s.StorageMode != domain.StorageLocal {
			b.Fatalf("the mode without object storage is %q", s.StorageMode)
		}
		for _, mode := range []domain.StorageMode{domain.StorageDual, domain.StorageS3, "", "both"} {
			if err := b.setMode(mode); !errors.Is(err, domain.ErrInvalid) {
				b.Errorf("mode %q without object storage: %v", mode, err)
			}
		}
		// Object storage is configured later: that alone changes nothing.
		remote := &fakeRemote{objects: map[domain.RemoteKey][]byte{}}
		b.registry.Remote = remote
		must(b.T, b.registry.Start(ctx, ""))
		stop := b.transfer()
		must(b.T, b.read("old"))
		if err := b.setMode(domain.StorageS3); !errors.Is(err, domain.ErrInUse) {
			b.Errorf("left the disk with blobs only there: %v", err)
		}
		if remote.puts.Load() != 0 {
			b.Error("replicated in the local mode")
		}

		remote.down.Store(true)
		must(b.T, b.setMode(domain.StorageDual))
		if n := b.status().Backlog.Blobs; n != 1 {
			b.Errorf("%d blobs queued", n)
		}
		if err := b.setMode(domain.StorageS3); !errors.Is(err, domain.ErrInUse) {
			b.Errorf("left the disk with a backlog: %v", err)
		}
		must(b.T, b.setMode(domain.StorageLocal))
		must(b.T, b.blob("meanwhile"))
		if n := b.status().Backlog.Blobs; n != 0 {
			b.Errorf("%d blobs wait in the local mode", n)
		}
		remote.down.Store(false)
		must(b.T, b.setMode(domain.StorageDual))
		b.synced()
		if remote.count() != 2 {
			b.Errorf("%d objects", remote.count())
		}
		must(b.T, b.setMode(domain.StorageS3))
		if got, err := b.registry.Download(ctx, b.target, sum("old")); err != nil || got.URL == "" {
			b.Errorf("download: %+v, %v", got, err)
		}

		// Back, with a disk that has lost it: it comes from where it is.
		b.lose("old")
		must(b.T, b.setMode(domain.StorageLocal))
		if got, err := b.registry.Download(ctx, b.target, sum("old")); err != nil || got.URL == "" {
			b.Errorf("download: %+v, %v", got, err)
		}
		b.until("fetched", func() bool { return b.read("old") == nil })
		stop()
		b.registry.Remote = nil
		must(b.T, b.registry.Start(ctx, "")) // the local mode needs none
		must(b.T, b.read("old"))
	})
}

// TestFirstStart finds the mode of a database from before there were modes.
func TestFirstStart(t *testing.T) {
	for _, c := range []struct {
		name         string
		blobs        bool // on the disk
		remote       bool
		want         domain.StorageMode
		synced, able bool
	}{
		{"disk", true, false, domain.StorageLocal, false, false},
		{"object storage", false, true, domain.StorageS3, true, true},
		{"object storage was only just added", true, true, domain.StorageLocal, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			eachBench(t, func(b *bench) {
				ctx := b.Context()
				must(b.T, b.blob("old"))
				if !c.blobs {
					b.lose("old")
				}
				if c.remote {
					b.registry.Remote = &fakeRemote{objects: map[domain.RemoteKey][]byte{}}
				}
				for range 2 {
					must(b.T, b.registry.Start(ctx, ""))
					s, err := b.db.Settings(ctx)
					must(b.T, err)
					got, err := b.db.Blob(ctx, b.repo.ID, sum("old"))
					must(b.T, err)
					if s.StorageMode != c.want || got.RemoteSynced() != c.synced {
						b.Fatalf("mode %q, blob %+v", s.StorageMode, got)
					}
				}
				if !c.able {
					return
				}
				must(b.T, b.setMode(domain.StorageDual))
				if waits := b.status().Backlog.Blobs == 1; waits == c.synced {
					b.Errorf("the blob is queued: %v", waits)
				}
				b.registry.Remote = nil
				if err := b.registry.Start(ctx, ""); err == nil {
					b.Error("started without the object storage that the mode needs")
				}
			})
		})
	}
}

// TestCollectionInBothStorages keeps what is protected, and deletes the rest
// from both, later if it has to be.
func TestCollectionInBothStorages(t *testing.T) {
	eachDual(t, func(b *bench, remote *fakeRemote) {
		ctx := b.Context()
		stop := b.transfer()
		pinned, tagged := b.image("pinned"), sum(manifestOf("tagged"))
		must(b.T, b.blob("tagged"))
		must(b.T, b.manifest("v1", "tagged"))
		_, err := b.pin("keep", pinned)
		must(b.T, err)
		_, _, err = b.control.SetTagPolicy(ctx, b.me, b.repo.ID, []string{"v*"}, 1)
		must(b.T, err)
		b.image("garbage")
		b.synced()
		stop()
		b.image("never replicated")
		keys := []domain.BlobKey{b.target.key(sum("garbage")), b.target.key(sum("never replicated"))}

		b.later.Store(int64(48 * time.Hour))
		dry, err := b.control.CollectAll(ctx, b.me, GCDryRun)
		must(b.T, err)
		if dry.Found.Blobs != 2 || remote.count() != 3 {
			b.Fatalf("dry run: %+v, %d objects", dry, remote.count())
		}
		remote.stuck.Store(true)
		out, err := b.control.CollectAll(ctx, b.me, GCSweep)
		must(b.T, err)
		if out.Found.Blobs != 2 || out.Deleted.Blobs != 0 || b.removals() != 2 {
			b.Errorf("collected %+v, %d removals are left", out, b.removals())
		}
		if b.registry.Tidy(ctx) == nil || b.removals() != 2 || !remote.has(keys[0]) {
			b.Error("forgot what object storage could not delete")
		}
		remote.stuck.Store(false)
		must(b.T, b.registry.Tidy(ctx))
		for _, key := range keys {
			if remote.has(key) || b.onDisk(key) {
				b.Errorf("%s is still there", key.Digest)
			}
		}
		if b.removals() != 0 || remote.count() != 2 || b.status().Backlog.Blobs != 0 {
			b.Errorf("%d removals, %d objects, status %+v", b.removals(), remote.count(), b.status())
		}
		must(b.T, b.whole(pinned, "pinned"))
		must(b.T, b.whole(tagged, "tagged"))
		if err := b.registry.DeleteBlob(ctx, b.target, sum("pinned")); !errors.Is(err, domain.ErrProtected) {
			b.Errorf("deleted a pinned layer: %v", err)
		}

		// A single deletion is finished later just the same.
		b.later.Store(0)
		must(b.T, b.blob("single"))
		b.transfer()
		b.synced()
		remote.stuck.Store(true)
		must(b.T, b.registry.DeleteBlob(ctx, b.target, sum("single")))
		if b.removals() != 1 || !remote.has(b.target.key(sum("single"))) {
			b.Errorf("%d removals", b.removals())
		}
		remote.stuck.Store(false)
		must(b.T, b.registry.Tidy(ctx))
		if b.removals() != 0 || remote.count() != 2 {
			b.Errorf("%d removals, %d objects", b.removals(), remote.count())
		}
	})
}

// TestTransfersHoldNobodyUp: a collection doesn't wait for one, nor does a push.
func TestTransfersHoldNobodyUp(t *testing.T) {
	eachDual(t, func(b *bench, remote *fakeRemote) {
		ctx, cancel := context.WithTimeout(b.Context(), 15*time.Second)
		defer cancel()
		arrived, goOn := hold(&remote.put)
		defer goOn()
		b.transfer()
		for _, content := range []string{"1", "2", "3", "4", "5", "6"} {
			b.image(content)
		}
		for range domain.DefaultSettings().ReplicationConcurrency {
			<-arrived
		}
		if n := b.registry.transfers.count(replication); n != 4 {
			b.Errorf("%d at once", n)
		}
		_, err := b.control.CollectAll(ctx, b.me, GCSweep)
		must(b.T, err)
		must(b.T, b.blob("7"))
		select {
		case key := <-arrived:
			b.Errorf("%s went over the limit", key.Digest)
		case <-time.After(50 * time.Millisecond):
		}
		s := b.status()
		if s.Backlog.Blobs != 7 || s.Backlog.Bytes != 7 || s.Stalled {
			b.Errorf("status: %+v", s)
		}
		b.later.Store(int64(31 * time.Minute))
		if s := b.status(); !s.Stalled || s.OldestAge < 30*time.Minute {
			b.Errorf("status after half an hour: %+v", s)
		}
		goOn()
		b.synced()
		if s := b.status(); s.Stalled || s.OldestAge != 0 || s.Backlog.Bytes != 0 || s.Replications.OK != 7 {
			b.Errorf("status at the end: %+v", s)
		}
	})
}

// TestReplicationTriesAgain, also in the next process.
func TestReplicationTriesAgain(t *testing.T) {
	eachDual(t, func(b *bench, remote *fakeRemote) {
		remote.down.Store(true)
		stop := b.transfer()
		must(b.T, b.blob("x"))
		b.until("failed", func() bool { return b.status().Replications.Error > 0 })
		time.Sleep(50 * time.Millisecond)
		if n := remote.puts.Load(); n > 2 {
			b.Errorf("%d attempts without a pause", n)
		}
		stop()
		remote.down.Store(false)
		b.later.Store(int64(time.Hour))
		must(b.T, b.registry.Start(b.Context(), ""))
		b.transfer()
		b.synced()
		if !remote.has(b.target.key(sum("x"))) {
			b.Error("not replicated")
		}
	})
}
