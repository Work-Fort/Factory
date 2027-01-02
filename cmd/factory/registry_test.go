// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	factoryv1 "github.com/Work-Fort/Proto/gen/go/workfort/factory/v1"

	"github.com/Work-Fort/Factory/internal/config"
	"github.com/Work-Fort/Factory/internal/domain"
	"github.com/Work-Fort/Factory/web"
)

func TestPushAndPull(t *testing.T) {
	each(t, func(f *factory) {
		ns := f.namespace("library", "")
		f.repository(ns, "valkey") // a third party's image, without any Git repository
		token := f.login(f.robot(ns, "read", "write"), "repository:library/valkey:pull,push")
		const repo = "library/valkey"

		amd, arm := f.image(repo, token, domain.MediaOCIManifest, "amd64"), f.image(repo, token, domain.MediaOCIManifest, "arm64")
		index, err := json.Marshal(obj{"schemaVersion": 2, "mediaType": domain.MediaOCIIndex, "manifests": []obj{
			descriptor(domain.MediaOCIManifest, amd), descriptor(domain.MediaOCIManifest, arm)}})
		must(t, err)
		f.want(f.v2("PUT", "/v2/"+repo+"/manifests/8", token, map[string]string{"Content-Type": domain.MediaOCIIndex}, index), 404)
		f.pushManifest(repo, digestOf(amd), token, domain.MediaOCIManifest, amd)
		f.pushManifest(repo, digestOf(arm), token, domain.MediaOCIManifest, arm)
		f.pushManifest(repo, "8", token, domain.MediaOCIIndex, index)
		docker := f.image(repo, token, domain.MediaDockerManifest, "docker")
		f.pushManifest(repo, "docker", token, domain.MediaDockerManifest, docker)
		dockerList, err := json.Marshal(obj{"schemaVersion": 2, "mediaType": domain.MediaDockerList, "manifests": []obj{
			descriptor(domain.MediaDockerManifest, docker)}})
		must(t, err)
		f.pushManifest(repo, "list", token, domain.MediaDockerList, dockerList)

		for ref, wanted := range map[string]struct {
			mediaType string
			body      []byte
		}{
			"8": {domain.MediaOCIIndex, index}, digestOf(index): {domain.MediaOCIIndex, index},
			digestOf(arm): {domain.MediaOCIManifest, arm}, "docker": {domain.MediaDockerManifest, docker},
			"list": {domain.MediaDockerList, dockerList},
		} {
			got := f.want(f.v2("GET", "/v2/"+repo+"/manifests/"+ref, token, nil, nil), 200)
			head := f.want(f.v2("HEAD", "/v2/"+repo+"/manifests/"+ref, token, nil, nil), 200)
			if !bytes.Equal(got.body, wanted.body) || got.header.Get("Content-Type") != wanted.mediaType ||
				head.header.Get("Docker-Content-Digest") != digestOf(wanted.body) || head.header.Get("Content-Length") != fmt.Sprint(len(wanted.body)) {
				t.Errorf("%s came back as %v %s", ref, got.header, got.body)
			}
		}

		layer := []byte("layer amd64")
		path := "/v2/" + repo + "/blobs/" + digestOf(layer)
		got := f.want(f.v2("GET", path, token, map[string]string{"Accept-Encoding": "gzip"}, nil), 200)
		if !bytes.Equal(got.body, layer) || got.header.Get("Content-Encoding") != "" || got.header.Get("Content-Length") != fmt.Sprint(len(layer)) ||
			got.header.Get("Docker-Content-Digest") != digestOf(layer) {
			t.Errorf("blob: %v %q", got.header, got.body)
		}
		part := f.want(f.v2("GET", path, token, map[string]string{"Range": "bytes=6-"}, nil), 206)
		if string(part.body) != "amd64" || part.header.Get("Content-Range") != "bytes 6-10/11" {
			t.Errorf("range: %v %q", part.header, part.body)
		}
		if head := f.want(f.v2("HEAD", path, token, nil, nil), 200); head.header.Get("Content-Length") != "11" {
			t.Errorf("HEAD: %v", head.header)
		}

		page := f.want(f.v2("GET", "/v2/"+repo+"/tags/list?n=2", token, nil, nil), 200)
		if string(page.body) != `{"name":"library/valkey","tags":["8","docker"]}` {
			t.Errorf("tags: %s", page.body)
		}
		next, _, _ := strings.Cut(strings.TrimPrefix(page.header.Get("Link"), "<"), ">")
		if page = f.want(f.v2("GET", next, token, nil, nil), 200); string(page.body) != `{"name":"library/valkey","tags":["list"]}` {
			t.Errorf("last tags: %s", page.body)
		}

		// An artifact that refers to the image.
		empty := []byte("{}")
		f.pushBlob(repo, token, empty)
		sbom, err := json.Marshal(obj{"schemaVersion": 2, "mediaType": domain.MediaOCIManifest, "artifactType": "application/spdx+json",
			"config": descriptor("application/vnd.oci.empty.v1+json", empty), "layers": []obj{}, "subject": descriptor(domain.MediaOCIManifest, amd)})
		must(t, err)
		res := f.want(f.v2("PUT", "/v2/"+repo+"/manifests/"+digestOf(sbom), token, map[string]string{"Content-Type": domain.MediaOCIManifest}, sbom), 201)
		if res.header.Get("OCI-Subject") != digestOf(amd) {
			t.Error("the subject was not taken in")
		}
		for filter, n := range map[string]int{"": 1, "?artifactType=application/spdx%2Bjson": 1, "?artifactType=x": 0} {
			refs := f.want(f.v2("GET", "/v2/"+repo+"/referrers/"+digestOf(amd)+filter, token, nil, nil), 200)
			if got := refs.json(t)["manifests"].([]any); len(got) != n || refs.header.Get("Content-Type") != domain.MediaOCIIndex {
				t.Errorf("referrers%s: %s", filter, refs.body)
			}
		}
		f.want(f.v2("PUT", "/v2/"+repo+"/manifests/"+digestOf(empty), token, map[string]string{"Content-Type": domain.MediaOCIManifest}, sbom), 400)
	})
}

