// SPDX-License-Identifier: Apache-2.0

package sqlstore_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"math/rand/v2"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/Work-Fort/Factory/internal/domain"
	"github.com/Work-Fort/Factory/internal/infra/sqlstore"
)

const chunk = 4 << 20

// noise returns n bytes that are the same for the same n only.
func noise(n int) []byte {
	out := make([]byte, n)
	_, _ = rand.NewChaCha8([32]byte{byte(n), byte(n >> 8), byte(n >> 16)}).Read(out) // never fails
	return out
}

func digestOf(b []byte) domain.Digest {
	sum := sha256.Sum256(b)
	return domain.Digest("sha256:" + hex.EncodeToString(sum[:]))
}

// contents is the store of a test, with a repository.
type contents struct {
	*testing.T
	sqlstore.Contents
	db   *sqlstore.Store
	repo domain.ImageRepository
}

func eachContents(t *testing.T, test func(c contents)) {
	contract(t, func(t *testing.T, s *sqlstore.Store) { test(contents{t, s.Contents(), s, repo(t, s, "a", "x")}) })
}

func (c contents) upload() domain.Upload {
	c.Helper()
	u, err := c.db.CreateUpload(c.Context(), domain.Upload{NamespaceID: c.repo.NamespaceID, RepoID: c.repo.ID, Principal: "user:a", Database: true})
	must(c.T, err)
	again, err := c.db.Upload(c.Context(), c.repo.ID, u.ID)
	must(c.T, err)
	if !again.Database || again.Remote {
		c.Fatalf("the upload came back as %+v", again)
	}
	return u
}

// add appends, and records it unless the process ends before.
func (c contents) add(u *domain.Upload, body []byte) {
	c.Helper()
	n, err := c.Append(c.Context(), *u, bytes.NewReader(body))
	must(c.T, err)
	if n != int64(len(body)) {
		c.Fatalf("stored %d of %d bytes", n, len(body))
	}
	u.Offset += n
}

func (c contents) key(body []byte) domain.BlobKey {
	return domain.BlobKey{NamespaceID: c.repo.NamespaceID, RepoID: c.repo.ID, Digest: digestOf(body)}
}

// push stores a blob, whose upload is no longer on record then.
func (c contents) push(body []byte) domain.BlobKey {
	c.Helper()
	u := c.upload()
	c.add(&u, body)
	must(c.T, c.Commit(c.Context(), u, c.key(body)))
	must(c.T, c.db.DeleteUpload(c.Context(), u.ID))
	return c.key(body)
}

func (c contents) has(key domain.BlobKey, body []byte) {
	c.Helper()
	got, err := c.Read(c.Context(), key, int64(len(body)))
	must(c.T, err)
	if !bytes.Equal(got, body) {
		c.Errorf("%d other bytes", len(got))
	}
}

func (c contents) lacks(key domain.BlobKey) {
	c.Helper()
	_, err := c.Open(c.Context(), key)
	want(c.T, err, fs.ErrNotExist)
	_, err = c.Read(c.Context(), key, 1)
	want(c.T, err, fs.ErrNotExist)
}

// chunks is how many there are of all contents.
func (c contents) chunks(n int) {
	c.Helper()
	if got := c.db.CountChunks(c.Context()); got != n {
		c.Errorf("%d chunks are there, not %d", got, n)
	}
}

func TestContentsOfAnySize(t *testing.T) {
	eachContents(t, func(c contents) {
		ctx := c.Context()
		total := 0
		for _, size := range []int{0, 1, chunk - 1, chunk, chunk + 1, 2*chunk + 7} {
			body := noise(size)
			c.has(c.push(body), body)
			total += (size + chunk - 1) / chunk
		}
		c.chunks(total)

		// In pieces that fit no chunk, and with a start that nobody recorded.
		body := noise(3*chunk + 100)
		u := c.upload()
		for at := 0; at < len(body); {
			next := min(at+chunk/2+12345, len(body))
			stray := u
			c.add(&stray, noise(chunk+99)) // the process ended before this was recorded
			c.add(&u, body[at:next])
			at = next
		}
		stray := u
		c.add(&stray, noise(chunk+99))
		must(t, c.Commit(ctx, u, c.key(body)))
		c.has(c.key(body), body)
		c.chunks(total + 4)
	})
}

