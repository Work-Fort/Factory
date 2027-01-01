// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	factoryv1 "github.com/Work-Fort/Proto/gen/go/workfort/factory/v1"
	"google.golang.org/protobuf/proto"

	"github.com/Work-Fort/Factory/internal/domain"
)

// index pushes a multi-platform image and returns the index with its children.
func (f *factory) index(repo, token, tag, content string) (index string, children []string, body []byte) {
	f.Helper()
	var parts []obj
	for _, arch := range []string{"amd64", "arm64"} {
		config := []byte(fmt.Sprintf(`{"os":"linux","architecture":%q,"config":{"Labels":{"built-by":%q}}}`, arch, content))
		layer := []byte("layer " + content + " " + arch)
		f.pushBlob(repo, token, config)
		f.pushBlob(repo, token, layer)
		m, err := json.Marshal(obj{"schemaVersion": 2, "mediaType": domain.MediaOCIManifest, "config": descriptor(ociConfig, config),
			"layers": []obj{descriptor(ociLayer, layer)}})
		must(f.T, err)
		children = append(children, f.pushManifest(repo, digestOf(m), token, domain.MediaOCIManifest, m))
		d := descriptor(domain.MediaOCIManifest, m)
		d["platform"] = obj{"os": "linux", "architecture": arch}
		parts = append(parts, d)
	}
	body, err := json.Marshal(obj{"schemaVersion": 2, "mediaType": domain.MediaOCIIndex, "manifests": parts,
		"annotations": obj{"org.opencontainers.image.revision": "claimed " + content}})
	must(f.T, err)
	if tag == "" {
		tag = digestOf(body)
	}
	return f.pushManifest(repo, tag, token, domain.MediaOCIIndex, body), children, body
}

func (f *factory) denied(res response, what string) {
	f.Helper()
	if res.code != 403 || !strings.Contains(string(res.body), `"DENIED"`) {
		f.Errorf("%s: got %d %s, want 403 DENIED", what, res.code, res.body)
	}
}

func TestProtectedContentStays(t *testing.T) {
	each(t, func(f *factory) {
		ns := f.namespace("a", "")
		id := f.repository(ns, "x")
		token := f.login(f.robot(ns, "read", "write", "admin"), "repository:a/x:pull,push,delete")
		at := "/v2/a/x/manifests/"
		oci := map[string]string{"Content-Type": domain.MediaOCIIndex}
		one, children, oneBody := f.index("a/x", token, "v1", "one")
		_, _, twoBody := f.index("a/x", token, "latest", "two")
		f.want(f.v2("PUT", at+"v0", token, oci, oneBody), 201)
		f.want(f.v2("PUT", at+"v0", token, oci, twoBody), 201) // no policy yet
		f.policy(id, 1, "v*")

		f.denied(f.v2("PUT", at+"v1", token, oci, twoBody), "moving a release tag")
		f.want(f.v2("PUT", at+"v1", token, oci, oneBody), 201) // the same again moves nothing
		f.want(f.v2("PUT", at+"v2", token, oci, oneBody), 201) // a new one can be made
		f.want(f.v2("PUT", at+"latest", token, oci, oneBody), 201)
		f.want(f.v2("PUT", at+"latest", token, oci, twoBody), 201)
		f.denied(f.v2("DELETE", at+"v1", token, nil, nil), "deleting a release tag")
		f.denied(f.v2("DELETE", at+one, token, nil, nil), "deleting its index")
		for _, child := range children {
			f.denied(f.v2("DELETE", at+child, token, nil, nil), "deleting a child of its index")
		}
		layer := "/v2/a/x/blobs/" + digestOf([]byte("layer one arm64"))
		f.denied(f.v2("DELETE", layer, token, nil, nil), "deleting a layer of a child")
		f.api(409, f.admin(), "DELETE", "/repositories/"+id, nil)
		if got := f.want(f.v2("GET", at+"v1", token, nil, nil), 200); got.header.Get("Docker-Content-Digest") != one {
			t.Error("v1 moved")
		}

		// The same for a pin, once no tag protects it.
		f.policy(id, 2)
		f.pin(place{repo: id, digests: strings.NewReplacer()}, "production", one, 1)
		f.denied(f.v2("DELETE", at+one, token, nil, nil), "deleting a pinned index")
		f.denied(f.v2("DELETE", at+children[1], token, nil, nil), "deleting a child of a pinned index")
		f.denied(f.v2("DELETE", layer, token, nil, nil), "deleting a layer below a pin")
		f.want(f.v2("DELETE", at+"v1", token, nil, nil), 202) // the image has its pin
		f.api(409, f.admin(), "DELETE", "/repositories/"+id, nil)
		f.call(f.admin(), "POST", "/repositories/"+id+"/pins/production/delete", []byte(`{"expected_revision":1}`), &factoryv1.DeletePinResponse{})
		f.want(f.v2("DELETE", at+one, token, nil, nil), 202)
		f.want(f.v2("DELETE", at+children[1], token, nil, nil), 202)
		f.api(204, f.admin(), "DELETE", "/repositories/"+id, nil)
	})
}