func TestResumableUpload(t *testing.T) {
	each(t, func(f *factory) {
		ns := f.namespace("a", "")
		f.repository(ns, "x")
		token := f.login(f.robot(ns, "read", "write"), "repository:a/x:pull,push")
		data := bytes.Repeat([]byte("0123456789"), 1<<20) // more than one step
		at := f.want(f.v2("POST", "/v2/a/x/blobs/uploads/", token, nil, nil), 202).header.Get("Location")
		send := func(from, to int) response {
			return f.v2("PATCH", at, token, map[string]string{"Content-Range": fmt.Sprintf("%d-%d", from, to-1)}, data[from:to])
		}
		half := 9 << 20
		if res := f.want(send(0, half), 202); res.header.Get("Range") != fmt.Sprintf("0-%d", half-1) {
			t.Errorf("range: %v", res.header)
		}
		if res := f.want(send(half+5, half+10), 416); res.header.Get("Range") != fmt.Sprintf("0-%d", half-1) {
			t.Errorf("a gap: %v", res.header)
		}
		f.want(send(0, 10), 416)
		// The daemon goes away in between.
		f.stop()
		f.start()
		if res := f.want(f.v2("GET", at, token, nil, nil), 204); res.header.Get("Range") != fmt.Sprintf("0-%d", half-1) {
			t.Errorf("status: %v", res.header)
		}
		// Another who may push can't touch it.
		other := f.login(f.robot(ns, "read", "write"), "repository:a/x:pull,push")
		f.want(f.v2("GET", at, other, nil, nil), 404)
		f.want(f.v2("PUT", at+"?digest="+digestOf(data), token, nil, data[half:]), 201)
		if got := f.want(f.v2("GET", "/v2/a/x/blobs/"+digestOf(data), token, nil, nil), 200); !bytes.Equal(got.body, data) {
			t.Error("the blob is another")
		}
		f.want(f.v2("PUT", at+"?digest="+digestOf(data), token, nil, nil), 404)

		// Content that isn't what it says is not kept.
		f.want(f.v2("POST", "/v2/a/x/blobs/uploads/?digest="+digestOf([]byte("good")), token, nil, []byte("evil")), 400)
		f.want(f.v2("HEAD", "/v2/a/x/blobs/"+digestOf([]byte("good")), token, nil, nil), 404)
		at = f.want(f.v2("POST", "/v2/a/x/blobs/uploads/", token, nil, nil), 202).header.Get("Location")
		f.want(f.v2("DELETE", at, token, nil, nil), 204)
		f.want(f.v2("GET", at, token, nil, nil), 404)
	})
}

