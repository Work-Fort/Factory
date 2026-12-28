// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Factory/internal/config"
	"github.com/Work-Fort/Factory/internal/domain"
	"github.com/Work-Fort/Factory/internal/infra/dbtest"
)

// s3For configures s as the object storage of a daemon.
func s3For(t *testing.T, s *objectStore) config.S3 {
	t.Helper()
	secret := filepath.Join(t.TempDir(), "secret")
	must(t, os.WriteFile(secret, []byte("s3secret\n"), 0o600))
	return config.S3{Endpoint: s.URL, PublicEndpoint: strings.Replace(s.URL, "127.0.0.1", "localhost", 1), Region: "auto",
		Bucket: "images", AccessKeyID: "id", SecretKeyFile: secret, PathStyle: true}
}

// metric reads a series of /metrics.
func (f *factory) metric(series string) float64 {
	f.Helper()
	m := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(series) + ` (\S+)$`).FindSubmatch(f.v2("GET", "/metrics", "", nil, nil).body)
	if m == nil {
		f.Fatalf("no metric %s", series)
	}
	v, err := strconv.ParseFloat(string(m[1]), 64)
	must(f.T, err)
	return v
}

func (f *factory) until(what string, ok func() bool) {
	f.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			f.Fatal("never happened: " + what)
		}
	}
}

func (f *factory) replicated() {
	f.Helper()
	f.until("replicated", func() bool { return f.metric("factory_blob_replication_pending_blobs") == 0 })
}

func (f *factory) blobFile(ns, repo, digest string) string {
	hash := strings.TrimPrefix(digest, "sha256:")
	return filepath.Join(f.cfg.DataDir, "blobs", ns, repo, "sha256", hash[:2], hash)
}

func TestDualStorage(t *testing.T) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, db string) {
		store := newObjectStore(t)
		cfg, i := configFor(t, db)
		cfg.S3 = s3For(t, store)
		f := start(t, cfg, i)
		if mode := f.api(200, f.admin(), "GET", "/settings", nil)["storage_mode"]; mode != "s3" {
			t.Fatalf("the first mode with object storage is %v", mode)
		}
		s := f.api(200, f.admin(), "PATCH", "/settings", obj{"storage_mode": "dual"})
		if s["storage_mode"] != "dual" || s["replication_concurrency"] != 4.0 || s["hydration_concurrency"] != 4.0 || s["replication_stall_age_seconds"] != 1800.0 {
			t.Fatalf("settings: %v", s)
		}
		for name, bad := range map[string][]any{"storage_mode": {"", "both"}, "replication_concurrency": {0, 33}, "hydration_concurrency": {0, 33},
			"replication_stall_age_seconds": {59}} {
			for _, v := range bad {
				f.api(400, f.admin(), "PATCH", "/settings", obj{name: v})
			}
		}
		ns := f.namespace("a", "")
		x := f.repository(ns, "x")
		token := f.login(f.robot(ns, "read", "write", "admin"), "repository:a/x:pull,push,delete")

		// A push is done when the disk has it, however slow the object storage is.
		hold := make(chan struct{})
		slow := func(r *http.Request) int {
			if r.Method == "PUT" {
				select {
				case <-hold:
				case <-r.Context().Done():
				}
			}
			return 0
		}
		store.before.Store(&slow)
		blob := []byte("bytes for both")
		d := f.pushBlob("a/x", token, blob)
		if n, size := f.metric("factory_blob_replication_pending_blobs"), f.metric("factory_blob_replication_pending_bytes"); n != 1 || size != float64(len(blob)) {
			t.Errorf("%v blobs of %v bytes wait", n, size)
		}
		if len(store.names()) != 0 || f.metric("factory_blob_replication_stalled") != 0 {
			t.Error("it can't be there yet")
		}
		f.want(f.v2("GET", "/v1/health", "", nil, nil), 200)
		f.api(409, f.admin(), "PATCH", "/settings", obj{"storage_mode": "s3"})
		close(hold)
		f.replicated()
		object := "/images/blobs/" + ns + "/" + x + "/sha256/" + strings.TrimPrefix(d, "sha256:")
		if got := store.names(); !slices.Equal(got, []string{object}) {
			t.Fatalf("objects: %v", got)
		}
		// It leaves the backlog just before it is counted.
		f.until("counted", func() bool { return f.metric(`factory_blob_replication_total{result="ok"}`) == 1 })
		if age := f.metric("factory_blob_replication_oldest_age_seconds"); age != 0 {
			t.Errorf("the oldest of no blobs waits for %v s", age)
		}

		pull := func() response { return f.v2("GET", "/v2/a/x/blobs/"+d, token, nil, nil) }
		if res := f.want(pull(), 200); !bytes.Equal(res.body, blob) {
			t.Errorf("pulled %q", res.body)
		}
		file := f.blobFile(ns, x, d)
		must(t, os.Remove(file))
		f.want(f.v2("GET", "/v2/a/x/blobs/"+d, "", nil, nil), 401) // no link without a token
		res := f.want(pull(), 307)
		link := res.header.Get("Location")
		if !strings.HasPrefix(link, cfg.S3.PublicEndpoint+object+"?") || !strings.Contains(link, "X-Amz-Signature=") || len(res.body) != 0 {
			t.Errorf("not a signed link: %s", link)
		}
		if got := f.want(f.v2("GET", link, "", nil, nil), 200); !bytes.Equal(got.body, blob) {
			t.Errorf("the link gives %q", got.body)
		}
		f.until("fetched", func() bool { return f.metric(`factory_blob_hydration_total{result="ok"}`) == 1 })
		if res := f.want(pull(), 200); !bytes.Equal(res.body, blob) {
			t.Errorf("pulled %q", res.body)
		}

		// A blob that was never replicated and is gone is an error, and no link.
		refuse := func(r *http.Request) int {
			if r.Method == "PUT" || r.Method == "DELETE" {
				return http.StatusForbidden
			}
			return 0
		}
		store.before.Store(&refuse)
		lost := f.pushBlob("a/x", token, []byte("lost"))
		must(t, os.Remove(f.blobFile(ns, x, lost)))
		f.want(f.v2("GET", "/v2/a/x/blobs/"+lost, token, nil, nil), 500)
		if f.metric("factory_blob_durability_incidents_total") < 1 {
			t.Error("the loss wasn't counted")
		}
		f.until("a failure", func() bool { return f.metric(`factory_blob_replication_total{result="error"}`) > 0 })

		// Deleted while object storage refuses, it goes at the next start.
		f.want(f.v2("DELETE", "/v2/a/x/blobs/"+d, token, nil, nil), 202)
		f.want(f.v2("DELETE", "/v2/a/x/blobs/"+lost, token, nil, nil), 202)
		f.want(pull(), 404)
		if got := store.names(); len(got) != 1 {
			t.Errorf("objects: %v", got)
		}
		store.before.Store(nil)
		f.stop()
		f.start()
		f.until("deleted", func() bool { return len(store.names()) == 0 })

		// Caught up, the disk can be left.
		token = f.login(f.robot(ns, "read", "write"), "repository:a/x:pull,push")
		m := f.image("a/x", token, domain.MediaOCIManifest, "arm64")
		f.pushManifest("a/x", "v1", token, domain.MediaOCIManifest, m)
		f.replicated()
		f.api(200, f.admin(), "PATCH", "/settings", obj{"storage_mode": "s3"})
		f.want(f.v2("GET", "/v2/a/x/blobs/"+digestOf([]byte("layer arm64")), token, nil, nil), 307)
		f.api(204, f.admin(), "DELETE", "/repositories/"+x, nil)
		if got := store.names(); len(got) != 0 {
			t.Errorf("objects after the repository: %v", got)
		}
		if _, err := os.Stat(filepath.Join(cfg.DataDir, "blobs", ns, x)); !os.IsNotExist(err) {
			t.Errorf("files after the repository: %v", err)
		}
		if len(store.leaked) != 0 {
			t.Errorf("the storage got registry credentials: %v", store.leaked)
		}
	})
}

