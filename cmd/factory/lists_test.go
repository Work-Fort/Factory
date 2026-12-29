// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Work-Fort/Factory/internal/domain"
	"github.com/Work-Fort/Factory/web"
)

// names returns one field of every item of a list, page by page.
func (f *factory) names(secret, path, list, field string, size int) (out []string) {
	f.Helper()
	next := ""
	for range 100 {
		page := f.api(200, secret, "GET", path+fmt.Sprintf("&page_size=%d&page_token=%s", size, next), nil)
		items, _ := page[list].([]any) // the contract leaves out empty lists
		if len(items) > size {
			f.Fatalf("%s: a page of %d", path, len(items))
		}
		for _, v := range items {
			out = append(out, v.(obj)[field].(string))
		}
		if next, _ = page["next_page_token"].(string); next == "" {
			return out
		}
	}
	f.Fatal("the list has no end")
	return nil
}

func TestSearch(t *testing.T) {
	each(t, func(f *factory) {
		want := func(path, list, field string, want ...string) {
			f.Helper()
			for _, size := range []int{1, 50} {
				if got := f.names(f.admin(), path, list, field, size); !slices.Equal(got, want) {
					f.Errorf("%s by %d: got %q, want %q", path, size, got, want)
				}
			}
		}
		ns := f.namespace("team-a", "")
		f.namespace("team-b", "")
		f.namespace("other", "")
		want("/namespaces?q=TEAM", "namespaces", "slug", "team-a", "team-b")
		want("/namespaces?q=", "namespaces", "slug", "other", "team-a", "team-b")
		want("/namespaces?q=zzz", "namespaces", "slug")

		x := f.repository(ns, "api_x")
		f.repository(ns, "apis")
		want("/namespaces/"+ns+"/repositories?q=api", "repositories", "name", "api_x", "apis")
		want("/namespaces/"+ns+"/repositories?q=api_", "repositories", "name", "api_x")

		// Images are found by tag and digest, and what has a meaning in LIKE has none here.
		token := f.login(f.robot(ns, "read", "write"), "repository:team-a/api_x:pull,push")
		tags := map[string]string{}
		for _, tag := range []string{"v1_0", "v1.0", "Main"} {
			m := f.image("team-a/api_x", token, domain.MediaOCIManifest, tag)
			tags[tag] = f.pushManifest("team-a/api_x", tag, token, domain.MediaOCIManifest, m)
		}
		images := "/repositories/" + x + "/images?q="
		want(images+"v1_0", "images", "digest", tags["v1_0"])
		want(images+"main", "images", "digest", tags["Main"])
		want(images+url.QueryEscape("%"), "images", "digest")
		want(images+url.QueryEscape("!"), "images", "digest")
		want(images+strings.TrimPrefix(tags["v1.0"], "sha256:")[:16], "images", "digest", tags["v1.0"])
		if got := f.names(f.admin(), images+"v1", "images", "digest", 1); len(got) != 2 || got[0] == got[1] {
			t.Errorf("v1: %q", got)
		}

		for _, name := range []string{"berlin.app", "berlin.db", "paris.app"} {
			f.api(201, f.admin(), "POST", "/repositories/"+x+"/pins", obj{"pin_name": name, "digest": tags["v1.0"],
				"kind": "IMAGE_PIN_KIND_DEPLOYED", "idempotency_key": name})
		}
		want("/repositories/"+x+"/pins?q=berlin", "pins", "pin_name", "berlin.app", "berlin.db")

		f.grant("user:bob", ns, "", "read")
		f.grant("user:bea", ns, "", "write")
		want("/grants?q=user:b", "grants", "principal", "user:bea", "user:bob")
		want("/grants?q=registry:write", "grants", "principal", f.names(f.admin(), "/grants?q=registry:write", "grants", "principal", 50)...)
		f.api(201, f.admin(), "POST", "/api-keys", obj{"name": "ci-2"})
		f.api(201, f.admin(), "POST", "/api-keys", obj{"name": "ci-1"})
		want("/api-keys?q=ci-", "api_keys", "name", "ci-1", "ci-2")

		// Without a page there is no limit to how many grants and keys come.
		for i := range 60 {
			f.grant(fmt.Sprintf("user:many-%d", i), ns, "", "read")
		}
		if n := len(f.api(200, f.admin(), "GET", "/grants", nil)["grants"].([]any)); n < 62 {
			t.Errorf("%d grants", n)
		}
		if n := len(f.names(f.admin(), "/grants?q=many-", "grants", "principal", 25)); n != 60 {
			t.Errorf("found %d grants", n)
		}

		// Others find nothing that they may not see.
		if got := f.names(f.oidc.token(t, "eve"), "/grants?q=user", "grants", "principal", 50); len(got) != 0 {
			t.Errorf("a stranger found %q", got)
		}

		// A token is good for the search that it came from only.
		next := f.api(200, f.admin(), "GET", "/namespaces?q=team&page_size=1", nil)["next_page_token"].(string)
		f.api(200, f.admin(), "GET", "/namespaces?q=team&page_token="+next, nil)
		f.api(400, f.admin(), "GET", "/namespaces?q=tea&page_token="+next, nil)
		f.api(400, f.admin(), "GET", "/namespaces?page_token="+next, nil)
		for _, path := range []string{"/namespaces?q=", images, "/grants?q="} {
			f.api(400, f.admin(), "GET", path+strings.Repeat("x", 256), nil)
			f.api(400, f.admin(), "GET", path+"%00", nil)
			f.api(400, f.admin(), "GET", path+"%ff", nil)
		}
	})
}

// TestEmbeddedUI looks at the UI that the binary is built with.
func TestEmbeddedUI(t *testing.T) {
	if web.Files() == nil {
		t.Skip(`built without the UI: run "mise run web:build", and test with -tags ui`)
	}
	cfg, i := configFor(t, filepath.Join(t.TempDir(), "factory.db"))
	f := start(t, cfg, i)
	m := f.want(f.v2("GET", "/ui/health", "", nil, nil), 200).json(t)
	if hash, _ := m["ui_hash"].(string); m["ui"] != true || len(hash) != 16 || m["name"] != "factory" || m["route"] != "/factory" || m["display"] != "nav" || m["icon"] != "package" {
		t.Errorf("manifest: %v", m)
	}
	entry := f.want(f.v2("GET", "/ui/remoteEntry.js", "", nil, nil), 200)
	if kind := entry.header.Get("Content-Type"); len(entry.body) == 0 || !strings.Contains(kind, "javascript") {
		t.Errorf("remoteEntry.js: %d bytes of %q", len(entry.body), kind)
	}
}
