// SPDX-License-Identifier: Apache-2.0

package blobs3

import (
	"bytes"
	"context"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/minio/minio-go/v7"

	"github.com/Work-Fort/Factory/internal/domain"
)

// An upload waits as segments: objects that are named by the offset where they
// start. A multipart upload could not take chunks of any size, since its parts
// have a least size, and in some stores all the same one. What lies at or beyond
// the offset of the upload was never recorded, and doesn't count.

// segmentBytes is the largest segment, so also what an upload needs in memory.
const segmentBytes = 8 << 20

// segmentTimeout is how long one segment may take to be stored.
const segmentTimeout = 2 * time.Minute

var uploadRE = regexp.MustCompile(`^up_[a-f0-9-]{36}$`)

// uploadDir is what the names of all segments of an upload start with.
func (s *Store) uploadDir(u domain.Upload) (string, error) {
	if !uploadRE.MatchString(u.ID) {
		return "", fmt.Errorf("%w upload ID", domain.ErrInvalid)
	}
	dir, err := s.dir(uploads, u.NamespaceID, u.RepoID)
	return dir + u.ID + "/", err
}

// segmentName sorts by offset.
func segmentName(dir string, offset int64) string { return fmt.Sprintf("%s%020d", dir, offset) }

// Append implements domain.UploadStaging. What arrived is stored even if ctx ends
// because the client went away: then it can resume there.
func (s *Store) Append(ctx context.Context, u domain.Upload, r io.Reader) (int64, error) {
	dir, err := s.uploadDir(u)
	if err != nil {
		return 0, err
	}
	if u.Offset > 0 {
		_, err := s.client.StatObject(ctx, s.cfg.Bucket, segmentName(dir, 0), minio.StatObjectOptions{})
		if minio.ToErrorResponse(err).StatusCode == http.StatusNotFound {
			return 0, fmt.Errorf("the upload lost its data: %w", fs.ErrNotExist)
		}
		if err != nil {
			return 0, err
		}
	}
	var stored int64
	var segment bytes.Buffer
	for {
		segment.Reset()
		n, readErr := io.CopyN(&segment, r, segmentBytes)
		if n > 0 {
			if err := s.putSegment(ctx, segmentName(dir, u.Offset+stored), segment.Bytes()); err != nil {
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
	}
}

func (s *Store) putSegment(ctx context.Context, name string, content []byte) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), segmentTimeout)
	defer cancel()
	_, err := s.client.PutObject(ctx, s.cfg.Bucket, name, bytes.NewReader(content), int64(len(content)),
		minio.PutObjectOptions{ContentType: "application/octet-stream"})
	return err
}

// Discard implements domain.UploadStaging.
func (s *Store) Discard(ctx context.Context, u domain.Upload) error {
	dir, err := s.uploadDir(u)
	if err != nil {
		return err
	}
	return s.clear(ctx, dir)
}

type segment struct {
	name string
	size int64
}

// OpenUpload implements domain.RemoteStaging.
func (s *Store) OpenUpload(ctx context.Context, u domain.Upload) (io.ReadCloser, error) {
	dir, err := s.uploadDir(u)
	if err != nil {
		return nil, err
	}
	listing, cancel := context.WithCancel(ctx) // ends it when returning early
	defer cancel()
	var found []segment
	var end int64
	for o := range s.client.ListObjects(listing, s.cfg.Bucket, minio.ListObjectsOptions{Prefix: dir, Recursive: true}) {
		if o.Err != nil {
			return nil, o.Err
		}
		start, err := strconv.ParseInt(strings.TrimPrefix(o.Key, dir), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("an object among the uploads is none: %q", o.Key)
		}
		if start >= u.Offset || start != end {
			break // never recorded, or after a gap
		}
		found = append(found, segment{o.Key, o.Size})
		end += o.Size
	}
	if err := ctx.Err(); err != nil {
		return nil, err // the listing may just end then
	}
	if end != u.Offset {
		return nil, fmt.Errorf("the upload lost its data, %d of %d bytes are there: %w", end, u.Offset, fs.ErrNotExist)
	}
	return &joined{ctx: ctx, s: s, left: found}, nil
}

// joined reads segments one after the other.
type joined struct {
	ctx  context.Context
	s    *Store
	left []segment
	open io.ReadCloser // of the first of left, or nil
	read int64         // of that one
}

func (j *joined) Read(p []byte) (int, error) {
	for len(j.left) > 0 {
		if err := j.ctx.Err(); err != nil {
			return 0, err
		}
		if j.open == nil {
			o, err := j.s.client.GetObject(j.ctx, j.s.cfg.Bucket, j.left[0].name, minio.GetObjectOptions{})
			if err != nil {
				return 0, err
			}
			j.open, j.read = o, 0
		}
		n, err := j.open.Read(p)
		j.read += int64(n)
		if err == io.EOF {
			if j.read != j.left[0].size {
				return n, io.ErrUnexpectedEOF
			}
			j.left = j.left[1:]
			err = j.Close()
		}
		if n > 0 || err != nil {
			return n, err
		}
	}
	return 0, io.EOF
}

func (j *joined) Close() error {
	if j.open == nil {
		return nil
	}
	err := j.open.Close()
	j.open = nil
	return err
}

// join stores the segments of an upload as the object name, if they are the blob
// d. Their bytes are checked on the way, and there is no object unless all of them
// are right.
func (s *Store) join(ctx context.Context, u domain.Upload, d domain.Digest, name string) error {
	reading, cancel := context.WithCancel(ctx)
	content, err := s.OpenUpload(reading, u)
	if err != nil {
		cancel()
		return err
	}
	body := &verified{content: content, digest: d, hash: d.Hash(), left: u.Offset}
	defer body.end()
	defer cancel()                           // first, so that a read under way ends
	if u.Offset == 0 && !d.Fits(body.hash) { // nobody reads an empty body
		return domain.ErrDigestMismatch
	}
	// When ctx ends, reading fails. The client still needs a context then, to
	// drop the parts that it has sent.
	_, err = s.client.PutObject(context.WithoutCancel(ctx), s.cfg.Bucket, name, body, u.Offset,
		minio.PutObjectOptions{ContentType: "application/octet-stream"})
	if err != nil && body.mismatched() {
		return domain.ErrDigestMismatch // whatever the client made of it
	}
	if err != nil {
		return fmt.Errorf("store blob: %w", err)
	}
	return nil
}

// verified holds the end of its content back unless that has the digest. An HTTP
// client may still read a body after it has failed, so there is a lock.
type verified struct {
	mu      sync.Mutex
	content io.ReadCloser // nil at the end
	digest  domain.Digest
	hash    hash.Hash
	left    int64
	wrong   bool
}

func (v *verified) Read(p []byte) (int, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.content == nil {
		return 0, io.ErrClosedPipe
	}
	n, err := v.content.Read(p)
	_, _ = v.hash.Write(p[:n]) // never fails
	v.left -= int64(n)
	if n > 0 && v.left <= 0 && (v.left < 0 || !v.digest.Fits(v.hash)) {
		v.wrong = true
	}
	if v.wrong {
		return 0, domain.ErrDigestMismatch
	}
	return n, err
}

func (v *verified) mismatched() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.wrong
}

func (v *verified) end() {
	v.mu.Lock()
	defer v.mu.Unlock()
	_ = v.content.Close() // it was only read
	v.content = nil
}
