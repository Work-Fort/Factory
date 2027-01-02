// SPDX-License-Identifier: Apache-2.0

package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Factory/internal/domain"
	"github.com/Work-Fort/Factory/internal/infra/blobcrypto"
)

// keys makes a cipher with a key for each ID, the first of them active.
func (b *bench) keys(ids ...string) domain.BlobCipher {
	b.Helper()
	text := ""
	for _, id := range ids {
		key := bytes.Repeat([]byte(id), 32)[:32]
		text += id + ":" + base64.StdEncoding.EncodeToString(key) + "\n"
	}
	ring, err := blobcrypto.ParseRing(text)
	must(b.T, err)
	return blobcrypto.New(b.db.FactoryID(), ring)
}

func (b *bench) set(mode domain.StorageMode, encrypt bool) error {
	_, err := b.control.ChangeSettings(b.Context(), b.me, func(s domain.Settings) (domain.Settings, error) {
		s.StorageMode, s.EncryptRemoteBlobs = mode, encrypt
		return s, nil
	})
	return err
}

// record is what the database says that object storage has.
func (b *bench) record(content string) domain.RemoteCopy {
	b.Helper()
	got, err := b.db.Blob(b.Context(), b.repo.ID, sum(content))
	must(b.T, err)
	return got.Remote
}

// objectsOf are the ends of the names of a blob's objects.
func (f *fakeRemote) objectsOf(key domain.BlobKey) (out []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for k := range f.objects {
		if k.BlobKey == key {
			out = append(out, k.Object)
		}
	}
	slices.Sort(out)
	return out
}

// shows reports whether an object has content readable in it.
func (f *fakeRemote) shows(content string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, body := range f.objects {
		if bytes.Contains(body, []byte(content)) {
			return true
		}
	}
	return false
}

// only checks that object storage has nothing of the blob but the copy on record,
// in that format.
func (b *bench) only(remote *fakeRemote, content string, format domain.RemoteFormat) domain.RemoteCopy {
	b.Helper()
	got := b.record(content)
	if names := remote.objectsOf(b.target.key(sum(content))); got.Format != format || !slices.Equal(names, []string{got.Object}) {
		b.Fatalf("%q is on record as %+v, and the objects are %q", content, got, names)
	}
	if format == domain.RemoteEncrypted && (!strings.HasPrefix(got.Object, ".enc.") || got.KeyID == "" || remote.shows(content)) {
		b.Fatalf("%q isn't encrypted: %+v", content, got)
	}
	return got
}

// hides pulls a blob that is only in object storage, encrypted.
func (b *bench) hides(content string) {
	b.Helper()
	if got, err := b.registry.Download(b.Context(), b.target, sum(content)); !errors.Is(err, domain.ErrHydrating) || got.URL != "" || got.Content != nil {
		b.Fatalf("download: %+v, %v", got, err)
	}
}

func eachEncrypted(t *testing.T, test func(b *bench, remote *fakeRemote)) {
	eachDual(t, func(b *bench, remote *fakeRemote) {
		b.registry.Cipher = b.keys("k1")
		test(b, remote)
	})
}

