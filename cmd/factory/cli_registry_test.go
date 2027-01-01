// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Work-Fort/Factory/internal/client"
	"github.com/Work-Fort/Factory/internal/domain"
)

// cli runs the command line as one caller.
type cli struct {
	*factory
	flags []string
}

func execute(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errs bytes.Buffer
	root := rootCommand()
	root.SetArgs(args)
	root.SetOut(&out)
	root.SetErr(&errs)
	err = root.ExecuteContext(t.Context())
	return out.String(), errs.String(), err
}

func secretFile(t *testing.T, secret string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "token")
	must(t, os.WriteFile(file, []byte("\n "+secret+" \n"), 0o600))
	return file
}

// cli signs in with secret, or not at all if it is "".
func (f *factory) cli(secret string) cli {
	f.Helper()
	c := cli{f, []string{"--url", f.url + "/"}}
	if secret != "" {
		c.flags = append(c.flags, "--token-file", secretFile(f.T, secret))
	}
	return c
}

func (c cli) run(args ...string) string {
	c.Helper()
	out, _, err := execute(c.T, append(slices.Clone(c.flags), args...)...)
	if err != nil {
		c.Fatalf("%q: %v", args, err)
	}
	return out
}

// json runs a command with --json and reads what it prints.
func (c cli) json(args ...string) map[string]any {
	c.Helper()
	return response{body: []byte(c.run(append(args, "--json")...))}.json(c.T)
}

// refused expects status, and that the error says it and text.
func (c cli) refused(status int, text string, args ...string) {
	c.Helper()
	out, _, err := execute(c.T, append(slices.Clone(c.flags), args...)...)
	var refusal *client.Error
	if !errors.As(err, &refusal) || refusal.Status != status || out != "" {
		c.Errorf("%q: got %v and %q, want status %d", args, err, out, status)
		return
	}
	if !strings.Contains(err.Error(), http.StatusText(status)) || !strings.Contains(err.Error(), text) {
		c.Errorf("%q: the error is %q, without %q", args, err, text)
	}
}

func contains(t *testing.T, out string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("no %q in:\n%s", w, out)
		}
	}
}

// same compares what the command line prints with the API's own answer.
func (c cli) same(path string, args ...string) {
	c.Helper()
	res, err := c.request("GET", c.url+"/api/v1"+path, "Bearer "+c.admin(), nil, nil)
	must(c.T, err)
	if got := c.run(append(args, "--json")...); got != string(res.body)+"\n" {
		c.Errorf("%q: got %s, want %s", args, got, res.body)
	}
}

