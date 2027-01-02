// SPDX-License-Identifier: Apache-2.0

package sqlstore

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"time"

	"github.com/Work-Fort/Factory/internal/domain"
)

const (
	// chunkBytes is the size of every chunk of a content but the last, so also
	// what an upload or a download needs in memory. Chunks that are in the
	// database stay as they are, so it can't change.
	chunkBytes = 4 << 20
	// chunkTimeout is how long one chunk may take to be stored.
	chunkTimeout = 2 * time.Minute
	// purgeChunks is how many chunks are deleted in one step.
	purgeChunks = 32
)

// Contents keeps the bytes of blobs and unfinished uploads in the database.
//
// An upload writes its chunks under its own ID, and committing it only says that
// a blob has them: no bytes are copied, and neither are they for a mount. They go
// when neither an upload nor a blob has them any more.
type Contents struct{ s *Store }

var _ domain.DatabaseContent = Contents{}

// Contents returns the part of the store that keeps bytes.
func (s *Store) Contents() Contents { return Contents{s} }

// lastChunk is the index of the last chunk of size bytes, and the bytes in it.
func lastChunk(size int64) (index, length int64) {
	if size == 0 {
		return -1, 0
	}
	index = (size - 1) / chunkBytes
	return index, size - index*chunkBytes
}

// trim drops what lies beyond the offset of an upload, which was never recorded.
// It fails with fs.ErrNotExist if the bytes before that are gone, or are those of
// a blob already, which must not change.
func (q querier) trim(ctx context.Context, u domain.Upload) error {
	taken, err := q.exists(ctx, `SELECT content_id FROM stored_blobs WHERE content_id = ?`, u.ID)
	if err != nil {
		return err
	}
	if taken {
		return fmt.Errorf("the upload was committed already: %w", fs.ErrNotExist)
	}
	index, length := lastChunk(u.Offset)
	if index >= 0 {
		var there int64
		// Chunks are deleted from the last to the first, so this one is enough.
		err := q.row(ctx, `SELECT LENGTH(data) FROM content_chunks WHERE content_id = ? AND chunk_index = ?`, u.ID, index).Scan(&there)
		if errors.Is(err, sql.ErrNoRows) || err == nil && there < length {
			return fmt.Errorf("the upload lost its data: %w", fs.ErrNotExist)
		}
		if err != nil {
			return err
		}
		if there > length {
			if err := q.exec(ctx, `UPDATE content_chunks SET data = SUBSTR(data, 1, CAST(? AS INTEGER)) WHERE content_id = ? AND chunk_index = ?`,
				length, u.ID, index); err != nil {
				return err
			}
		}
	}
	return q.exec(ctx, `DELETE FROM content_chunks WHERE content_id = ? AND chunk_index > ?`, u.ID, index)
}

// Append implements domain.UploadStaging. What arrived is stored even if ctx ends
// because the client went away: then it can resume there.
func (c Contents) Append(ctx context.Context, u domain.Upload, r io.Reader) (int64, error) {
	var chunk bytes.Buffer
	index, length := lastChunk(u.Offset)
	if index < 0 || length == chunkBytes {
		index++
		length = 0
	}
	err := c.s.txShared(ctx, func(q querier) error {
		if err := q.trim(ctx, u); err != nil || length == 0 {
			return err
		}
		var begun []byte
		err := q.row(ctx, `SELECT data FROM content_chunks WHERE content_id = ? AND chunk_index = ?`, u.ID, index).Scan(&begun)
		_, _ = chunk.Write(begun) // never fails
		return err
	})
	if err != nil {
		return 0, err
	}
	var stored int64
	for {
		n, readErr := io.CopyN(&chunk, r, chunkBytes-int64(chunk.Len()))
		if n > 0 {
			if err := c.put(ctx, u.ID, index, chunk.Bytes()); err != nil {
				return stored, fmt.Errorf("store a part of the upload: %w", err)
			}
			stored += n
		}
		if readErr == io.EOF {
			return stored, nil
		}
		if readErr != nil {
			return stored, readErr
		}
		index++
		chunk.Reset()
	}
}

func (c Contents) put(ctx context.Context, id string, index int64, data []byte) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), chunkTimeout)
	defer cancel()
	return c.s.txShared(ctx, func(q querier) error {
		return q.exec(ctx, `INSERT INTO content_chunks (content_id, chunk_index, data) VALUES (?, ?, ?)
			ON CONFLICT (content_id, chunk_index) DO UPDATE SET data = excluded.data`, id, index, data)
	})
}

// Discard implements domain.UploadStaging. What a blob has stays.
func (c Contents) Discard(ctx context.Context, u domain.Upload) error { return c.purge(ctx, u.ID) }

