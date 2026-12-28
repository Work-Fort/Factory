// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/rand"
	"encoding/json"
	"net/http"
	"testing"

	factoryv1 "github.com/Work-Fort/Proto/gen/go/workfort/factory/v1"

	"github.com/Work-Fort/Factory/internal/domain"
)

const (
	refused = factoryv1.FactoryErrorCode_FACTORY_ERROR_CODE_PERMISSION_DENIED
	stale   = factoryv1.FactoryErrorCode_FACTORY_ERROR_CODE_STALE_REVISION
)

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	must(t, err)
	return data
}

// shared is a repository that several installations pin images of.
type shared struct {
	*factory
	ns, repo, digest string
	token            string // to pull and push
}

func newShared(f *factory) shared {
	f.Helper()
	ns := f.namespace("a", "")
	s := shared{factory: f, ns: ns, repo: f.repository(ns, "x"), token: f.login(f.robot(ns, "read", "write"), "repository:a/x:pull,push")}
	s.digest, _, _ = f.index("a/x", s.token, "latest", "one")
	return s
}

func (s shared) user(name string) string { return s.oidc.token(s.T, name) }

// delegate lets a user manage the pins below prefix, and returns the grant's ID.
func (s shared) delegate(name, prefix string, more obj) string {
	s.Helper()
	in := obj{"principal": "user:" + name, "capability": "registry:pin", "image_repo_id": s.repo, "pin_prefix": prefix}
	for k, v := range more {
		in[k] = v
	}
	g := s.api(201, s.admin(), "POST", "/grants", in)
	if g["pin_prefix"] != prefix {
		s.Fatalf("granted %v", g)
	}
	return g["grant_id"].(string)
}

// change sends a pin operation and expects code.
func (s shared) change(code int, who, method, path string, body obj) (*factoryv1.ImagePin, *factoryv1.FactoryError) {
	s.Helper()
	data := mustJSON(s.T, body)
	out := &factoryv1.ImagePin{}
	got, e := s.call(who, method, "/repositories/"+s.repo+"/pins"+path, data, out)
	if got != code {
		s.Fatalf("%s %s %s: got %d %v, want %d", method, path, data, got, e, code)
	}
	return out, e
}

func (s shared) body(more obj) obj {
	out := obj{"digest": s.digest, "kind": "IMAGE_PIN_KIND_DEPLOYED"}
	for k, v := range more {
		out[k] = v
	}
	return out
}

func (s shared) create(code int, who, name string, more obj) (*factoryv1.ImagePin, *factoryv1.FactoryError) {
	s.Helper()
	in := s.body(obj{"pin_name": name, "idempotency_key": rand.Text()})
	for k, v := range more {
		in[k] = v
	}
	return s.change(code, who, "POST", "", in)
}

func (s shared) update(code int, who, name string, revision int, more obj) (*factoryv1.ImagePin, *factoryv1.FactoryError) {
	s.Helper()
	in := s.body(obj{"expected_revision": revision})
	for k, v := range more {
		in[k] = v
	}
	return s.change(code, who, "PUT", "/"+name, in)
}

func (s shared) remove(code int, who, name string, revision int) *factoryv1.FactoryError {
	s.Helper()
	got, e := s.call(who, "POST", "/repositories/"+s.repo+"/pins/"+name+"/delete", mustJSON(s.T, obj{"expected_revision": revision}), &factoryv1.DeletePinResponse{})
	if got != code {
		s.Fatalf("delete %s: got %d %v, want %d", name, got, e, code)
	}
	return e
}