func TestAccessNeedsAnExplicitGrant(t *testing.T) {
	each(t, func(f *factory) {
		open := f.namespace("noproject", "")
		one, two := f.namespace("one", "prj_1"), f.namespace("two", "prj_2")
		for _, ns := range []string{open, one, two} {
			f.repository(ns, "x")
		}
		all := []string{"repository:noproject/x:pull,push,delete", "repository:one/x:pull,push,delete", "repository:two/x:pull,push,delete"}
		m := func(repo string) string { return "/v2/" + repo + "/manifests/latest" }

		res := f.want(f.v2("GET", m("noproject/x"), "", nil, nil), 401)
		if want := `Bearer realm="` + f.url + `/v2/token",service="factory-registry/`; !strings.HasPrefix(res.header.Get("WWW-Authenticate"), want) ||
			!strings.HasSuffix(res.header.Get("WWW-Authenticate"), `,scope="repository:noproject/x:pull"`) {
			t.Errorf("challenge: %s", res.header.Get("WWW-Authenticate"))
		}
		f.want(f.v2("GET", "/v2/", "", nil, nil), 401)
		f.want(f.v2("GET", "/v2/token", "", nil, nil), 401)
		f.want(f.v2("GET", "/v2/token", "fak_wrong", nil, nil), 401)

		// A stranger may not see any content, and what exists looks the same as what
		// doesn't.
		stranger := f.login(f.oidc.token(t, "stranger"), all...)
		f.want(f.v2("GET", "/v2/", stranger, nil, nil), 200)
		for _, repo := range []string{"noproject/x", "one/x", "two/x", "none/x"} {
			f.want(f.v2("GET", m(repo), stranger, nil, nil), 401)
			f.want(f.v2("POST", "/v2/"+repo+"/blobs/uploads/", stranger, nil, nil), 401)
			f.want(f.v2("DELETE", m(repo), stranger, nil, nil), 401)
		}

		// The service admin pushes, pulls and deletes everywhere, without a grant
		// there.
		admin := f.login(f.admin(), all...)
		for _, repo := range []string{"noproject/x", "one/x", "two/x"} {
			image := f.image(repo, admin, domain.MediaOCIManifest, "admin")
			d := f.pushManifest(repo, "latest", admin, domain.MediaOCIManifest, image)
			if got := f.want(f.v2("GET", m(repo), admin, nil, nil), 200); !bytes.Equal(got.body, image) {
				t.Errorf("%s: pulled another manifest", repo)
			}
			f.want(f.v2("GET", m(repo), stranger, nil, nil), 401)
			f.want(f.v2("DELETE", "/v2/"+repo+"/manifests/"+d, admin, nil, nil), 202)
			f.want(f.v2("GET", m(repo), admin, nil, nil), 404)
		}
		f.want(f.v2("GET", m("none/x"), admin, nil, nil), 401)

		// A grant on one namespace opens no other, and reading is not writing.
		grant := f.grant("user:reader", one, "", "read")
		token := f.login(f.oidc.token(t, "reader"), all...)
		f.want(f.v2("GET", m("one/x"), token, nil, nil), 404)
		f.want(f.v2("GET", m("two/x"), token, nil, nil), 401)
		f.want(f.v2("GET", m("noproject/x"), token, nil, nil), 401)
		f.want(f.v2("POST", "/v2/one/x/blobs/uploads/", token, nil, nil), 401)
		f.want(f.v2("DELETE", m("one/x"), token, nil, nil), 401)
		// A token has only what was asked for.
		f.want(f.v2("GET", m("one/x"), f.login(f.oidc.token(t, "reader")), nil, nil), 401)
		// Taking the grant away works on tokens that are out there.
		f.api(204, f.admin(), "DELETE", "/grants/"+grant, nil)
		f.want(f.v2("GET", m("one/x"), token, nil, nil), 403)

		// Projects get access only to their own namespaces.
		f.api(400, f.admin(), "POST", "/grants", obj{"principal": "project:prj_1", "capability": "registry:read", "namespace_id": open})
		f.api(400, f.admin(), "POST", "/grants", obj{"principal": "project:prj_1", "capability": "registry:read", "namespace_id": two})
		f.api(400, f.admin(), "POST", "/grants", obj{"principal": "user:x", "capability": "registry:read"})
		if e := f.api(400, f.admin(), "POST", "/grants", obj{"principal": "robot", "capability": "registry:read", "namespace_id": two}); e["field"] != "principal" {
			t.Errorf("a principal of no kind: %v", e)
		}

		// A namespace's admin manages that one only.
		f.grant("user:lead", one, "", "admin")
		lead := f.oidc.token(t, "lead")
		f.api(201, lead, "POST", "/namespaces/"+one+"/repositories", obj{"name": "y", "idempotency_key": "y"})
		f.api(404, lead, "POST", "/namespaces/"+two+"/repositories", obj{"name": "y", "idempotency_key": "y"})
		f.api(404, lead, "GET", "/namespaces/"+two, nil)
		f.api(403, lead, "PATCH", "/namespaces/"+one, obj{"quota_bytes": 1 << 40})
		f.api(403, lead, "POST", "/namespaces", obj{"slug": "mine", "idempotency_key": "m"})
		f.api(403, lead, "POST", "/grants", obj{"principal": "user:lead", "capability": "registry:admin"})
		f.api(403, lead, "GET", "/settings", nil)
		if n := len(f.api(200, lead, "GET", "/namespaces", nil)["namespaces"].([]any)); n != 1 {
			t.Errorf("the lead sees %d namespaces", n)
		}
	})
}

func TestProjectMembersFromHive(t *testing.T) {
	t.Parallel()
	hive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("ETag", `"1"`)
		_, _ = io.WriteString(w, `{"etag":"1","teams":[{"id":"t","slug":"t","members":[{"kind":"user","principal":"member"}],"projects":[{"id":"prj_1","name":"One"}]}]}`)
	}))
	defer hive.Close()
	cfg, i := configFor(t, filepath.Join(t.TempDir(), "db"))
	cfg.Hive.URL = hive.URL
	f := start(t, cfg, i)
	one := f.namespace("one", "prj_1")
	f.repository(one, "x")
	scope := "repository:one/x:pull,push"
	status := func(who string) int {
		return f.v2("GET", "/v2/one/x/manifests/latest", f.login(f.oidc.token(t, who), scope), nil, nil).code
	}
	if got := status("member"); got != 401 {
		t.Errorf("being in the project alone gave access: %d", got)
	}
	f.grant("project:prj_1", one, "", "read")
	for deadline := time.Now().Add(10 * time.Second); status("member") != 404; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the member can't read")
		}
	}
	if got := status("stranger"); got != 401 {
		t.Errorf("a stranger got %d", got)
	}
}

func TestMountNeedsBothGrants(t *testing.T) {
	each(t, func(f *factory) {
		source, target := f.namespace("source", ""), f.namespace("target", "")
		f.repository(source, "x")
		f.repository(target, "x")
		writer := f.login(f.robot(source, "read", "write"), "repository:source/x:pull,push")
		blob := []byte("secret")
		d := f.pushBlob("source/x", writer, blob)
		scopes := []string{"repository:target/x:pull,push", "repository:source/x:pull"}
		mount := "/v2/target/x/blobs/uploads/?mount=" + d + "&from=source/x"
		absent := func(token string) {
			t.Helper()
			f.want(f.v2("HEAD", "/v2/target/x/blobs/"+d, token, nil, nil), 404)
		}

		// Without a grant to read the source: an ordinary upload, as if it wasn't there.
		outsider := f.robot(target, "read", "write")
		token := f.login(outsider, scopes...)
		f.want(f.v2("POST", mount, token, nil, nil), 202)
		absent(token)

		k := f.api(201, f.admin(), "POST", "/api-keys", obj{"name": "both"})
		who := k["principal"].(string)
		f.grant(who, target, "", "read", "write")
		read := f.grant(who, source, "", "read")
		// The token was not made for the source.
		narrow := f.login(k["key"].(string), scopes[0])
		f.want(f.v2("POST", mount, narrow, nil, nil), 202)
		absent(narrow)
		// The grant was taken away after the token was made.
		token = f.login(k["key"].(string), scopes...)
		f.api(204, f.admin(), "DELETE", "/grants/"+read, nil)
		f.want(f.v2("POST", mount, token, nil, nil), 202)
		absent(token)

		f.grant(who, source, "", "read")
		f.want(f.v2("POST", mount, token, nil, nil), 201)
		if got := f.want(f.v2("GET", "/v2/target/x/blobs/"+d, token, nil, nil), 200); !bytes.Equal(got.body, blob) {
			t.Error("another blob was mounted")
		}
		// Reading the source is not writing to it.
		f.want(f.v2("POST", "/v2/source/x/blobs/uploads/?mount="+d+"&from=target/x", token, nil, nil), 401)
	})
}

