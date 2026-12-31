// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	commonv1 "github.com/Work-Fort/Proto/gen/go/workfort/common/v1"
	factoryv1 "github.com/Work-Fort/Proto/gen/go/workfort/factory/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/Work-Fort/Factory/internal/domain"
	"github.com/Work-Fort/Factory/internal/infra/sqlstore"
)

type tagVector struct {
	Tag       string
	Digest    domain.Digest
	UpdatedAt time.Time `json:"updated_at"`
}

type retentionVectors struct {
	Requests []struct {
		ID, Route, Type, Error, Field string
		Body                          map[string]any
		Status                        int
	}
	Selections []struct {
		ID         string
		AsOf       time.Time `json:"as_of"`
		Rule       json.RawMessage
		Tags       []tagVector
		Protected  []domain.Digest
		Candidates []string
		Cutoff     time.Time
	}
	PolicySequences []struct {
		ID    string
		Steps []struct {
			Op     string
			Body   json.RawMessage
			Status int
			Error  json.RawMessage
			Policy json.RawMessage
		}
	} `json:"policy_sequences"`
	Previews []struct {
		ID        string
		SavedRule json.RawMessage `json:"saved_rule"`
		Calls     []struct {
			At      time.Time
			Request map[string]any
			Status  int
			Body    json.RawMessage
		}
	}
	Hidden struct {
		ManifestBytes int64                    `json:"manifest_bytes,string"`
		Blobs         map[domain.Digest]string // sizes
		Scenarios     []struct {
			ID        string
			Elsewhere []domain.Digest `json:"referenced_elsewhere"`
			Answers   []struct {
				Grants []string
				Type   string
				Body   json.RawMessage
			}
		}
	} `json:"hidden_references"`
	Applies []struct {
		ID       string
		Snapshot struct {
			Rule      json.RawMessage
			Cutoff    time.Time
			All       []tagVector `json:"repository_tags"`
			Tags      []tagVector
			Manifests []struct {
				Digest domain.Digest
			}
		}
		Sequences []struct {
			ID    string
			Calls []struct {
				Before []struct {
					tagVector
					Revision        string
					DefaultRevision string        `json:"fort_default_revision"`
					ProtectTag      string        `json:"protect_tag"`
					NeedManifest    domain.Digest `json:"need_manifest"`
					DeleteManifest  domain.Digest `json:"delete_manifest"`
				}
				Status int
				Body   json.RawMessage
			}
		}
	}
}

func readRetentionVectors(t *testing.T) (v retentionVectors) {
	t.Helper()
	readVectors(t, "factory_retention.json", &v)
	if len(v.Requests) == 0 || len(v.Selections) == 0 || len(v.PolicySequences) == 0 || len(v.Applies) == 0 {
		t.Fatal("vectors are missing")
	}
	return v
}

func ruleOf(t *testing.T, raw json.RawMessage) domain.RetentionRule {
	t.Helper()
	var r factoryv1.RetentionRule
	must(t, protojson.Unmarshal(raw, &r))
	return domain.RetentionRule{Enabled: r.Enabled, KeepLastTags: r.KeepLastTags, MaxAgeDays: r.MaxAgeDays}
}

func contentsOf(tags []tagVector) *domain.Contents {
	c := &domain.Contents{Manifests: map[domain.Digest]domain.ManifestRecord{}, Keeps: map[domain.Digest][]domain.Digest{}}
	for _, t := range tags {
		c.Tags = append(c.Tags, domain.TagBinding{Name: t.Tag, Digest: t.Digest, UpdatedAt: t.UpdatedAt})
		c.Manifests[t.Digest] = domain.ManifestRecord{Digest: t.Digest}
	}
	return c
}

func TestRetentionSelections(t *testing.T) {
	t.Parallel()
	for _, v := range readRetentionVectors(t).Selections {
		c := contentsOf(v.Tags)
		c.Pins = v.Protected
		rule := ruleOf(t, v.Rule)
		cutoff := rule.Cutoff(v.AsOf)
		if !cutoff.Equal(v.Cutoff) {
			t.Errorf("%s: cutoff %v, want %v", v.ID, cutoff, v.Cutoff)
		}
		got := []string{}
		for _, tag := range c.Surplus(rule, cutoff) {
			got = append(got, tag.Name)
		}
		if !slices.Equal(got, v.Candidates) {
			t.Errorf("%s: got %v, want %v", v.ID, got, v.Candidates)
		}
	}
}

// leftAlone are the calls that the vectors still refuse with 409 because a
// candidate no longer qualifies. It is skipped instead, with these names.
var leftAlone = map[string]struct{ tags, manifests []string }{
	"count-and-age/retagged":                {tags: []string{"b2"}},
	"count-and-age/protected-tag":           {[]string{"b1"}, []string{string(same("1"))}},
	"count-and-age/needed-manifest":         {[]string{"b2"}, []string{string(same("2"))}},
	"count-and-age/now-among-newest":        {tags: []string{"b3"}},
	"count-and-age/new-tag-on-candidate":    {manifests: []string{string(same("2"))}},
	"count-only/moved-away-and-back":        {[]string{"c2"}, []string{string(same("2"))}},
	"count-only/unknown-age-now-known":      {[]string{"legacy"}, []string{string(same("1"))}},
	"count-only/newest-in-same-second-gone": {[]string{"c2"}, []string{string(same("2"))}},
}