func TestPinsNeedTheWholeGraph(t *testing.T) {
	each(t, func(f *factory) {
		ns := f.namespace("a", "")
		id := f.repository(ns, "x")
		token := f.login(f.robot(ns, "read", "write", "admin"), "repository:a/x:pull,push,delete")
		index, children, _ := f.index("a/x", token, "latest", "one")
		f.want(f.v2("DELETE", "/v2/a/x/manifests/"+children[0], token, nil, nil), 202)
		for digest, want := range map[string]factoryv1.FactoryErrorCode{
			index:    factoryv1.FactoryErrorCode_FACTORY_ERROR_CODE_MANIFEST_INCOMPLETE,
			digestA:  factoryv1.FactoryErrorCode_FACTORY_ERROR_CODE_MANIFEST_NOT_FOUND,
			"latest": factoryv1.FactoryErrorCode_FACTORY_ERROR_CODE_INVALID_ARGUMENT,
		} {
			_, e := f.call(f.admin(), "POST", "/repositories/"+id+"/pins", encode(t, &factoryv1.CreatePinRequest{IdempotencyKey: "k",
				PinName: "p", Digest: digest, Kind: factoryv1.ImagePinKind_IMAGE_PIN_KIND_RELEASE}), &factoryv1.ImagePin{})
			if e.GetCode() != want {
				t.Errorf("%s: %v, want %v", digest, e, want)
			}
		}
	})
}

// TestReplaceADeployedImage has garbage collected after every step, as if it
// ran all the time: the image to go back to is never without protection.
func TestReplaceADeployedImage(t *testing.T) {
	each(t, func(f *factory) {
		ns := f.namespace("a", "")
		id := f.repository(ns, "x")
		token := f.login(f.robot(ns, "read", "write"), "repository:a/x:pull,push")
		gc := f.collector()
		p := place{repo: id, digests: strings.NewReplacer()}
		pullable := func(index string, children []string, content string) {
			t.Helper()
			f.age()
			f.collect(gc, factoryv1.GCMode_GC_MODE_SWEEP)
			for _, d := range append(children, index) {
				f.want(f.v2("GET", "/v2/a/x/manifests/"+d, token, nil, nil), 200)
			}
			for _, arch := range []string{"amd64", "arm64"} {
				f.want(f.v2("GET", "/v2/a/x/blobs/"+digestOf([]byte("layer "+content+" "+arch)), token, nil, nil), 200)
			}
		}
		old, oldChildren, _ := f.index("a/x", token, "latest", "old")
		f.pin(p, "production", old, 1)
		next, nextChildren, _ := f.index("a/x", token, "latest", "next") // old has no tag now
		pullable(old, oldChildren, "old")
		f.pin(p, "rollback", old, 1)
		pullable(old, oldChildren, "old")
		move := func(name, to string, expected int64) {
			t.Helper()
			if code, e := f.call(f.admin(), "PUT", "/repositories/"+id+"/pins/"+name, encode(t, &factoryv1.UpdatePinRequest{Digest: to,
				Kind: factoryv1.ImagePinKind_IMAGE_PIN_KIND_DEPLOYED, ExpectedRevision: expected}), &factoryv1.ImagePin{}); code != 200 {
				t.Fatalf("move %s: %d %v", name, code, e)
			}
		}
		move("production", next, 1)
		pullable(old, oldChildren, "old")
		pullable(next, nextChildren, "next")
		move("production", old, 2) // rolled back
		move("rollback", next, 1)
		pullable(old, oldChildren, "old")
	})
}