// purge deletes a content unless a blob has it. Nothing can take one that no blob
// has but its own upload, so it is enough to look once. It goes in steps, so that
// nobody waits long, and from the end: see trim.
func (c Contents) purge(ctx context.Context, id string) error {
	taken, err := c.s.reader().exists(ctx, `SELECT content_id FROM stored_blobs WHERE content_id = ?`, id)
	if err != nil || taken {
		return err
	}
	var last int64
	if err := c.s.reader().row(ctx, `SELECT COALESCE(MAX(chunk_index), -1) FROM content_chunks WHERE content_id = ?`, id).Scan(&last); err != nil {
		return err
	}
	for ; last >= 0; last -= purgeChunks {
		if err := c.s.txShared(ctx, func(q querier) error {
			return q.exec(ctx, `DELETE FROM content_chunks WHERE content_id = ? AND chunk_index > ?`, id, last-purgeChunks)
		}); err != nil {
			return err
		}
	}
	return nil
}

// Commit implements domain.BlobCommitter. If the upload was committed before, and
// the process ended before anyone knew, that is fine.
func (c Contents) Commit(ctx context.Context, u domain.Upload, key domain.BlobKey) error {
	if _, err := domain.ParseDigest(string(key.Digest)); err != nil {
		return err
	}
	err := c.s.txShared(ctx, func(q querier) error { return q.trim(ctx, u) })
	if errors.Is(err, fs.ErrNotExist) {
		return c.committed(ctx, u, key)
	}
	if err != nil {
		return err
	}
	if err := verify(&reader{ctx: ctx, size: u.Offset, chunk: c.ofContent(u.ID)}, key.Digest); err != nil {
		return err
	}
	replaced := ""
	err = c.s.tx(ctx, func(q querier) error {
		err := q.row(ctx, `SELECT content_id FROM stored_blobs WHERE repo_id = ? AND digest = ?`, key.RepoID, key.Digest).Scan(&replaced)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		return q.exec(ctx, `INSERT INTO stored_blobs (repo_id, digest, namespace_id, content_id, size, stored_at) VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (repo_id, digest) DO UPDATE SET content_id = excluded.content_id, size = excluded.size, stored_at = excluded.stored_at`,
			key.RepoID, key.Digest, key.NamespaceID, u.ID, u.Offset, now())
	})
	if err != nil || replaced == "" {
		return err
	}
	// The blob is there: what can't be deleted now, Sweep finds.
	_ = c.purge(ctx, replaced)
	return nil
}

// committed fails with fs.ErrNotExist unless the blob is there, as large as the
// upload.
func (c Contents) committed(ctx context.Context, u domain.Upload, key domain.BlobKey) error {
	content, err := c.open(ctx, key)
	if err != nil {
		return err
	}
	err = verify(content, key.Digest)
	if content.size != u.Offset || errors.Is(err, domain.ErrDigestMismatch) {
		return fmt.Errorf("the upload lost its data: %w", fs.ErrNotExist)
	}
	return err
}

func verify(r io.Reader, d domain.Digest) error {
	hash := d.Hash()
	if _, err := io.Copy(hash, r); err != nil {
		return err
	}
	if !d.Fits(hash) {
		return domain.ErrDigestMismatch
	}
	return nil
}

// Copy implements domain.BlobContent. Contents never change, so both blobs can
// have the same.
func (c Contents) Copy(ctx context.Context, from, to domain.BlobKey) error {
	return c.s.tx(ctx, func(q querier) error {
		found, err := q.exists(ctx, `SELECT digest FROM stored_blobs WHERE repo_id = ? AND digest = ?`, from.RepoID, from.Digest)
		if err != nil {
			return err
		}
		if !found {
			return missing(from)
		}
		return q.exec(ctx, `INSERT INTO stored_blobs (repo_id, digest, namespace_id, content_id, size, stored_at)
			SELECT CAST(? AS TEXT), digest, CAST(? AS TEXT), content_id, size, CAST(? AS BIGINT) FROM stored_blobs WHERE repo_id = ? AND digest = ?
			ON CONFLICT DO NOTHING`, to.RepoID, to.NamespaceID, now(), from.RepoID, from.Digest)
	})
}

func missing(key domain.BlobKey) error {
	return fmt.Errorf("the database has no content for %s: %w", key.Digest, fs.ErrNotExist)
}

// Read implements domain.BlobContent.
func (c Contents) Read(ctx context.Context, key domain.BlobKey, limit int64) ([]byte, error) {
	content, err := c.open(ctx, key)
	if err != nil {
		return nil, err
	}
	if content.size > limit {
		return nil, domain.ErrTooLarge
	}
	return io.ReadAll(content)
}

// Delete implements domain.BlobContent.
func (c Contents) Delete(ctx context.Context, key domain.BlobKey) error {
	const which = ` FROM stored_blobs WHERE repo_id = ? AND digest = ?`
	var id string
	err := c.s.reader().row(ctx, `SELECT content_id`+which, key.RepoID, key.Digest).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := c.s.tx(ctx, func(q querier) error { return q.exec(ctx, `DELETE`+which, key.RepoID, key.Digest) }); err != nil {
		return err
	}
	return c.purge(ctx, id)
}