// TestRetentionRechecks runs what changes between a preview and its deletion in
// the vectors. What they say about access and time is tested on a daemon.
func TestRetentionRechecks(t *testing.T) {
	t.Parallel()
	ran := 0
	for _, v := range readRetentionVectors(t).Applies {
		grace := v.Snapshot.Cutoff.AddDate(1, 0, 0) // no manifest was pushed lately
		if v.Snapshot.Cutoff.IsZero() {
			grace = time.Now().AddDate(10, 0, 0)
		}
		for _, seq := range v.Sequences {
			if len(seq.Calls) != 1 {
				continue
			}
			call := seq.Calls[0]
			if len(call.Before) == 0 {
				continue
			}
			ran++
			policy := domain.RetentionPolicy{Revision: 2, Default: domain.RetentionDefault{Revision: 4}}
			snap := domain.RetentionSnapshot{Rule: ruleOf(t, v.Snapshot.Rule), Cutoff: v.Snapshot.Cutoff, Grace: grace, Revision: 2, DefaultRevision: 4}
			for _, tag := range v.Snapshot.Tags {
				snap.Tags = append(snap.Tags, domain.TagBinding{Name: tag.Tag, Digest: tag.Digest, UpdatedAt: tag.UpdatedAt})
			}
			for _, m := range v.Snapshot.Manifests {
				snap.Manifests = append(snap.Manifests, domain.ManifestRecord{Digest: m.Digest, Size: 1024})
			}
			tags := slices.Clone(v.Snapshot.All)
			then := []func(*domain.Contents){func(c *domain.Contents) { // also those that lose their tag
				for _, m := range snap.Manifests {
					c.Manifests[m.Digest] = m
				}
			}}
			for _, b := range call.Before {
				switch {
				case b.Revision != "":
					policy.Revision++
				case b.DefaultRevision != "":
					policy.Default.Revision++
				case b.ProtectTag != "":
					then = append(then, func(c *domain.Contents) { c.Policy.Patterns = []string{b.ProtectTag} })
				case b.NeedManifest != "":
					then = append(then, func(c *domain.Contents) { c.Pins = append(c.Pins, b.NeedManifest) })
				case b.DeleteManifest != "":
					tags = slices.DeleteFunc(tags, func(t tagVector) bool { return t.Digest == b.DeleteManifest })
					then = append(then, func(c *domain.Contents) { delete(c.Manifests, b.DeleteManifest) })
				default:
					tags = slices.DeleteFunc(tags, func(t tagVector) bool { return t.Tag == b.Tag })
					if b.Digest != "" {
						tags = append(tags, b.tagVector)
					}
				}
			}
			c := contentsOf(tags)
			for _, change := range then {
				change(c)
			}
			gone, manifests, err := snap.Recheck(c, policy, grace)
			if want, ok := leftAlone[v.ID+"/"+seq.ID]; ok {
				got := snap.Outcome(gone, manifests)
				if err != nil || !slices.Equal(got.SkippedTags.First, want.tags) || !slices.Equal(got.SkippedManifests.First, want.manifests) ||
					len(gone) != len(snap.Tags)-len(want.tags) || len(manifests) != len(snap.Manifests)-len(want.manifests) {
					t.Errorf("%s/%s: %+v, %v, want %v", v.ID, seq.ID, got, err, want)
				}
				continue
			}
			if (err == nil) != (call.Status == 200) {
				t.Errorf("%s/%s: %v, want %d", v.ID, seq.ID, err, call.Status)
				continue
			}
			if err != nil {
				continue
			}
			var want factoryv1.ApplyRetentionResponse
			must(t, protojson.Unmarshal(call.Body, &want))
			got := snap.Outcome(gone, manifests)
			// A tag that went with its manifest is not named in the vector.
			if got.Manifests != want.DeletedManifests || !slices.Equal(got.SkippedManifests.First, want.SkippedManifests) || got.Tags > want.DeletedTags {
				t.Errorf("%s/%s: %+v, want %v", v.ID, seq.ID, got, &want)
			}
		}
	}
	if ran < 10 {
		t.Fatalf("only %d vectors ran", ran)
	}
}

// pruned is a repository with images that a rule can delete.
type pruned struct {
	*factory
	ns, repo, name, push string
}

func (f *factory) pruned(slug string) pruned {
	f.Helper()
	p := pruned{factory: f, ns: f.namespace(slug, ""), name: slug + "/x"}
	p.repo = f.repository(p.ns, "x")
	p.push = f.login(f.robot(p.ns, "read", "write", "admin"), "repository:"+p.name+":pull,push,delete")
	return p
}

// image pushes an image under tags, and returns its digest.
func (p pruned) tagged(content string, tags ...string) string {
	p.Helper()
	m := p.image(p.name, p.push, domain.MediaOCIManifest, content)
	for _, tag := range tags {
		p.pushManifest(p.name, tag, p.push, domain.MediaOCIManifest, m)
	}
	return digestOf(m)
}

// old makes a tag look as old as so many days, and what was pushed past the grace.
func (p pruned) old(days int, tags ...string) {
	p.Helper()
	for _, tag := range tags {
		p.sql(fmt.Sprintf(`UPDATE tags SET updated_at = %d WHERE repo_id = '%s' AND name = '%s'`,
			time.Now().Add(-time.Duration(days)*24*time.Hour).UnixMilli(), p.repo, tag))
	}
	p.age()
}

func (p pruned) user(name string, capabilities ...string) string {
	p.Helper()
	p.grant("user:"+name, p.ns, p.repo, capabilities...)
	return p.oidc.token(p.T, name)
}

func (p pruned) rule(rule *factoryv1.RetentionRule) {
	p.Helper()
	now := &factoryv1.RetentionPolicy{}
	p.ok(p.admin(), "GET", "/repositories/"+p.repo+"/retention-policy", nil, now)
	p.ok(p.admin(), "PUT", "/repositories/"+p.repo+"/retention-policy", &factoryv1.UpdateRetentionPolicyRequest{
		Source: factoryv1.RetentionPolicySource_RETENTION_POLICY_SOURCE_CUSTOM, Rule: rule, ExpectedRevision: now.Revision}, now)
}

// ok calls the control API and expects success.
func (f *factory) ok(secret, method, path string, in, out proto.Message) {
	f.Helper()
	if code, e := f.send(secret, method, path, in, out); code != 200 {
		f.Fatalf("%s %s: %d %v", method, path, code, e)
	}
}

func (f *factory) send(secret, method, path string, in, out proto.Message) (int, *factoryv1.FactoryError) {
	f.Helper()
	var body []byte
	if in != nil {
		body = encode(f.T, in)
	}
	return f.call(secret, method, path, body, out)
}

func (f *factory) refused(secret, method, path string, in proto.Message, code int, why factoryv1.FactoryErrorCode, field string) {
	f.Helper()
	got, e := f.send(secret, method, path, in, &factoryv1.ApplyRetentionResponse{})
	if got != code || e.GetCode() != why || e.GetField() != field {
		f.Errorf("%s %s: got %d %v, want %d %v %q", method, path, got, e, code, why, field)
	}
}

const (
	staleCode    = factoryv1.FactoryErrorCode_FACTORY_ERROR_CODE_STALE_REVISION
	invalidCode  = factoryv1.FactoryErrorCode_FACTORY_ERROR_CODE_INVALID_ARGUMENT
	deniedCode   = factoryv1.FactoryErrorCode_FACTORY_ERROR_CODE_PERMISSION_DENIED
	noRepository = factoryv1.FactoryErrorCode_FACTORY_ERROR_CODE_REPOSITORY_NOT_FOUND
)

func (p pruned) preview(secret string, in *factoryv1.PreviewRetentionRequest) *factoryv1.PreviewRetentionResponse {
	p.Helper()
	out := &factoryv1.PreviewRetentionResponse{}
	p.ok(secret, "POST", "/repositories/"+p.repo+"/retention/preview", in, out)
	return out
}

func (p pruned) applyPath() string { return "/repositories/" + p.repo + "/retention/apply" }

