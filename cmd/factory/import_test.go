// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	factoryv1 "github.com/Work-Fort/Proto/gen/go/workfort/factory/v1"
)

// ociClient is a machine with crane, a standard OCI client, and nothing else: its
// home is empty, and it reaches no host but this one.
type ociClient struct {
	*testing.T
	env []string
}

func newClient(t *testing.T, logins map[string]string) ociClient {
	t.Helper()
	home := t.TempDir()
	auths := obj{}
	for host, key := range logins {
		auths[host] = obj{"username": "robot", "password": key}
	}
	config, err := json.Marshal(obj{"auths": auths})
	must(t, err)
	must(t, os.WriteFile(filepath.Join(home, "config.json"), config, 0o600))
	// Every host but this one is behind a proxy that refuses.
	wall := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }))
	t.Cleanup(wall.Close)
	return ociClient{t, []string{"HOME=" + home, "DOCKER_CONFIG=" + home, "HTTP_PROXY=" + wall.URL, "HTTPS_PROXY=" + wall.URL, "NO_PROXY=127.0.0.1"}}
}

func (c ociClient) run(args ...string) (string, error) {
	path, err := exec.LookPath("crane")
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(c.Context(), path, args...)
	cmd.Env = c.env
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (c ociClient) crane(args ...string) string {
	c.Helper()
	out, err := c.run(args...)
	if err != nil {
		c.Fatalf("crane %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return out
}

// pulled returns the digests of all content in an OCI layout that crane wrote.
func pulled(t *testing.T, dir string) (digests []string) {
	t.Helper()
	files, err := os.ReadDir(filepath.Join(dir, "blobs", "sha256"))
	must(t, err)
	for _, f := range files {
		body, err := os.ReadFile(filepath.Join(dir, "blobs", "sha256", f.Name()))
		must(t, err)
		if digestOf(body) != "sha256:"+f.Name() {
			t.Errorf("%s has other content", f.Name())
		}
		digests = append(digests, "sha256:"+f.Name())
	}
	return digests
}

// TestImportThirdPartyImage copies a multi-platform image by its digest from
// another registry with crane, then takes that registry away. A new client pulls
// all of it from Factory, which runs alone: no Combine, no Git repository and
// nothing upstream. Then a newer image is rolled back.
func TestImportThirdPartyImage(t *testing.T) {
	if _, err := exec.LookPath("crane"); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("CI must have crane, which mise.toml names")
		}
		t.Skip("crane is not installed: run the tests with mise")
	}
	each(t, func(f *factory) {
		upstreamConfig, i := configFor(t, filepath.Join(t.TempDir(), "upstream.db"))
		upstream := start(t, upstreamConfig, i)
		ns := upstream.namespace("valkey", "")
		upstream.repository(ns, "valkey")
		upstreamKey := upstream.robot(ns, "read", "write")
		push := upstream.login(upstreamKey, "repository:valkey/valkey:pull,push")
		pinned, children, _ := upstream.index("valkey/valkey", push, "8", "8.1.0")
		newer, _, _ := upstream.index("valkey/valkey", push, "8", "8.1.1")

		library := f.namespace("library", "")
		repo := f.repository(library, "valkey")
		f.policy(repo, 1, "v*")
		host, from := f.cfg.Addr, upstream.cfg.Addr+"/valkey/valkey@"
		importer := newClient(t, map[string]string{host: f.robot(library, "read", "write"), upstream.cfg.Addr: upstreamKey})
		importer.crane("copy", from+pinned, host+"/library/valkey:v8.1.0")
		importer.crane("copy", from+newer, host+"/library/valkey:v8.1.1")
		upstream.stop()
		if out, err := importer.run("digest", from+pinned); err == nil {
			t.Fatalf("the upstream registry still answers: %s", out)
		}

		puller := newClient(t, map[string]string{host: f.robot(library, "read")})
		pull := func(ref, content string) {
			t.Helper()
			layout := filepath.Join(t.TempDir(), "layout")
			puller.crane("pull", "--format=oci", host+"/library/valkey"+ref, layout)
			got := pulled(t, layout)
			for _, arch := range []string{"amd64", "arm64"} {
				if !slices.Contains(got, digestOf([]byte("layer "+content+" "+arch))) {
					t.Errorf("%s came without its layer for %s", ref, arch)
				}
			}
			if len(got) != 7 { // the index, and three for each platform
				t.Errorf("%s came as %v", ref, got)
			}
		}
		if got := puller.crane("digest", host+"/library/valkey:v8.1.0"); got != pinned {
			t.Errorf("the digest was %s and is %s", pinned, got)
		}
		if got := puller.crane("digest", "--platform=linux/arm64", host+"/library/valkey:v8.1.0"); got != children[1] {
			t.Errorf("the digest for arm64 was %s and is %s", children[1], got)
		}
		pull(":v8.1.0", "8.1.0")

		// What Factory doesn't have, it doesn't fetch from elsewhere.
		for _, missing := range []string{"/library/valkey:9", "/library/postgres:17", "/valkey/valkey:8"} {
			if out, err := puller.run("digest", host+missing); err == nil {
				t.Errorf("%s came from somewhere: %s", missing, out)
			}
		}
		if out, err := importer.run("copy", host+"/library/valkey:v8.1.1", host+"/library/valkey:v8.1.0"); err == nil {
			t.Errorf("a release tag was moved: %s", out)
		}

		// v8.1.1 runs, is bad, and goes back by digest, with garbage collected.
		p := place{repo: repo, digests: strings.NewReplacer()}
		f.pin(p, "rollback", pinned, 1)
		f.pin(p, "production", newer, 1)
		f.policy(repo, 2) // only the pins protect now
		f.age()
		f.collect(f.collector(), factoryv1.GCMode_GC_MODE_SWEEP)
		pull("@"+newer, "8.1.1")
		pull("@"+pinned, "8.1.0")
	})
}

// TestImportFromTheInternet does the same with a real image, such as
// FACTORY_TEST_IMPORT=docker.io/valkey/valkey@sha256:<digest>. CI doesn't, as it
// would fail with the other registry.
func TestImportFromTheInternet(t *testing.T) {
	from := os.Getenv("FACTORY_TEST_IMPORT")
	if from == "" {
		t.Skip("set FACTORY_TEST_IMPORT to an image by digest to import it")
	}
	_, digest, ok := strings.Cut(from, "@")
	if !ok {
		t.Fatal("FACTORY_TEST_IMPORT needs a digest")
	}
	each(t, func(f *factory) {
		library := f.namespace("library", "")
		f.repository(library, "imported")
		image := f.cfg.Addr + "/library/imported"
		importer := newClient(t, map[string]string{f.cfg.Addr: f.robot(library, "read", "write")})
		importer.env = importer.env[:2] // without the wall
		importer.crane("copy", from, image+":v1")

		puller := newClient(t, map[string]string{f.cfg.Addr: f.robot(library, "read")})
		if out, err := puller.run("digest", from); err == nil {
			t.Fatalf("the puller reaches the upstream registry: %s", out)
		}
		if got := puller.crane("digest", image+":v1"); got != digest {
			t.Errorf("the digest was %s and is %s", digest, got)
		}
		var index struct{ Manifests []struct{ Digest string } }
		must(t, json.Unmarshal([]byte(puller.crane("manifest", image+"@"+digest)), &index))
		layout := filepath.Join(t.TempDir(), "layout")
		puller.crane("pull", "--format=oci", image+"@"+digest, layout)
		got := pulled(t, layout)
		for _, m := range index.Manifests {
			if !slices.Contains(got, m.Digest) {
				t.Errorf("%s is missing", m.Digest)
			}
		}
		t.Logf("pulled %d manifests of %s with %d pieces of content", len(index.Manifests), from, len(got))
	})
}
