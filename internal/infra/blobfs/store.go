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

	"github.com/Work-Fort/Factory/internal/domain"
)

// Store implements the content ports on local storage.
type Store struct{ root *os.Root }

var (
	_ domain.UploadStaging = (*Store)(nil)
	_ domain.BlobContent   = (*Store)(nil)
	_ domain.BlobOpener    = (*Store)(nil)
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
	f, err := s.root.OpenFile(name, os.O_CREATE|os.O_WRONLY, 0o600)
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

// Commit implements domain.BlobContent.
func (s *Store) Commit(ctx context.Context, u domain.Upload, key domain.BlobKey) error {
	to, err := blobPath(key)
	if err != nil {
		return err
	}
	f, err := s.OpenVerified(ctx, u, key.Digest)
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
	for _, area := range []string{"blobs", "uploads"} {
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