func applyRequest(token string) *factoryv1.ApplyRetentionRequest {
	return &factoryv1.ApplyRetentionRequest{PreviewToken: token, Confirm: true, IdempotencyKey: rand.Text()}
}

func (p pruned) storage(secret string) *factoryv1.RepositoryStorage {
	p.Helper()
	out := &factoryv1.RepositoryStorage{}
	p.ok(secret, "GET", "/repositories/"+p.repo+"/storage", nil, out)
	return out
}

func (f *factory) usage(secret, query string) *commonv1.StorageUsage {
	f.Helper()
	res, err := f.request("GET", f.url+"/v1/storage/usage"+query, "Bearer "+secret, nil, nil)
	must(f.T, err)
	f.want(res, 200)
	if c := res.header.Get("Cache-Control"); c != "private, no-store" {
		f.Errorf("Cache-Control: %q", c)
	}
	out := &commonv1.StorageUsage{}
	if err := protojson.Unmarshal(res.body, out); err != nil {
		f.Fatalf("%v: %s", err, res.body)
	}
	return out
}

func (p pruned) tags() string {
	p.Helper()
	var out struct{ Tags []string }
	must(p.T, json.Unmarshal(p.want(p.v2("GET", "/v2/"+p.name+"/tags/list", p.push, nil, nil), 200).body, &out))
	return strings.Join(out.Tags, " ")
}

func TestRetentionContractRequests(t *testing.T) {
	v := readRetentionVectors(t)
	each(t, func(f *factory) {
		p := f.pruned("a")
		p.tagged("1", "one")
		p.tagged("2", "two")
		p.old(100, "one")
		p.rule(&factoryv1.RetentionRule{KeepLastTags: 1})
		token := p.preview(f.admin(), &factoryv1.PreviewRetentionRequest{}).PreviewToken
		for _, r := range v.Requests {
			method, path, _ := strings.Cut(strings.ReplaceAll(r.Route, "{image_repo_id}", p.repo), " /api/v1")
			method = strings.TrimSpace(method)
			// The revisions are those that the request is about.
			set := func(query string, field string) {
				if n, ok := r.Body[field].(string); ok && method == "PUT" {
					f.sql(fmt.Sprintf(query, n))
				}
			}
			if path == "/retention-policy" {
				set(`UPDATE retention_default SET revision = %s`, "expected_revision")
			} else {
				set(`UPDATE retention_policies SET revision = %s`, "expected_revision")
				set(`UPDATE retention_default SET revision = %s`, "expected_fort_default_revision")
			}
			if strings.HasSuffix(path, "/preview") || r.ID == "apply" {
				f.sql(`UPDATE retention_policies SET revision = 2, custom = 1, enabled = 0, keep_last_tags = 1, max_age_days = 0`,
					`UPDATE retention_default SET revision = 1`)
			}
			if _, ok := r.Body["preview_token"]; ok {
				r.Body["preview_token"] = token
			}
			body, err := json.Marshal(r.Body)
			must(t, err)
			res, err := f.request(method, f.url+"/api/v1"+path, "Bearer "+f.admin(), map[string]string{"Content-Type": "application/json"}, body)
			must(t, err)
			var e factoryv1.FactoryError
			if res.code >= 300 {
				must(t, protojson.Unmarshal(res.body, &e))
			}
			if res.code != r.Status || (r.Error != "" && e.Code.String() != r.Error) || e.Field != r.Field {
				t.Errorf("%s: %d %s, want %d %s", r.ID, res.code, res.body, r.Status, r.Field)
			}
		}
	})
}

func TestRetentionPolicySequences(t *testing.T) {
	v := readRetentionVectors(t)
	for _, seq := range v.PolicySequences {
		t.Run(seq.ID, func(t *testing.T) {
			each(t, func(f *factory) {
				p := f.pruned("a")
				for i, step := range seq.Steps {
					path := "/retention-policy"
					if step.Op == "update_repository" {
						path = "/repositories/" + p.repo + path
					}
					res, err := f.request("PUT", f.url+"/api/v1"+path, "Bearer "+f.admin(), map[string]string{"Content-Type": "application/json"}, step.Body)
					must(t, err)
					f.want(res, step.Status)
					if step.Status != 200 {
						var got, want factoryv1.FactoryError
						must(t, protojson.Unmarshal(res.body, &got))
						must(t, protojson.Unmarshal(step.Error, &want))
						if want.Message = got.Message; !proto.Equal(&got, &want) {
							t.Errorf("step %d: %v, want %v", i, &got, &want)
						}
					}
					got, want := &factoryv1.RetentionPolicy{}, &factoryv1.RetentionPolicy{}
					f.ok(f.admin(), "GET", "/repositories/"+p.repo+"/retention-policy", nil, got)
					must(t, protojson.Unmarshal(step.Policy, want))
					got.FactoryId, got.ImageRepoId, got.UpdatedAt = want.FactoryId, want.ImageRepoId, nil
					if !proto.Equal(got, want) {
						t.Errorf("step %d: %v, want %v", i, got, want)
					}
				}
			})
		})
	}
}