func TestImagesAreDescribed(t *testing.T) {
	each(t, func(f *factory) {
		ns := f.namespace("a", "")
		id := f.repository(ns, "x")
		images := "/repositories/" + id + "/images"
		token := f.login(f.robot(ns, "read", "write"), "repository:a/x:pull,push")
		index, children, body := f.index("a/x", token, "v1", "one")
		f.policy(id, 1, "v*")
		f.pin(place{repo: id, digests: strings.NewReplacer()}, "production", index, 1)
		// What the importer says goes along as an artifact, or the digest would change.
		f.pushBlob("a/x", token, []byte("{}"))
		note, err := json.Marshal(obj{"schemaVersion": 2, "mediaType": domain.MediaOCIManifest, "artifactType": domain.ArtifactImport,
			"config": descriptor("application/vnd.oci.empty.v1+json", []byte("{}")), "layers": []obj{},
			"subject":     descriptor(domain.MediaOCIIndex, body),
			"annotations": obj{domain.AnnotationImportRef: "docker.io/valkey/valkey:8", domain.AnnotationImportDigest: index}})
		must(t, err)
		noteDigest := f.pushManifest("a/x", digestOf(note), token, domain.MediaOCIManifest, note)

		reader := f.robot(ns, "read")
		got := &factoryv1.ImageManifest{}
		f.call(reader, "GET", images+"/"+index, nil, got)
		host := strings.TrimPrefix(f.url, "http://")
		if got.PullRef != host+"/a/x@"+index || got.PushedBy == "" || got.PushedAt == nil || got.FactoryId == "" || got.FullName != "a/x" {
			t.Errorf("image: %v", got)
		}
		if len(got.Tags) != 1 || !got.Tags[0].Protected || got.Tags[0].PullRef != host+"/a/x:v1" || len(got.Pins) != 1 || got.Pins[0].PinName != "production" {
			t.Errorf("tags and pins: %v %v", got.Tags, got.Pins)
		}
		if len(got.Platforms) != 2 || got.Platforms[1].Digest != children[1] || got.Platforms[1].Architecture != "arm64" || got.Platforms[1].Os != "linux" {
			t.Errorf("platforms: %v", got.Platforms)
		}
		if m := got.ClientMetadata; m.GetImportSourceRef() != "docker.io/valkey/valkey:8" || m.GetImportSourceDigest() != index ||
			m.GetAnnotations()["org.opencontainers.image.revision"] != "claimed one" {
			t.Errorf("client metadata: %v", m)
		}
		if want := int64(len(body)) + got.Platforms[0].SizeBytes + got.Platforms[1].SizeBytes; got.SizeBytes != want {
			t.Errorf("%d bytes, not %d", got.SizeBytes, want)
		}
		child := &factoryv1.ImageManifest{}
		f.call(reader, "GET", images+"/"+children[1], nil, child)
		if len(child.Platforms) != 1 || child.Platforms[0].Architecture != "arm64" || child.ClientMetadata.GetLabels()["built-by"] != "one" ||
			child.SizeBytes != got.Platforms[1].SizeBytes || len(child.Pins) != 0 {
			t.Errorf("child: %v", child)
		}

		// Two pages: children are only in their index.
		var listed []string
		next := ""
		for range 2 {
			page := &factoryv1.ListImagesResponse{}
			f.call(reader, "GET", images+"?page_size=1&page_token="+next, nil, page)
			if len(page.Images) != 1 || page.RegistryOrigin != host {
				t.Fatalf("page: %v", page)
			}
			if page.Images[0].Digest == index && !proto.Equal(page.Images[0], got) {
				t.Errorf("listed as %v", page.Images[0])
			}
			listed, next = append(listed, page.Images[0].Digest), page.NextPageToken
			if next == "" {
				break
			}
			// A token is only for its caller and list.
			for who, path := range map[string]string{f.admin(): images, reader: "/namespaces"} {
				if code, _ := f.call(who, "GET", path+"?page_token="+next, nil, page); code != 400 {
					t.Errorf("a token of another list gave %d", code)
				}
			}
		}
		if next != "" || len(listed) != 2 || listed[0] == listed[1] || !strings.Contains(strings.Join(listed, " "), noteDigest) {
			t.Errorf("listed %v", listed)
		}

		// Garbage collection keeps what refers to a kept image.
		f.age()
		f.collect(f.collector(), factoryv1.GCMode_GC_MODE_SWEEP)
		f.want(f.v2("GET", "/v2/a/x/manifests/"+noteDigest, token, nil, nil), 200)
	})
}

