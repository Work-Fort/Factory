// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Factory/internal/client"
	"github.com/Work-Fort/Factory/internal/infra/dbtest"
)

// unsent expects a command to fail with text, before it asks the API.
func (c cli) unsent(text string, args ...string) {
	c.Helper()
	out, _, err := execute(c.T, append(slices.Clone(c.flags), args...)...)
	var refusal *client.Error
	if err == nil || errors.As(err, &refusal) || out != "" || !strings.Contains(err.Error(), text) {
		c.Errorf("%q: got %q and %v, want an error with %q", args, out, err, text)
	}
}

// int64Text is how JSON of the contract has an int64.
func int64Text(n int64) string { return strconv.FormatInt(n, 10) }

func TestCLIGrantsAndAPIKeysParity(t *testing.T) {
	each(t, func(f *factory) {
		s := newShared(f)
		c := f.cli(f.admin())

		// A key shows its secret once, and signs in to the command line with it.
		out, hint, err := execute(t, append(slices.Clone(c.flags), "api-keys", "create", "ci")...)
		must(t, err)
		contains(t, out, "Key ID", "ci", "key:", "never", "fak_")
		contains(t, hint, "never shown again")
		if strings.Contains(hint, "fak_") {
			t.Errorf("the key is on stderr too: %q", hint)
		}
		expires := time.Now().Add(time.Hour).UTC().Truncate(time.Second).Format(time.RFC3339)
		k := c.json("api-keys", "create", "robot", "--expires", expires)
		id, secret, principal := k["key_id"].(string), k["key"].(string), k["principal"].(string)
		if principal != "key:"+id || k["expires_at"] != expires {
			t.Errorf("created %v", k)
		}
		robot := f.cli(secret)
		robot.refused(404, "", "repos", "get", s.repo) // it is known, but has no access

		g := c.json("grants", "create", "--principal", principal, "--capability", "registry:read", "--repo", s.repo)
		grant := g["grant_id"].(string)
		if g["principal"] != principal || g["capability"] != "registry:read" || g["image_repo_id"] != s.repo {
			t.Errorf("granted %v", g)
		}
		contains(t, robot.run("repos", "get", s.repo), "a/x")
		contains(t, c.run("grants", "list"), "GRANT ID", grant, principal, "registry:read", "repository "+s.repo, "service", "registry:admin")
		c.same("/grants?q=registry:read&page_size=1", "grants", "list", "--q", "registry:read", "--page-size", "1")
		if out := c.run("grants", "list", "--q", grant); strings.Contains(out, "registry:admin") || !strings.Contains(out, grant) {
			t.Errorf("found:\n%s", out)
		}
		first := c.json("grants", "list", "--page-size", "1")
		second := c.json("grants", "list", "--page-size", "1", "--page-token", first["next_page_token"].(string))
		if a, b := first["grants"].([]any), second["grants"].([]any); len(a) != 1 || len(b) != 1 || a[0].(obj)["grant_id"] == b[0].(obj)["grant_id"] {
			t.Errorf("pages: %v %v", first, second)
		}

		contains(t, c.run("grants", "revoke", grant), "Deleted grant "+grant)
		robot.refused(404, "", "repos", "get", s.repo)
		c.refused(404, "", "grants", "revoke", grant)

		// Rotating hands a prefix over with its pins, and leaves no old grant.
		pin := func(who string) []string {
			return []string{"--principal", "user:" + who, "--capability", "registry:pin", "--namespace", s.ns, "--pin-prefix", "app."}
		}
		old := c.json(append([]string{"grants", "create"}, pin("old")...)...)["grant_id"].(string)
		f.cli(s.user("old")).run("pins", "create", "app.live", "--repo", s.repo, "--digest", s.digest, "--kind", "deployed")
		c.refused(409, "", append([]string{"grants", "create"}, pin("new")...)...) // it overlaps
		contains(t, c.run(append([]string{"grants", "rotate", old}, pin("new")...)...), "user:new", "registry:pin", "namespace "+s.ns, "app.")
		if out := c.run("grants", "list", "--q", "app."); strings.Contains(out, old) || !strings.Contains(out, "user:new") {
			t.Errorf("after rotating:\n%s", out)
		}
		f.cli(s.user("old")).refused(404, "", "pins", "list", "--repo", s.repo)
		f.cli(s.user("new")).run("pins", "delete", "app.live", "--repo", s.repo, "--expected-revision", "1")
		c.refused(400, "", append([]string{"grants", "rotate", old}, pin("new")...)...) // it is gone

		// Keys: a personal one is its maker, and lists never have the secret.
		if p := f.cli(s.user("ann")).json("api-keys", "create", "mine", "--personal"); p["principal"] != "user:ann" || p["expires_at"] != nil {
			t.Errorf("personal: %v", p)
		}
		list := c.run("api-keys", "list")
		contains(t, list, "KEY ID", id, "robot", "mine", "user:ann", "never")
		if strings.Contains(list+c.run("api-keys", "list", "--json"), secret) {
			t.Error("the list has the secret")
		}
		c.same("/api-keys?q=robot", "api-keys", "list", "--q", "robot")
		if out := f.cli(s.user("ann")).run("api-keys", "list"); strings.Contains(out, id) || !strings.Contains(out, "mine") {
			t.Errorf("Ann sees:\n%s", out)
		}
		robot.refused(403, "", "api-keys", "create", "another", "--personal")
		f.cli(s.user("ann")).refused(403, "", "api-keys", "create", "robot")
		f.cli(s.user("ann")).refused(403, "", "grants", "create", "--principal", "user:ann", "--capability", "registry:admin")
		f.cli(s.user("ann")).refused(404, "", "api-keys", "revoke", id)
		robot.run("instance")
		contains(t, c.run("api-keys", "revoke", id), "Deleted API key "+id)
		robot.refused(401, "", "instance")
		c.refused(404, "", "api-keys", "revoke", id)

		c.unsent("such as 2027", "api-keys", "create", "x", "--expires", "tomorrow")
		c.unsent("accepts 1 arg", "api-keys", "create")
		c.unsent("required", "grants", "create", "--principal", "user:x")
		c.unsent("--namespace is empty", "grants", "create", "--principal", "user:x", "--capability", "registry:admin", "--namespace", "")
		c.unsent("--repo is empty", "grants", "create", "--principal", "user:x", "--capability", "registry:read", "--namespace", s.ns, "--repo", "")
		c.unsent("no ID", append([]string{"grants", "rotate", ""}, pin("new")...)...)
	})
}

