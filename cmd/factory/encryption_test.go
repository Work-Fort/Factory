// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Factory/internal/config"
	"github.com/Work-Fort/Factory/internal/domain"
	"github.com/Work-Fort/Factory/internal/infra/dbtest"
)

func newKey(id string) string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails
	return id + ":" + base64.StdEncoding.EncodeToString(b) + "\n"
}

// refuses expects the daemon not to start.
func refuses(t *testing.T, cfg *config.Config, why string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if err := runDaemon(ctx, cfg, net.Listen); err == nil || !strings.Contains(err.Error(), why) {
		t.Fatalf("the daemon started, or ended with %v", err)
	}
}

func (s *objectStore) contains(what []byte) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, body := range s.objects {
		if bytes.Contains(body, what) {
			return true
		}
	}
	return false
}

// TestEncryptedBackup goes from a plain backup to an encrypted one, a new key, a
// lost disk, and back to plain.
func TestEncryptedBackup(t *testing.T) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, db string) {
		store := newObjectStore(t)
		cfg, i := configFor(t, db)
		cfg.S3 = s3For(t, store)
		ring := filepath.Join(t.TempDir(), "keys")
		first, second := newKey("2026-01"), newKey("2026-02")
		f := start(t, cfg, i)
		f.api(200, f.admin(), "PATCH", "/settings", obj{"storage_mode": "dual"})
		f.api(400, f.admin(), "PATCH", "/settings", obj{"encrypt_remote_blobs": true}) // there is no key
		ns := f.namespace("a", "")
		x := f.repository(ns, "x")
		robot := f.robot(ns, "read", "write", "admin")
		login := func() string { return f.login(robot, "repository:a/x:pull,push,delete") }
		token := login()
		status := func() obj { return f.api(200, f.admin(), "GET", "/storage/status", nil) }
		has := func(want obj) {
			t.Helper()
			got := status()
			for name, v := range want {
				if got[name] != v {
					t.Errorf("%s is %v, want %v", name, got[name], v)
				}
			}
		}
		pull := func(d string) response { return f.v2("GET", "/v2/a/x/blobs/"+d, token, nil, nil) }
		before := []byte("pushed before there was encryption")
		old := f.pushBlob("a/x", token, before)
		f.replicated()
		has(obj{"encrypt_remote_blobs": false, "encryption_configured": false, "active_key_id": "", "total_blobs": 1.0, "plaintext_remote_blobs": 1.0,
			"plaintext_remote_bytes": float64(len(before)), "encrypted_blobs": 0.0, "unsynced_blobs": 0.0})
		if !store.contains(before) {
			t.Fatal("the plain copy isn't there")
		}
		f.stop()

		must(t, os.WriteFile(ring, []byte("not a key"), 0o600))
		cfg.S3.EncryptionKeyFile = ring
		refuses(t, cfg, "s3-encryption-key-file")
		must(t, os.WriteFile(ring, []byte("# keys\n"+first), 0o600))
		must(t, os.Remove(f.blobFile(ns, x, old))) // the backup has the only copy
		f.start()
		token = login()
		if s := f.api(200, f.admin(), "PATCH", "/settings", obj{"encrypt_remote_blobs": true}); s["encrypt_remote_blobs"] != true {
			t.Fatalf("settings: %v", s)
		}
		f.until("encrypted", func() bool { return status()["encrypted_blobs"] == 1.0 })
		large := bytes.Repeat([]byte("0123456789abcdef"), 3<<14)
		d := f.pushBlob("a/x", token, large)
		m := f.image("a/x", token, domain.MediaOCIManifest, "arm64")
		image := f.pushManifest("a/x", "v1", token, domain.MediaOCIManifest, m)
		f.replicated()
		f.until("cleaned up", func() bool { return f.metric("factory_blob_plaintext_cleanup_pending") == 0 })
		has(obj{"active_key_id": "2026-01", "encryption_configured": true, "encrypt_remote_blobs": true, "total_blobs": 4.0, "encrypted_blobs": 4.0,
			"plaintext_remote_blobs": 0.0, "pending_plaintext_removals": 0.0, "failed_plaintext_removals": 0.0, "pending_blobs": 0.0, "stalled": false})
		if f.metric("factory_blob_remote_encrypted_blobs") != 4 || f.metric("factory_blob_remote_plaintext_blobs") != 0 {
			t.Error("the metrics say something else")
		}
		names := store.names()
		name := regexp.MustCompile(`^/images/blobs/` + ns + `/` + x + `/sha256/[a-f0-9]{64}\.enc\.[a-f0-9-]{36}$`)
		if len(names) != 4 || slices.ContainsFunc(names, func(n string) bool { return !name.MatchString(n) }) {
			t.Errorf("objects: %q", names)
		}
		for _, secret := range [][]byte{before, []byte("0123456789abcdef"), []byte("arm64")} {
			if store.contains(secret) {
				t.Errorf("object storage can read %q", secret)
			}
		}

		// A miss is no link, and only asks for the blob if the caller may have it.
		gets := make(chan struct{}, 100)
		watch := func(r *http.Request) int {
			if r.Method == "GET" {
				gets <- struct{}{}
			}
			return 0
		}
		store.before.Store(&watch)
		must(t, os.Remove(f.blobFile(ns, x, d)))
		f.want(f.v2("GET", "/v2/a/x/blobs/"+d, "", nil, nil), 401)
		select {
		case <-gets:
			t.Error("fetched for nobody")
		case <-time.After(300 * time.Millisecond):
		}
		if res := f.want(pull(d), 503); res.header.Get("Retry-After") == "" || res.header.Get("Location") != "" || bytes.Contains(res.body, []byte("X-Amz")) {
			t.Errorf("a miss: %v %s", res.header, res.body)
		}
		f.until("fetched", func() bool { res := pull(d); return res.code == 200 && bytes.Equal(res.body, large) })
		store.before.Store(nil)

		// Off: what is encrypted stays so.
		f.api(409, f.admin(), "PATCH", "/settings", obj{"storage_mode": "s3"})
		f.api(409, f.admin(), "POST", "/storage/decrypt", obj{"confirm": true})
		f.api(200, f.admin(), "PATCH", "/settings", obj{"encrypt_remote_blobs": false})
		after := []byte("pushed after it")
		f.pushBlob("a/x", token, after)
		f.replicated()
		has(obj{"encrypted_blobs": 4.0, "plaintext_remote_blobs": 1.0})
		if !store.contains(after) || store.contains(before) {
			t.Error("the wrong ones are plain")
		}
		must(t, os.Remove(f.blobFile(ns, x, d)))
		f.want(pull(d), 503)
		f.until("fetched", func() bool { return pull(d).code == 200 })
		f.api(409, f.admin(), "PATCH", "/settings", obj{"storage_mode": "s3"})
		f.stop()

		// The keys are still needed, all of them.
		cfg.S3.EncryptionKeyFile = ""
		refuses(t, cfg, "2026-01")
		cfg.S3.EncryptionKeyFile = ring
		must(t, os.WriteFile(ring, []byte(second), 0o600))
		refuses(t, cfg, "2026-01")

		// The disk is lost. The database, the keys and object storage are enough.
		must(t, os.WriteFile(ring, []byte(second+first), 0o600))
		must(t, os.RemoveAll(cfg.DataDir))
		f.start()
		token = login()
		f.api(200, f.admin(), "PATCH", "/settings", obj{"encrypt_remote_blobs": true})
		if got := f.api(200, f.admin(), "POST", "/storage/hydrate", nil); got["queued_blobs"].(float64) < 4 {
			t.Errorf("queued: %v", got)
		}
		f.until("restored", func() bool { return f.api(200, f.admin(), "POST", "/storage/hydrate", nil)["queued_blobs"] == 0.0 })
		for digest, want := range map[string][]byte{old: before, d: large, digestOf(after): after, digestOf([]byte("layer arm64")): []byte("layer arm64")} {
			if res := f.want(pull(digest), 200); !bytes.Equal(res.body, want) || digestOf(res.body) != digest {
				t.Errorf("%s came back as %d bytes", digest, len(res.body))
			}
		}
		if got := f.api(200, f.admin(), "GET", "/repositories/"+x+"/images/"+image, nil); !strings.Contains(fmt.Sprint(got["platforms"]), "arm64") {
			t.Errorf("image: %v", got)
		}
		rotated := []byte("with the new key")
		f.pushBlob("a/x", token, rotated)
		f.replicated()
		has(obj{"active_key_id": "2026-02", "encrypted_blobs": 6.0, "plaintext_remote_blobs": 0.0, "durability_incidents": 0.0})

		// Back to plain, which takes a confirmation and a service admin.
		f.api(200, f.admin(), "PATCH", "/settings", obj{"encrypt_remote_blobs": false})
		f.api(400, f.admin(), "POST", "/storage/decrypt", obj{})
		f.api(400, f.admin(), "POST", "/storage/decrypt", obj{"confirm": false})
		for _, call := range [][2]string{{"GET", "/storage/status"}, {"POST", "/storage/decrypt"}, {"POST", "/storage/hydrate"}} {
			var body any
			if call[1] == "/storage/decrypt" {
				body = obj{"confirm": true}
			}
			f.api(403, robot, call[0], call[1], body)
			f.api(401, "nobody", call[0], call[1], body)
		}
		has(obj{"encrypted_blobs": 6.0, "pending_blobs": 0.0})
		if got := f.api(200, f.admin(), "POST", "/storage/decrypt", obj{"confirm": true}); got["queued_blobs"] != 6.0 || got["queued_bytes"].(float64) < float64(len(large)) {
			t.Errorf("queued: %v", got)
		}
		f.replicated()
		f.until("decrypted", func() bool { return len(store.names()) == 6 })
		if names := strings.Join(store.names(), " "); strings.Contains(names, ".enc.") {
			t.Errorf("objects: %s", names)
		}
		f.api(200, f.admin(), "PATCH", "/settings", obj{"storage_mode": "s3"})
		link := f.want(pull(d), 307).header.Get("Location")
		if res := f.want(f.v2("GET", link, "", nil, nil), 200); !bytes.Equal(res.body, large) {
			t.Errorf("the link gives %d bytes", len(res.body))
		}
		f.api(204, f.admin(), "DELETE", "/repositories/"+x, nil)
		if names := store.names(); len(names) != 0 {
			t.Errorf("objects after the repository: %q", names)
		}
	})
}
