// SPDX-License-Identifier: Apache-2.0

package blobs3

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/Work-Fort/Factory/internal/domain"
)

var up = domain.Upload{ID: "up_0b6c1f0e-93a4-4b1e-8a55-1d0f6a1c2b3d", NamespaceID: "ns_1", RepoID: "img_1", Remote: true}

const upDir = "/images/uploads/ns_1/img_1/up_0b6c1f0e-93a4-4b1e-8a55-1d0f6a1c2b3d/"

// bucket has the segments of uploads, by offset, and takes blobs in parts.
type bucket struct {
	mu       sync.Mutex
	segments map[string]int // their sizes: all bytes are 0
	open     bool           // a multipart upload
	done     bool
	part     func()
}

func (b *bucket) serve(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	size, err := strconv.Atoi(r.Header.Get("X-Amz-Decoded-Content-Length")) // of a body that is signed in chunks
	if err != nil {
		size = int(r.ContentLength)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	q := r.URL.Query()
	n, isSegment := b.segments[r.URL.Path]
	switch {
	case r.Method == "POST" && q.Has("uploads"):
		b.open = true
		_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><Bucket>images</Bucket><Key>k</Key><UploadId>u1</UploadId></InitiateMultipartUploadResult>`)
	case r.Method == "PUT" && q.Has("uploadId"):
		w.Header().Set("ETag", `"e"`)
		b.part()
	case r.Method == "POST" && q.Has("uploadId"):
		b.open, b.done = false, true
		_, _ = io.WriteString(w, `<CompleteMultipartUploadResult><Bucket>images</Bucket><Key>k</Key><ETag>"e"</ETag></CompleteMultipartUploadResult>`)
	case r.Method == "DELETE" && q.Has("uploadId"):
		b.open = false
		w.WriteHeader(http.StatusNoContent)
	case r.Method == "PUT":
		b.segments[r.URL.Path] = size
		w.Header().Set("ETag", `"e"`)
	case r.Method == "DELETE":
		delete(b.segments, r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	case q.Has("list-type"):
		var names []string
		for name := range b.segments {
			names = append(names, name)
		}
		slices.Sort(names)
		_, _ = io.WriteString(w, `<ListBucketResult><IsTruncated>false</IsTruncated>`)
		for _, name := range names {
			if key := strings.TrimPrefix(name, "/images/"); strings.HasPrefix(key, q.Get("prefix")) {
				_, _ = fmt.Fprintf(w, `<Contents><Key>%s</Key><Size>%d</Size></Contents>`, key, b.segments[name])
			}
		}
		_, _ = io.WriteString(w, `</ListBucketResult>`)
	case isSegment:
		w.Header().Set("ETag", `"e"`)
		w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
		w.Header().Set("Content-Length", fmt.Sprint(n))
		if r.Method == "GET" {
			_, _ = w.Write(make([]byte, n))
		}
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func zeros(n int64) domain.BlobKey {
	hash := domain.Digest("sha256:" + strings.Repeat("0", 64)).Hash()
	_, _ = hash.Write(make([]byte, n)) // never fails
	k := key.BlobKey
	k.Digest = domain.Digest(fmt.Sprintf("sha256:%x", hash.Sum(nil)))
	return k
}

// TestCommitInParts of a large upload leaves none behind, whatever happens.
func TestCommitInParts(t *testing.T) {
	const size = 2*singlePut + 5
	u := up
	u.Offset = size
	for name, c := range map[string]struct {
		key    domain.BlobKey
		cancel bool
		want   error
	}{
		"right":     {zeros(size), false, nil},
		"wrong":     {zeros(size - 1), false, domain.ErrDigestMismatch},
		"cancelled": {zeros(size), true, context.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			b := &bucket{segments: map[string]int{}, part: func() {
				if c.cancel {
					cancel()
				}
			}}
			s := storeAt(t, b.serve)
			start := u
			start.Offset = 0
			if n, err := s.Append(ctx, start, bytes.NewReader(make([]byte, size))); n != size || err != nil {
				t.Fatalf("append: %d, %v", n, err)
			}
			if n := len(b.segments); n != size/segmentBytes+1 || b.segments[upDir+fmt.Sprintf("%020d", segmentBytes)] != segmentBytes {
				t.Fatalf("segments: %v", b.segments)
			}
			if err := s.Commit(ctx, u, c.key); !errors.Is(err, c.want) {
				t.Errorf("commit: %v, want %v", err, c.want)
			}
			b.mu.Lock()
			defer b.mu.Unlock()
			if b.open || b.done != (c.want == nil) || (len(b.segments) == 0) != (c.want == nil) {
				t.Errorf("parts are left: %v, there is a blob: %v, segments: %v", b.open, b.done, b.segments)
			}
		})
	}
}

// TestUploadsThatLostData are not taken for shorter ones.
func TestUploadsThatLostData(t *testing.T) {
	segment := func(offset int) string { return upDir + fmt.Sprintf("%020d", offset) }
	u := up
	u.Offset = 10
	for _, segments := range []map[string]int{
		{}, {segment(0): 4}, {segment(4): 6}, {segment(0): 4, segment(5): 5}, {segment(0): 4, segment(10): 6},
	} {
		s := storeAt(t, (&bucket{segments: segments}).serve)
		if _, err := s.OpenUpload(t.Context(), u); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%v: %v", segments, err)
		}
	}
	s := storeAt(t, (&bucket{segments: map[string]int{}}).serve)
	body := strings.NewReader("more")
	if _, err := s.Append(t.Context(), u, body); !errors.Is(err, fs.ErrNotExist) || body.Len() != 4 {
		t.Errorf("append: %v, %d bytes are unread", err, body.Len())
	}
}

// TestUploadNames can't reach anything else.
func TestUploadNames(t *testing.T) {
	s := storeAt(t, func(_ http.ResponseWriter, r *http.Request) { t.Errorf("unexpected %s %s", r.Method, r.URL) })
	for _, id := range []string{"", "up_", "..", up.ID + "/x"} {
		u := up
		u.ID = id
		if err := s.Discard(t.Context(), u); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("%q: %v", id, err)
		}
	}
	u := up
	u.RepoID = ""
	if err := s.Discard(t.Context(), u); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("without a repository: %v", err)
	}
	u = up
	u.Remote = false
	if err := s.Commit(t.Context(), u, key.BlobKey); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("an upload on a disk that isn't there: %v", err)
	}
}