func TestContentsSeek(t *testing.T) {
	eachContents(t, func(c contents) {
		body := noise(2*chunk + 1000)
		key := c.push(body)
		r, err := c.Open(c.Context(), key)
		must(t, err)
		defer r.Close() //nolint:errcheck // only read
		for _, part := range [][2]int{{0, 10}, {chunk - 5, 10}, {2 * chunk, 1000}, {5, 2 * chunk}, {2*chunk + 999, 1}} {
			if _, err := r.Seek(int64(part[0]), io.SeekStart); err != nil {
				t.Fatal(err)
			}
			got := make([]byte, part[1])
			if _, err := io.ReadFull(r, got); err != nil || !bytes.Equal(got, body[part[0]:part[0]+part[1]]) {
				t.Errorf("from %d: %v, or other bytes", part[0], err)
			}
		}
		if at, err := r.Seek(-1000, io.SeekEnd); err != nil || at != 2*chunk {
			t.Errorf("seeking from the end went to %d, %v", at, err)
		}
		if at, err := r.Seek(10, io.SeekCurrent); err != nil || at != 2*chunk+10 {
			t.Errorf("seeking further went to %d, %v", at, err)
		}
		if _, err := r.Seek(-1, io.SeekStart); err == nil {
			t.Error("went before the start")
		}
		if _, err := r.Seek(1, io.SeekEnd); err != nil {
			t.Error(err)
		}
		if n, err := r.Read(make([]byte, 1)); n != 0 || err != io.EOF {
			t.Errorf("beyond the end: %d, %v", n, err)
		}
		_, err = c.Read(c.Context(), key, int64(len(body)-1))
		want(t, err, domain.ErrTooLarge)

		// Pushed again while somebody reads, and then deleted.
		_, err = r.Seek(0, io.SeekStart)
		must(t, err)
		if _, err := io.ReadFull(r, make([]byte, 10)); err != nil {
			t.Fatal(err)
		}
		c.push(body)
		c.chunks(3)
		if rest, err := io.ReadAll(r); err != nil || !bytes.Equal(rest, body[10:]) {
			t.Errorf("the rest: %v, or other bytes", err)
		}
		_, err = r.Seek(0, io.SeekStart)
		must(t, err)
		must(t, c.Delete(c.Context(), key))
		if _, err := io.ReadAll(r); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("read a deleted blob: %v", err)
		}
	})
}

func TestContentsAreChecked(t *testing.T) {
	eachContents(t, func(c contents) {
		ctx := c.Context()
		u := c.upload()
		c.add(&u, []byte("evil"))
		want(t, c.Commit(ctx, u, c.key([]byte("good"))), domain.ErrDigestMismatch)
		c.lacks(c.key([]byte("good")))
		empty := c.upload()
		want(t, c.Commit(ctx, empty, c.key([]byte("good"))), domain.ErrDigestMismatch)

		// What arrived before the client went away is kept.
		gone, leave := context.WithCancel(ctx)
		cut := c.upload()
		body := noise(chunk + 50)
		n, err := c.Append(gone, cut, io.MultiReader(bytes.NewReader(body), iotest.ErrReader(io.ErrUnexpectedEOF)))
		if n != int64(len(body)) || !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("%d bytes, %v", n, err)
		}
		leave()
		cut.Offset = n
		must(t, c.Commit(ctx, cut, c.key(body)))
		c.has(c.key(body), body)

		// Bytes that are gone are not made up, and nothing is read then.
		must(t, c.Discard(ctx, u))
		rest := strings.NewReader("more")
		_, err = c.Append(ctx, u, rest)
		want(t, err, fs.ErrNotExist)
		if rest.Len() != 4 {
			t.Error("it read what it can't store")
		}
		want(t, c.Commit(ctx, u, c.key([]byte("evil"))), fs.ErrNotExist)
		must(t, c.Discard(ctx, u))
	})
}

// TestContentsAreCommittedOnce though the process may end before anyone knows.
func TestContentsAreCommittedOnce(t *testing.T) {
	eachContents(t, func(c contents) {
		ctx := c.Context()
		body := noise(chunk + 1)
		u := c.upload()
		c.add(&u, body)
		for range 2 {
			must(t, c.Commit(ctx, u, c.key(body)))
		}
		// It is the blob's now, so the upload can't change or delete it.
		_, err := c.Append(ctx, u, strings.NewReader("more"))
		want(t, err, fs.ErrNotExist)
		want(t, c.Commit(ctx, u, c.key([]byte("another"))), fs.ErrNotExist)
		must(t, c.Discard(ctx, u))
		must(t, c.Sweep(ctx))
		c.has(c.key(body), body)
		shorter := u
		shorter.Offset--
		want(t, c.Commit(ctx, shorter, c.key(body)), fs.ErrNotExist)

		var seen []domain.BlobKey
		must(t, c.Walk(ctx, func(key domain.BlobKey, at time.Time) error {
			if time.Since(at).Abs() > time.Minute {
				t.Errorf("stored at %v", at)
			}
			seen = append(seen, key)
			return nil
		}))
		if len(seen) != 1 || seen[0] != c.key(body) {
			t.Errorf("there are %v", seen)
		}
	})
}