func TestNamesUsedAgainStartEmpty(t *testing.T) {
	each(t, func(f *factory) {
		ns := f.namespace("team", "")
		old := f.repository(ns, "app")
		k := f.api(201, f.admin(), "POST", "/api-keys", obj{"name": "app"})
		f.grant(k["principal"].(string), "", old, "read", "write", "admin")
		scope := "repository:team/app:pull,push,delete"
		token := f.login(k["key"].(string), scope)
		m := f.image("team/app", token, domain.MediaOCIManifest, "old")
		f.pushManifest("team/app", "v1", token, domain.MediaOCIManifest, m)

		// Renamed: the new name works after a new token at most, the old is gone.
		f.api(200, f.admin(), "PATCH", "/repositories/"+old, obj{"name": "renamed"})
		f.want(f.v2("GET", "/v2/team/app/manifests/v1", token, nil, nil), 401)
		f.want(f.v2("GET", "/v2/team/renamed/manifests/v1", token, nil, nil), 200)

		// Another repository under the old name: the grant and token are not for it.
		next := f.repository(ns, "app")
		if next == old {
			t.Fatal("the ID was used again")
		}
		f.want(f.v2("GET", "/v2/team/app/manifests/v1", token, nil, nil), 401)
		f.want(f.v2("GET", "/v2/team/app/manifests/v1", f.login(k["key"].(string), scope), nil, nil), 401)

		// Deleted and made again: nothing of the old one is there for those who may read.
		reader := f.robot(ns, "read", "write")
		before := f.login(reader, scope, "repository:team/renamed:pull,push")
		f.want(f.v2("GET", "/v2/team/renamed/manifests/v1", before, nil, nil), 200)
		f.api(204, f.admin(), "DELETE", "/repositories/"+old, nil)
		if left, _ := filepath.Glob(filepath.Join(f.cfg.DataDir, "blobs", ns, old)); len(left) != 0 {
			t.Errorf("content left: %v", left)
		}
		f.repository(ns, "renamed")
		f.want(f.v2("GET", "/v2/team/renamed/manifests/v1", before, nil, nil), 401)
		after := f.login(reader, "repository:team/renamed:pull")
		f.want(f.v2("GET", "/v2/team/renamed/manifests/v1", after, nil, nil), 404)
		f.want(f.v2("GET", "/v2/team/renamed/blobs/"+digestOf([]byte("layer old")), after, nil, nil), 404)

		// The same with the namespace: a grant on it doesn't follow its slug.
		other := f.namespace("gone", "")
		insider := f.robot(other, "read")
		f.api(204, f.admin(), "DELETE", "/namespaces/"+other, nil)
		f.repository(f.namespace("gone", ""), "x")
		f.want(f.v2("GET", "/v2/gone/x/tags/list", f.login(insider, "repository:gone/x:pull"), nil, nil), 401)
	})
}

func TestTokensAreGoodForOneAPIOnly(t *testing.T) {
	each(t, func(f *factory) {
		ns := f.namespace("a", "")
		f.repository(ns, "x")
		f.grant("user:admin", ns, "", "read")
		key := f.api(201, f.admin(), "POST", "/api-keys", obj{"name": "mine", "personal": true})["key"].(string)
		registry := f.login(key, "repository:a/x:pull")
		f.want(f.v2("GET", "/v2/a/x/tags/list", registry, nil, nil), 200)
		f.api(200, key, "GET", "/settings", nil) // it is the admin's own key

		f.api(401, registry, "GET", "/namespaces", nil)
		f.api(401, registry, "GET", "/settings", nil)
		for _, secret := range []string{f.admin(), key} {
			f.want(f.v2("GET", "/v2/", secret, nil, nil), 401)
			f.want(f.v2("GET", "/v2/a/x/tags/list", secret, nil, nil), 401)
		}
		f.want(f.v2("GET", "/v2/token", registry, nil, nil), 401) // nor does one get another
		res, err := f.request("GET", f.url+"/v2/a/x/tags/list", "Basic YTpi", nil, nil)
		must(t, err)
		f.want(res, 401)

		// The control API takes nothing that a browser would send on its own.
		basic := &http.Request{Header: http.Header{}}
		basic.SetBasicAuth("x", key)
		res, err = f.request("GET", f.url+"/api/v1/namespaces", basic.Header.Get("Authorization"), nil, nil)
		must(t, err)
		f.want(res, 401)
		res, err = f.request("POST", f.url+"/api/v1/namespaces", "Bearer "+key,
			map[string]string{"Sec-Fetch-Site": "cross-site", "Content-Type": "application/json"}, []byte(`{"slug":"evil"}`))
		must(t, err)
		f.want(res, 403)

		// The OAuth2 form of the exchange.
		form := "grant_type=password&username=x&scope=repository:a/x:pull&password=" + key
		res = f.want(f.v2("POST", "/v2/token", "", map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, []byte(form)), 200)
		f.want(f.v2("GET", "/v2/a/x/tags/list", res.json(t)["access_token"].(string), nil, nil), 200)

		// A key can't make keys, and stops working when it is deleted.
		f.api(403, key, "POST", "/api-keys", obj{"name": "next", "personal": true})
		id := f.api(200, f.admin(), "GET", "/api-keys", nil)["api_keys"].([]any)[0].(obj)["key_id"].(string)
		f.api(204, f.admin(), "DELETE", "/api-keys/"+id, nil)
		f.api(401, key, "GET", "/namespaces", nil)
	})
}