func TestCLINamespacesAndReposCRUDParity(t *testing.T) {
	each(t, func(f *factory) {
		c := f.cli(f.admin())
		id := f.api(200, f.admin(), "GET", "/instance", nil)["factory_id"].(string)
		contains(t, c.run("instance"), "Factory ID", id)
		c.same("/instance", "instance")

		n := c.json("namespaces", "create", "team-a", "--project-id", "prj_1", "--quota", "10MiB", "--idempotency-key", "one")
		ns := n["namespace_id"].(string)
		if n["quota_bytes"] != float64(10<<20) || n["project_id"] != "prj_1" {
			t.Errorf("created %v", n)
		}
		if again := c.json("namespaces", "create", "team-a", "--project-id", "prj_1", "--quota", "10MiB", "--idempotency-key", "one"); again["namespace_id"] != ns {
			t.Errorf("the same key made %v", again)
		}
		c.refused(409, "", "namespaces", "create", "team-a") // a key of its own
		contains(t, c.run("namespaces", "create", "other"), "Slug", "other", "default")

		contains(t, c.run("namespaces", "list"), "NAMESPACE ID", ns, "team-a", "0 B", "10 MiB", "other")
		if out := c.run("namespaces", "list", "--q", "TEAM"); !strings.Contains(out, "team-a") || strings.Contains(out, "other") {
			t.Errorf("found:\n%s", out)
		}
		c.same("/namespaces?q=team", "namespaces", "list", "--q", "team")
		next := c.json("namespaces", "list", "--page-size", "1")["next_page_token"].(string)
		if _, hint, err := execute(t, append(c.flags, "namespaces", "list", "--page-size", "1")...); err != nil || !strings.Contains(hint, "--page-token "+next) {
			t.Errorf("no way to the next page: %q %v", hint, err)
		}
		if out := c.run("namespaces", "list", "--page-size", "1", "--page-token", next); !strings.Contains(out, "team-a") || strings.Contains(out, "other") {
			t.Errorf("the second page:\n%s", out)
		}

		contains(t, c.run("namespaces", "get", ns), ns, "team-a", "prj_1", "10 MiB")
		c.same("/namespaces/"+ns, "namespaces", "get", ns)
		if n := c.json("namespaces", "update", ns, "--slug", "team-b"); n["slug"] != "team-b" || n["quota_bytes"] != float64(10<<20) {
			t.Errorf("renamed to %v", n)
		}
		if n := c.json("namespaces", "update", ns, "--quota", "0"); n["slug"] != "team-b" || n["quota_bytes"] != float64(0) {
			t.Errorf("without a quota: %v", n)
		}

		r := c.json("repos", "create", "--namespace", ns, "api", "--quota", "1.5m", "--idempotency-key", "one")
		repo := r["image_repo_id"].(string)
		if r["full_name"] != "team-b/api" || r["quota_bytes"] != float64(3<<19) {
			t.Errorf("created %v", r)
		}
		contains(t, c.run("repos", "create", "--namespace", ns, "web"), "team-b/web", "default")
		contains(t, c.run("repos", "list", "--namespace", ns), "REPOSITORY ID", repo, "team-b/api", "1.5 MiB", "team-b/web")
		if out := c.run("repos", "list", "--namespace", ns, "--q", "ap"); !strings.Contains(out, "api") || strings.Contains(out, "web") {
			t.Errorf("found:\n%s", out)
		}
		c.same("/namespaces/"+ns+"/repositories?page_size=1", "repos", "list", "--namespace", ns, "--page-size", "1")
		contains(t, c.run("repos", "get", repo), repo, "team-b/api")
		c.same("/repositories/"+repo, "repos", "get", repo)
		if r := c.json("repos", "update", repo, "--name", "server", "--quota", "2048"); r["name"] != "server" || r["quota_bytes"] != float64(2048) {
			t.Errorf("updated to %v", r)
		}

		c.refused(409, "", "namespaces", "delete", ns) // it isn't empty
		contains(t, c.run("repos", "delete", repo), "Deleted repository "+repo)
		c.refused(404, "", "repos", "get", repo)
		web := c.json("repos", "list", "--namespace", ns)["repositories"].([]any)[0].(obj)["image_repo_id"].(string)
		if out := c.run("repos", "delete", web, "--json"); out != "" {
			t.Errorf("the API says nothing, but it prints %q", out)
		}
		contains(t, c.run("namespaces", "delete", ns), "Deleted namespace "+ns)
		c.refused(404, "", "namespaces", "get", ns)

		// What is wrong with the command itself is never sent.
		for _, args := range [][]string{
			{"namespaces", "update", ns}, {"repos", "update", repo}, {"repos", "list"}, {"repos", "create", "x"}, {"namespaces", "nothing"},
			{"namespaces", "create", "x", "--quota", "ten"}, {"namespaces", "create"}, {"repos", "get", ".."}, {"namespaces", "delete", ""},
		} {
			_, _, err := execute(t, append(slices.Clone(c.flags), args...)...)
			var refusal *client.Error
			if err == nil || errors.As(err, &refusal) {
				t.Errorf("%q: %v", args, err)
			}
		}
	})
}

