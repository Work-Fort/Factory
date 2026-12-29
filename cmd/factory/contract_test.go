// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	factoryv1 "github.com/Work-Fort/Proto/gen/go/workfort/factory/v1"
	"github.com/Work-Fort/Proto/wire"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/Work-Fort/Factory/internal/domain"
	"github.com/Work-Fort/Factory/internal/infra/sqlstore"
)

type vectors struct {
	Requests []struct {
		ID, Route, Permission, Type, Error string
		Body                               json.RawMessage
		Status                             int
	}
	PinSequences []struct {
		ID        string
		Manifests []string
		Steps     []struct {
			Op, Digest, Revision, Error string
			PinName                     string `json:"pin_name"`
			Expected                    string `json:"expected_revision"`
			Status                      int
			Kept                        []string
		}
	} `json:"pin_sequences"`
	GC struct {
		Repositories []struct {
			ID                        string `json:"image_repo_id"`
			Pinned, Tagged, Manifests []string
		}
		References            map[string][]string
		UnreferencedManifests []string `json:"unreferenced_manifests"`
		UnreferencedBlobs     []string `json:"unreferenced_blobs"`
	}
	Discovery struct {
		Namespaces, Repositories []map[string]any
		Sequences                []struct {
			ID, Route, Target string
			Calls             []struct {
				Grants    []string
				PageSize  int    `json:"page_size"`
				PageToken string `json:"page_token"`
				Status    int
				Type      string
				Body      json.RawMessage
			}
		}
	}
}

// readVectors reads vectors of the version of Proto in go.mod.
func readVectors(t *testing.T, name string, v any) {
	t.Helper()
	dir, err := exec.CommandContext(t.Context(), "go", "list", "-m", "-f", "{{.Dir}}", "github.com/Work-Fort/Proto").Output()
	must(t, err)
	raw, err := os.ReadFile(filepath.Join(strings.TrimSpace(string(dir)), "contract-tests", name))
	must(t, err)
	must(t, json.Unmarshal(raw, v))
}

func contractVectors(t *testing.T) (v vectors) {
	t.Helper()
	readVectors(t, "factory_registry.json", &v)
	if len(v.Requests) == 0 || len(v.PinSequences) == 0 || len(v.GC.Repositories) == 0 || len(v.Discovery.Sequences) == 0 {
		t.Fatal("vectors are missing")
	}
	return v
}

// age makes everything in the registry look pushed long ago, past the grace of
// garbage collection.
func (f *factory) age() {
	f.Helper()
	f.sql(`UPDATE manifests SET touched_at = 1`, `UPDATE blobs SET pushed_at = 1`)
}

// sql changes the database behind the daemon's back.
func (f *factory) sql(queries ...string) {
	f.Helper()
	driver := "sqlite"
	dsn := f.cfg.DB
	if sqlstore.IsPostgres(dsn) {
		driver = "pgx"
	} else {
		dsn = "file:" + dsn + "?_pragma=busy_timeout(5000)"
	}
	db, err := sql.Open(driver, dsn)
	must(f.T, err)
	defer db.Close() //nolint:errcheck // test cleanup
	for _, q := range queries {
		_, err := db.ExecContext(f.Context(), q)
		must(f.T, err)
	}
}

// call sends body to the control API and decodes the answer as the message out,
// or as a FactoryError. It fails on fields that the contract doesn't have,
// except the additions that are documented.
func (f *factory) call(secret, method, path string, body []byte, out proto.Message) (int, *factoryv1.FactoryError) {
	f.Helper()
	header := map[string]string{}
	if body != nil {
		header["Content-Type"] = "application/json"
	}
	res, err := f.request(method, f.url+"/api/v1"+path, "Bearer "+secret, header, body)
	must(f.T, err)
	if res.code >= 300 {
		e := &factoryv1.FactoryError{}
		if err := protojson.Unmarshal(res.body, e); err != nil || e.Message == "" {
			f.Fatalf("%s %s: %d with no FactoryError: %s", method, path, res.code, res.body)
		}
		// What is stale about retention is named, and a preview has no revision.
		isStale := e.Code == factoryv1.FactoryErrorCode_FACTORY_ERROR_CODE_STALE_REVISION
		preview := e.Field == "preview_token" || e.Field == "page_token"
		if ((e.Field != "") != (res.code == 400) && !isStale) || (e.CurrentRevision > 0) != (isStale && !preview) {
			f.Errorf("%s %s: %s", method, path, res.body)
		}
		return res.code, e
	}
	var v any
	must(f.T, json.Unmarshal(res.body, &v))
	own, err := json.Marshal(withoutUse(v))
	must(f.T, err)
	if err := protojson.Unmarshal(own, out); err != nil {
		f.Fatalf("%s %s: %v: %s", method, path, err, res.body)
	}
	return res.code, nil
}