func TestLimits(t *testing.T) {
	each(t, func(f *factory) {
		ns := f.namespace("a", "")
		repo := f.repository(ns, "x")
		f.repository(ns, "y")
		token := f.login(f.robot(ns, "read", "write"), "repository:a/x:pull,push", "repository:a/y:pull,push")
		set := func(name string, value int) { f.api(200, f.admin(), "PATCH", "/settings", obj{name: value}) }
		push := func(name string, size int, fill string) int {
			data := bytes.Repeat([]byte(fill), size)
			return f.v2("POST", "/v2/a/"+name+"/blobs/uploads/?digest="+digestOf(data), token, nil, data).code
		}
		expect := func(got, want int) {
			t.Helper()
			if got != want {
				t.Fatalf("got %d, want %d", got, want)
			}
		}
		usedBytes := func() float64 {
			return f.api(200, f.admin(), "GET", "/repositories/"+repo, nil)["used_bytes"].(float64)
		}

		set("max_blob_bytes", 1000)
		expect(push("x", 1001, "a"), 413)
		expect(push("x", 1000, "a"), 201)
		set("max_manifest_bytes", 1024)
		f.want(f.v2("PUT", "/v2/a/x/manifests/v1", token, map[string]string{"Content-Type": domain.MediaOCIManifest}, make([]byte, 1025)), 413)
		if n := usedBytes(); n != 1000 {
			t.Fatalf("%v bytes used: a refused upload was counted", n)
		}

		f.api(200, f.admin(), "PATCH", "/repositories/"+repo, obj{"quota_bytes": 1500})
		expect(push("x", 501, "b"), 403)
		expect(push("y", 501, "b"), 201)
		f.api(200, f.admin(), "PATCH", "/namespaces/"+ns, obj{"quota_bytes": 2000})
		expect(push("y", 500, "c"), 403)
		expect(push("y", 499, "c"), 201)
		f.api(200, f.admin(), "PATCH", "/namespaces/"+ns, obj{"quota_bytes": 5000})
		set("global_quota_bytes", 2100)
		expect(push("y", 101, "d"), 403)
		// A mount counts too.
		f.want(f.v2("POST", "/v2/a/y/blobs/uploads/?mount="+digestOf(bytes.Repeat([]byte("a"), 1000))+"&from=a/x", token, nil, nil), 403)
		set("global_quota_bytes", 1<<30)
		f.api(400, f.admin(), "PATCH", "/settings", obj{"max_concurrent_transfers": 0})

		// One slot, held by an upload that has not ended.
		set("max_concurrent_transfers", 1)
		at := f.want(f.v2("POST", "/v2/a/x/blobs/uploads/", token, nil, nil), 202).header.Get("Location")
		body, feed := io.Pipe()
		var wg sync.WaitGroup
		wg.Go(func() {
			req, _ := http.NewRequest("PATCH", f.url+at, body)
			req.Header.Set("Authorization", "Bearer "+token)
			if res, err := f.client.Do(req); err != nil || res.StatusCode != 202 {
				t.Errorf("the slow upload failed: %v %v", res, err)
			}
		})
		_, err := feed.Write([]byte("x"))
		must(t, err)
		f.waitForTransfer() // before asking for a slot, which could take the only one
		if res := f.want(f.v2("GET", "/v2/a/x/tags/list", token, nil, nil), 429); res.header.Get("Retry-After") == "" {
			t.Error("it doesn't say when to try again")
		}
		must(t, feed.Close())
		wg.Wait()
		f.want(f.v2("GET", "/v2/a/x/tags/list", token, nil, nil), 200)
	})
}

func TestRestartKeepsEverything(t *testing.T) {
	each(t, func(f *factory) {
		ns := f.namespace("a", "")
		f.repository(ns, "x")
		key := f.robot(ns, "read", "write")
		token := f.login(key, "repository:a/x:pull,push")
		m := f.image("a/x", token, domain.MediaOCIManifest, "kept")
		f.pushManifest("a/x", "v1", token, domain.MediaOCIManifest, m)
		id := f.api(200, f.admin(), "GET", "/instance", nil)["factory_id"]
		f.stop()
		f.start()
		if again := f.api(200, f.admin(), "GET", "/instance", nil)["factory_id"]; again != id {
			t.Errorf("the instance was %v and is %v", id, again)
		}
		for _, token := range []string{token, f.login(key, "repository:a/x:pull")} {
			if got := f.want(f.v2("GET", "/v2/a/x/manifests/v1", token, nil, nil), 200); !bytes.Equal(got.body, m) {
				t.Error("the manifest is another")
			}
			f.want(f.v2("GET", "/v2/a/x/blobs/"+digestOf([]byte("layer kept")), token, nil, nil), 200)
		}
	})
}