func TestEncryptedPushAndMiss(t *testing.T) {
	eachEncrypted(t, func(b *bench, remote *fakeRemote) {
		must(b.T, b.set(domain.StorageDual, true))
		b.transfer()
		contents := []string{"secret layer", "", strings.Repeat("0123456789abcdef", 40000)}
		for _, c := range contents {
			must(b.T, b.blob(c))
		}
		b.synced()
		for _, c := range contents {
			if c != "" {
				b.only(remote, c, domain.RemoteEncrypted)
			}
			must(b.T, b.read(c))
			b.lose(c)
			b.hides(c)
			b.until("fetched", func() bool { return b.onDisk(b.target.key(sum(c))) })
			must(b.T, b.read(c))
		}
		if s := b.status(); s.Incidents != 0 || s.Holdings.Encrypted.Blobs != 3 || s.Holdings.Plain.Blobs != 0 || s.Holdings.Unsynced.Blobs != 0 ||
			s.Holdings.Encrypted.Bytes != int64(len(contents[0])+len(contents[2])) || s.Holdings.Total != s.Holdings.Encrypted {
			b.Errorf("status: %+v", s)
		}
		// Damaged ciphertext is an incident, and never served.
		b.hydrated()
		b.lose("secret layer")
		key := domain.RemoteKey{BlobKey: b.target.key(sum("secret layer")), Object: b.record("secret layer").Object}
		remote.mu.Lock()
		remote.objects[key] = append(bytes.Clone(remote.objects[key]), 0)
		remote.mu.Unlock()
		b.hides("secret layer")
		b.until("an incident", func() bool { return b.status().Incidents == 1 })
		b.hydrated()
		if b.onDisk(key.BlobKey) {
			b.Error("published what isn't authentic")
		}
		if _, err := b.registry.read(b.Context(), key.BlobKey, 100); !errors.Is(err, domain.ErrCiphertext) {
			b.Errorf("read: %v", err)
		}
		// Pushing it again repairs the backup too.
		must(b.T, b.blob("secret layer"))
		b.synced()
		if now := b.only(remote, "secret layer", domain.RemoteEncrypted); now.Object == key.Object {
			b.Error("an object name was used twice")
		}
	})
}

// TestEncryptingWhatIsThere never leaves a blob without a good copy.
func TestEncryptingWhatIsThere(t *testing.T) {
	eachEncrypted(t, func(b *bench, remote *fakeRemote) {
		ctx := b.Context()
		stop := b.transfer()
		must(b.T, b.blob("on the disk"))
		must(b.T, b.blob("only remote"))
		b.synced()
		stop()
		must(b.T, b.blob("not yet there"))
		b.lose("only remote")
		remote.stuck.Store(true)
		must(b.T, b.set(domain.StorageDual, true))
		if s := b.status(); s.Backlog.Encrypt != 3 || s.Backlog.Blobs != 3 || s.Holdings.Plain.Blobs != 2 || s.Holdings.Unsynced.Blobs != 1 || s.Holdings.Encrypted.Blobs != 0 {
			b.Fatalf("status: %+v", s)
		}
		// Object storage takes nothing: the plain copies stay on record, and work.
		remote.down.Store(true)
		stop = b.transfer()
		b.until("failures", func() bool { return b.status().Backlog.Failed == 3 })
		if b.record("only remote") != (domain.RemoteCopy{Format: domain.RemotePlain}) || !remote.has(b.target.key(sum("only remote"))) {
			b.Fatal("the last good copy went before there was another")
		}
		if !b.onDisk(b.target.key(sum("only remote"))) {
			b.Error("not fetched before it is encrypted")
		}
		stop()
		remote.down.Store(false)
		b.later.Store(int64(time.Hour))
		stop = b.transfer()
		b.synced()
		stop()
		// They are encrypted, but the plain ones couldn't be deleted. Nobody hides that.
		if s := b.status(); s.Holdings.Encrypted.Blobs != 3 || s.Holdings.PlainRemovals != 2 || s.Holdings.FailedPlainRemovals != 2 || !remote.shows("only remote") {
			b.Fatalf("status: %+v", s)
		}
		if b.registry.Tidy(ctx) == nil || b.status().Holdings.PlainRemovals != 2 {
			b.Error("forgot what could not be deleted")
		}
		remote.stuck.Store(false)
		must(b.T, b.registry.Tidy(ctx))
		if s := b.status(); s.Holdings.PlainRemovals != 0 || s.Holdings.FailedPlainRemovals != 0 {
			b.Errorf("status: %+v", s)
		}
		for _, c := range []string{"on the disk", "only remote", "not yet there"} {
			b.only(remote, c, domain.RemoteEncrypted)
			must(b.T, b.read(c))
		}
	})
}

