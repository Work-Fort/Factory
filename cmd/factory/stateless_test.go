// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	factoryv1 "github.com/Work-Fort/Proto/gen/go/workfort/factory/v1"
	"github.com/spf13/pflag"

	"github.com/Work-Fort/Factory/internal/config"
	"github.com/Work-Fort/Factory/internal/domain"
	"github.com/Work-Fort/Factory/internal/infra/dbtest"
	"github.com/Work-Fort/Factory/internal/infra/sqlstore"
)

// daemonEnv has the test binary be a daemon instead, by its command line.
// The environment of the tests themselves is shared by all that run in parallel.
const daemonEnv = "FACTORY_TEST_DAEMON"

// noFiles is its value for a daemon that can't write to any file, wherever it is.
const noFiles = "nofiles"

func TestMain(m *testing.M) {
	if how := os.Getenv(daemonEnv); how != "" {
		if err := daemonProcess(how); err != nil {
			fmt.Fprintln(os.Stderr, "daemon:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// daemonProcess serves on the listener that it inherits.
func daemonProcess(how string) error {
	if how == noFiles {
		if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{}); err != nil {
			return err
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	flags := pflag.NewFlagSet("daemon", pflag.ContinueOnError)
	config.AddFlags(flags)
	if err := flags.Parse(os.Args[1:]); err != nil {
		return err
	}
	cfg, err := config.Load(flags)
	if err != nil {
		return err
	}
	return runDaemon(ctx, cfg, func(string, string) (net.Listener, error) { return net.FileListener(os.NewFile(3, "listener")) })
}

// stateless is a daemon in a process of its own, to which the directories that it
// could find are read-only.
type stateless struct {
	*factory
	dirs  []string
	ended chan error
	log   *bytes.Buffer // read it when the daemon has ended
}

func startStateless(t *testing.T, db string, s3 *config.S3, flags ...string) *stateless {
	t.Helper()
	i := newIssuer(t)
	s := &stateless{ended: make(chan error, 1), log: &bytes.Buffer{}}
	s.factory = &factory{T: t, oidc: i, cfg: &config.Config{DB: db}, client: &http.Client{Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	env := []string{"PATH=" + os.Getenv("PATH")}
	root := t.TempDir()
	for _, name := range []string{"HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_RUNTIME_DIR", "TMPDIR", "PWD"} {
		dir := filepath.Join(root, strings.ToLower(name))
		must(t, os.Mkdir(dir, 0o500))
		s.dirs = append(s.dirs, dir)
		env = append(env, name+"="+dir)
	}
	how := "1"
	if sqlstore.IsPostgres(db) {
		how = noFiles
	}
	env = append(env, daemonEnv+"="+how)

	l, err := net.Listen("tcp", anyPort)
	must(t, err)
	s.addr = l.Addr().String()
	s.url = "http://" + s.addr
	inherited, err := l.(*net.TCPListener).File()
	must(t, err)
	must(t, l.Close()) // the daemon has its own
	args := []string{"--db=" + db, "--log-level=error", "--oidc-issuer=" + i.URL, "--oidc-audiences=" + audience, "--bootstrap-admin=user:admin"}
	args = append(args, flags...)
	if s3 != nil {
		args = append(args, "--s3-endpoint="+s3.Endpoint, "--s3-public-endpoint="+s3.PublicEndpoint, "--s3-region="+s3.Region, "--s3-bucket="+s3.Bucket,
			"--s3-access-key-id="+s3.AccessKeyID, "--s3-secret-key-file="+s3.SecretKeyFile, "--s3-path-style")
	}
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env, cmd.Dir, cmd.Stderr, cmd.ExtraFiles = env, s.dirs[len(s.dirs)-1], s.log, []*os.File{inherited}
	must(t, cmd.Start())
	must(t, inherited.Close())
	go func() { s.ended <- cmd.Wait() }()
	stopped := false
	s.stop = func() {
		if stopped {
			return
		}
		stopped = true
		_ = cmd.Process.Signal(syscall.SIGTERM) // or it has ended already
		select {
		case err := <-s.ended:
			if err != nil {
				t.Errorf("the daemon ended with %v: %s", err, s.log)
			}
		case <-time.After(20 * time.Second):
			_ = cmd.Process.Kill()
			t.Errorf("the daemon doesn't stop, and was killed: %v", <-s.ended)
		}
		if t.Failed() {
			t.Logf("the daemon's log: %s", s.log)
		}
	}
	return s
}

// left returns whatever is in the directories.
func (s *stateless) left() (names []string) {
	s.Helper()
	for _, dir := range s.dirs {
		must(s.T, filepath.WalkDir(dir, func(name string, _ fs.DirEntry, err error) error {
			if name != dir {
				names = append(names, name)
			}
			return err
		}))
	}
	return names
}

// TestCloudModeZeroHostDisk has a daemon with object storage and no directory do
// all that it can, and lets it write nothing to the disk. With PostgreSQL it can't
// write to any file at all. SQLite is a file, elsewhere.
func TestCloudModeZeroHostDisk(t *testing.T) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, db string) {
		store := newObjectStore(t)
		s3 := s3For(t, store)
		s := startStateless(t, db, &s3)
		t.Cleanup(s.stop)
		if err := s.answers(s.ended, time.Now().Add(30*time.Second)); err != nil {
			t.Fatalf("the daemon did not start: %v: %s", err, s.log)
		}
		f := s.factory
		f.want(f.v2("GET", "/v1/health", "", nil, nil), 200)
		if mode := f.api(200, f.admin(), "GET", "/settings", nil)["storage_mode"]; mode != "s3" {
			t.Fatalf("the storage mode is %v", mode)
		}
		for _, mode := range []string{"local", "dual"} {
			if e := f.api(400, f.admin(), "PATCH", "/settings", obj{"storage_mode": mode}); !strings.Contains(fmt.Sprint(e), "--data-dir") {
				t.Errorf("%s: %v", mode, e)
			}
		}
		f.api(200, f.admin(), "PATCH", "/settings", obj{"storage_mode": "s3"})

		ns := f.namespace("a", "")
		x, y := f.repository(ns, "x"), f.repository(ns, "y")
		person := f.oidc.token(t, "person")
		f.grant("user:person", ns, "", "read")
		token := f.login(f.robot(ns, "read", "write", "admin"), "repository:a/x:pull,push,delete", "repository:a/y:pull,push,delete")

		// Pushes: whole, empty, in chunks, wrong and cancelled.
		const uploads = "/v2/a/x/blobs/uploads/"
		begin := func() string {
			return f.want(f.v2("POST", uploads, token, nil, nil), 202).header.Get("Location")
		}
		f.pushBlob("a/x", token, nil)
		large := make([]byte, 20<<20+7) // object storage gets it in parts
		_, _ = rand.Read(large)         // never fails
		layer := digestOf(large)
		chunks := func(at string) {
			f.want(f.v2("PATCH", at, token, map[string]string{"Content-Range": fmt.Sprintf("0-%d", 9<<20-1)}, large[:9<<20]), 202)
			f.want(f.v2("PATCH", at, token, map[string]string{"Content-Range": "3-5"}, []byte("gap")), 416)
			f.want(f.v2("PATCH", at, token, nil, large[9<<20:9<<20+3]), 202)
		}
		at := begin()
		chunks(at)
		f.want(f.v2("PUT", at+"?digest="+layer, token, nil, large[9<<20+3:]), 201)
		at = begin()
		chunks(at)
		f.want(f.v2("PUT", at+"?digest="+digestOf([]byte("another")), token, nil, large[9<<20+3:]), 400)
		f.want(f.v2("GET", at, token, nil, nil), 404)
		f.want(f.v2("POST", uploads+"?digest="+digestOf([]byte("good")), token, nil, []byte("evil")), 400)
		f.want(f.v2("POST", uploads+"?digest="+digestOf([]byte("good")), token, nil, nil), 400)
		f.want(f.v2("HEAD", "/v2/a/x/blobs/"+digestOf([]byte("good")), token, nil, nil), 404)
		at = begin()
		chunks(at)
		f.want(f.v2("DELETE", at, token, nil, nil), 204)
		if got := store.names(); len(got) != 2 || store.unfinished() != 0 {
			t.Errorf("object storage has %v, and %d unfinished uploads", got, store.unfinished())
		}

		// Manifests and pulls, also of a mounted blob.
		push := func(tag, content string) string {
			return f.pushManifest("a/x", tag, token, domain.MediaOCIManifest, f.image("a/x", token, domain.MediaOCIManifest, content))
		}
		first := push("v1", "one")
		second, third := push("v2", "two"), push("v3", "three")
		f.want(f.v2("GET", "/v2/a/x/manifests/v1", token, nil, nil), 200)
		f.want(f.v2("POST", "/v2/a/y/blobs/uploads/?mount="+layer+"&from=a/x", token, nil, nil), 201)
		for _, repo := range []string{"a/x", "a/y"} {
			link := f.want(f.v2("GET", "/v2/"+repo+"/blobs/"+layer, f.login(person, "repository:"+repo+":pull"), nil, nil), 307).header.Get("Location")
			if got := f.want(f.v2("GET", link, "", nil, nil), 200); !bytes.Equal(got.body, large) {
				t.Errorf("%s gives %d other bytes", repo, len(got.body))
			}
		}

		// Everything that deletes.
		f.api(201, f.admin(), "POST", "/repositories/"+x+"/pins", obj{"pin_name": "live", "digest": first, "kind": "IMAGE_PIN_KIND_DEPLOYED", "idempotency_key": "k"})
		f.want(f.v2("DELETE", "/v2/a/x/manifests/"+first, token, nil, nil), 403)
		f.age()
		p := pruned{factory: f, repo: x}
		p.rule(&factoryv1.RetentionRule{KeepLastTags: 1})
		shown := p.preview(f.admin(), &factoryv1.PreviewRetentionRequest{})
		f.ok(f.admin(), "POST", p.applyPath(), applyRequest(shown.PreviewToken), &factoryv1.ApplyRetentionResponse{})
		f.want(f.v2("DELETE", "/v2/a/x/manifests/"+third, token, nil, nil), 202)
		f.want(f.v2("GET", "/v2/a/x/manifests/"+second, token, nil, nil), 404)
		f.api(200, f.admin(), "POST", "/repositories/"+y+"/gc", nil)
		if out := f.collect(f.collector(), factoryv1.GCMode_GC_MODE_SWEEP); out.DeletedBlobs == 0 {
			t.Errorf("collected %v", out)
		}
		f.want(f.v2("HEAD", "/v2/a/x/blobs/"+layer, token, nil, nil), 404)
		if got := store.names(); len(got) != 2 { // the image that is pinned
			t.Errorf("after the collection: %v", got)
		}
		f.want(f.v2("GET", "/metrics", "", nil, nil), 200)
		at = f.want(f.v2("POST", "/v2/a/y/blobs/uploads/", token, nil, nil), 202).header.Get("Location")
		f.want(f.v2("PATCH", at, token, nil, []byte("never ended")), 202)
		f.api(204, f.admin(), "DELETE", "/repositories/"+y, nil)
		f.api(200, f.admin(), "POST", "/repositories/"+x+"/pins/live/delete", obj{"expected_revision": 1})
		f.api(204, f.admin(), "DELETE", "/repositories/"+x, nil)
		if got := store.names(); len(got) != 0 {
			t.Errorf("after the repositories: %v", got)
		}

		s.stop()
		if got := s.left(); len(got) != 0 {
			t.Errorf("the daemon wrote to the disk: %v", got)
		}
	})
}

// TestTheDiskGuardNotices a daemon that wants a directory.
func TestTheDiskGuardNotices(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root may write to read-only directories")
	}
	s := startStateless(t, filepath.Join(t.TempDir(), "db"), nil)
	select {
	case err := <-s.ended:
		if err == nil || !strings.Contains(s.log.String(), "permission denied") {
			t.Errorf("it ended with %v: %s", err, s.log)
		}
	case <-time.After(20 * time.Second):
		t.Error("it started")
		s.stop()
	}
}

// TestUploadsWaitInObjectStorage in the s3 mode, though there is a disk, and can
// go on after whatever happened.
func TestUploadsWaitInObjectStorage(t *testing.T) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, db string) {
		store := newObjectStore(t)
		cfg, i := configFor(t, db)
		cfg.S3 = s3For(t, store)
		f := start(t, cfg, i)
		ns := f.namespace("a", "")
		x := f.repository(ns, "x")
		token := f.login(f.robot(ns, "read", "write"), "repository:a/x:pull,push")
		begin := func(content string) string {
			at := f.want(f.v2("POST", "/v2/a/x/blobs/uploads/", token, nil, nil), 202).header.Get("Location")
			f.want(f.v2("PATCH", at, token, nil, []byte(content)), 202)
			return at
		}
		finish := func(at, rest, whole string, code int) {
			t.Helper()
			f.want(f.v2("PUT", at+"?digest="+digestOf([]byte(whole)), token, nil, []byte(rest)), code)
		}
		mode := func(mode string) { f.api(200, f.admin(), "PATCH", "/settings", obj{"storage_mode": mode}) }
		staged := func() (n int) {
			for _, name := range store.names() {
				if strings.HasPrefix(name, "/images/uploads/"+ns+"/"+x+"/up_") {
					n++
				}
			}
			return n
		}
		onDisk := func() (n int) {
			must(t, filepath.WalkDir(filepath.Join(cfg.DataDir), func(_ string, d fs.DirEntry, err error) error {
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				if err == nil && !d.IsDir() {
					n++
				}
				return err
			}))
			return n
		}
		blob := func(content string) string {
			return "/images/blobs/" + ns + "/" + x + "/sha256/" + strings.TrimPrefix(digestOf([]byte(content)), "sha256:")
		}

		// What arrived before the client went away is kept.
		at := f.want(f.v2("POST", "/v2/a/x/blobs/uploads/", token, nil, nil), 202).header.Get("Location")
		conn, err := net.Dial("tcp", f.addr)
		must(t, err)
		_, err = fmt.Fprintf(conn, "PATCH %s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Length: 100\r\n\r\nhello", at, f.addr, token)
		must(t, err)
		f.waitForTransfer()
		must(t, conn.Close())
		f.until("the rest is kept", func() bool { return f.v2("GET", at, token, nil, nil).header.Get("Range") == "0-4" })
		f.stop()
		f.start()
		finish(at, " again", "hello again", 201)
		if staged() != 0 || onDisk() != 0 {
			t.Errorf("%d segments and %d files are left", staged(), onDisk())
		}

		// Object storage fails at the last step: the client may try that again.
		at = begin("fai")
		away := func(r *http.Request) int {
			if r.Method == "PUT" && strings.Contains(r.URL.Path, "/blobs/") {
				return http.StatusForbidden
			}
			return 0
		}
		store.before.Store(&away)
		finish(at, "ling", "failing", 500)
		store.before.Store(nil)
		finish(at, "", "failing", 201)

		// The process ended between the commit and its record.
		at = begin("committed")
		store.mu.Lock()
		for name := range store.objects {
			if strings.Contains(name, "/uploads/") {
				delete(store.objects, name)
			}
		}
		store.objects[blob("committed")] = []byte("committed")
		store.mu.Unlock()
		f.want(f.v2("PATCH", at, token, nil, []byte("more")), 500)
		finish(at, "", "committed", 201)

		// An object that an upload didn't record doesn't count.
		at = begin("good")
		id := at[strings.LastIndex(at, "/")+1:]
		store.mu.Lock()
		store.objects[fmt.Sprintf("/images/uploads/%s/%s/%s/%020d", ns, x, id, 4)] = []byte("stray")
		store.mu.Unlock()
		finish(at, "", "good", 201)
		if staged() != 0 {
			t.Errorf("segments are left: %v", store.names())
		}

		// The mode changes while uploads are under way, which stay where they are.
		there, wrong := begin("from "), begin("wrong")
		mode("dual")
		here := begin("to ")
		if staged() != 2 || onDisk() != 1 {
			t.Errorf("%d segments and %d files", staged(), onDisk())
		}
		finish(there, "s3", "from s3", 201)
		if res := f.want(f.v2("GET", "/v2/a/x/blobs/"+digestOf([]byte("from s3")), token, nil, nil), 200); string(res.body) != "from s3" {
			t.Errorf("pulled %q", res.body)
		}
		finish(wrong, "", "right", 400)
		if staged() != 0 || onDisk() != 2 { // a blob and an upload
			t.Errorf("%d segments and %d files", staged(), onDisk())
		}
		f.replicated()
		mode("s3")
		finish(here, "s3", "to s3", 201)
		f.want(f.v2("GET", "/v2/a/x/blobs/"+digestOf([]byte("to s3")), token, nil, nil), 307)
		if onDisk() != 1 {
			t.Errorf("%d files", onDisk())
		}

		// Without its disk the daemon only starts in the s3 mode. Uploads on the disk
		// have to begin again, and those that nobody goes on with are dropped.
		mode("dual")
		here = begin("lost")
		mode("s3")
		old := begin("old")
		f.stop()
		dir := cfg.DataDir
		cfg.DataDir = ""
		f.start()
		f.want(f.v2("GET", here, token, nil, nil), 404)
		f.want(f.v2("PATCH", here, token, nil, []byte("x")), 404)
		f.stop()
		f.sql(`UPDATE uploads SET updated_at = 1`)
		f.start()
		f.until("dropped", func() bool { return staged() == 0 && f.v2("GET", old, token, nil, nil).code == 404 })
		if store.unfinished() != 0 {
			t.Error("parts are left")
		}
		cfg.DataDir = dir
		f.stop()
		f.start()
		mode("dual")
		f.stop()
		cfg.DataDir = ""
		err = runDaemon(t.Context(), cfg, net.Listen)
		if err == nil || !strings.Contains(err.Error(), "data-dir is not set") {
			t.Errorf("without its disk: %v", err)
		}
	})
}