func TestRetentionPagesAndReplay(t *testing.T) {
	each(t, func(f *factory) {
		p := f.pruned("a")
		admin := p.user("kim", "admin")
		for i := range 4 {
			p.tagged(fmt.Sprint(i), fmt.Sprintf("t%d", i))
			p.old(100-i, fmt.Sprintf("t%d", i))
		}
		p.tagged("new", "new")
		p.age()
		previewPath := "/repositories/" + p.repo + "/retention/preview"
		p.refused(admin, "POST", previewPath, &factoryv1.PreviewRetentionRequest{}, 400, invalidCode, "candidate_rule") // no criterion
		p.rule(&factoryv1.RetentionRule{KeepLastTags: 1, MaxAgeDays: 99})
		if out := p.preview(admin, &factoryv1.PreviewRetentionRequest{CandidateRule: &factoryv1.RetentionRule{KeepLastTags: 1}}); out.TotalTags != 4 || out.PreviewToken != "" {
			t.Errorf("a rule that isn't saved: %v", out)
		}
		first := p.preview(admin, &factoryv1.PreviewRetentionRequest{})
		if first.TotalTags != 2 || first.Tags[0].Tag != "t0" || first.Cutoff == nil { // 99 days and a moment is too old too
			t.Fatalf("both criteria: %v", first)
		}
		p.rule(&factoryv1.RetentionRule{KeepLastTags: 1})
		first = p.preview(admin, &factoryv1.PreviewRetentionRequest{PageSize: 3})
		p.tagged("later", "later") // changes nothing about the snapshot
		var tags, manifests []string
		pages, page := 0, first
		for {
			pages++
			for _, x := range page.Tags {
				tags = append(tags, x.Tag)
			}
			for _, x := range page.Manifests {
				manifests = append(manifests, x.Digest)
			}
			if page.PreviewToken != first.PreviewToken || page.TotalTags != 4 || page.TotalManifests != 4 || !proto.Equal(page.AsOf, first.AsOf) {
				t.Errorf("another snapshot: %v", page)
			}
			if page.NextPageToken == "" {
				break
			}
			page = p.preview(admin, &factoryv1.PreviewRetentionRequest{PageSize: 3, PageToken: page.NextPageToken})
		}
		if pages != 3 || strings.Join(tags, " ") != "t0 t1 t2 t3" || len(manifests) != 4 || !slices.IsSorted(manifests) {
			t.Fatalf("%d pages: %v %v", pages, tags, manifests)
		}
		next := first.NextPageToken
		p.refused(admin, "POST", previewPath, &factoryv1.PreviewRetentionRequest{PageToken: next, CandidateRule: &factoryv1.RetentionRule{KeepLastTags: 1}}, 400, invalidCode, "candidate_rule")
		p.refused(f.admin(), "POST", previewPath, &factoryv1.PreviewRetentionRequest{PageToken: next}, 400, invalidCode, "page_token")
		p.refused(admin, "POST", previewPath, &factoryv1.PreviewRetentionRequest{PageSize: -1}, 400, invalidCode, "page_size")

		in := applyRequest(first.PreviewToken)
		p.refused(f.admin(), "POST", p.applyPath(), in, 400, invalidCode, "preview_token") // not issued to this caller
		p.refused(admin, "POST", p.applyPath(), applyRequest(next), 400, invalidCode, "preview_token")
		before := p.storage(admin).GetLiveBytes()
		out := &factoryv1.ApplyRetentionResponse{}
		p.ok(admin, "POST", p.applyPath(), in, out)
		if out.DeletedTags != 4 || out.DeletedManifests != 4 || out.QueuedGcBlobs != nil || out.SkippedTagsTotal != 0 {
			t.Fatalf("deleted: %v", out)
		}
		if n := before - p.storage(admin).GetLiveBytes(); n != out.DeletedManifestBytes {
			t.Errorf("%d bytes were given back, not %d", n, out.DeletedManifestBytes)
		}
		if tags := p.tags(); tags != "later new" {
			t.Errorf("left: %s", tags)
		}
		// Repeated, with the grants of now.
		again := &factoryv1.ApplyRetentionResponse{}
		p.ok(admin, "POST", p.applyPath(), in, again)
		if !proto.Equal(out, again) {
			t.Errorf("repeated: %v, want %v", again, out)
		}
		p.grant("user:kim", "", "", "gc")
		p.ok(admin, "POST", p.applyPath(), in, again)
		if again.GetQueuedGcBlobs() != 8 || again.GetQueuedGcBlobBytes() == 0 {
			t.Errorf("repeated by who may know the effects: %v", again)
		}
		other := p.preview(admin, &factoryv1.PreviewRetentionRequest{})
		if other.PreviewToken != "" && other.TotalTags == 0 && other.TotalManifests == 0 {
			t.Error("there is a token for nothing")
		}
		p.sql(`UPDATE retention_previews SET expires_at = 1`)
		p.preview(admin, &factoryv1.PreviewRetentionRequest{}) // drops them
		p.ok(admin, "POST", p.applyPath(), in, again)
		p.refused(admin, "POST", p.applyPath(), applyRequest(first.PreviewToken), 409, staleCode, "preview_token")
		if other.PreviewToken != "" {
			conflict := applyRequest(other.PreviewToken)
			conflict.IdempotencyKey = in.IdempotencyKey
			p.refused(admin, "POST", p.applyPath(), conflict, 409, factoryv1.FactoryErrorCode_FACTORY_ERROR_CODE_IDEMPOTENCY_CONFLICT, "")
		}
		// Access is checked first.
		reader, collector := p.user("ann", "read"), f.collector()
		p.refused(reader, "POST", p.applyPath(), in, 403, deniedCode, "")
		p.refused(collector, "POST", p.applyPath(), in, 404, noRepository, "")
		p.refused(collector, "POST", previewPath, &factoryv1.PreviewRetentionRequest{}, 404, noRepository, "")
		p.refused(collector, "GET", "/retention-policy", nil, 403, deniedCode, "")
		p.refused(reader, "PUT", "/repositories/"+p.repo+"/retention-policy", &factoryv1.UpdateRetentionPolicyRequest{}, 403, deniedCode, "")
		p.refused(admin, "PUT", "/retention-policy", &factoryv1.UpdateFortRetentionPolicyRequest{}, 403, deniedCode, "")
	})
}