func TestCLIRetentionFortAndRepoPreviewApplyParity(t *testing.T) {
	each(t, func(f *factory) {
		p := f.pruned("a")
		c := f.cli(f.admin())
		in := func(verb string, args ...string) []string {
			return append([]string{"retention", "repo", verb, "--repo", p.repo}, args...)
		}
		path := "/repositories/" + p.repo

		contains(t, c.run("retention", "fort", "get"), "Automatic", "no", "no limit", "Revision")
		c.same("/retention-policy", "retention", "fort", "get")
		fort := c.json("retention", "fort", "get")["revision"].(string)
		set := c.json("retention", "fort", "set", "--enabled=false", "--keep-last-tags", "5", "--max-age-days", "30", "--expected-revision", fort)
		if r := set["rule"].(obj); r["keep_last_tags"] != 5.0 || r["max_age_days"] != 30.0 || r["enabled"] == true {
			t.Errorf("the default is %v", set)
		}
		c.refused(409, "", "retention", "fort", "set", "--enabled=false", "--expected-revision", fort)
		c.refused(400, "keep_last_tags or max_age_days", "retention", "fort", "set", "--enabled", "--expected-revision", set["revision"].(string))
		fort = set["revision"].(string)

		contains(t, c.run(in("get")...), "default", "30 days", "Fort revision")
		c.same(path+"/retention-policy", in("get")...)
		now := c.json(in("get")...)["revision"].(string)
		custom := c.json(in("set", "--source", "custom", "--keep-last-tags", "1", "--expected-revision", now)...)
		if custom["source"] != "RETENTION_POLICY_SOURCE_CUSTOM" || custom["custom_rule"].(obj)["keep_last_tags"] != 1.0 {
			t.Errorf("custom: %v", custom)
		}
		c.refused(409, "", in("set", "--source", "custom", "--keep-last-tags", "2", "--expected-revision", now)...)
		now = custom["revision"].(string)
		c.refused(400, "", in("set", "--source", "default", "--expected-revision", now)...) // based on which default?
		c.refused(400, "", in("set", "--source", "custom", "--expected-revision", now)...)  // which rule?
		back := c.json(in("set", "--source", "default", "--expected-revision", now, "--expected-fort-revision", fort)...)
		if back["source"] != "RETENTION_POLICY_SOURCE_DEFAULT" || back["effective_rule"].(obj)["keep_last_tags"] != 5.0 {
			t.Errorf("back to the default: %v", back)
		}
		contains(t, c.run(in("set", "--source", "custom", "--keep-last-tags", "1", "--expected-revision", back["revision"].(string))...), "custom")

		old, older := p.tagged("one", "v1"), p.tagged("two", "v2")
		p.tagged("three", "v3")
		p.old(9, "v1")
		p.old(8, "v2")
		contains(t, c.run(in("storage")...), "Used", "KiB", "Without a tag or pin", "Pinned images")
		want := p.storage(f.admin())
		if got := c.json(in("storage")...); got["live_bytes"] != int64Text(want.GetLiveBytes()) || got["unpinned_bytes"] != int64Text(want.GetUnpinnedBytes()) {
			t.Errorf("storage: %v, want %v", got, want)
		}

		// Another rule can be looked at, but only the saved one applied.
		if other := c.json(in("preview", "--keep-last-tags", "2")...); other["total_tags"] != "1" || other["preview_token"] != nil {
			t.Errorf("a rule that isn't saved: %v", other)
		}
		contains(t, c.run(in("preview")...), "Tags to delete", "Preview token", "v1", "v2", old, older)
		first := c.json(in("preview", "--page-size", "1")...)
		if tags := first["tags"].([]any); first["total_tags"] != "2" || len(tags) != 1 || tags[0].(obj)["tag"] != "v1" {
			t.Errorf("the first page: %v", first)
		}
		next := c.json(in("preview", "--page-size", "1", "--page-token", first["next_page_token"].(string))...)
		if next["preview_token"] != first["preview_token"] || next["tags"].([]any)[0].(obj)["tag"] != "v2" {
			t.Errorf("the second page: %v", next)
		}
		token := first["preview_token"].(string)
		c.unsent("--confirm", in("apply", "--preview-token", token)...)
		c.unsent("--confirm", in("apply", "--preview-token", token, "--confirm=false")...)
		if tags := p.tags(); tags != "v1 v2 v3" {
			t.Fatalf("something was deleted: %s", tags)
		}

		// The policy has changed since.
		p.sql(`UPDATE retention_policies SET revision = revision + 1`)
		c.refused(409, "", in("apply", "--preview-token", token, "--confirm")...)
		c.refused(400, "", in("apply", "--preview-token", "nonsense", "--confirm")...)
		if tags := p.tags(); tags != "v1 v2 v3" {
			t.Fatalf("a stale preview deleted: %s", tags)
		}

		// One of the tags has moved since.
		apply := in("apply", "--preview-token", c.json(in("preview")...)["preview_token"].(string), "--confirm", "--idempotency-key", "one")
		p.tagged("three", "v1")
		done := c.json(apply...)
		if done["deleted_tags"] != "1" || done["skipped_tags_total"] != "1" || p.tags() != "v1 v3" {
			t.Errorf("deleted %v, left %s", done, p.tags())
		}
		contains(t, c.run(apply...), "Deleted tags", "1", "Skipped tags", "v1") // the same key, the same answer

		reader := f.cli(p.user("ann", "read"))
		reader.run(in("get")...)
		reader.run(in("storage")...)
		reader.refused(403, "", "retention", "fort", "get")
		reader.refused(403, "", "retention", "fort", "set", "--enabled=false", "--expected-revision", fort)
		reader.refused(403, "", in("set", "--source", "custom", "--keep-last-tags", "1", "--expected-revision", "1")...)
		reader.refused(403, "", in("preview")...)
		reader.refused(403, "", in("apply", "--preview-token", token, "--confirm")...)

		c.unsent("required", "retention", "fort", "set", "--expected-revision", "1")
		c.unsent("required", "retention", "fort", "set", "--enabled")
		c.unsent("default or custom", in("set", "--source", "mine", "--expected-revision", "1")...)
		c.unsent("required", "retention", "repo", "get")
	})
}

