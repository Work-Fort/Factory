// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"crypto/rand"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	factoryv1 "github.com/Work-Fort/Proto/gen/go/workfort/factory/v1"

	"github.com/Work-Fort/Factory/internal/domain"
	"github.com/Work-Fort/Factory/internal/infra/dbtest"
	"github.com/Work-Fort/Factory/internal/infra/sqlstore"
)

// stored counts what the database has of the bytes of blobs and uploads.
func (f *factory) stored() (blobs, contents, chunks int) {
	f.Helper()
	driver, dsn := "sqlite", "file:"+f.cfg.DB+"?_pragma=busy_timeout(5000)"
	if sqlstore.IsPostgres(f.cfg.DB) {
		driver, dsn = "pgx", f.cfg.DB
	}
	db, err := sql.Open(driver, dsn)
	must(f.T, err)
	defer db.Close() //nolint:errcheck // only read
	must(f.T, db.QueryRowContext(f.Context(), `SELECT (SELECT COUNT(*) FROM stored_blobs), COUNT(DISTINCT content_id), COUNT(*) FROM content_chunks`).
		Scan(&blobs, &contents, &chunks))
	return blobs, contents, chunks
}

// TestDatabaseModeZeroHostDisk has a daemon with nothing but its database do all
// that it can. With PostgreSQL it can't write to any file at all. SQLite is a file,
// elsewhere.
func TestDatabaseModeZeroHostDisk(t *testing.T) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, db string) {
		s := startStateless(t, db, nil, "--storage-mode=db")
		t.Cleanup(s.stop)
		if err := s.answers(s.ended, time.Now().Add(30*time.Second)); err != nil {
			t.Fatalf("the daemon did not start: %v: %s", err, s.log)
		}
		f := s.factory
		expect := func(blobs, contents, chunks int) {
			t.Helper()
			if b, c, n := f.stored(); b != blobs || c != contents || n != chunks {
				t.Errorf("the database has %d blobs, %d contents and %d chunks, not %d, %d and %d", b, c, n, blobs, contents, chunks)
			}
		}
		if mode := f.api(200, f.admin(), "GET", "/settings", nil)["storage_mode"]; mode != "db" {
			t.Fatalf("the storage mode is %v", mode)
		}
		for mode, needs := range map[string]string{"local": "--data-dir", "dual": "--s3-endpoint", "s3": "--s3-endpoint"} {
			if e := f.api(400, f.admin(), "PATCH", "/settings", obj{"storage_mode": mode}); !strings.Contains(fmt.Sprint(e), needs) {
				t.Errorf("%s: %v", mode, e)
			}
		}
		f.api(200, f.admin(), "PATCH", "/settings", obj{"storage_mode": "db"})
		c := f.cli(f.admin())
		if got := c.json("storage", "set-settings", "--mode", "db")["storage_mode"]; got != "db" {
			t.Errorf("by the command line the mode is %v", got)
		}
		c.refused(400, "", "storage", "hydrate")

		ns := f.namespace("a", "")
		x, y := f.repository(ns, "x"), f.repository(ns, "y")
		token := f.login(f.robot(ns, "read", "write", "admin"), "repository:a/x:pull,push,delete", "repository:a/y:pull,push,delete")

		// Pushes: whole, empty, in requests that fit no chunk, wrong and cancelled.
		const uploads = "/v2/a/x/blobs/uploads/"
		begin := func() string {
			return f.want(f.v2("POST", uploads, token, nil, nil), 202).header.Get("Location")
		}
		whole := make([]byte, 9<<20+1)
		_, _ = rand.Read(whole) // never fails
		f.pushBlob("a/x", token, whole)
		f.pushBlob("a/x", token, nil)
		expect(2, 1, 3)
		large := make([]byte, 20<<20+7)
		_, _ = rand.Read(large)
		layer := digestOf(large)
		chunks := func(at string) {
			f.want(f.v2("PATCH", at, token, map[string]string{"Content-Range": fmt.Sprintf("0-%d", 9<<20-1)}, large[:9<<20]), 202)
			f.want(f.v2("PATCH", at, token, map[string]string{"Content-Range": "3-5"}, []byte("gap")), 416)
			if got := f.want(f.v2("PATCH", at, token, nil, large[9<<20:9<<20+3]), 202).header.Get("Range"); got != fmt.Sprintf("0-%d", 9<<20+2) {
				t.Errorf("the upload is at %s", got)
			}
		}
		at := begin()
		chunks(at)
		expect(2, 2, 6)
		f.want(f.v2("PUT", at+"?digest="+layer, token, nil, large[9<<20+3:]), 201)
		expect(3, 2, 9)
		at = begin()
		chunks(at)
		f.want(f.v2("PUT", at+"?digest="+digestOf([]byte("another")), token, nil, large[9<<20+3:]), 400)
		f.want(f.v2("GET", at, token, nil, nil), 404)
		f.want(f.v2("POST", uploads+"?digest="+digestOf([]byte("good")), token, nil, []byte("evil")), 400)
		f.want(f.v2("HEAD", "/v2/a/x/blobs/"+digestOf([]byte("good")), token, nil, nil), 404)
		at = begin()
		chunks(at)
		f.want(f.v2("DELETE", at, token, nil, nil), 204)
		f.want(f.v2("GET", at, token, nil, nil), 404)
		expect(3, 2, 9)

		// A mount costs no bytes. Pulls are served from here, also in part.
		f.want(f.v2("POST", "/v2/a/y/blobs/uploads/?mount="+layer+"&from=a/x", token, nil, nil), 201)
		expect(4, 2, 9)
		for _, repo := range []string{"a/x", "a/y"} {
			path := "/v2/" + repo + "/blobs/" + layer
			if got := f.want(f.v2("GET", path, token, nil, nil), 200); !bytes.Equal(got.body, large) {
				t.Errorf("%s gives %d other bytes", repo, len(got.body))
			}
			for spec, part := range map[string][2]int{"5-9": {5, 10}, fmt.Sprintf("%d-%d", 4<<20-2, 12<<20): {4<<20 - 2, 12<<20 + 1},
				fmt.Sprintf("%d-", 20<<20): {20 << 20, len(large)}, "-3": {len(large) - 3, len(large)}} {
				got := f.want(f.v2("GET", path, token, map[string]string{"Range": "bytes=" + spec}, nil), 206)
				if !bytes.Equal(got.body, large[part[0]:part[1]]) || got.header.Get("Content-Range") != fmt.Sprintf("bytes %d-%d/%d", part[0], part[1]-1, len(large)) {
					t.Errorf("%s of %s: %s and %d bytes", spec, repo, got.header.Get("Content-Range"), len(got.body))
				}
			}
			f.want(f.v2("GET", path, token, map[string]string{"Range": "bytes=99999999-"}, nil), 416)
		}
		if got := f.want(f.v2("GET", "/v2/a/x/blobs/"+digestOf(nil), token, nil, nil), 200); len(got.body) != 0 {
			t.Errorf("the empty blob has %d bytes", len(got.body))
		}

		// Manifests, and everything that deletes.
		push := func(tag, content string) string {
			return f.pushManifest("a/x", tag, token, domain.MediaOCIManifest, f.image("a/x", token, domain.MediaOCIManifest, content))
		}
		first := push("v1", "one")
		second, third := push("v2", "two"), push("v3", "three")
		f.want(f.v2("GET", "/v2/a/x/manifests/v1", token, nil, nil), 200)
		got := &factoryv1.ImageManifest{}
		if code, e := f.call(f.admin(), "GET", "/repositories/"+x+"/images/"+first, nil, got); code != 200 || got.Platforms[0].Architecture != "one" {
			t.Errorf("image: %d %v %v", code, e, got)
		}
		f.api(201, f.admin(), "POST", "/repositories/"+x+"/pins", obj{"pin_name": "live", "digest": first, "kind": "IMAGE_PIN_KIND_DEPLOYED", "idempotency_key": "k"})
		f.want(f.v2("DELETE", "/v2/a/x/manifests/"+first, token, nil, nil), 403)
		f.age()
		p := pruned{factory: f, repo: x}
		p.rule(&factoryv1.RetentionRule{KeepLastTags: 1})
		shown := p.preview(f.admin(), &factoryv1.PreviewRetentionRequest{})
		f.ok(f.admin(), "POST", p.applyPath(), applyRequest(shown.PreviewToken), &factoryv1.ApplyRetentionResponse{})
		f.want(f.v2("GET", "/v2/a/x/manifests/"+second, token, nil, nil), 404)
		f.want(f.v2("DELETE", "/v2/a/x/manifests/"+third, token, nil, nil), 202)
		if out := f.collect(f.collector(), factoryv1.GCMode_GC_MODE_DRY_RUN); out.UnreferencedBlobs == 0 {
			t.Errorf("counted %v", out)
		}
		f.api(200, f.admin(), "POST", "/repositories/"+x+"/gc", nil)
		f.want(f.v2("HEAD", "/v2/a/x/blobs/"+layer, token, nil, nil), 404)
		if got := f.want(f.v2("GET", "/v2/a/y/blobs/"+layer, token, nil, nil), 200); !bytes.Equal(got.body, large) {
			t.Error("the mounted blob went with its source")
		}
		if out := f.collect(f.collector(), factoryv1.GCMode_GC_MODE_SWEEP); out.DeletedBlobs != 1 {
			t.Errorf("collected %v", out)
		}
		expect(2, 2, 2) // the image that is pinned
		f.want(f.v2("GET", "/v2/a/x/blobs/"+digestOf([]byte("layer one")), token, nil, nil), 200)
		if f.metric("factory_blob_durability_incidents_total") != 0 {
			t.Error("something was lost")
		}

		f.pushBlob("a/y", token, large)
		at = f.want(f.v2("POST", "/v2/a/y/blobs/uploads/", token, nil, nil), 202).header.Get("Location")
		f.want(f.v2("PATCH", at, token, nil, []byte("never ended")), 202)
		expect(3, 4, 9)
		f.api(204, f.admin(), "DELETE", "/repositories/"+y, nil)
		expect(2, 2, 2)
		f.api(200, f.admin(), "POST", "/repositories/"+x+"/pins/live/delete", obj{"expected_revision": 1})
		f.api(204, f.admin(), "DELETE", "/repositories/"+x, nil)
		expect(0, 0, 0)

		s.stop()
		if got := s.left(); len(got) != 0 {
			t.Errorf("the daemon wrote to the disk: %v", got)
		}
	})
}