// TestContentsAreShared by mounts, and go with the last blob that has them.
func TestContentsAreShared(t *testing.T) {
	eachContents(t, func(c contents) {
		ctx := c.Context()
		y, z := repo(t, c.db, "b", "y"), repo(t, c.db, "c", "z")
		body := noise(2*chunk + 1)
		first := c.push(body)
		in := func(r domain.ImageRepository) domain.BlobKey {
			return domain.BlobKey{NamespaceID: r.NamespaceID, RepoID: r.ID, Digest: first.Digest}
		}
		want(t, c.Copy(ctx, in(y), in(z)), fs.ErrNotExist)
		for range 2 {
			must(t, c.Copy(ctx, first, in(y)))
		}
		must(t, c.Copy(ctx, in(y), in(z)))
		c.chunks(3)

		must(t, c.Delete(ctx, first))
		must(t, c.Delete(ctx, first))
		c.lacks(first)
		c.has(in(y), body)
		must(t, c.DeleteRepository(ctx, y.NamespaceID, y.ID))
		c.lacks(in(y))
		c.has(in(z), body)
		// Pushed again, it has bytes of its own.
		c.push(body)
		c.chunks(6)
		must(t, c.Delete(ctx, in(z)))
		c.chunks(3)
		c.has(first, body)

		// The uploads of a deleted repository go too, and no others.
		u := c.upload()
		c.add(&u, noise(chunk+1))
		must(t, c.db.DeleteRepository(ctx, c.repo.ID))
		kept, err := c.db.CreateUpload(ctx, domain.Upload{NamespaceID: y.NamespaceID, RepoID: y.ID, Principal: "user:a", Database: true})
		must(t, err)
		c.add(&kept, []byte("kept"))
		c.chunks(6)
		must(t, c.DeleteRepository(ctx, c.repo.NamespaceID, c.repo.ID))
		c.chunks(1)
		must(t, c.Discard(ctx, kept))
		c.chunks(0)
	})
}

// TestTheDatabaseModeIsForAnEmptyRegistry since nothing moves bytes.
func TestTheDatabaseModeIsForAnEmptyRegistry(t *testing.T) {
	contract(t, func(t *testing.T, s *sqlstore.Store) {
		ctx := t.Context()
		r := repo(t, s, "a", "x")
		mode := func(m domain.StorageMode) error {
			set, err := s.Settings(ctx)
			must(t, err)
			set.StorageMode = m
			return s.SaveSettings(ctx, set)
		}
		must(t, mode(domain.StorageLocal))
		must(t, mode(domain.StorageDB))
		must(t, mode(domain.StorageS3))
		must(t, mode(domain.StorageLocal))
		must(t, addBlob(t, s, r.ID, domain.Blob{Digest: digest("a"), Size: 1}))
		want(t, mode(domain.StorageDB), domain.ErrInUse)
		must(t, s.DeleteBlob(ctx, r.ID, digest("a")))
		must(t, mode(domain.StorageDB))
		must(t, addBlob(t, s, r.ID, domain.Blob{Digest: digest("b"), Size: 1}))
		must(t, mode(domain.StorageDB))
		for _, m := range []domain.StorageMode{domain.StorageLocal, domain.StorageDual, domain.StorageS3} {
			want(t, mode(m), domain.ErrInUse)
		}
		set, err := s.Settings(ctx)
		must(t, err)
		if set.StorageMode != domain.StorageDB {
			t.Errorf("the mode is %q after it was refused to change", set.StorageMode)
		}
		b, err := s.Blob(ctx, r.ID, digest("b"))
		must(t, err)
		if n, err := s.Backlog(ctx); err != nil || n.Blobs != 0 || b.RemoteSynced() {
			t.Errorf("%+v waits for object storage: %v", n, err)
		}
	})
}