// TestConversionIsChecked: a copy is not replaced by one that is not as it should be.
func TestConversionIsChecked(t *testing.T) {
	eachEncrypted(t, func(b *bench, remote *fakeRemote) {
		stop := b.transfer()
		must(b.T, b.blob("good"))
		b.synced()
		stop()
		key := b.target.key(sum("good"))
		// The disk has it wrong.
		b.lose("good")
		f, err := b.gates.Stage(b.Context(), b.target.key(sum("evil")), 4, strings.NewReader("evil"))
		must(b.T, err)
		must(b.T, f.Publish())
		b.registry.Local = &swapped{b.registry.Local, key, b.target.key(sum("evil"))}
		must(b.T, b.set(domain.StorageDual, true))
		stop = b.transfer()
		b.until("a failure", func() bool { return b.status().Backlog.Failed == 1 })
		stop()
		if b.record("good").Format != domain.RemotePlain || !slices.Equal(remote.objectsOf(key), []string{""}) {
			b.Fatalf("%+v, objects %q", b.record("good"), remote.objectsOf(key))
		}
		// Object storage keeps something else than it was given.
		b.registry.Local = b.gates
		must(b.T, b.blob("good"))
		spoil := func(_ context.Context, key domain.BlobKey) {
			remote.mu.Lock()
			defer remote.mu.Unlock()
			for k, body := range remote.objects {
				if k.BlobKey == key && k.Object != "" {
					remote.objects[k] = body[:len(body)-1]
				}
			}
		}
		remote.get.Store(&spoil)
		stop = b.transfer()
		b.until("a failure", func() bool { return b.status().Backlog.Failed == 1 })
		stop()
		if b.record("good").Format != domain.RemotePlain || !remote.has(key) {
			b.Fatal("replaced by a copy that is cut off")
		}
		remote.get.Store(nil)
		b.later.Store(int64(time.Hour))
		b.transfer()
		b.synced()
		must(b.T, b.registry.Tidy(b.Context())) // what the failed attempts left
		b.only(remote, "good", domain.RemoteEncrypted)
	})
}

// swapped reads one blob as another.
type swapped struct {
	domain.LocalContent
	key, as domain.BlobKey
}

func (s *swapped) Open(ctx context.Context, key domain.BlobKey) (io.ReadSeekCloser, error) {
	if key == s.key {
		key = s.as
	}
	return s.LocalContent.Open(ctx, key)
}

// TestPolicyFencesTransfers that began before it changed.
func TestPolicyFencesTransfers(t *testing.T) {
	eachEncrypted(t, func(b *bench, remote *fakeRemote) {
		ctx := b.Context()
		remote.late.Store(true)
		arrived, goOn := hold(&remote.put)
		b.transfer()
		must(b.T, b.blob("the content x"))
		<-arrived
		must(b.T, b.set(domain.StorageDual, true))
		// A tidying meanwhile leaves the upload alone.
		must(b.T, b.registry.Tidy(ctx))
		goOn()
		b.synced()
		if s := b.status(); s.Replications != (Results{OK: 1, Fenced: 1}) {
			b.Errorf("status: %+v", s)
		}
		// The plain upload that was under way had no record, and is gone all the same.
		b.only(remote, "the content x", domain.RemoteEncrypted)

		arrived, goOn = hold(&remote.put)
		must(b.T, b.blob("the content y"))
		<-arrived
		must(b.T, b.set(domain.StorageDual, false))
		must(b.T, b.registry.Tidy(ctx))
		goOn()
		b.synced()
		must(b.T, b.registry.Tidy(ctx))
		b.only(remote, "the content y", domain.RemotePlain)
		b.only(remote, "the content x", domain.RemoteEncrypted)

		// A deletion during an upload leaves nothing.
		must(b.T, b.set(domain.StorageDual, true))
		b.synced()
		arrived, goOn = hold(&remote.put)
		defer goOn()
		must(b.T, b.blob("the content z"))
		<-arrived
		must(b.T, b.registry.DeleteBlob(ctx, b.target, sum("the content z")))
		must(b.T, b.registry.Tidy(ctx))
		if left := remote.objectsOf(b.target.key(sum("the content z"))); len(left) != 0 || b.removals() != 0 {
			b.Errorf("objects %q, %d removals", left, b.removals())
		}
	})
}