func TestPinCapabilityIsNarrow(t *testing.T) {
	each(t, func(f *factory) {
		s := newShared(f)
		y := f.repository(s.ns, "y")
		grant := s.delegate("ctl", "app.", nil)
		s.delegate("wide", "wide.", obj{"image_repo_id": "", "namespace_id": s.ns})
		repo := "/repositories/" + s.repo
		ctl, wide := s.user("ctl"), s.user("wide")
		s.create(201, ctl, "app.deployed", nil)
		s.create(201, wide, "wide.deployed", nil)

		for path, want := range map[string]int{
			"/namespaces": 200, "/namespaces/" + s.ns: 200, "/namespaces/" + s.ns + "/repositories": 200,
			repo: 200, repo + "/images": 200, repo + "/images/" + s.digest: 200, repo + "/pins": 200,
			"/repositories/" + y: 404, "/repositories/" + y + "/pins": 404, "/settings": 403,
		} {
			f.api(want, ctl, "GET", path, nil)
		}
		f.api(200, wide, "GET", "/repositories/"+y+"/pins", nil)
		if l := f.api(200, ctl, "GET", "/namespaces/"+s.ns+"/repositories", nil)["repositories"].([]any); len(l) != 1 {
			t.Errorf("sees %v", l)
		}

		for _, who := range []string{ctl, wide} {
			for _, c := range []struct {
				method, path string
				body         any
				code         int
			}{
				{"PATCH", repo, obj{"name": "z"}, 403},
				{"DELETE", repo, nil, 403},
				{"PUT", repo + "/tag-policy", obj{"immutable_patterns": []string{"*"}, "expected_revision": 1}, 403},
				{"POST", repo + "/gc", obj{}, 403},
				{"POST", "/gc", obj{"mode": "GC_MODE_DRY_RUN"}, 403},
				{"PATCH", "/settings", obj{}, 403},
				{"POST", "/grants", obj{"principal": "user:ctl", "capability": "registry:admin", "image_repo_id": s.repo}, 403},
				{"POST", "/grants", obj{"principal": "user:x", "capability": "registry:pin", "image_repo_id": s.repo, "pin_prefix": "app.",
					"replaces_grant_id": grant}, 403},
				{"DELETE", "/grants/" + grant, nil, 403},
				{"POST", "/api-keys", obj{"name": "robot"}, 403},
				{"POST", "/namespaces", obj{"slug": "z", "idempotency_key": "k"}, 403},
			} {
				f.api(c.code, who, c.method, c.path, c.body)
			}
			if g := f.api(200, who, "GET", "/grants", nil)["grants"].([]any); len(g) != 0 {
				t.Errorf("sees grants %v", g)
			}
			hidden := map[string]int{ctl: 404, wide: 403}[who] // the namespace, to who has only a repository
			f.api(hidden, who, "POST", "/namespaces/"+s.ns+"/repositories", obj{"name": "z", "idempotency_key": "k"})
			token := f.login(who, "repository:a/x:pull,push,delete")
			at := "/v2/a/x/manifests/"
			for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
				res := f.v2(method, at+"latest", token, map[string]string{"Content-Type": domain.MediaOCIIndex}, []byte("{}"))
				if res.code != 401 && res.code != 403 {
					t.Errorf("%s with registry:pin: %d %s", method, res.code, res.body)
				}
			}
			f.want(f.v2("POST", "/v2/a/x/blobs/uploads/", token, nil, nil), 401)
		}
		f.want(f.v2("GET", "/v2/a/x/manifests/latest", s.token, nil, nil), 200) // all is still there
	})
}