// DeleteRepository implements domain.BlobContent. The records of its uploads are
// gone by then, so Sweep finds their bytes too.
func (c Contents) DeleteRepository(ctx context.Context, _ domain.NamespaceID, repo domain.ImageRepoID) error {
	if err := c.s.tx(ctx, func(q querier) error {
		return q.exec(ctx, `DELETE FROM stored_blobs WHERE repo_id = ?`, repo)
	}); err != nil {
		return err
	}
	return c.Sweep(ctx)
}

// Sweep implements domain.DatabaseContent. An upload is on record before its first
// byte arrives and until a blob has them, so it can't lose any here.
func (c Contents) Sweep(ctx context.Context) error {
	lost, err := all(ctx, c.s.reader(), scanString, `SELECT c.content_id FROM content_chunks c WHERE c.chunk_index = 0
		AND NOT EXISTS (SELECT 1 FROM uploads u WHERE u.id = c.content_id)
		AND NOT EXISTS (SELECT 1 FROM stored_blobs b WHERE b.content_id = c.content_id)`)
	for _, id := range lost {
		err = errors.Join(err, c.purge(ctx, id))
	}
	return err
}

// Walk implements domain.ServedContent.
func (c Contents) Walk(ctx context.Context, fn func(domain.BlobKey, time.Time) error) error {
	type stored struct {
		key domain.BlobKey
		at  int64
	}
	blobs, err := all(ctx, c.s.reader(), func(scan func(...any) error) (b stored, err error) {
		return b, scan(&b.key.NamespaceID, &b.key.RepoID, &b.key.Digest, &b.at)
	}, `SELECT namespace_id, repo_id, digest, stored_at FROM stored_blobs`)
	if err != nil {
		return err
	}
	for _, b := range blobs {
		if err := fn(b.key, at(b.at)); err != nil {
			return err
		}
	}
	return nil
}

// Open implements domain.BlobOpener.
func (c Contents) Open(ctx context.Context, key domain.BlobKey) (io.ReadSeekCloser, error) {
	r, err := c.open(ctx, key)
	if err != nil {
		return nil, err
	}
	return r, nil
}

func (c Contents) open(ctx context.Context, key domain.BlobKey) (*reader, error) {
	r := &reader{ctx: ctx, chunk: c.ofBlob(key)}
	err := c.s.reader().row(ctx, `SELECT size FROM stored_blobs WHERE repo_id = ? AND digest = ?`, key.RepoID, key.Digest).Scan(&r.size)
	if errors.Is(err, sql.ErrNoRows) {
		err = missing(key)
	}
	return r, err
}

func (c Contents) ofContent(id string) func(context.Context, int64) *sql.Row {
	return func(ctx context.Context, index int64) *sql.Row {
		return c.s.reader().row(ctx, `SELECT data FROM content_chunks WHERE content_id = ? AND chunk_index = ?`, id, index)
	}
}

// ofBlob looks the content up for each chunk, since pushing the blob again gives it
// another. That has the same bytes in the same chunks.
func (c Contents) ofBlob(key domain.BlobKey) func(context.Context, int64) *sql.Row {
	return func(ctx context.Context, index int64) *sql.Row {
		return c.s.reader().row(ctx, `SELECT c.data FROM stored_blobs b JOIN content_chunks c ON c.content_id = b.content_id
			WHERE b.repo_id = ? AND b.digest = ? AND c.chunk_index = ?`, key.RepoID, key.Digest, index)
	}
}

// reader reads size bytes, one chunk at a time. Between two of them it holds no
// connection, however slow its client is.
type reader struct {
	ctx   context.Context
	size  int64
	chunk func(ctx context.Context, index int64) *sql.Row

	offset int64
	have   []byte // the chunk index, or nil
	index  int64
}

func (r *reader) Read(p []byte) (int, error) {
	if r.offset >= r.size {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	if index := r.offset / chunkBytes; r.have == nil || r.index != index {
		r.have = nil // it isn't needed while the next one comes
		var data []byte
		err := r.chunk(r.ctx, index).Scan(&data)
		if errors.Is(err, sql.ErrNoRows) || err == nil && int64(len(data)) != min(chunkBytes, r.size-index*chunkBytes) {
			return 0, fmt.Errorf("the database lost chunk %d of the content: %w", index, io.ErrUnexpectedEOF)
		}
		if err != nil {
			return 0, err
		}
		r.have, r.index = data, index
	}
	n := copy(p, r.have[r.offset-r.index*chunkBytes:])
	r.offset += int64(n)
	return n, nil
}

func (r *reader) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		offset += r.offset
	case io.SeekEnd:
		offset += r.size
	}
	if offset < 0 {
		return 0, errors.New("seek before the start of a blob")
	}
	r.offset = offset
	return offset, nil
}

func (r *reader) Close() error { return nil }