// TestDatabaseModeIsSafeToChange goes to the database and back, and never while that
// would leave blobs behind.
func TestDatabaseModeIsSafeToChange(t *testing.T) {
	each(t, func(f *factory) {
		mode := func(code int, mode string) map[string]any {
			f.Helper()
			return f.api(code, f.admin(), "PATCH", "/settings", obj{"storage_mode": mode})
		}
		ns := f.namespace("a", "")
		f.repository(ns, "x")
		token := f.login(f.robot(ns, "read", "write", "admin"), "repository:a/x:pull,push,delete")
		pull := func(d, want string) {
			f.Helper()
			if got := f.want(f.v2("GET", "/v2/a/x/blobs/"+d, token, nil, nil), 200); string(got.body) != want {
				f.Errorf("pulled %q", got.body)
			}
		}
		file := f.pushBlob("a/x", token, []byte("on the disk"))
		if e := mode(409, "db"); !strings.Contains(fmt.Sprint(e), "1 blobs") {
			t.Errorf("it doesn't say why: %v", e)
		}
		pull(file, "on the disk")
		f.want(f.v2("DELETE", "/v2/a/x/blobs/"+file, token, nil, nil), 202)
		mode(200, "db")
		row := f.pushBlob("a/x", token, []byte("in the database"))
		f.stop()
		f.cfg.DataDir = "" // it isn't needed any more
		f.start()
		pull(row, "in the database")
		mode(400, "local")
		f.stop()
		f.cfg.DataDir = t.TempDir()
		f.start()
		mode(409, "local")
		pull(row, "in the database")
		f.want(f.v2("DELETE", "/v2/a/x/blobs/"+row, token, nil, nil), 202)
		mode(200, "local")
		pull(f.pushBlob("a/x", token, []byte("on the disk")), "on the disk")
		if b, c, n := f.stored(); b+c+n != 0 {
			t.Errorf("the database still has %d blobs, %d contents and %d chunks", b, c, n)
		}
	})
}