// TestTurningEncryptionOff keeps the backup encrypted until an admin asks for more.
func TestTurningEncryptionOff(t *testing.T) {
	eachEncrypted(t, func(b *bench, remote *fakeRemote) {
		ctx := b.Context()
		must(b.T, b.set(domain.StorageDual, true))
		stop := b.transfer()
		must(b.T, b.blob("old"))
		must(b.T, b.blob("lost"))
		b.synced()
		stop()
		must(b.T, b.blob("waiting"))
		if _, err := b.control.DecryptStorage(ctx, b.me, true); !errors.Is(err, domain.ErrInUse) {
			b.Errorf("decrypted while encryption is on: %v", err)
		}
		if err := b.set(domain.StorageS3, true); !errors.Is(err, domain.ErrInUse) {
			b.Errorf("left the disk with encryption on: %v", err)
		}
		if err := b.set(domain.StorageLocal, true); !errors.Is(err, domain.ErrInvalid) {
			b.Errorf("encryption in the local mode: %v", err)
		}
		must(b.T, b.set(domain.StorageDual, false))
		if s := b.status(); s.Backlog.Blobs != 1 || s.Backlog.Encrypt != 0 || s.Backlog.Decrypt != 0 {
			b.Errorf("status: %+v", s)
		}
		b.transfer()
		must(b.T, b.blob("new"))
		must(b.T, b.blob("old")) // again: that is no reason to store it in plain
		b.synced()
		b.only(remote, "new", domain.RemotePlain)
		b.only(remote, "waiting", domain.RemotePlain)
		b.only(remote, "old", domain.RemoteEncrypted)
		was := b.only(remote, "lost", domain.RemoteEncrypted)
		b.lose("lost")
		b.hides("lost")
		b.until("fetched", func() bool { return b.read("lost") == nil })
		b.hydrated()
		b.lose("lost")
		if err := b.set(domain.StorageS3, false); !errors.Is(err, domain.ErrInUse) {
			b.Errorf("left the disk with encrypted copies: %v", err)
		}
		must(b.T, b.registry.Start(ctx, ""))
		b.registry.Cipher = nil
		if err := b.registry.Start(ctx, ""); err == nil {
			b.Error("started without the key that the backup needs")
		}
		b.registry.Cipher = b.keys("k1")

		if _, err := b.control.DecryptStorage(ctx, b.me, false); !errors.Is(err, domain.ErrInvalid) || b.status().Backlog.Blobs != 0 {
			b.Errorf("decrypted without a confirmation: %v", err)
		}
		// The encrypted copy stays until the plain one is there.
		remote.down.Store(true)
		got, err := b.control.DecryptStorage(ctx, b.me, true)
		if err != nil || got != (domain.Amount{Blobs: 2, Bytes: 7}) {
			b.Fatalf("queued %+v, %v", got, err)
		}
		b.until("failures", func() bool { return b.status().Backlog.Failed == 2 })
		if s := b.status(); s.Backlog.Decrypt != 2 || s.Holdings.Encrypted.Blobs != 2 || b.record("lost") != was {
			b.Errorf("status: %+v", s)
		}
		if !slices.Contains(remote.objectsOf(b.target.key(sum("lost"))), was.Object) {
			b.Fatal("the encrypted copy went first")
		}
		if err := b.set(domain.StorageS3, false); !errors.Is(err, domain.ErrInUse) {
			b.Errorf("left the disk while decrypting: %v", err)
		}
		remote.down.Store(false)
		b.later.Store(int64(time.Hour))
		b.registry.transfers.nudge()
		b.synced()
		must(b.T, b.registry.Tidy(ctx))
		for _, c := range []string{"old", "lost", "new", "waiting"} {
			b.only(remote, c, domain.RemotePlain)
		}
		if s := b.status(); s.Holdings.Encrypted.Blobs != 0 || s.Holdings.Plain.Blobs != 4 || s.Incidents != 0 {
			b.Errorf("status: %+v", s)
		}
		must(b.T, b.set(domain.StorageS3, false))
		link, err := b.registry.Download(ctx, b.target, sum("lost"))
		if err != nil || !strings.HasSuffix(link.URL, b.record("lost").Object) {
			b.Errorf("download: %+v, %v", link, err)
		}
		b.registry.Cipher = nil
		must(b.T, b.registry.Start(ctx, "")) // nothing needs a key any more
		must(b.T, b.registry.DeleteBlob(ctx, b.target, sum("lost")))
		if left := remote.objectsOf(b.target.key(sum("lost"))); len(left) != 0 {
			b.Errorf("objects %q", left)
		}
	})
}