func TestCLIImagesPinsAndTagPolicyParity(t *testing.T) {
	each(t, func(f *factory) {
		s := newShared(f)
		c := f.cli(f.admin())
		second, _, _ := f.index("a/x", s.token, "v2", "two")
		in := func(args ...string) []string { return append(args, "--repo", s.repo) }
		path := "/repositories/" + s.repo

		contains(t, c.run(in("images", "list")...), "DIGEST", s.digest, "latest", second, "v2", "linux/amd64, linux/arm64")
		if out := c.run(in("images", "list", "--q", "latest")...); !strings.Contains(out, s.digest) || strings.Contains(out, second) {
			t.Errorf("found:\n%s", out)
		}
		c.same(path+"/images?page_size=1", in("images", "list", "--page-size", "1")...)
		contains(t, c.run(in("images", "get", s.digest)...), s.digest, "a/x", "latest", domain.MediaOCIIndex)
		c.same(path+"/images/"+s.digest, in("images", "get", s.digest)...)
		c.refused(404, "", in("images", "get", "sha256:"+strings.Repeat("0", 64))...)

		create := in("pins", "create", "app.live", "--digest", s.digest, "--kind", "deployed", "--note", "by\thand", "--owner-scope", "app.", "--idempotency-key", "one")
		p := c.json(create...)
		if p["kind"] != "IMAGE_PIN_KIND_DEPLOYED" || p["note"] != "by\thand" || p["revision"] != "1" {
			t.Errorf("pinned %v", p)
		}
		if again := c.json(create...); again["revision"] != "1" || again["created_at"] != p["created_at"] {
			t.Errorf("the same key made %v", again)
		}
		// The owner scope went along: a grant for that prefix may change the pin.
		s.delegate("ctl", "app.", nil)
		ctl := f.cli(s.user("ctl"))
		if p := ctl.json(in("pins", "update", "app.live", "--digest", second, "--kind", "rollback", "--expected-revision", "1")...); p["revision"] != "2" ||
			p["digest"] != second || p["kind"] != "IMAGE_PIN_KIND_ROLLBACK" || p["note"] != nil {
			t.Errorf("updated to %v", p)
		}
		contains(t, c.run(in("pins", "create", "db", "--digest", second, "--kind", "release")...), "db", "release", "Revision")
		contains(t, c.run(in("pins", "list")...), "PIN", "app.live", "rollback", "db", second)
		c.same(path+"/pins?q=live", in("pins", "list", "--q", "live")...)
		contains(t, c.run(in("images", "get", second)...), "app.live, db")

		c.refused(409, "the revision is 2 now", in("pins", "update", "app.live", "--digest", s.digest, "--kind", "deployed", "--expected-revision", "1")...)
		c.refused(409, "the revision is 2 now", in("pins", "delete", "app.live", "--expected-revision", "1")...)
		contains(t, c.run(in("pins", "delete", "app.live", "--expected-revision", "2")...), "Deleted pin app.live")
		if d := c.json(in("pins", "delete", "db", "--expected-revision", "1")...); d["deleted_revision"] != "1" {
			t.Errorf("deleted %v", d)
		}
		c.refused(404, "", in("pins", "delete", "db", "--expected-revision", "1")...)

		c.same(path+"/tag-policy", in("tag-policy", "get")...)
		now := c.json(in("tag-policy", "get")...)["revision"].(string)
		set := c.json(in("tag-policy", "set", "--pattern", "v*", "--pattern", "release-*", "--expected-revision", now)...)
		if got := set["immutable_patterns"].([]any); len(got) != 2 || got[0] != "v*" || got[1] != "release-*" {
			t.Errorf("set %v", set)
		}
		contains(t, c.run(in("tag-policy", "get")...), "v*, release-*", set["revision"].(string))
		c.refused(409, "the revision is", in("tag-policy", "set", "--expected-revision", now)...)
		if p := c.json(in("tag-policy", "set", "--expected-revision", set["revision"].(string))...); p["immutable_patterns"] != nil {
			t.Errorf("without patterns: %v", p)
		}

		for _, args := range [][]string{
			{"pins", "create", "x", "--digest", s.digest, "--kind", "unspecified"}, {"pins", "create", "x", "--kind", "release"},
			{"pins", "update", "x", "--digest", s.digest, "--kind", "release"}, {"pins", "delete", "x"}, {"tag-policy", "set"},
		} {
			_, _, err := execute(t, append(slices.Clone(c.flags), in(args...)...)...)
			var refusal *client.Error
			if err == nil || errors.As(err, &refusal) {
				t.Errorf("%q: %v", args, err)
			}
		}
	})
}

func TestCLIRegistryPermissionEnforcement(t *testing.T) {
	each(t, func(f *factory) {
		s := newShared(f)
		admin := f.cli(f.admin())
		admin.run("pins", "create", "kept", "--repo", s.repo, "--digest", s.digest, "--kind", "deployed")
		revision := admin.json("tag-policy", "get", "--repo", s.repo)["revision"].(string)
		reads := [][]string{
			{"instance"}, {"namespaces", "list"}, {"namespaces", "get", s.ns}, {"repos", "list", "--namespace", s.ns}, {"repos", "get", s.repo},
			{"images", "list", "--repo", s.repo}, {"images", "get", s.digest, "--repo", s.repo}, {"pins", "list", "--repo", s.repo},
			{"tag-policy", "get", "--repo", s.repo},
		}
		changes := [][]string{
			{"namespaces", "create", "mine"}, {"namespaces", "update", s.ns, "--slug", "mine"}, {"namespaces", "delete", s.ns},
			{"repos", "create", "--namespace", s.ns, "mine"}, {"repos", "update", s.repo, "--quota", "1GiB"}, {"repos", "delete", s.repo},
			{"pins", "create", "mine", "--repo", s.repo, "--digest", s.digest, "--kind", "release"},
			{"pins", "update", "kept", "--repo", s.repo, "--digest", s.digest, "--kind", "release", "--expected-revision", "1"},
			{"pins", "delete", "kept", "--repo", s.repo, "--expected-revision", "1"},
			{"tag-policy", "set", "--repo", s.repo, "--pattern", "*", "--expected-revision", revision},
		}
		state := func() string {
			var all strings.Builder
			for _, args := range reads {
				all.WriteString(admin.run(append(args, "--json")...))
			}
			return all.String()
		}
		before := state()

		for _, who := range []cli{f.cli(""), f.cli("fac_nobody_knows_this")} {
			for _, args := range slices.Concat(reads, changes) {
				who.refused(401, "", args...)
			}
		}
		reader := f.cli(f.robot(s.ns, "read"))
		for _, args := range reads {
			reader.run(args...)
		}
		for _, args := range changes {
			reader.refused(403, "", args...)
		}
		stranger := f.cli(s.user("stranger"))
		stranger.refused(404, "", "repos", "get", s.repo)
		if after := state(); after != before {
			t.Errorf("something changed:\n%s\n%s", before, after)
		}
	})
}