func TestDeleteAndCollect(t *testing.T) {
	each(t, func(f *factory) {
		ns := f.namespace("a", "")
		repo := f.repository(ns, "x")
		key := f.robot(ns, "read", "write", "admin", "gc")
		token := f.login(key, "repository:a/x:*")
		m := f.image("a/x", token, domain.MediaOCIManifest, "one")
		d := f.pushManifest("a/x", "v1", token, domain.MediaOCIManifest, m)
		layer := "/v2/a/x/blobs/" + digestOf([]byte("layer one"))
		f.want(f.v2("DELETE", layer, token, nil, nil), 409)
		f.pushManifest("a/x", "v2", token, domain.MediaOCIManifest, m)
		f.want(f.v2("DELETE", "/v2/a/x/manifests/v2", token, nil, nil), 202)
		f.want(f.v2("GET", "/v2/a/x/manifests/v1", token, nil, nil), 200)
		f.want(f.v2("DELETE", "/v2/a/x/manifests/"+d, token, nil, nil), 202)
		f.want(f.v2("GET", "/v2/a/x/manifests/v1", token, nil, nil), 404)

		// What was pushed just now stays: its manifest may be on the way.
		if out := f.api(200, key, "POST", "/repositories/"+repo+"/gc", nil); out["deleted_blobs"].(float64) != 0 {
			t.Errorf("collected %v", out)
		}
		f.api(200, f.admin(), "POST", "/repositories/"+repo+"/gc", nil) // a service admin needs no grant for it
		f.grant("user:lead", "", repo, "admin")
		f.api(403, f.oidc.token(t, "lead"), "POST", "/repositories/"+repo+"/gc", nil) // a repository's admin does
		f.want(f.v2("DELETE", layer, token, nil, nil), 202)
		f.want(f.v2("GET", layer, token, nil, nil), 404)
	})
}

func TestCreateOnlyWithIdempotency(t *testing.T) {
	each(t, func(f *factory) {
		in := obj{"slug": "a", "idempotency_key": "k1"}
		first := f.api(201, f.admin(), "POST", "/namespaces", in)
		if again := f.api(201, f.admin(), "POST", "/namespaces", in); again["namespace_id"] != first["namespace_id"] {
			t.Error("a repeated create made another")
		}
		f.api(409, f.admin(), "POST", "/namespaces", obj{"slug": "a", "idempotency_key": "k2"})
		f.api(409, f.admin(), "POST", "/namespaces", obj{"slug": "b", "idempotency_key": "k1"})
		repos := fmt.Sprintf("/namespaces/%s/repositories", first["namespace_id"])
		repo := f.api(201, f.admin(), "POST", repos, obj{"name": "deep/er/x", "idempotency_key": "K"})
		if repo["full_name"] != "a/deep/er/x" || repo["factory_id"] != first["factory_id"] {
			t.Errorf("repository: %v", repo)
		}
		f.api(409, f.admin(), "POST", repos, obj{"name": "deep/er/x", "idempotency_key": "L"})
		for _, bad := range []string{"", "..", "a/../b", "/x", "UP", "a//b"} {
			f.api(400, f.admin(), "POST", repos, obj{"name": bad, "idempotency_key": "b"})
			f.api(400, f.admin(), "POST", "/namespaces", obj{"slug": bad, "idempotency_key": "b"})
		}
		// Pushing doesn't create.
		token := f.login(f.robot(first["namespace_id"].(string), "read", "write"), "repository:a/new:pull,push")
		f.want(f.v2("POST", "/v2/a/new/blobs/uploads/", token, nil, nil), 401)
	})
}

// objectStore is enough of S3 for Factory. It checks that no request carries a
// credential of the registry.
type objectStore struct {
	*httptest.Server
	mu      sync.Mutex
	objects map[string][]byte
	parts   map[string]map[int][]byte // of multipart uploads, by their ID
	leaked  []string
	// before is asked about each request, if set. It answers with a status to
	// refuse it, or 0. It may block.
	before atomic.Pointer[func(*http.Request) int]
}