func TestPinGrantsAreChecked(t *testing.T) {
	each(t, func(f *factory) {
		s := newShared(f)
		y := f.repository(s.ns, "y")
		grant := func(code int, capability, ns, repo, prefix string) obj {
			t.Helper()
			in := obj{"principal": "user:" + rand.Text(), "capability": "registry:" + capability, "namespace_id": ns, "image_repo_id": repo}
			if prefix != "" {
				in["pin_prefix"] = prefix
			}
			return f.api(code, f.admin(), "POST", "/grants", in)
		}
		for _, bad := range []string{"", "app", ".", "App.", "a/", "."} {
			if e := grant(400, "pin", "", s.repo, bad); e["field"] != "pin_prefix" {
				t.Errorf("%q: %v", bad, e)
			}
		}
		for _, c := range []string{"read", "write", "admin", "gc"} {
			if e := grant(400, c, s.ns, "", "app."); e["field"] != "pin_prefix" {
				t.Errorf("%s: %v", c, e)
			}
		}
		if e := grant(400, "pin", "", "", "app."); e["field"] != "capability" {
			t.Errorf("on the service: %v", e)
		}
		grant(201, "pin", "", s.repo, "app.")
		grant(201, "pin", "", s.repo, "app2.")
		grant(201, "pin", "", s.repo, "app-")
		grant(201, "pin", "", y, "app.") // another repository
		grant(409, "pin", "", s.repo, "app.")
		grant(409, "pin", "", s.repo, "app.prod.")
		grant(409, "pin", s.ns, "", "app.")
		grant(409, "pin", s.ns, "", "app-b-")
		grant(201, "pin", s.ns, "", "all.")
		grant(409, "pin", s.ns, "", "all.b.")
		grant(409, "pin", "", y, "all.")
		prefixes := map[any]int{}
		for _, g := range f.api(200, f.admin(), "GET", "/grants", nil)["grants"].([]any) {
			prefixes[g.(obj)["pin_prefix"]]++
		}
		if prefixes["app."] != 2 || prefixes["app2."] != 1 || prefixes["all."] != 1 {
			t.Errorf("listed %v", prefixes)
		}
	})
}

func TestInstallationsAreIsolated(t *testing.T) {
	each(t, func(f *factory) {
		s := newShared(f)
		s.delegate("one", "app.", nil)
		s.delegate("two", "app2.", nil)
		one, two := s.user("one"), s.user("two")
		s.create(201, one, "app.deployed", nil)
		s.create(201, two, "app2.deployed", nil)
		for _, name := range []string{"app.", "app", "app2.x", "app-x", "other"} {
			if _, e := s.create(403, one, name, nil); e.Code != refused {
				t.Errorf("%s: %v", name, e)
			}
		}
		for _, revision := range []int{1, 9} { // the wrong one tells nothing
			if _, e := s.update(403, two, "app.deployed", revision, nil); e.Code != refused || e.CurrentRevision != 0 {
				t.Errorf("update at %d: %v", revision, e)
			}
			if e := s.remove(403, two, "app.deployed", revision); e.Code != refused || e.CurrentRevision != 0 {
				t.Errorf("delete at %d: %v", revision, e)
			}
		}
		s.create(403, one, "app.x", obj{"owner_scope": "app2."})
		s.create(403, one, "app.x", obj{"owner_scope": ""})
		s.update(403, one, "app.deployed", 1, obj{"owner_scope": ""})
		if p, _ := s.update(200, one, "app.deployed", 1, obj{"owner_scope": "app."}); p.UpdatedBy != "user:one" || p.Revision != 2 {
			t.Errorf("updated: %v", p)
		}
		if _, e := s.update(409, one, "app.deployed", 1, nil); e.Code != stale || e.CurrentRevision != 2 {
			t.Errorf("its own stale revision: %v", e)
		}

		// Deleting a pin gives its name to nobody else, and its revisions go on.
		s.remove(200, one, "app.deployed", 2)
		s.create(403, two, "app.deployed", nil)
		if p, _ := s.create(201, one, "app.deployed", nil); p.Revision != 3 {
			t.Errorf("made again: %v", p)
		}
		s.remove(200, one, "app.deployed", 3)
	})
}