// withoutUse takes the quota and use off, which Factory adds to namespaces and
// repositories.
func withoutUse(v any) any {
	switch v := v.(type) {
	case map[string]any:
		delete(v, "quota_bytes")
		delete(v, "used_bytes")
		for _, inner := range v {
			withoutUse(inner)
		}
	case []any:
		for _, inner := range v {
			withoutUse(inner)
		}
	}
	return v
}

func newMessage(t *testing.T, name string) proto.Message {
	t.Helper()
	kind, err := protoregistry.GlobalTypes.FindMessageByName(protoreflect.FullName(name))
	must(t, err)
	return kind.New().Interface()
}

func encode(t *testing.T, m proto.Message) []byte {
	t.Helper()
	body, err := wire.Marshal(m)
	must(t, err)
	return body
}

const (
	digestA = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	digestD = "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
)

// place is a repository with two images, A and D of the vectors.
type place struct {
	ns, repo, name, token string
	digests               *strings.Replacer // from the vectors' to the real ones
	back                  *strings.Replacer
}

func (f *factory) place(slug string) place {
	f.Helper()
	p := place{ns: f.namespace(slug, ""), name: slug + "/x"}
	p.repo = f.repository(p.ns, "x")
	p.token = f.login(f.robot(p.ns, "read", "write", "admin"), "repository:"+p.name+":pull,push,delete")
	var pairs, back []string
	for _, d := range []string{digestA, digestD} {
		m := f.image(p.name, p.token, domain.MediaOCIManifest, slug+d[7:8])
		real := f.pushManifest(p.name, digestOf(m), p.token, domain.MediaOCIManifest, m)
		pairs, back = append(pairs, d, real), append(back, real, d)
	}
	p.digests, p.back = strings.NewReplacer(pairs...), strings.NewReplacer(back...)
	return p
}

func (f *factory) collector() string {
	f.Helper()
	k := f.api(201, f.admin(), "POST", "/api-keys", obj{"name": "collector"})
	f.grant(k["principal"].(string), "", "", "gc")
	return k["key"].(string)
}

func (f *factory) collect(secret string, mode factoryv1.GCMode) *factoryv1.RunGCResponse {
	f.Helper()
	out := &factoryv1.RunGCResponse{}
	if code, e := f.call(secret, "POST", "/gc", encode(f.T, &factoryv1.RunGCRequest{Mode: mode}), out); code != 200 {
		f.Fatalf("garbage collection: %d %v", code, e)
	}
	return out
}

func TestContractRequests(t *testing.T) {
	v := contractVectors(t)
	each(t, func(f *factory) {
		gc := f.collector()
		stranger := f.oidc.token(t, "stranger")
		for i, r := range v.Requests {
			p := f.place(fmt.Sprintf("r%d", i))
			method, path, _ := strings.Cut(r.Route, " /api/v1")
			path = strings.NewReplacer("{namespace_id}", p.ns, "{image_repo_id}", p.repo, "{pin_name}", "production").Replace(path)
			if method == "PUT" && strings.Contains(path, "/pins/") || strings.HasSuffix(path, "/delete") {
				f.pin(p, "production", digestD, 7) // the revision that the vectors expect
			}
			if r.ID == "tag-policy-clear" {
				f.policy(p.repo, 1, "v*")
			}
			// The vectors' slug and name are the same in several of them.
			body := []byte(strings.NewReplacer(`"library"`, fmt.Sprintf(`"library%d"`, i)).Replace(p.digests.Replace(string(r.Body))))
			secret := f.admin()
			if r.Permission == "registry:gc" {
				secret = gc
			}
			out := map[string]proto.Message{"CreateNamespaceRequest": &factoryv1.Namespace{}, "CreateImageRepositoryRequest": &factoryv1.ImageRepository{},
				"CreatePinRequest": &factoryv1.ImagePin{}, "UpdatePinRequest": &factoryv1.ImagePin{}, "DeletePinRequest": &factoryv1.DeletePinResponse{},
				"UpdateTagPolicyRequest": &factoryv1.TagPolicy{}, "RunGCRequest": &factoryv1.RunGCResponse{}}[r.Type[strings.LastIndex(r.Type, ".")+1:]]
			if code, _ := f.call(stranger, method, path, body, out); code != 403 && code != 404 && r.Status != 400 {
				t.Errorf("%s: a stranger got %d", r.ID, code)
			}
			code, e := f.call(secret, method, path, body, out)
			if code != r.Status || e.GetCode().String() != r.Error && r.Error != "" {
				t.Errorf("%s: got %d %v, want %d %s", r.ID, code, e, r.Status, r.Error)
			}
			if r.Status == 201 { // a repeated create gets the same answer
				again := proto.Clone(out)
				proto.Reset(again)
				if code, _ := f.call(secret, method, path, body, again); code != 201 || !proto.Equal(out, again) {
					t.Errorf("%s again: %d %v, not %v", r.ID, code, again, out)
				}
			}
		}
	})
}