func TestKeyRotation(t *testing.T) {
	eachEncrypted(t, func(b *bench, remote *fakeRemote) {
		ctx := b.Context()
		must(b.T, b.set(domain.StorageDual, true))
		stop := b.transfer()
		must(b.T, b.blob("one"))
		must(b.T, b.blob("two"))
		b.synced()
		stop()
		b.registry.Cipher = b.keys("k2")
		if err := b.registry.Start(ctx, ""); err == nil || !strings.Contains(err.Error(), "k1") {
			b.Errorf("started without the old key: %v", err)
		}
		b.registry.Cipher = b.keys("k2", "k1")
		must(b.T, b.registry.Start(ctx, ""))
		b.transfer()
		must(b.T, b.blob("three"))
		must(b.T, b.blob("two")) // again: that takes the new key
		b.synced()
		for c, key := range map[string]string{"one": "k1", "two": "k2", "three": "k2"} {
			if got := b.only(remote, c, domain.RemoteEncrypted); got.KeyID != key {
				b.Errorf("%q is encrypted with %q", c, got.KeyID)
			}
			b.lose(c)
			b.hides(c)
			b.until("fetched", func() bool { return b.read(c) == nil })
		}
	})
}

func TestEncryptionSettings(t *testing.T) {
	eachDual(t, func(b *bench, _ *fakeRemote) {
		if err := b.set(domain.StorageDual, true); !errors.Is(err, domain.ErrInvalid) {
			b.Errorf("encryption without keys: %v", err)
		}
		must(b.T, b.set(domain.StorageLocal, false))
		b.registry.Cipher = b.keys("k1")
		for _, mode := range []domain.StorageMode{domain.StorageLocal, domain.StorageS3} {
			if err := b.set(mode, true); !errors.Is(err, domain.ErrInvalid) {
				b.Errorf("encryption in the mode %q: %v", mode, err)
			}
		}
		must(b.T, b.blob("local"))
		must(b.T, b.set(domain.StorageDual, true)) // both at once
		if n := b.status().Backlog.Encrypt; n != 1 {
			b.Errorf("%d blobs are to be encrypted", n)
		}
		b.registry.Cipher = nil
		if err := b.registry.Start(b.Context(), ""); err == nil {
			b.Error("started without the keys that the settings need")
		}
		// Even then nothing goes out in plain.
		stop := b.transfer()
		b.until("a failure", func() bool { return b.status().Backlog.Failed == 1 })
		stop()
		if n := b.registry.Remote.(*fakeRemote).count(); n != 0 {
			b.Errorf("%d objects", n)
		}
		for _, call := range []func(domain.Caller) error{
			func(by domain.Caller) error { _, err := b.control.StorageStatus(b.Context(), by); return err },
			func(by domain.Caller) error { _, err := b.control.DecryptStorage(b.Context(), by, true); return err },
			func(by domain.Caller) error { _, err := b.control.RestoreStorage(b.Context(), by); return err },
		} {
			if err := call(domain.Caller{Principal: domain.Principal{Type: domain.PrincipalUser, Name: "other"}}); !errors.Is(err, domain.ErrForbidden) {
				b.Errorf("someone else: %v", err)
			}
		}
	})
}

