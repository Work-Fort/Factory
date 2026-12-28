// SPDX-License-Identifier: Apache-2.0

// Package blobfs keeps blobs and unfinished uploads in a directory. Every path
// is made of immutable IDs and a digest, and os.Root keeps all of them, links
// included, below the directory.
package blobfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/Work-Fort/Factory/internal/domain"
)

// Store implements the content ports on local storage.
type Store struct{ root *os.Root }

var (
	_ domain.UploadStaging = (*Store)(nil)
	_ domain.LocalContent  = (*Store)(nil)
)

// Open opens the directory dir, creating it if needed.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create data directory: %w", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open data directory: %w", err)
	}
	// What was staged when the last process ended is worth nothing.
	if err := root.RemoveAll(staged); err != nil {
		return nil, errors.Join(fmt.Errorf("clean data directory: %w", err), root.Close())
	}
	return &Store{root}, nil
}

// Close releases the directory.
func (s *Store) Close() error { return s.root.Close() }

var idRE = regexp.MustCompile(`^[a-z]+_[a-f0-9-]{36}$`)

func join(area string, ids ...string) (string, error) {
	for _, id := range ids {
		if !idRE.MatchString(id) {
			return "", fmt.Errorf("%w storage ID %q", domain.ErrInvalid, id)
		}
	}
	return path.Join(append([]string{area}, ids...)...), nil
}

func uploadPath(u domain.Upload) (string, error) {
	return join("uploads", string(u.NamespaceID), string(u.RepoID), u.ID)
}

func blobPath(k domain.BlobKey) (string, error) {
	d, err := domain.ParseDigest(string(k.Digest))
	if err != nil {
		return "", err
	}
	dir, err := join("blobs", string(k.NamespaceID), string(k.RepoID))
	return path.Join(dir, d.Algorithm(), d.Hex()[:2], d.Hex()), err
}

// contextReader stops reading when ctx ends.
type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

// Append implements domain.UploadStaging.
func (s *Store) Append(ctx context.Context, u domain.Upload, r io.Reader) (n int64, err error) {
	name, err := uploadPath(u)
	if err != nil {
		return 0, err
	}
	if err := s.root.MkdirAll(path.Dir(name), 0o700); err != nil {
		return 0, err
	}
	flags := os.O_WRONLY
	if u.Offset == 0 { // or the file must be there
		flags |= os.O_CREATE
	}
	f, err := s.root.OpenFile(name, flags, 0o600)
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	// What lies beyond the offset was never recorded: a crash left it.
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if info.Size() < u.Offset {
		return 0, fmt.Errorf("the upload lost data: %d of %d bytes are there", info.Size(), u.Offset)
	}
	if err := f.Truncate(u.Offset); err != nil {
		return 0, err
	}
	if _, err := f.Seek(u.Offset, io.SeekStart); err != nil {
		return 0, err
	}
	return io.Copy(f, contextReader{ctx, r})
}

// Discard implements domain.UploadStaging.
func (s *Store) Discard(_ context.Context, u domain.Upload) error {
	name, err := uploadPath(u)
	if err != nil {
		return err
	}
	return ignoreMissing(s.root.Remove(name))
}

func ignoreMissing(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// OpenVerified opens a complete upload whose content has the digest d. An
// upload without any bytes has no file yet, and gets one.
func (s *Store) OpenVerified(ctx context.Context, u domain.Upload, d domain.Digest) (_ *os.File, err error) {
	name, err := uploadPath(u)
	if err != nil {
		return nil, err
	}
	if u.Offset == 0 {
		if _, err := s.Append(ctx, u, eof{}); err != nil {
			return nil, err
		}
	}
	f, err := s.root.OpenFile(name, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = f.Close() // err says what went wrong
		}
	}()
	if err := f.Truncate(u.Offset); err != nil {
		return nil, err
	}
	hash := d.Hash()
	n, err := io.Copy(hash, contextReader{ctx, f})
	if err != nil {
		return nil, err
	}
	if n != u.Offset || !d.Fits(hash) {
		return nil, domain.ErrDigestMismatch
	}
	_, err = f.Seek(0, io.SeekStart)
	return f, err
}

type eof struct{}

func (eof) Read([]byte) (int, error) { return 0, io.EOF }