// TestCLIConnection is not parallel: it sets the environment.
func TestCLIConnection(t *testing.T) {
	var got *http.Request
	answer := func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"factory_id":"fac_1"}`)) }
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		answer(w, r)
	}))
	ca, dir := newAuthority(t), t.TempDir()
	cert, key := ca.issue(t, dir, "server", x509.ExtKeyUsageServerAuth)
	pair, err := tls.LoadX509KeyPair(cert, key)
	must(t, err)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{pair}, ClientAuth: tls.RequireAnyClientCert, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	defer server.Close()
	caFile := filepath.Join(dir, "ca.crt")
	must(t, os.WriteFile(caFile, pemOf(ca), 0o600))
	clientCert, clientKey := ca.issue(t, dir, "me", x509.ExtKeyUsageClientAuth)

	const secret = "fac_very_secret"
	t.Setenv("FACTORY_URL", server.URL+"/below")
	t.Setenv("FACTORY_TOKEN_FILE", secretFile(t, secret))
	t.Setenv("FACTORY_CA_CERT", caFile)
	t.Setenv("FACTORY_CLIENT_CERT", clientCert)
	t.Setenv("FACTORY_CLIENT_KEY", clientKey)
	if out, stderr, err := execute(t, "instance"); err != nil || !strings.Contains(out, "fac_1") || stderr != "" {
		t.Fatalf("%q %q %v", out, stderr, err)
	}
	if got.URL.Path != "/below/api/v1/instance" || got.Header.Get("Authorization") != "Bearer "+secret || len(got.TLS.PeerCertificates) != 1 {
		t.Errorf("asked %s with %v", got.URL, got.Header)
	}
	if _, _, err := execute(t, "instance", "--url", "ftp://x"); err == nil {
		t.Error("the flag doesn't count before the environment")
	}
	if _, _, err := execute(t, "instance", "--client-key", caFile); err == nil {
		t.Error("takes a key that isn't one")
	}

	// Nothing that goes wrong shows the token, and none of it passes for an answer.
	broken := filepath.Join(dir, "two-tokens")
	must(t, os.WriteFile(broken, []byte(secret+"\n"+secret), 0o600))
	for name, c := range map[string]struct {
		answer http.HandlerFunc
		args   []string
		want   string
	}{
		"a proxy's page":    {func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>")) }, nil, "not JSON"},
		"a proxy's error":   {func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "<html>", http.StatusBadGateway) }, nil, "502 Bad Gateway"},
		"a redirect":        {func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/login", http.StatusFound) }, nil, "302 Found"},
		"no server":         {answer, []string{"--url", "http://127.0.0.1:1"}, "refused"}, // no ephemeral port, so nothing takes it
		"two tokens":        {answer, []string{"--token-file", broken}, "one token"},
		"a user in the URL": {answer, []string{"--url", "https://me:" + secret + "@x"}, "no user"},
	} {
		answer = c.answer
		out, stderr, err := execute(t, append([]string{"instance"}, c.args...)...)
		if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error()+out+stderr, secret) {
			t.Errorf("%s: %q %q %v", name, out, stderr, err)
		}
	}
}

func TestSizesAreThoseOfTheWebUI(t *testing.T) {
	// The cases of web/test/format.test.ts, and a few more.
	for text, want := range map[string]int64{"0": 0, "10 GiB": 10 << 30, "1.5m": 3 << 19, "512 kb": 512 << 10, "7 B": 7,
		"500MiB": 500 << 20, "10GiB": 10 << 30, "123456789": 123456789, "0.5": 1} {
		if got, err := parseBytes(text); err != nil || got != want {
			t.Errorf("%q is %d, %v", text, got, err)
		}
	}
	for _, text := range []string{"", "-1", "ten", "1 XB", "99999999 PiB", strings.Repeat("9", 400)} {
		if got, err := parseBytes(text); err == nil {
			t.Errorf("%q is %d", text, got)
		}
	}
	for n, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1536: "1.5 KiB", 20 << 30: "20 GiB", 100: "100 B"} {
		if got := formatBytes(n); got != want {
			t.Errorf("%d is %q", n, got)
		}
	}
	if got := printable("a\tb\x1b[2J\n"); got != "a b [2J " {
		t.Errorf("printable: %q", got)
	}
}