func newObjectStore(t *testing.T) *objectStore {
	s := &objectStore{objects: map[string][]byte{}, parts: map[string]map[int][]byte{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

func (s *objectStore) serve(w http.ResponseWriter, r *http.Request) {
	if before := s.before.Load(); before != nil {
		if status := (*before)(r); status != 0 {
			w.WriteHeader(status)
			return
		}
	}
	// A body that was cut off is stored nowhere.
	sent, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(400)
		return
	}
	if strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING") {
		sent = unchunk(sent)
	}
	query := r.URL.Query()
	id := query.Get("uploadId")
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer") || r.Header.Get("Authorization") != "" && r.URL.Query().Has("X-Amz-Signature") {
		s.leaked = append(s.leaked, r.Method+" "+r.URL.Path)
	}
	switch from := r.Header.Get("X-Amz-Copy-Source"); {
	case r.Method == "POST" && query.Has("uploads"):
		id = strings.ToLower(rand.Text())
		s.parts[id] = map[int][]byte{}
		_, _ = io.WriteString(w, "<InitiateMultipartUploadResult><UploadId>"+id+"</UploadId></InitiateMultipartUploadResult>")
	case id != "" && s.parts[id] == nil:
		w.WriteHeader(404)
	case r.Method == "PUT" && id != "":
		n, _ := strconv.Atoi(query.Get("partNumber"))
		s.parts[id][n] = sent
		w.Header().Set("ETag", `"e"`)
	case r.Method == "POST" && id != "":
		var whole []byte
		for n := 1; n <= len(s.parts[id]); n++ {
			whole = append(whole, s.parts[id][n]...)
		}
		s.objects[r.URL.Path] = whole
		delete(s.parts, id)
		_, _ = io.WriteString(w, `<CompleteMultipartUploadResult><Bucket>images</Bucket><Key>k</Key><ETag>"e"</ETag></CompleteMultipartUploadResult>`)
	case r.Method == "DELETE" && id != "":
		delete(s.parts, id)
		w.WriteHeader(204)
	case r.Method == "PUT" && from != "":
		s.objects[r.URL.Path] = s.objects["/"+strings.TrimPrefix(from, "/")]
		_, _ = io.WriteString(w, `<CopyObjectResult><ETag>"e"</ETag><LastModified>2026-01-01T00:00:00Z</LastModified></CopyObjectResult>`)
	case r.Method == "PUT":
		s.objects[r.URL.Path] = sent
		w.Header().Set("ETag", `"e"`)
	case r.Method == "DELETE":
		delete(s.objects, r.URL.Path)
		w.WriteHeader(204)
	case r.URL.Query().Has("list-type"):
		out := "<ListBucketResult><IsTruncated>false</IsTruncated>"
		for _, name := range slices.Sorted(maps.Keys(s.objects)) {
			if key := strings.TrimPrefix(name, "/images/"); strings.HasPrefix(key, query.Get("prefix")) {
				out += fmt.Sprintf("<Contents><Key>%s</Key><Size>%d</Size></Contents>", key, len(s.objects[name]))
			}
		}
		_, _ = io.WriteString(w, out+"</ListBucketResult>")
	default:
		body, ok := s.objects[r.URL.Path]
		if !ok {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("ETag", `"e"`)
		http.ServeContent(w, r, "", time.Unix(1, 0), bytes.NewReader(body))
	}
}

// unchunk takes the frames of a signed streaming body off.
func unchunk(b []byte) (out []byte) {
	for {
		head, rest, _ := bytes.Cut(b, []byte("\r\n"))
		var n int
		if _, err := fmt.Sscanf(string(head), "%x", &n); err != nil || n == 0 {
			return out
		}
		out, b = append(out, rest[:n]...), rest[n+2:]
	}
}

func (s *objectStore) names() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(maps.Keys(s.objects))
}

// unfinished is how many multipart uploads were neither completed nor aborted.
func (s *objectStore) unfinished() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.parts)
}