// pin makes a pin at a revision, by making and deleting it before.
func (f *factory) pin(p place, name, digest string, revision int64) {
	f.Helper()
	path := "/repositories/" + p.repo + "/pins"
	for r := int64(1); ; r++ {
		out := &factoryv1.ImagePin{}
		code, e := f.call(f.admin(), "POST", path, encode(f.T, &factoryv1.CreatePinRequest{IdempotencyKey: rand.Text(), PinName: name,
			Digest: p.digests.Replace(digest), Kind: factoryv1.ImagePinKind_IMAGE_PIN_KIND_DEPLOYED}), out)
		if code != 201 || out.Revision != r {
			f.Fatalf("pin %s: %d %v %v", name, code, e, out)
		}
		if r == revision {
			return
		}
		if code, e := f.call(f.admin(), "POST", path+"/"+name+"/delete", encode(f.T, &factoryv1.DeletePinRequest{ExpectedRevision: r}),
			&factoryv1.DeletePinResponse{}); code != 200 {
			f.Fatalf("unpin %s: %d %v", name, code, e)
		}
	}
}

func (f *factory) policy(repo string, expected int64, patterns ...string) {
	f.Helper()
	if code, e := f.call(f.admin(), "PUT", "/repositories/"+repo+"/tag-policy",
		encode(f.T, &factoryv1.UpdateTagPolicyRequest{ImmutablePatterns: patterns, ExpectedRevision: expected}), &factoryv1.TagPolicy{}); code != 200 {
		f.Fatalf("tag policy: %d %v", code, e)
	}
}

func TestContractPinSequences(t *testing.T) {
	v := contractVectors(t)
	each(t, func(f *factory) {
		gc := f.collector()
		for i, seq := range v.PinSequences {
			p := f.place(fmt.Sprintf("s%d", i))
			path := "/repositories/" + p.repo + "/pins"
			for n, s := range seq.Steps {
				in := obj{"pin_name": s.PinName, "digest": p.digests.Replace(s.Digest), "kind": "IMAGE_PIN_KIND_DEPLOYED",
					"expected_revision": s.Expected, "idempotency_key": fmt.Sprint(n)}
				method, to := "POST", path
				var out proto.Message = &factoryv1.ImagePin{}
				switch s.Op {
				case "sweep":
					f.age()
					f.collect(gc, factoryv1.GCMode_GC_MODE_SWEEP)
					list := &factoryv1.ListImagesResponse{}
					f.call(f.admin(), "GET", "/repositories/"+p.repo+"/images", nil, list)
					var kept []string
					for _, m := range list.Images {
						kept = append(kept, p.back.Replace(m.Digest))
					}
					slices.Sort(kept)
					if !slices.Equal(kept, s.Kept) {
						t.Errorf("%s: step %d kept %v", seq.ID, n, kept)
					}
					continue
				case "create":
					delete(in, "expected_revision")
				case "update":
					method, to = "PUT", path+"/"+s.PinName
				case "delete":
					to, out = path+"/"+s.PinName+"/delete", &factoryv1.DeletePinResponse{}
				}
				body, err := json.Marshal(in)
				must(t, err)
				code, e := f.call(f.admin(), method, to, body, out)
				if code != s.Status || s.Error != "" && e.GetCode().String() != s.Error {
					t.Errorf("%s: step %d got %d %v, want %d %s", seq.ID, n, code, e, s.Status, s.Error)
				}
				if pin, ok := out.(*factoryv1.ImagePin); ok && s.Revision != "" && fmt.Sprint(pin.Revision) != s.Revision {
					t.Errorf("%s: step %d has revision %d, want %s", seq.ID, n, pin.Revision, s.Revision)
				}
			}
		}
	})
}

