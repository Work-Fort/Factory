// SPDX-License-Identifier: Apache-2.0

package blobs3

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Work-Fort/Factory/internal/domain"
)

var key = domain.BlobKey{NamespaceID: "ns_1", RepoID: "img_1", Digest: domain.Digest("sha256:" + strings.Repeat("a", 64))}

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