// TestObjectStorageIsAddedLater to a registry that has only used its disk.
func TestObjectStorageIsAddedLater(t *testing.T) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, db string) {
		cfg, i := configFor(t, db)
		f := start(t, cfg, i)
		f.api(400, f.admin(), "PATCH", "/settings", obj{"storage_mode": "dual"})
		ns := f.namespace("a", "")
		f.repository(ns, "x")
		token := f.login(f.robot(ns, "read", "write"), "repository:a/x:pull,push")
		large := bytes.Repeat([]byte("0123456789abcdef"), 1<<16)
		d := f.pushBlob("a/x", token, large)
		f.pushBlob("a/x", token, nil)
		f.stop()

		store := newObjectStore(t)
		cfg.S3 = s3For(t, store)
		f.start()
		if mode := f.api(200, f.admin(), "GET", "/settings", nil)["storage_mode"]; mode != "local" {
			t.Fatalf("the mode became %v", mode)
		}
		f.want(f.v2("GET", "/v2/a/x/blobs/"+d, token, nil, nil), 200)
		f.api(409, f.admin(), "PATCH", "/settings", obj{"storage_mode": "s3"})
		f.api(200, f.admin(), "PATCH", "/settings", obj{"storage_mode": "dual"})
		f.replicated()
		if n := len(store.names()); n != 2 {
			t.Fatalf("%d objects", n)
		}
		f.api(200, f.admin(), "PATCH", "/settings", obj{"storage_mode": "s3"})
		res := f.want(f.v2("GET", "/v2/a/x/blobs/"+d, token, nil, nil), 307)
		if got := f.want(f.v2("GET", res.header.Get("Location"), "", nil, nil), 200); !bytes.Equal(got.body, large) {
			t.Errorf("the link gives %d bytes", len(got.body))
		}
	})
}