// TestContractGarbage builds the graph of the vectors and compares what the
// mark phase finds, in a dry run and in a sweep.
func TestContractGarbage(t *testing.T) {
	v := contractVectors(t).GC
	each(t, func(f *factory) {
		gc := f.collector()
		var bytes, blobBytes int64
		type stored struct {
			repo, token, digest string
			body                []byte
		}
		manifests := map[string]stored{}
		for i, r := range v.Repositories {
			ns := f.namespace(fmt.Sprintf("n%d", i), "")
			name := fmt.Sprintf("n%d/x", i)
			id := f.repository(ns, "x")
			token := f.login(f.robot(ns, "read", "write"), "repository:"+name+":pull,push")
			for _, m := range slices.Backward(r.Manifests) { // children come first
				doc, kind := obj{"schemaVersion": 2, "mediaType": domain.MediaOCIManifest}, domain.MediaOCIManifest
				var parts []obj
				for _, ref := range v.References[m] {
					if child, ok := manifests[ref]; ok {
						kind = domain.MediaOCIIndex
						parts = append(parts, descriptor(domain.MediaOCIManifest, child.body))
						continue
					}
					f.pushBlob(name, token, []byte(ref))
					parts = append(parts, descriptor(ociLayer, []byte(ref)))
				}
				if kind == domain.MediaOCIIndex {
					doc["mediaType"], doc["manifests"] = kind, parts
				} else {
					doc["config"], doc["layers"] = parts[0], parts[1:]
				}
				body, err := json.Marshal(doc)
				must(t, err)
				ref := digestOf(body)
				if slices.Contains(r.Tagged, m) {
					ref = "latest"
				}
				manifests[m] = stored{name, token, f.pushManifest(name, ref, token, kind, body), body}
				if slices.Contains(r.Pinned, m) {
					f.pin(place{repo: id, digests: strings.NewReplacer()}, "p", manifests[m].digest, 1)
				}
			}
		}
		for _, m := range v.UnreferencedManifests {
			bytes += int64(len(manifests[m].body))
		}
		for _, b := range v.UnreferencedBlobs {
			blobBytes += int64(len(b))
		}
		if out := f.collect(gc, factoryv1.GCMode_GC_MODE_DRY_RUN); out.UnreferencedManifests != 0 || out.UnreferencedBlobs != 0 {
			t.Errorf("within the grace period: %v", out)
		}
		f.age()
		for _, mode := range []factoryv1.GCMode{factoryv1.GCMode_GC_MODE_DRY_RUN, factoryv1.GCMode_GC_MODE_SWEEP} {
			out := f.collect(gc, mode)
			want := &factoryv1.RunGCResponse{FactoryId: out.FactoryId, Mode: mode, UnreferencedManifests: int64(len(v.UnreferencedManifests)),
				UnreferencedManifestBytes: bytes, UnreferencedBlobs: int64(len(v.UnreferencedBlobs)), UnreferencedBlobBytes: blobBytes,
				PinnedDigests: 1, WritesPausedMs: out.WritesPausedMs}
			if mode == factoryv1.GCMode_GC_MODE_SWEEP {
				want.DeletedManifests, want.DeletedManifestBytes = want.UnreferencedManifests, bytes
				want.DeletedBlobs, want.DeletedBlobBytes = want.UnreferencedBlobs, blobBytes
			}
			if !proto.Equal(out, want) {
				t.Errorf("got %v, want %v", out, want)
			}
		}
		for name, m := range manifests {
			code := 200
			if slices.Contains(v.UnreferencedManifests, name) {
				code = 404
			}
			f.want(f.v2("GET", "/v2/"+m.repo+"/manifests/"+m.digest, m.token, nil, nil), code)
			for _, ref := range v.References[name] {
				if _, child := manifests[ref]; child {
					continue
				}
				code := 200
				if slices.Contains(v.UnreferencedBlobs, ref) {
					code = 404
				}
				if got := f.want(f.v2("GET", "/v2/"+m.repo+"/blobs/"+digestOf([]byte(ref)), m.token, nil, nil), code); code == 200 && string(got.body) != ref {
					t.Errorf("%s is now %q", ref, got.body)
				}
			}
		}
		if out := f.collect(gc, factoryv1.GCMode_GC_MODE_SWEEP); out.UnreferencedManifests != 0 || out.UnreferencedBlobs != 0 {
			t.Errorf("a second sweep found %v", out)
		}
	})
}