// TestEncryptedMount copies no ciphertext, which would be worth nothing there.
func TestEncryptedMount(t *testing.T) {
	eachEncrypted(t, func(b *bench, remote *fakeRemote) {
		ctx := b.Context()
		must(b.T, b.set(domain.StorageDual, true))
		repo, err := b.db.CreateRepository(ctx, domain.ImageRepository{NamespaceID: b.repo.NamespaceID, Name: "y"}, domain.Idempotency{})
		must(b.T, err)
		_, err = b.db.CreateGrant(ctx, domain.Grant{Principal: b.me.Principal, Capability: domain.CapRead, NamespaceID: repo.NamespaceID})
		must(b.T, err)
		target := Target{repo, domain.RegistryClaims{Principal: b.me.Principal, Access: []domain.Access{
			{NamespaceID: b.repo.NamespaceID, RepoID: b.repo.ID, Actions: []domain.Action{domain.ActionPull}}}}}
		b.transfer()
		must(b.T, b.blob("shared"))
		b.synced()
		b.lose("shared")
		if ok, err := b.registry.Mount(ctx, target, "a/x", sum("shared")); ok || err != nil {
			b.Fatalf("mounted what isn't on the disk: %v %v", ok, err)
		}
		b.until("fetched", func() bool { return b.read("shared") == nil })
		b.hydrated()
		if ok, err := b.registry.Mount(ctx, target, "a/x", sum("shared")); !ok || err != nil {
			b.Fatalf("mount: %v %v", ok, err)
		}
		b.synced()
		source := b.target
		first := remote.objectsOf(source.key(sum("shared")))
		b.repo, b.target = repo, target
		b.only(remote, "shared", domain.RemoteEncrypted)
		remote.mu.Lock()
		second := remote.objects[domain.RemoteKey{BlobKey: target.key(sum("shared")), Object: b.record("shared").Object}]
		same := bytes.Equal(second, remote.objects[domain.RemoteKey{BlobKey: source.key(sum("shared")), Object: first[0]}])
		remote.mu.Unlock()
		if same {
			b.Error("the ciphertext was copied")
		}
		b.lose("shared")
		b.hides("shared")
		b.until("fetched", func() bool { return b.read("shared") == nil })
	})
}

// TestEncryptedConfig is read for the API while it isn't on the disk.
func TestEncryptedConfig(t *testing.T) {
	eachEncrypted(t, func(b *bench, _ *fakeRemote) {
		must(b.T, b.set(domain.StorageDual, true))
		config := `{"os":"linux","architecture":"riscv64"}`
		stop := b.transfer()
		must(b.T, b.blob(config))
		b.synced()
		stop()
		b.lose(config)
		m := &domain.Manifest{Blobs: []domain.Descriptor{{MediaType: domain.MediaOCIConfig, Digest: sum(config)}}}
		if got := b.registry.readConfig(b.Context(), b.repo, m); got == nil || got.Architecture != "riscv64" {
			b.Errorf("config: %+v", got)
		}
		if _, err := b.registry.read(b.Context(), b.target.key(sum(config)), 5); !errors.Is(err, domain.ErrTooLarge) {
			b.Errorf("over the limit: %v", err)
		}
		b.transfer() // it was also asked to come back
		b.until("fetched", func() bool { return b.read(config) == nil })
	})
}