func TestRetentionDrift(t *testing.T) {
	each(t, func(f *factory) {
		grantOf := map[string]string{}
		for i, c := range []struct {
			name   string
			change func(p pruned, old string, body []byte)
			code   int
			why    factoryv1.FactoryErrorCode
			// What is skipped of the one tag and the one manifest, and which tags stay.
			tags, manifests int64
			left            string
		}{
			{"nothing", func(pruned, string, []byte) {}, 200, 0, 0, 0, "new"},
			{"moved", func(p pruned, _ string, _ []byte) { p.tagged("another", "old") }, 200, 0, 1, 0, "new old"},
			{"pushed again", func(p pruned, old string, body []byte) {
				p.pushManifest(p.name, old, p.push, domain.MediaOCIManifest, body) // by digest: within the grace now
			}, 200, 0, 0, 1, "new"},
			{"pin", func(p pruned, old string, _ []byte) {
				p.api(201, p.admin(), "POST", "/repositories/"+p.repo+"/pins", obj{"pin_name": "p", "digest": old, "kind": "IMAGE_PIN_KIND_RELEASE", "idempotency_key": "k"})
			}, 200, 0, 1, 1, "new old"},
			{"immutable tag", func(p pruned, _ string, _ []byte) {
				p.api(200, p.admin(), "PUT", "/repositories/"+p.repo+"/tag-policy", obj{"immutable_patterns": []string{"ol*"}, "expected_revision": "1"})
			}, 200, 0, 1, 1, "new old"},
			{"referrer", func(p pruned, old string, body []byte) {
				config := []byte("{}")
				p.pushBlob(p.name, p.push, config)
				m, err := json.Marshal(obj{"schemaVersion": 2, "mediaType": domain.MediaOCIManifest, "config": descriptor("application/vnd.oci.empty.v1+json", config),
					"layers": []obj{}, "subject": obj{"mediaType": domain.MediaOCIManifest, "digest": old, "size": len(body)}})
				must(p.T, err)
				index, err := json.Marshal(obj{"schemaVersion": 2, "mediaType": domain.MediaOCIIndex, "manifests": []obj{descriptor(domain.MediaOCIManifest, body)}})
				must(p.T, err)
				p.pushManifest(p.name, digestOf(m), p.push, domain.MediaOCIManifest, m)
				p.pushManifest(p.name, "needs-old", p.push, domain.MediaOCIIndex, index)
			}, 200, 0, 0, 1, "needs-old new"},
			{"upload", func(p pruned, _ string, _ []byte) {
				p.want(p.v2("POST", "/v2/"+p.name+"/blobs/uploads/", p.push, nil, nil), 202)
			}, 200, 0, 0, 1, "new"},
			{"among the newest", func(p pruned, _ string, _ []byte) {
				p.want(p.v2("DELETE", "/v2/"+p.name+"/manifests/new", p.push, nil, nil), 202)
			}, 200, 0, 1, 1, "old"},
			{"policy", func(p pruned, _ string, _ []byte) { p.rule(&factoryv1.RetentionRule{KeepLastTags: 1}) }, 409, staleCode, 0, 0, "new old"},
			{"expired", func(p pruned, _ string, _ []byte) {
				p.sql(`DELETE FROM retention_previews WHERE repo_id = '` + p.repo + `'`)
			}, 409, staleCode, 0, 0, "new old"},
			{"revoked", func(p pruned, _ string, _ []byte) {
				p.api(204, p.admin(), "DELETE", "/grants/"+grantOf[p.repo], nil)
			}, 403, deniedCode, 0, 0, "new old"},
			{"gone", func(p pruned, _ string, _ []byte) {
				p.want(p.v2("DELETE", "/v2/"+p.name+"/manifests/old", p.push, nil, nil), 202)
			}, 200, 0, 1, 0, "new"},
			{"more qualifies", func(p pruned, _ string, _ []byte) { p.tagged("newer", "newer"); p.age() }, 200, 0, 0, 0, "new newer"},
		} {
			p := f.pruned(fmt.Sprintf("d%d", i))
			body := p.image(p.name, p.push, domain.MediaOCIManifest, "old"+p.name)
			old := p.pushManifest(p.name, "old", p.push, domain.MediaOCIManifest, body)
			p.tagged("new"+p.name, "new")
			p.old(50, "old")
			p.rule(&factoryv1.RetentionRule{KeepLastTags: 1})
			user := "kim" + p.repo
			grantOf[p.repo] = p.grant("user:"+user, p.ns, p.repo, "read", "admin")
			secret := p.oidc.token(t, user)
			in := applyRequest(p.preview(secret, &factoryv1.PreviewRetentionRequest{}).PreviewToken)
			c.change(p, old, body)
			out := &factoryv1.ApplyRetentionResponse{}
			code, e := f.send(secret, "POST", p.applyPath(), in, out)
			if code != c.code || e.GetCode() != c.why {
				t.Errorf("%s: %d %v", c.name, code, e)
			}
			if left := p.tags(); left != c.left {
				t.Errorf("%s: left are %q, want %q", c.name, left, c.left)
			}
			if c.code == 200 && (out.SkippedTagsTotal != c.tags || out.DeletedTags != 1-c.tags || out.SkippedManifestsTotal != c.manifests || out.DeletedManifests != 1-c.manifests) {
				t.Errorf("%s: %v", c.name, out)
			}
		}
	})
}

// has reports whether the repository still has a manifest.
func (p pruned) has(digest string) bool {
	p.Helper()
	return p.v2("GET", "/v2/"+p.name+"/manifests/"+digest, p.push, nil, nil).code == 200
}

func TestApplyRetentionSkipsMovedOrProtectedTagInsteadOfAborting(t *testing.T) {
	each(t, func(f *factory) {
		p := f.pruned("a")
		digests := map[string]string{}
		for i, tag := range []string{"gone1", "gone2", "moved", "pinned", "fixed"} {
			digests[tag] = p.tagged(tag, tag)
			p.old(50-i, tag)
		}
		p.tagged("new", "new")
		p.rule(&factoryv1.RetentionRule{KeepLastTags: 1})
		preview := p.preview(f.admin(), &factoryv1.PreviewRetentionRequest{})
		if preview.TotalTags != 5 || preview.TotalManifests != 5 {
			t.Fatalf("preview: %v", preview)
		}

		target := p.tagged("other", "moved")
		p.api(201, p.admin(), "POST", "/repositories/"+p.repo+"/pins", obj{"pin_name": "p", "digest": digests["pinned"], "kind": "IMAGE_PIN_KIND_RELEASE", "idempotency_key": "k"})
		p.api(200, p.admin(), "PUT", "/repositories/"+p.repo+"/tag-policy", obj{"immutable_patterns": []string{"fix*"}, "expected_revision": "1"})

		out := &factoryv1.ApplyRetentionResponse{}
		p.ok(f.admin(), "POST", p.applyPath(), applyRequest(preview.PreviewToken), out)
		kept := []string{digests["fixed"], digests["pinned"]}
		slices.Sort(kept)
		if out.DeletedTags != 2 || out.SkippedTagsTotal != 3 || !slices.Equal(out.SkippedTags, []string{"fixed", "moved", "pinned"}) {
			t.Errorf("tags: %v", out)
		}
		// Nothing leads to what the moved tag was on.
		if out.DeletedManifests != 3 || out.SkippedManifestsTotal != 2 || !slices.Equal(out.SkippedManifests, kept) {
			t.Errorf("manifests: %v", out)
		}
		if tags := p.tags(); tags != "fixed moved new pinned" {
			t.Errorf("left: %s", tags)
		}
		for tag, digest := range digests {
			if want := slices.Contains(kept, digest); p.has(digest) != want {
				t.Errorf("the image of %s is there: %v, want %v", tag, !want, want)
			}
		}
		if !p.has("moved") || !p.has(target) {
			t.Error("the moved tag has lost its image")
		}
	})
}

func TestApplyRetentionNeverDeletesTagAddedAfterPreview(t *testing.T) {
	each(t, func(f *factory) {
		p := f.pruned("a")
		old := []string{p.tagged("1", "old1"), p.tagged("2", "old2")}
		p.old(50, "old1", "old2")
		p.tagged("new", "new")
		p.rule(&factoryv1.RetentionRule{KeepLastTags: 1})
		preview := p.preview(f.admin(), &factoryv1.PreviewRetentionRequest{})
		if preview.TotalTags != 2 || preview.TotalManifests != 2 {
			t.Fatalf("preview: %v", preview)
		}

		// Both would be deleted by a preview of now: the tag is old, and nothing
		// leads to the manifest, which is past the grace.
		added := p.tagged("added", "added")
		body := p.image(p.name, p.push, domain.MediaOCIManifest, "untagged")
		untagged := p.pushManifest(p.name, digestOf(body), p.push, domain.MediaOCIManifest, body)
		p.old(60, "added")
		if now := p.preview(f.admin(), &factoryv1.PreviewRetentionRequest{}); now.TotalTags != 3 || now.TotalManifests != 4 {
			t.Fatalf("they don't qualify: %v", now)
		}

		out := &factoryv1.ApplyRetentionResponse{}
		p.ok(f.admin(), "POST", p.applyPath(), applyRequest(preview.PreviewToken), out)
		if out.DeletedTags != 2 || out.DeletedManifests != 2 || out.SkippedTagsTotal != 0 || out.SkippedManifestsTotal != 0 {
			t.Errorf("deleted: %v", out)
		}
		if tags := p.tags(); tags != "added new" {
			t.Errorf("left: %s", tags)
		}
		if !p.has(added) || !p.has(untagged) {
			t.Error("something was deleted that the preview didn't list")
		}
		if p.has(old[0]) || p.has(old[1]) {
			t.Error("what the preview listed is still there")
		}
	})
}