// TestContractDiscovery makes each sequence's calls with the grants of the
// moment, and compares the answers with the IDs of the vectors put in.
func TestContractDiscovery(t *testing.T) {
	v := contractVectors(t).Discovery
	each(t, func(f *factory) {
		var ids []string // of the vectors, then the real ones
		add := func(theirs, ours any) { ids = append(ids, ours.(string), theirs.(string)) }
		real := map[string]string{}
		for _, n := range v.Namespaces {
			project, _ := n["project_id"].(string)
			id := f.namespace(n["slug"].(string), project)
			add(n["namespace_id"], id)
			real[n["namespace_id"].(string)] = id
		}
		for _, r := range v.Repositories {
			id := f.repository(real[r["namespace_id"].(string)], r["name"].(string))
			add(r["image_repo_id"], id)
			real[r["image_repo_id"].(string)] = id
		}
		add("fac_01", f.api(200, f.admin(), "GET", "/instance", nil)["factory_id"])
		normal := strings.NewReplacer(ids...)
		for _, seq := range v.Sequences {
			k := f.api(201, f.admin(), "POST", "/api-keys", obj{"name": seq.ID})
			who, key := k["principal"].(string), k["key"].(string)
			target := real[seq.Target]
			if target == "" {
				target = seq.Target
			}
			tokens := map[string]string{"": ""}
			for i, call := range seq.Calls {
				var grants []string
				for _, g := range call.Grants {
					kind, id, _ := strings.Cut(g, ":")
					if kind == "namespace" {
						grants = append(grants, f.grant(who, real[id], "", "read"))
					} else {
						grants = append(grants, f.grant(who, "", real[id], "read"))
					}
				}
				path := strings.NewReplacer("GET /api/v1", "", "{namespace_id}", target, "{image_repo_id}", target).Replace(seq.Route)
				if call.PageSize > 0 {
					path += fmt.Sprintf("?page_size=%d&page_token=%s", call.PageSize, tokens[call.PageToken])
				}
				want, got := newMessage(t, call.Type), newMessage(t, call.Type)
				must(t, protojson.Unmarshal(call.Body, want))
				code, e := f.call(key, "GET", path, nil, got)
				if e != nil {
					got = e
					e.Message = want.(*factoryv1.FactoryError).Message // for people
				}
				token := func(m proto.Message) (s string) {
					if m, ok := m.(interface{ GetNextPageToken() string }); ok {
						s = m.GetNextPageToken()
					}
					return s
				}
				if next := token(got); (next != "") != (token(want) != "") {
					t.Errorf("%s: call %d has next_page_token %q", seq.ID, i, next)
				} else if next != "" {
					tokens[token(want)] = next
				}
				if a, b := timeless(t, normal, got), timeless(t, strings.NewReplacer(), want); code != call.Status || a != b {
					t.Errorf("%s: call %d got %d %s, want %d %s", seq.ID, i, code, a, call.Status, b)
				}
				for _, g := range grants {
					f.api(204, f.admin(), "DELETE", "/grants/"+g, nil)
				}
			}
		}
	})
}

// timeless writes m with one time for all times and one token for all tokens.
func timeless(t *testing.T, ids *strings.Replacer, m proto.Message) string {
	t.Helper()
	var v any
	must(t, json.Unmarshal([]byte(ids.Replace(string(encode(t, m)))), &v))
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, inner := range v {
				if k == "created_at" || k == "next_page_token" {
					v[k] = "some"
				}
				walk(inner)
			}
		case []any:
			for _, inner := range v {
				walk(inner)
			}
		}
	}
	walk(v)
	out, err := json.Marshal(v)
	must(t, err)
	return string(out)
}