func TestObjectStorageServesDownloads(t *testing.T) {
	t.Parallel()
	store := newObjectStore(t)
	cfg, i := configFor(t, filepath.Join(t.TempDir(), "db"))
	secret := filepath.Join(t.TempDir(), "secret")
	must(t, os.WriteFile(secret, []byte("s3secret\n"), 0o600))
	// Clients reach it under another host name than Factory's.
	public := strings.Replace(store.URL, "127.0.0.1", "localhost", 1)
	cfg.S3 = config.S3{Endpoint: store.URL, PublicEndpoint: public, Region: "auto", Bucket: "images", AccessKeyID: "id", SecretKeyFile: secret, PathStyle: true}
	f := start(t, cfg, i)
	ns := f.namespace("a", "")
	x, y := f.repository(ns, "x"), f.repository(ns, "y")
	token := f.login(f.robot(ns, "read", "write"), "repository:a/x:pull,push", "repository:a/y:pull,push")
	blob := []byte("bytes that never pass Factory again")
	d := f.pushBlob("a/x", token, blob)
	f.want(f.v2("POST", "/v2/a/y/blobs/uploads/?mount="+d+"&from=a/x", token, nil, nil), 201)
	object := func(repo string) string {
		return "/images/blobs/" + ns + "/" + repo + "/sha256/" + strings.TrimPrefix(d, "sha256:")
	}
	want := []string{object(x), object(y)}
	slices.Sort(want)
	if got := store.names(); !slices.Equal(got, want) {
		t.Fatalf("objects: %v", got)
	}

	res := f.want(f.v2("GET", "/v2/a/x/blobs/"+d, token, nil, nil), 307)
	link := res.header.Get("Location")
	if !strings.HasPrefix(link, public+object(x)+"?") || !strings.Contains(link, "X-Amz-Signature=") || !strings.Contains(link, "X-Amz-Expires=300") {
		t.Errorf("not a signed link: %s", link)
	}
	if strings.Contains(link, token) || len(res.body) != 0 || res.header.Get("Authorization") != "" || res.header.Get("Cache-Control") != "no-store" {
		t.Errorf("the redirect says too much: %v %q", res.header, res.body)
	}
	if head := f.want(f.v2("HEAD", "/v2/a/x/blobs/"+d, token, nil, nil), 200); head.header.Get("Content-Length") != fmt.Sprint(len(blob)) {
		t.Errorf("HEAD: %v", head.header)
	}
	f.want(f.v2("GET", "/v2/a/x/blobs/"+d, "", nil, nil), 401) // no link without a token

	// A client that follows it, as container tools do.
	req, err := http.NewRequest("GET", f.url+"/v2/a/x/blobs/"+d, nil)
	must(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	got, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	must(t, err)
	defer got.Body.Close() //nolint:errcheck // only read
	body, err := io.ReadAll(got.Body)
	must(t, err)
	if got.StatusCode != 200 || !bytes.Equal(body, blob) || got.Request.URL.Host != strings.TrimPrefix(public, "http://") {
		t.Errorf("following the link: %d %q", got.StatusCode, body)
	}
	if len(store.leaked) != 0 {
		t.Errorf("the storage got registry credentials: %v", store.leaked)
	}
	f.api(204, f.admin(), "DELETE", "/repositories/"+x, nil)
	if got := store.names(); !slices.Equal(got, []string{object(y)}) {
		t.Errorf("after deleting x: %v", got)
	}
}

func TestListenersAndShutdown(t *testing.T) {
	t.Parallel()
	dir, ca := t.TempDir(), newAuthority(t)
	caFile := filepath.Join(dir, "ca.crt")
	must(t, os.WriteFile(caFile, pemOf(ca), 0o600))
	serverCert, serverKey := ca.issue(t, dir, "server.test", x509.ExtKeyUsageServerAuth)
	clientCert, clientKey := ca.issue(t, dir, "builder.agents.test", x509.ExtKeyUsageClientAuth)
	strayCert, strayKey := ca.issue(t, dir, "builder.elsewhere.test", x509.ExtKeyUsageClientAuth)

	cfg, i := configFor(t, filepath.Join(dir, "db"))
	cfg.TLS = config.TLS{CertFile: serverCert, KeyFile: serverKey}
	cfg.MTLS = config.MTLS{Addr: anyPort, CertFile: serverCert, KeyFile: serverKey, ClientCAFile: caFile, SANSuffix: "agents.test"}
	f := &factory{T: t, cfg: cfg, oidc: i, client: ca.client(t, "", "")}
	f.start()

	uiCode := 267 // built without the UI, unless with the tag "ui"
	if web.Files() != nil {
		uiCode = 200
	}
	for path, code := range map[string]int{"/v1/health": 200, "/ui/health": uiCode, "/metrics": 200, "/v2/": 401, "/elsewhere": 404} {
		f.want(f.v2("GET", path, "", nil, nil), code)
	}
	if m := f.v2("GET", "/ui/health", "", nil, nil).json(t); m["name"] != "factory" || m["status"] != "ok" {
		t.Errorf("manifest: %v", m)
	}
	if m := f.v2("GET", "/metrics", "", nil, nil); !bytes.Contains(m.body, []byte("factory_database_up 1")) {
		t.Error("no metrics of the database")
	}

	// An agent signs in with its certificate, on the other listener.
	ns := f.namespace("a", "")
	f.repository(ns, "x")
	f.grant("mtls:builder", ns, "", "read", "write")
	agent := &factory{T: t, cfg: cfg, oidc: i, url: "https://" + f.mtlsAddr, client: ca.client(t, clientCert, clientKey)}
	challenge := agent.want(agent.v2("GET", "/v2/a/x/tags/list", "", nil, nil), 401).header.Get("WWW-Authenticate")
	if !strings.Contains(challenge, `realm="`+agent.url+`/v2/token"`) {
		t.Errorf("challenge: %s", challenge)
	}
	token := agent.want(agent.v2("GET", "/v2/token?scope=repository:a/x:pull,push", "", nil, nil), 200).json(t)["token"].(string)
	agent.pushBlob("a/x", token, []byte("from an agent"))
	stray := &factory{T: t, url: agent.url, client: ca.client(t, strayCert, strayKey)}
	stray.want(stray.v2("GET", "/v2/token", "", nil, nil), 401)
	if _, err := ca.client(t, "", "").Get(agent.url + "/v1/health"); err == nil {
		t.Error("the listener took a client without a certificate")
	}

	// A request under way ends before the daemon does.
	at := agent.want(agent.v2("POST", "/v2/a/x/blobs/uploads/", token, nil, nil), 202).header.Get("Location")
	body, feed := io.Pipe()
	answered := make(chan int, 1)
	go func() {
		req, _ := http.NewRequest("PATCH", agent.url+at, body)
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := agent.client.Do(req)
		if err != nil {
			t.Errorf("the upload was cut: %v", err)
			answered <- 0
			return
		}
		answered <- res.StatusCode
	}()
	_, err := feed.Write([]byte("begun"))
	must(t, err)
	f.waitForTransfer()
	go func() {
		time.Sleep(200 * time.Millisecond)
		_, _ = feed.Write([]byte(" and ended"))
		_ = feed.Close()
	}()
	f.stop()
	if code := <-answered; code != 202 {
		t.Errorf("the upload got %d", code)
	}
}

// TestObjectStorageIsCollected reads an image config from the object storage,
// and deletes there what nothing needs.
func TestObjectStorageIsCollected(t *testing.T) {
	t.Parallel()
	store := newObjectStore(t)
	cfg, i := configFor(t, filepath.Join(t.TempDir(), "db"))
	secret := filepath.Join(t.TempDir(), "secret")
	must(t, os.WriteFile(secret, []byte("s3secret\n"), 0o600))
	cfg.S3 = config.S3{Endpoint: store.URL, Region: "auto", Bucket: "images", AccessKeyID: "id", SecretKeyFile: secret, PathStyle: true}
	f := start(t, cfg, i)
	ns := f.namespace("a", "")
	x := f.repository(ns, "x")
	token := f.login(f.robot(ns, "read", "write"), "repository:a/x:pull,push")
	m := f.image("a/x", token, domain.MediaOCIManifest, "arm64")
	d := f.pushManifest("a/x", "v1", token, domain.MediaOCIManifest, m)
	got := &factoryv1.ImageManifest{}
	if code, e := f.call(f.admin(), "GET", "/repositories/"+x+"/images/"+d, nil, got); code != 200 || got.Platforms[0].Architecture != "arm64" {
		t.Errorf("image: %d %v %v", code, e, got)
	}
	kept := store.names()
	f.pushBlob("a/x", token, []byte("nobody needs this"))
	f.age()
	if out := f.collect(f.collector(), factoryv1.GCMode_GC_MODE_SWEEP); out.DeletedBlobs != 1 || out.DeletedBlobBytes != 17 {
		t.Errorf("collected %v", out)
	}
	if now := store.names(); len(kept) != 2 || !slices.Equal(now, kept) {
		t.Errorf("objects: %v, not %v", now, kept)
	}
}