func TestAdminPinsStayWithAdmins(t *testing.T) {
	each(t, func(f *factory) {
		s := newShared(f)
		s.create(201, f.admin(), "app.old", nil) // before there was a grant
		s.delegate("one", "app.", nil)
		one := s.user("one")
		for _, revision := range []int{1, 9} {
			if _, e := s.update(403, one, "app.old", revision, nil); e.CurrentRevision != 0 {
				t.Errorf("update at %d: %v", revision, e)
			}
			s.update(403, one, "app.old", revision, obj{"owner_scope": "app."}) // nor can it be claimed
			s.remove(403, one, "app.old", revision)
		}
		for _, bad := range []string{"app", "app2.", "app.old", "app.old."} {
			if _, e := s.update(400, f.admin(), "app.old", 1, obj{"owner_scope": bad}); e.Field != "owner_scope" {
				t.Errorf("%q: %v", bad, e)
			}
		}
		s.create(400, f.admin(), "app.new", obj{"owner_scope": "app2."})
		s.update(200, f.admin(), "app.old", 1, obj{"owner_scope": "app."})
		s.update(200, one, "app.old", 2, nil)

		// An admin's change of a delegated pin leaves it delegated.
		if p, _ := s.update(200, f.admin(), "app.old", 3, nil); p.UpdatedBy != "user:admin" {
			t.Errorf("changed by an admin: %v", p)
		}
		if p, _ := s.update(200, one, "app.old", 4, nil); p.UpdatedBy != "user:one" {
			t.Errorf("changed by its owner: %v", p)
		}
		s.update(200, f.admin(), "app.old", 5, obj{"owner_scope": ""})
		s.remove(403, one, "app.old", 6)
		s.create(201, f.admin(), "app.given", obj{"owner_scope": "app."})
		s.remove(200, one, "app.given", 1)
	})
}

func TestPinGrantsAreRotated(t *testing.T) {
	each(t, func(f *factory) {
		s := newShared(f)
		first := s.delegate("one", "app.", nil)
		s.create(201, s.user("one"), "app.deployed", nil)

		// Taken away and given to another.
		f.api(204, f.admin(), "DELETE", "/grants/"+first, nil)
		s.update(404, s.user("one"), "app.deployed", 1, nil)
		second := s.delegate("two", "app.", nil)
		if p, _ := s.update(200, s.user("two"), "app.deployed", 1, nil); p.UpdatedBy != "user:two" {
			t.Errorf("after a new grant: %v", p)
		}

		// In one step.
		in := obj{"principal": "user:three", "capability": "registry:pin", "image_repo_id": s.repo, "pin_prefix": "app."}
		f.api(409, f.admin(), "POST", "/grants", in)
		for _, bad := range []string{first, "grt_none"} {
			in["replaces_grant_id"] = bad
			if e := f.api(400, f.admin(), "POST", "/grants", in); e["field"] != "replaces_grant_id" {
				t.Errorf("replacing %s: %v", bad, e)
			}
		}
		s.delegate("three", "app.", obj{"replaces_grant_id": second})
		s.update(404, s.user("two"), "app.deployed", 2, nil)
		if p, _ := s.update(200, s.user("three"), "app.deployed", 2, nil); p.UpdatedBy != "user:three" {
			t.Errorf("after a replacement: %v", p)
		}
		s.remove(200, s.user("three"), "app.deployed", 3)
	})
}

func TestPinReplaysNeedTheGrant(t *testing.T) {
	each(t, func(f *factory) {
		s := newShared(f)
		grant := s.delegate("one", "app.", nil)
		one, key := s.user("one"), obj{"idempotency_key": "k"}
		s.create(201, one, "app.deployed", key)
		if p, _ := s.create(201, one, "app.deployed", key); p.Revision != 1 {
			t.Errorf("replayed: %v", p)
		}
		if _, e := s.create(409, one, "app.other", key); e.Code != factoryv1.FactoryErrorCode_FACTORY_ERROR_CODE_IDEMPOTENCY_CONFLICT {
			t.Errorf("another request with the key: %v", e)
		}
		f.api(204, f.admin(), "DELETE", "/grants/"+grant, nil)
		s.create(404, one, "app.deployed", key)
		f.grant("user:one", "", s.repo, "read")
		s.create(403, one, "app.deployed", key)
		s.delegate("one", "app2.", nil)
		s.create(403, one, "app.deployed", key)
	})
}