// TestHiddenReferences compares what callers get with and without a repository
// that they can't see and that shares a layer.
func TestHiddenReferences(t *testing.T) {
	varies := regexp.MustCompile(`"(factory_id|image_repo_id|as_of|updated_at|expires_at|preview_token|digest|id|name)":"[^"]*"`)
	each(t, func(f *factory) {
		run := func(slug string, hidden bool) (restricted, full string, freed int64) {
			p := f.pruned(slug)
			p.tagged("o"+slug, "old")
			p.tagged("n"+slug, "new")
			if hidden {
				h := f.pruned("h" + slug)
				h.tagged("o"+slug, "keep")
			}
			p.old(50, "old")
			p.rule(&factoryv1.RetentionRule{KeepLastTags: 1})
			restrictedUser, fullUser := p.user("r"+slug, "admin"), p.user("f"+slug, "admin")
			f.grant("user:f"+slug, "", "", "gc")
			usage := func(secret string) string {
				u := f.usage(secret, "")
				if u.FortTotals != nil {
					u.FortTotals = nil // of all scenarios together
				}
				return string(encode(t, u))
			}
			see := func(secret string) string {
				repo := p.api(200, secret, "GET", "/repositories/"+p.repo, nil) // with its quota
				return fmt.Sprint(repo["used_bytes"], repo["quota_bytes"]) + usage(secret) + string(encode(t, p.storage(secret))) + string(encode(t, p.preview(secret, &factoryv1.PreviewRetentionRequest{})))
			}
			full = see(fullUser)
			freed = p.storage(fullUser).GetEstimatedReclaimableBytes()
			if u := f.usage(fullUser, "").Buckets[0]; u.GetEstimatedReclaimableBytes() != freed {
				t.Errorf("the bucket says %d, and the repository %d", u.GetEstimatedReclaimableBytes(), freed)
			}
			restricted = see(restrictedUser)
			in, out := applyRequest(p.preview(restrictedUser, &factoryv1.PreviewRetentionRequest{}).PreviewToken), &factoryv1.ApplyRetentionResponse{}
			p.ok(restrictedUser, "POST", p.applyPath(), in, out)
			restricted += string(encode(t, out)) + see(restrictedUser)
			f.grant("user:r"+slug, "", "", "gc")
			p.ok(restrictedUser, "POST", p.applyPath(), in, out)
			if want := map[bool]int64{true: 0, false: 2}[hidden]; out.QueuedGcBlobs == nil || *out.QueuedGcBlobs != want {
				t.Errorf("queued: %v, want %d", out, want)
			}
			if freed != out.DeletedManifestBytes+out.GetQueuedGcBlobBytes() {
				t.Errorf("%d bytes were estimated for %v", freed, out)
			}
			return varies.ReplaceAllString(restricted, `"$1":""`), varies.ReplaceAllString(full, `"$1":""`), freed
		}
		without, fullWithout, all := run("aa", false)
		with, fullWith, some := run("bb", true)
		if without != with {
			t.Errorf("a hidden repository shows:\n%s\n%s", without, with)
		}
		if strings.Contains(with, "reclaimable") || strings.Contains(with, "queued") {
			t.Errorf("effects are told: %s", with)
		}
		if fullWithout == fullWith || some >= all {
			t.Errorf("who may know the effects is told %d and %d", all, some)
		}
	})
}

func TestStorageUsage(t *testing.T) {
	each(t, func(f *factory) {
		a, b, c := f.pruned("a"), f.pruned("b"), f.pruned("c")
		a.tagged("small", "t")
		b.tagged("large "+strings.Repeat("x", 1000), "t")
		c.tagged("middle "+strings.Repeat("x", 500), "t")
		a.rule(&factoryv1.RetentionRule{KeepLastTags: 1})
		res, err := f.request("GET", f.url+"/v1/storage/usage", "", nil, nil)
		must(t, err)
		f.want(res, 401)

		all := f.usage(f.admin(), "")
		var sum int64
		names := ""
		for _, x := range all.Buckets {
			sum += x.GetLiveBytes()
			names += x.Name + " "
			if x.Kind != "repo" || (x.EstimatedReclaimableBytes != nil) != (x.Id == a.repo) {
				t.Errorf("bucket: %v", x)
			}
		}
		if names != "b/x c/x a/x " || all.FortTotals.GetLiveBytes() != sum || all.GetVisibleLiveBytes() != sum || all.Service != "factory" ||
			all.FortTotals.PendingGcBytes == nil || all.FortTotals.LockedBackupBytes != nil || all.FortTotalsWithheld || all.Incomplete {
			t.Errorf("of an admin: %v", all)
		}
		gc := f.usage(f.collector(), "")
		if gc.FortTotals.GetLiveBytes() != sum || len(gc.Buckets) != 0 || gc.VisibleLiveBytes == nil || *gc.VisibleLiveBytes != 0 {
			t.Errorf("of who only collects garbage: %v", gc)
		}
		if other := f.usage(f.admin(), "?bucket_kind=channel"); len(other.Buckets) != 0 || other.GetVisibleLiveBytes() != sum || other.FortTotals.GetLiveBytes() != sum {
			t.Errorf("of another kind: %v", other)
		}

		// What a repository took that was deleted before this was recorded.
		f.sql(`INSERT INTO removals (repo_id, namespace_id) VALUES ('old', 'old')`)
		if u := f.usage(f.admin(), ""); u.FortTotals.PendingGcBytes != nil || u.FortTotals.GetLiveBytes() != sum {
			t.Errorf("with an unknown size: %v", u)
		}

		viewer := a.user("kim", "admin")
		grant := f.grant("user:kim", b.ns, b.repo, "read")
		one := f.usage(viewer, "?page_size=1&bucket_kind=repo")
		if one.FortTotals != nil || !one.FortTotalsWithheld || len(one.Buckets) != 1 || one.Buckets[0].Id != b.repo || one.NextPageToken == "" ||
			one.GetVisibleLiveBytes() != all.Buckets[0].GetLiveBytes()+all.Buckets[2].GetLiveBytes() {
			t.Errorf("the first page: %v", one)
		}
		two := f.usage(viewer, "?page_size=1&bucket_kind=repo&page_token="+one.NextPageToken)
		if len(two.Buckets) != 1 || two.Buckets[0].Id != a.repo || two.NextPageToken != "" || two.Buckets[0].EstimatedReclaimableBytes != nil {
			t.Errorf("the second page: %v", two)
		}
		f.api(204, f.admin(), "DELETE", "/grants/"+a.grant("user:kim", a.ns, a.repo, "read"), nil)
		f.sql(`DELETE FROM grants WHERE principal = 'user:kim' AND repo_id = '` + a.repo + `'`)
		if two = f.usage(viewer, "?page_size=1&bucket_kind=repo&page_token="+one.NextPageToken); len(two.Buckets) != 0 || two.GetVisibleLiveBytes() != all.Buckets[0].GetLiveBytes() {
			t.Errorf("the second page after a grant was taken away: %v", two)
		}
		f.api(204, f.admin(), "DELETE", "/grants/"+grant, nil)
		if none := f.usage(viewer, ""); len(none.Buckets) != 0 || none.GetVisibleLiveBytes() != 0 {
			t.Errorf("without grants: %v", none)
		}
		for _, bad := range []string{"?page_size=-1", "?page_token=x", "?page_token=" + one.NextPageToken, "?bucket_kind=repo&page_size=x"} {
			res, err := f.request("GET", f.url+"/v1/storage/usage"+bad, "Bearer "+viewer, nil, nil)
			must(t, err)
			f.want(res, 400)
		}
	})
}