// TestNothingIsLeftOfDeletedBlobs, neither the live copy nor those it replaced.
func TestNothingIsLeftOfDeletedBlobs(t *testing.T) {
	eachEncrypted(t, func(b *bench, remote *fakeRemote) {
		ctx := b.Context()
		stop := b.transfer()
		contents := []string{"swept", "deleted", "pushed again", "of the repository"}
		for _, c := range contents[1:] {
			must(b.T, b.blob(c))
		}
		b.image("swept")
		b.synced()
		remote.stuck.Store(true)
		must(b.T, b.set(domain.StorageDual, true))
		b.synced()
		for _, c := range contents {
			if n := len(remote.objectsOf(b.target.key(sum(c)))); n != 2 {
				b.Fatalf("%d objects of %q", n, c)
			}
		}
		stop()
		must(b.T, b.registry.DeleteBlob(ctx, b.target, sum("deleted")))
		must(b.T, b.registry.DeleteBlob(ctx, b.target, sum("pushed again")))
		must(b.T, b.blob("pushed again"))
		b.later.Store(int64(48 * time.Hour))
		for _, c := range []string{"pushed again", "of the repository"} {
			must(b.T, b.manifest(string(sum(manifestOf(c))), c))
			_, err := b.pin("keep-"+c[:2], sum(manifestOf(c)))
			must(b.T, err)
		}
		_, err := b.control.CollectAll(ctx, b.me, GCSweep)
		must(b.T, err)
		remote.stuck.Store(false)
		must(b.T, b.registry.Tidy(ctx))
		for _, c := range []string{"swept", "deleted"} {
			if left := remote.objectsOf(b.target.key(sum(c))); len(left) != 0 {
				b.Errorf("objects of %q: %q", c, left)
			}
		}
		b.transfer()
		b.synced()
		must(b.T, b.registry.Tidy(ctx))
		b.only(remote, "pushed again", domain.RemoteEncrypted)
		b.only(remote, "of the repository", domain.RemoteEncrypted)
		if n, err := b.db.ObjectRemovals(ctx); err != nil || len(n) != 0 {
			b.Errorf("still to be deleted: %+v, %v", n, err)
		}

		// A repository goes with all of it.
		remote.stuck.Store(true)
		must(b.T, b.blob("of the repository"))
		b.synced()
		for _, name := range []string{"keep-pu", "keep-of"} {
			_, err := b.control.DeletePin(ctx, b.me, b.repo.ID, name, 1)
			must(b.T, err)
		}
		must(b.T, b.control.DeleteRepository(ctx, b.me, b.repo.ID))
		remote.stuck.Store(false)
		must(b.T, b.registry.Tidy(ctx))
		if n, err := b.db.ObjectRemovals(ctx); err != nil || len(n) != 0 || remote.count() != 0 || b.removals() != 0 {
			b.Errorf("%d objects are left, to be deleted: %+v, %v", remote.count(), n, err)
		}
	})
}

// TestRestore brings everything back, first what is pulled.
func TestRestore(t *testing.T) {
	eachEncrypted(t, func(b *bench, remote *fakeRemote) {
		ctx := b.Context()
		stop := b.transfer()
		must(b.T, b.blob("plain"))
		b.synced()
		must(b.T, b.set(domain.StorageDual, true))
		contents := []string{"plain", "1", "2", "3", "here"}
		for _, c := range contents {
			must(b.T, b.blob(c))
		}
		b.synced()
		stop()
		for _, c := range contents[:4] {
			b.lose(c)
		}
		for range 2 { // asking twice queues nothing twice
			got, err := b.control.RestoreStorage(ctx, b.me)
			if err != nil || got != (domain.Amount{Blobs: 4, Bytes: 8}) {
				b.Fatalf("queued %+v, %v", got, err)
			}
		}
		b.hides("3")
		if key, _, ok := b.registry.transfers.next(); !ok || key != b.target.key(sum("3")) {
			b.Errorf("%s goes before what was pulled", key.Digest)
		}
		b.hides("3")
		remote.gets.Store(0)
		b.transfer()
		b.until("restored", func() bool { got, err := b.control.RestoreStorage(ctx, b.me); return err == nil && got.Blobs == 0 })
		b.hydrated()
		for _, c := range contents {
			must(b.T, b.read(c))
		}
		if s := b.status(); s.Incidents != 0 || s.Hydrations.Error != 0 {
			b.Errorf("status: %+v", s)
		}
	})
}