// Commit implements domain.BlobContent. If the upload is gone because it was
// committed before, and the process ended before anyone knew, that is fine.
func (s *Store) Commit(ctx context.Context, u domain.Upload, key domain.BlobKey) error {
	to, err := blobPath(key)
	if err != nil {
		return err
	}
	f, err := s.OpenVerified(ctx, u, key.Digest)
	if errors.Is(err, fs.ErrNotExist) {
		if err := s.verify(ctx, to, key.Digest, u.Offset); err != nil {
			return err
		}
		return s.syncAbove(to)
	}
	if err != nil {
		return err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	from, err := uploadPath(u)
	if err != nil {
		return err
	}
	if err := s.root.MkdirAll(path.Dir(to), 0o700); err != nil {
		return err
	}
	if err := s.root.Rename(from, to); err != nil {
		return err
	}
	return s.syncAbove(to)
}

// verify fails with fs.ErrNotExist unless the file is all of the blob d.
func (s *Store) verify(ctx context.Context, name string, d domain.Digest, size int64) (err error) {
	f, err := s.root.Open(name)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	hash := d.Hash()
	n, err := io.Copy(hash, contextReader{ctx, f})
	if err == nil && (n != size || !d.Fits(hash)) {
		err = fmt.Errorf("the upload lost its data: %w", fs.ErrNotExist)
	}
	return err
}

// syncAbove makes a new name last through a power cut, with the directories
// that may have been made for it.
func (s *Store) syncAbove(name string) error {
	for dir := path.Dir(name); ; dir = path.Dir(dir) {
		d, err := s.root.Open(dir)
		if err != nil {
			return err
		}
		if err := errors.Join(d.Sync(), d.Close()); err != nil {
			return err
		}
		if dir == "." {
			return nil
		}
	}
}

// Copy implements domain.BlobContent. Blobs never change, so a link will do.
func (s *Store) Copy(_ context.Context, from, to domain.BlobKey) error {
	source, err := blobPath(from)
	if err != nil {
		return err
	}
	target, err := blobPath(to)
	if err != nil {
		return err
	}
	if err := s.root.MkdirAll(path.Dir(target), 0o700); err != nil {
		return err
	}
	if err := s.root.Link(source, target); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return s.syncAbove(target)
}

// Read implements domain.BlobContent.
func (s *Store) Read(ctx context.Context, key domain.BlobKey, limit int64) (_ []byte, err error) {
	f, err := s.Open(ctx, key)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	body, err := io.ReadAll(io.LimitReader(contextReader{ctx, f}, limit+1))
	if err == nil && int64(len(body)) > limit {
		err = domain.ErrTooLarge
	}
	return body, err
}

// Delete implements domain.BlobContent.
func (s *Store) Delete(_ context.Context, key domain.BlobKey) error {
	name, err := blobPath(key)
	if err != nil {
		return err
	}
	return ignoreMissing(s.root.Remove(name))
}

// DeleteRepository implements domain.BlobContent.
func (s *Store) DeleteRepository(_ context.Context, ns domain.NamespaceID, repo domain.ImageRepoID) error {
	var errs []error
	for _, area := range []string{"blobs", "uploads", staged} {
		dir, err := join(area, string(ns), string(repo))
		if err != nil {
			return err
		}
		errs = append(errs, s.root.RemoveAll(dir))
	}
	return errors.Join(errs...)
}

// Open implements domain.BlobOpener.
func (s *Store) Open(_ context.Context, key domain.BlobKey) (io.ReadSeekCloser, error) {
	name, err := blobPath(key)
	if err != nil {
		return nil, err
	}
	f, err := s.root.Open(name)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// staged is the area for blobs that are being fetched.
const staged = "staged"

type stagedBlob struct {
	store    *Store
	from, to string
}

// Stage implements domain.LocalContent. A blob is staged once at a time.
func (s *Store) Stage(ctx context.Context, key domain.BlobKey, size int64, r io.Reader) (_ domain.StagedBlob, err error) {
	to, err := blobPath(key)
	if err != nil {
		return nil, err
	}
	dir, err := join(staged, string(key.NamespaceID), string(key.RepoID))
	if err != nil {
		return nil, err
	}
	if err := s.root.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	out := stagedBlob{s, path.Join(dir, key.Digest.Algorithm()+"-"+key.Digest.Hex()), to}
	f, err := s.root.OpenFile(out.from, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	hash := key.Digest.Hash()
	n, err := io.Copy(io.MultiWriter(f, hash), contextReader{ctx, io.LimitReader(r, size+1)})
	if err == nil && (n != size || !key.Digest.Fits(hash)) {
		err = domain.ErrDigestMismatch
	}
	if err == nil {
		err = f.Sync()
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return nil, errors.Join(err, out.Discard())
	}
	return out, nil
}

// Publish implements domain.StagedBlob.
func (b stagedBlob) Publish() error {
	if err := b.store.root.MkdirAll(path.Dir(b.to), 0o700); err != nil {
		return err
	}
	if err := b.store.root.Rename(b.from, b.to); err != nil {
		return err
	}
	return b.store.syncAbove(b.to)
}

// Discard implements domain.StagedBlob.
func (b stagedBlob) Discard() error { return ignoreMissing(b.store.root.Remove(b.from)) }

// Walk implements domain.LocalContent.
func (s *Store) Walk(ctx context.Context, fn func(domain.BlobKey, time.Time) error) error {
	return fs.WalkDir(s.root.FS(), "blobs", func(name string, d fs.DirEntry, err error) error {
		if err == nil {
			err = ctx.Err()
		}
		if err != nil || d.IsDir() {
			return ignoreMissing(err) // it may go meanwhile
		}
		parts := strings.Split(name, "/") // blobs, namespace, repository, algorithm, start of the hash, hash
		if len(parts) != 6 {
			return nil
		}
		key := domain.BlobKey{NamespaceID: domain.NamespaceID(parts[1]), RepoID: domain.ImageRepoID(parts[2]), Digest: domain.Digest(parts[3] + ":" + parts[5])}
		if own, err := blobPath(key); err != nil || own != name {
			return nil // not a blob
		}
		info, err := d.Info()
		if err != nil {
			return ignoreMissing(err)
		}
		return fn(key, info.ModTime())
	})
}