func TestStorageBreakdown(t *testing.T) {
	each(t, func(f *factory) {
		p := f.pruned("a")
		kept, release := p.tagged("1", "pinned"), p.tagged("2", "v1")
		p.tagged("3", "latest")
		p.pushBlob(p.name, p.push, []byte("garbage"))
		f.api(201, f.admin(), "POST", "/repositories/"+p.repo+"/pins", obj{"pin_name": "p", "digest": kept, "kind": "IMAGE_PIN_KIND_RELEASE", "idempotency_key": "k"})
		f.api(201, f.admin(), "POST", "/repositories/"+p.repo+"/pins", obj{"pin_name": "q", "digest": release, "kind": "IMAGE_PIN_KIND_RELEASE", "idempotency_key": "l"})
		f.api(200, f.admin(), "PUT", "/repositories/"+p.repo+"/tag-policy", obj{"immutable_patterns": []string{"v*"}, "expected_revision": "1"})
		p.want(p.v2("POST", "/v2/"+p.name+"/blobs/uploads/", p.push, nil, nil), 202)
		s := p.storage(p.user("ann", "read"))
		size := s.GetUnpinnedBytes() // all three images have the same
		if size == 0 || s.GetPinnedBytes() != 2*size || s.GetImmutableTagBytes() != size || s.GetUnreferencedBytes() != 7 ||
			s.GetLiveBytes() != 3*size+7 || s.GetPinnedDigests() != 2 || s.GetProtectedTags() != 1 || s.EstimatedReclaimableBytes != nil {
			t.Errorf("breakdown: %v", s)
		}
		if s := p.storage(f.admin()); s.EstimatedReclaimableBytes != nil {
			t.Errorf("an estimate without a criterion: %v", s)
		}
	})
}

func same(c string) domain.Digest { return domain.Digest("sha256:" + strings.Repeat(c, 64)) }

// record puts a manifest from the vectors in the database, which no push can make.
func (p pruned) record(digest domain.Digest, size int64, blobs map[domain.Digest]string, tag string, updated time.Time) {
	p.Helper()
	body := strings.Repeat("20", int(size))
	if sqlstore.IsPostgres(p.cfg.DB) {
		body = `'\x` + body + `'`
	} else {
		body = `X'` + body + `'`
	}
	q := []string{fmt.Sprintf(`INSERT INTO manifests (repo_id, digest, media_type, body, created_at, touched_at) VALUES ('%s', '%s', '%s', %s, 1, 1)`,
		p.repo, digest, domain.MediaOCIManifest, body)}
	used := size
	for d, n := range blobs {
		bytes, err := strconv.ParseInt(n, 10, 64)
		must(p.T, err)
		used += bytes
		q = append(q, fmt.Sprintf(`INSERT INTO blobs (repo_id, digest, size, pushed_at) VALUES ('%s', '%s', %d, 1)`, p.repo, d, bytes),
			fmt.Sprintf(`INSERT INTO manifest_blobs (repo_id, manifest, blob) VALUES ('%s', '%s', '%s')`, p.repo, digest, d))
	}
	if tag != "" {
		q = append(q, fmt.Sprintf(`INSERT INTO tags (repo_id, name, digest, updated_at) VALUES ('%s', '%s', '%s', %d)`, p.repo, tag, digest, updated.UnixMilli()))
	}
	p.sql(append(q, fmt.Sprintf(`UPDATE repositories SET used_bytes = used_bytes + %d WHERE id = '%s'`, used, p.repo))...)
}

// plain drops what differs between a daemon and the vectors: IDs, times and tokens.
func plain(t *testing.T, typ string, raw []byte) string {
	t.Helper()
	var m map[string]any
	must(t, json.Unmarshal(raw, &m))
	for _, k := range []string{"factory_id", "image_repo_id", "as_of", "cutoff", "expires_at", "preview_token", "next_page_token", "message"} {
		delete(m, k)
	}
	if typ == "RepositoryStorage" {
		delete(m, "retention_policy")
	}
	out, err := json.Marshal(m)
	must(t, err)
	return string(out)
}

func (f *factory) raw(secret, method, path string, body any) response {
	f.Helper()
	header := map[string]string{}
	var data []byte
	if body != nil {
		var err error
		data, err = json.Marshal(body)
		must(f.T, err)
		header["Content-Type"] = "application/json"
	}
	res, err := f.request(method, f.url+"/api/v1"+path, "Bearer "+secret, header, data)
	must(f.T, err)
	return res
}