func TestCLIGCAndStorageParity(t *testing.T) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, db string) {
		cfg, i := configFor(t, db)
		cfg.S3 = s3For(t, newObjectStore(t))
		cfg.S3.EncryptionKeyFile = filepath.Join(t.TempDir(), "keys")
		must(t, os.WriteFile(cfg.S3.EncryptionKeyFile, []byte(newKey("2026-01")), 0o600))
		f := start(t, cfg, i)
		p := f.pruned("a")
		c, collector, reader := f.cli(f.admin()), f.cli(f.collector()), f.cli(p.user("ann", "read"))

		// Only what is asked for changes.
		c.same("/settings", "storage", "settings")
		contains(t, c.run("storage", "settings"), "Storage mode", "s3", "Replication concurrency")
		before := c.json("storage", "settings")
		after := c.json("storage", "set-settings", "--mode", "dual", "--replication-concurrency", "3")
		for name, v := range after {
			want := before[name]
			switch name {
			case "storage_mode":
				want = "dual"
			case "replication_concurrency":
				want = 3.0
			}
			if v != want {
				t.Errorf("%s is %v, want %v", name, v, want)
			}
		}
		contains(t, c.run("storage", "set-settings", "--encrypt-remote-blobs", "--hydration-concurrency", "2", "--replication-stall-age", "120"), "dual", "yes", "2m0s")
		c.refused(400, "", "storage", "set-settings", "--replication-concurrency", "0") // it was given, so it is sent
		c.unsent("at least one", "storage", "set-settings")
		c.unsent("local or dual or s3 or db", "storage", "set-settings", "--mode", "tape")

		kept := p.tagged("kept", "v1")
		loose := p.pushBlob(p.name, p.push, []byte("nothing leads here"))
		f.replicated()
		c.same("/storage/status", "storage", "status")
		contains(t, c.run("storage", "status"), "dual", "2026-01", "Encrypted remote blobs", "Stalled")
		if q := c.json("storage", "hydrate"); q["queued_blobs"] != 0.0 {
			t.Errorf("nothing is missing, but: %v", q)
		}
		must(t, os.Remove(f.blobFile(p.ns, p.repo, loose)))
		contains(t, c.run("storage", "hydrate"), "Blobs to fetch", "1 (18 B)")
		f.until("fetched", func() bool { _, err := os.Stat(f.blobFile(p.ns, p.repo, loose)); return err == nil })

		usage := c.json("storage", "usage")
		if b := usage["buckets"].([]any); len(b) != 1 || b[0].(obj)["id"] != p.repo || usage["fort_totals"] == nil {
			t.Errorf("usage: %v", usage)
		}
		contains(t, c.run("storage", "usage", "--page-size", "1"), "You can see", "REPOSITORY ID", p.repo, "a/x")
		contains(t, reader.run("storage", "usage"), "a/x", "only for who manages the service")

		// Encryption can't be left without saying so.
		c.run("storage", "set-settings", "--encrypt-remote-blobs=false")
		c.unsent("--confirm", "storage", "decrypt")
		if s := c.json("storage", "status"); s["pending_decrypt_blobs"] != 0.0 || s["encrypted_blobs"] != s["total_blobs"] {
			t.Errorf("without --confirm: %v", s)
		}
		contains(t, c.run("storage", "decrypt", "--confirm"), "Blobs to decrypt", "3 (")
		f.until("decrypted", func() bool { return c.json("storage", "status")["encrypted_blobs"] == 0.0 })

		// The default only counts, and nothing deletes without --confirm.
		p.age()
		there := func(code int) {
			t.Helper()
			p.want(p.v2("GET", "/v2/"+p.name+"/blobs/"+loose, p.push, nil, nil), code)
		}
		contains(t, collector.run("gc"), "dry-run", "Unreferenced blobs", "1 (18 B)")
		if g := collector.json("gc", "--mode", "dry-run"); g["mode"] != "GC_MODE_DRY_RUN" || g["unreferenced_blobs"] != "1" || g["deleted_blobs"] != nil {
			t.Errorf("counted %v", g)
		}
		collector.unsent("--confirm", "gc", "--mode", "sweep")
		collector.unsent("--confirm", "gc", "--mode", "sweep", "--repo", p.repo)
		collector.unsent("dry run", "gc", "--repo", p.repo) // the API would delete
		collector.unsent("dry run", "gc", "--repo", p.repo, "--confirm")
		collector.unsent("no ID", "gc", "--repo", "", "--mode", "sweep", "--confirm")
		collector.unsent("dry-run or sweep", "gc", "--mode", "all")
		there(200)
		contains(t, collector.run("gc", "--mode", "sweep", "--confirm"), "sweep", "Deleted blobs", "1 (18 B)")
		there(404)
		p.want(p.v2("GET", "/v2/"+p.name+"/manifests/"+kept, p.push, nil, nil), 200)

		// In one repository.
		p.pushBlob(p.name, p.push, []byte("nothing leads here"))
		p.age()
		own := f.cli(p.user("kim", "gc"))
		if g := own.json("gc", "--repo", p.repo, "--mode", "sweep", "--confirm"); g["deleted_blobs"] != 1.0 || g["deleted_bytes"] != 18.0 {
			t.Errorf("collected %v", g)
		}
		there(404)

		own.refused(403, "", "gc")          // only in its repository
		contains(t, c.run("gc"), "dry-run") // a service admin needs no grant for it
		reader.refused(403, "", "gc", "--repo", p.repo, "--mode", "sweep", "--confirm")
		for _, who := range []cli{reader, collector} {
			for _, args := range [][]string{{"status"}, {"settings"}, {"set-settings", "--mode", "local"}, {"decrypt", "--confirm"}, {"hydrate"}} {
				who.refused(403, "", append([]string{"storage"}, args...)...)
			}
		}
		if s := c.json("storage", "settings"); s["storage_mode"] != "dual" {
			t.Errorf("somebody changed the settings: %v", s)
		}
	})
}