func TestRetentionAccess(t *testing.T) {
	each(t, func(f *factory) {
		ns := f.namespace("a", "")
		x, y := f.repository(ns, "x"), f.repository(ns, "y")
		f.grant("user:reader", "", x, "read")
		f.grant("user:lead", "", x, "admin")
		f.grant("user:writer", "", x, "write")
		pin := []byte(`{"idempotency_key":"k","pin_name":"p","digest":"` + digestA + `","kind":"IMAGE_PIN_KIND_RELEASE"}`)
		pins := func(who, repo string, create bool) int {
			t.Helper()
			method, body := "GET", []byte(nil)
			if create {
				method, body = "POST", pin
			}
			code, e := f.call(f.oidc.token(t, who), method, "/repositories/"+repo+"/pins", body, &factoryv1.ListPinsResponse{})
			// Hidden and missing repositories look the same.
			if _, none := f.call(f.oidc.token(t, who), method, "/repositories/img_none/pins", body, &factoryv1.ListPinsResponse{}); code == 404 &&
				e.Code == factoryv1.FactoryErrorCode_FACTORY_ERROR_CODE_REPOSITORY_NOT_FOUND && !proto.Equal(e, none) {
				t.Errorf("hidden: %v, missing: %v", e, none)
			}
			return code
		}
		for _, c := range []struct {
			who    string
			repo   string
			create bool
			code   int
		}{
			{"reader", x, false, 200}, {"reader", x, true, 403}, {"reader", y, false, 404}, {"reader", y, true, 404},
			{"lead", x, false, 200}, {"lead", x, true, 404 /* the manifest */}, {"lead", y, true, 404},
			{"writer", x, false, 404}, {"stranger", x, false, 404}, {"admin", y, false, 200},
		} {
			if code := pins(c.who, c.repo, c.create); code != c.code {
				t.Errorf("%s, create %v: got %d, want %d", c.who, c.create, code, c.code)
			}
		}
		// Collecting everything takes a permission on the service: its own, or that
		// of the service admin.
		run := []byte(`{"mode":"GC_MODE_SWEEP"}`)
		f.grant("user:janitor", ns, "", "gc")
		for _, who := range []string{"janitor", "lead"} {
			if code, _ := f.call(f.oidc.token(t, who), "POST", "/gc", run, &factoryv1.RunGCResponse{}); code != 403 {
				t.Errorf("%s could collect everything: %d", who, code)
			}
		}
		for _, mode := range []string{"GC_MODE_DRY_RUN", "GC_MODE_SWEEP"} {
			f.api(200, f.admin(), "POST", "/gc", obj{"mode": mode})
		}
		f.api(200, f.admin(), "POST", "/repositories/"+x+"/gc", nil)
		gc := f.collector()
		f.api(200, gc, "POST", "/gc", obj{"mode": "GC_MODE_DRY_RUN"})
		for _, mode := range []any{"GC_MODE_UNSPECIFIED", "FROM_THE_FUTURE", 99, 0} {
			if e := f.api(400, gc, "POST", "/gc", obj{"mode": mode}); e["code"] != "FACTORY_ERROR_CODE_INVALID_GC_MODE" || e["field"] != "mode" {
				t.Errorf("mode %v: %v", mode, e)
			}
		}
		f.api(403, gc, "GET", "/settings", nil)
		// The last admin stays, however many collectors there are.
		for _, g := range f.api(200, f.admin(), "GET", "/grants", nil)["grants"].([]any) {
			if g := g.(obj); g["principal"] == "user:admin" {
				f.api(409, f.admin(), "DELETE", "/grants/"+g["grant_id"].(string), nil)
			}
		}
	})
}