// TestHiddenReferenceVectors asks all that the vectors answer, with the grants
// and the references that they name.
func TestHiddenReferenceVectors(t *testing.T) {
	v := readRetentionVectors(t).Hidden
	each(t, func(f *factory) {
		n := 0
		for _, s := range v.Scenarios {
			for _, a := range s.Answers {
				n++
				slug := fmt.Sprintf("s%d", n)
				p := f.pruned(slug)
				p.record(same("1"), v.ManifestBytes, v.Blobs, "b1", time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
				p.rule(&factoryv1.RetentionRule{KeepLastTags: 1, MaxAgeDays: 30})
				typ := a.Type[strings.LastIndex(a.Type, ".")+1:]
				if typ != "RepositoryStorage" { // the newest tag, of which the vectors say nothing
					p.record(same("9"), 1, nil, "newest", time.Now())
				}
				// Other scenarios have the same blobs, which are out of the way by now.
				f.sql(`DELETE FROM manifest_blobs WHERE repo_id <> '` + p.repo + `'`)
				if len(s.Elsewhere) > 0 {
					h := f.pruned("h" + slug)
					blobs := map[domain.Digest]string{}
					for _, d := range s.Elsewhere {
						blobs[d] = v.Blobs[d]
					}
					h.record(same("7"), 1, blobs, "keep", time.Now())
				}
				for _, g := range a.Grants {
					where, capability, _ := strings.Cut(g, ":registry:")
					switch where {
					case "repository":
						f.grant("user:"+slug, p.ns, p.repo, capability)
					case "namespace":
						f.grant("user:"+slug, p.ns, "", capability)
					default:
						f.grant("user:"+slug, "", "", capability)
					}
				}
				secret, base := f.oidc.token(t, slug), "/repositories/"+p.repo
				var res response
				switch typ {
				case "RepositoryStorage":
					// The tag is the newest here. The rule deletes it if there is a newer one.
					if strings.Contains(string(a.Body), "estimated_reclaimable_bytes") {
						f.sql(`UPDATE retention_policies SET keep_last_tags = 0 WHERE repo_id = '` + p.repo + `'`)
					}
					res = f.raw(secret, "GET", base+"/storage", nil)
				case "PreviewRetentionResponse":
					res = f.raw(secret, "POST", base+"/retention/preview", obj{})
				case "ApplyRetentionResponse":
					token := p.preview(secret, &factoryv1.PreviewRetentionRequest{}).PreviewToken
					res = f.raw(secret, "POST", base+"/retention/apply", obj{"preview_token": token, "confirm": true, "idempotency_key": "k"})
				default:
					t.Fatalf("unknown type %s", typ)
				}
				if got, want := plain(t, typ, res.body), plain(t, typ, a.Body); res.code != 200 || got != want {
					t.Errorf("%s, %v, %s: %d\n%s, want\n%s", s.ID, a.Grants, typ, res.code, got, want)
				}
			}
		}
	})
}

func TestPreviewVectors(t *testing.T) {
	v := readRetentionVectors(t)
	each(t, func(f *factory) {
		for i, x := range v.Previews {
			p := f.pruned(fmt.Sprintf("p%d", i))
			rule := ruleOf(t, x.SavedRule)
			p.rule(&factoryv1.RetentionRule{KeepLastTags: rule.KeepLastTags, MaxAgeDays: rule.MaxAgeDays})
			for j := range 3 {
				p.record(same(fmt.Sprint(j+1)), 1024, nil, fmt.Sprintf("b%d", j+1), time.Date(2026, 10, j+1, 0, 0, 0, 0, time.UTC))
			}
			p.record(same("9"), 1, nil, "newest", time.Now())
			// Something else refers to the manifest of b3.
			p.sql(fmt.Sprintf(`INSERT INTO manifest_edges (repo_id, manifest, source, target) VALUES ('%s', '%s', '%s', '%s')`, p.repo, same("9"), same("9"), same("3")))
			tokens := map[string]string{}
			for j, call := range x.Calls {
				var want map[string]any
				must(t, json.Unmarshal(call.Body, &want))
				if call.Status == 409 {
					f.sql(`DELETE FROM retention_previews`) // as once it has expired
				}
				request := maps.Clone(call.Request) // each database has its own tokens
				if token, ok := request["page_token"].(string); ok {
					request["page_token"] = tokens[token]
				}
				res := f.raw(f.admin(), "POST", "/repositories/"+p.repo+"/retention/preview", request)
				var got map[string]any
				must(t, json.Unmarshal(res.body, &got))
				for _, k := range []string{"next_page_token", "preview_token"} {
					if (got[k] == nil) != (want[k] == nil) {
						t.Errorf("%s, call %d: %s is %v, want %v", x.ID, j, k, got[k], want[k])
					}
				}
				if next, ok := want["next_page_token"].(string); ok {
					tokens[next], _ = got["next_page_token"].(string)
				}
				// These callers have no permission for effects, but an admin does.
				delete(got, "estimated_reclaimable_bytes")
				raw, err := json.Marshal(got)
				must(t, err)
				if g, w := plain(t, "", raw), plain(t, "", call.Body); res.code != call.Status || g != w {
					t.Errorf("%s, call %d: %d\n%s, want %d\n%s", x.ID, j, res.code, g, call.Status, w)
				}
			}
		}
	})
}

// TestUsageCountsObjects counts a blob once for all manifests of a repository
// that need it, and once more for another repository that it was mounted in:
// that has a copy of its own, which its quota pays for.
func TestUsageCountsObjects(t *testing.T) {
	each(t, func(f *factory) {
		a, b := f.pruned("a"), f.pruned("b")
		layer := bytes.Repeat([]byte("l"), 10_000)
		a.pushBlob(a.name, a.push, layer)
		want := int64(len(layer))
		for _, tag := range []string{"one", "two"} {
			m, err := json.Marshal(obj{"schemaVersion": 2, "mediaType": domain.MediaOCIManifest, "config": descriptor(ociConfig, layer),
				"layers": []obj{}, "annotations": obj{"for": tag}})
			must(t, err)
			a.pushManifest(a.name, tag, a.push, domain.MediaOCIManifest, m)
			want += int64(len(m))
		}
		only := a.user("ann", "read")
		check := func(secret string, visible, live int64) {
			t.Helper()
			if n := f.usage(secret, "").GetVisibleLiveBytes(); n != visible {
				t.Errorf("%d bytes are visible, want %d", n, visible)
			}
			if n := f.usage(f.admin(), "").FortTotals.GetLiveBytes(); n != live {
				t.Errorf("%d bytes in all, want %d", n, live)
			}
		}
		check(only, want, want)

		k := f.api(201, f.admin(), "POST", "/api-keys", obj{"name": "both"})
		f.grant(k["principal"].(string), a.ns, "", "read")
		f.grant(k["principal"].(string), b.ns, "", "read", "write")
		token := f.login(k["key"].(string), "repository:a/x:pull", "repository:b/x:pull,push")
		f.want(f.v2("POST", "/v2/b/x/blobs/uploads/?mount="+digestOf(layer)+"&from=a/x", token, nil, nil), 201)
		mounted := want + int64(len(layer))
		check(only, want, mounted)
		b.user("ann", "read")
		check(only, mounted, mounted)
	})
}
