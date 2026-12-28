// SPDX-License-Identifier: Apache-2.0

package blobs3

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Work-Fort/Factory/internal/domain"
)

var key = domain.RemoteKey{BlobKey: domain.BlobKey{NamespaceID: "ns_1", RepoID: "img_1", Digest: domain.Digest("sha256:" + strings.Repeat("a", 64))}}

func storeAt(t *testing.T, handler http.HandlerFunc) *Store {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	s, err := New(Config{Endpoint: server.URL, Region: "auto", Bucket: "images", AccessKeyID: "id", SecretKey: "s", PathStyle: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// TestCancelledPutLeavesNoParts, which would be stored and paid for unseen.
func TestCancelledPutLeavesNoParts(t *testing.T) {
	object := "blobs/ns_1/img_1/sha256/" + key.Digest.Hex()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var mu sync.Mutex
	open := false
	s := storeAt(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == "POST" && q.Has("uploads"):
			open = true
			_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><Bucket>images</Bucket><Key>`+object+`</Key><UploadId>u1</UploadId></InitiateMultipartUploadResult>`)
		case r.Method == "PUT" && q.Get("uploadId") == "u1":
			cancel()
		case r.Method == "GET" && q.Has("uploads"):
			out := `<ListMultipartUploadsResult><Bucket>images</Bucket><IsTruncated>false</IsTruncated>`
			if open {
				out += `<Upload><Key>` + object + `</Key><UploadId>u1</UploadId><Initiated>2026-01-01T00:00:00Z</Initiated></Upload>`
			}
			_, _ = io.WriteString(w, out+`</ListMultipartUploadsResult>`)
		case r.Method == "DELETE" && q.Get("uploadId") == "u1":
			open = false
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
	})
	body := bytes.NewReader(make([]byte, 2*singlePut))
	if err := s.Put(ctx, key, body.Size(), body); !errors.Is(err, context.Canceled) {
		t.Errorf("put: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if open {
		t.Error("the parts are still there")
	}
}

func TestGetTellsMissingFromAway(t *testing.T) {
	status := http.StatusNotFound
	s := storeAt(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err := s.Get(ctx, key); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("a missing object: %v", err)
	}
	status = http.StatusForbidden
	if _, err := s.Get(ctx, key); err == nil || errors.Is(err, domain.ErrNotFound) {
		t.Errorf("a refusal: %v", err)
	}
}

// TestObjectNames of the copies of one blob, which all are in its repository.
func TestObjectNames(t *testing.T) {
	var got string
	s := storeAt(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Method + " " + r.URL.Path
		w.WriteHeader(http.StatusNoContent)
	})
	plain := "/images/blobs/ns_1/img_1/sha256/" + key.Digest.Hex()
	for _, end := range []string{"", ".enc.0b6c1f0e-93a4-4b1e-8a55-1d0f6a1c2b3d", ".plain.0b6c1f0e-93a4-4b1e-8a55-1d0f6a1c2b3d"} {
		k := key
		k.Object = end
		if err := s.Delete(t.Context(), k); err != nil || got != "DELETE "+plain+end {
			t.Errorf("%q: %s, %v", end, got, err)
		}
	}
	got = ""
	for _, end := range []string{"/../x", ".enc.", ".enc.1", ".other.0b6c1f0e-93a4-4b1e-8a55-1d0f6a1c2b3d", "x"} {
		k := key
		k.Object = end
		if err := s.Delete(t.Context(), k); !errors.Is(err, domain.ErrInvalid) || got != "" {
			t.Errorf("%q: %s, %v", end, got, err)
		}
	}
}

// TestPutStreams a large object that can only be read once, as encrypted ones.
func TestPutStreams(t *testing.T) {
	var mu sync.Mutex
	parts := map[string]int64{}
	done := false
	s := storeAt(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == "POST" && q.Has("uploads"):
			_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><Bucket>images</Bucket><Key>k</Key><UploadId>u1</UploadId></InitiateMultipartUploadResult>`)
		case r.Method == "PUT" && q.Get("uploadId") == "u1":
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				t.Error(err)
			}
			n, err := strconv.ParseInt(r.Header.Get("X-Amz-Decoded-Content-Length"), 10, 64)
			if err != nil {
				n = r.ContentLength
			}
			parts[q.Get("partNumber")] = n
			w.Header().Set("ETag", `"e"`)
		case r.Method == "POST" && q.Get("uploadId") == "u1":
			done = true
			_, _ = io.WriteString(w, `<CompleteMultipartUploadResult><Bucket>images</Bucket><Key>k</Key><ETag>"e"</ETag></CompleteMultipartUploadResult>`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
	})
	const size = 2*singlePut + 12345
	k := key
	k.Object = ".enc.0b6c1f0e-93a4-4b1e-8a55-1d0f6a1c2b3d"
	if err := s.Put(t.Context(), k, size, struct{ io.Reader }{bytes.NewReader(make([]byte, size))}); err != nil {
		t.Fatal(err)
	}
	total := int64(0)
	for _, n := range parts {
		total += n
	}
	if !done || len(parts) != 3 || total != size {
		t.Errorf("parts %v, completed: %v", parts, done)
	}
}
