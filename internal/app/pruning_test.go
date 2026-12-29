// SPDX-License-Identifier: Apache-2.0

package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Work-Fort/Factory/internal/domain"
)

// logged keeps what is logged, by tests at the same time.
type logged struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logged) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

// of returns the entries with a message about a repository.
func (l *logged) of(t *testing.T, msg string, id domain.ImageRepoID) (out []map[string]any) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	for line := range strings.Lines(l.buf.String()) {
		var e map[string]any
		must(t, json.Unmarshal([]byte(line), &e))
		if e["msg"] == msg && e["image_repo_id"] == string(id) {
			out = append(out, e)
		}
	}
	return out
}

func (b *bench) tagged(tags ...string) {
	b.Helper()
	for _, tag := range tags {
		must(b.T, b.blob(tag))
		must(b.T, b.manifest(tag, tag))
		time.Sleep(2 * time.Millisecond) // so that the order is known
	}
}

func (b *bench) tags(repo domain.ImageRepoID) string {
	b.Helper()
	names, err := b.db.Tags(b.Context(), repo, "", 100)
	must(b.T, err)
	return strings.Join(names, " ")
}

func TestTidyAppliesRetention(t *testing.T) {
	log := &logged{}
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(log, nil)))
	t.Cleanup(func() { slog.SetDefault(was) })
	eachBench(t, func(b *bench) {
		ctx := b.Context()
		other := func(name string) domain.ImageRepository {
			r, err := b.db.CreateRepository(ctx, domain.ImageRepository{NamespaceID: b.repo.NamespaceID, Name: name}, domain.Idempotency{})
			must(b.T, err)
			mine := b.target
			b.target.Repo = r
			b.tagged("a1", "a2", "a3")
			b.target = mine
			return r
		}
		off, own := other("off"), other("own")
		b.tagged("a1", "a2", "a3", "a4", "a5")
		b.later.Store(int64(48 * time.Hour))
		must(b.T, b.registry.Tidy(ctx))
		if got := b.tags(b.repo.ID); got != "a1 a2 a3 a4 a5" {
			b.Fatalf("without a rule there are left: %s", got)
		}
		choose := func(id domain.ImageRepoID, rule *domain.RetentionRule) {
			_, _, err := b.control.SetRetentionPolicy(ctx, b.me, id, RetentionChoice{Rule: rule, Expected: 1})
			must(b.T, err)
		}
		choose(off.ID, &domain.RetentionRule{})
		choose(own.ID, &domain.RetentionRule{Enabled: true, KeepLastTags: 2})
		_, err := b.control.SetRetentionDefault(ctx, b.me, &domain.RetentionRule{Enabled: true, KeepLastTags: 1}, 1)
		must(b.T, err)

		// A step has a limit.
		grace := time.Now().Add(24 * time.Hour)
		step, err := b.db.PruneRepository(ctx, b.repo.ID, time.Now(), grace, 1)
		must(b.T, err)
		if step.Tags != 1 || step.Manifests > 1 || !step.More || b.tags(b.repo.ID) != "a2 a3 a4 a5" {
			b.Fatalf("one step: %+v, left: %s", step, b.tags(b.repo.ID))
		}
		must(b.T, b.registry.Tidy(ctx))
		for id, want := range map[domain.ImageRepoID]string{b.repo.ID: "a5", off.ID: "a1 a2 a3", own.ID: "a2 a3"} {
			if got := b.tags(id); got != want {
				b.Errorf("left in %s: %s, want %s", id, got, want)
			}
		}
		if e := log.of(b.T, "retention applied", b.repo.ID); len(e) != 1 || e[0]["tags"] != 3.0 || e[0]["default"] != true || e[0]["keep_last_tags"] != 1.0 {
			b.Errorf("logged: %v", e)
		}
		if e := log.of(b.T, "retention applied", own.ID); len(e) != 1 || e[0]["tags"] != 1.0 || e[0]["default"] != false {
			b.Errorf("logged: %v", e)
		}
		if e := log.of(b.T, "retention applied", off.ID); len(e) != 0 {
			b.Errorf("logged: %v", e)
		}
		must(b.T, b.registry.Tidy(ctx))
		if e := log.of(b.T, "retention applied", b.repo.ID); len(e) != 1 {
			b.Errorf("logged again: %v", e)
		}
	})
}

// TestPendingRemovals counts what is to be deleted once, whether it was
// garbage in its repository before that was deleted or not.
func TestPendingRemovals(t *testing.T) {
	eachBench(t, func(b *bench) {
		ctx := b.Context()
		pending := func() int64 {
			u, err := b.control.StorageUsage(ctx, b.me, "", Page{})
			must(b.T, err)
			if u.Totals == nil || u.Totals.PendingGC == nil {
				b.Fatalf("no totals: %+v", u)
			}
			return *u.Totals.PendingGC
		}
		b.tagged("kept")
		must(b.T, b.blob("garbage"))
		if n := pending(); n != 0 {
			b.Fatalf("%d bytes wait at first", n)
		}
		b.gates.broken.Store(true)
		b.later.Store(int64(48 * time.Hour))
		_, _ = b.control.CollectAll(ctx, b.me, GCSweep) // can't delete the content
		if n := pending(); n != int64(len("garbage")) {
			b.Errorf("%d bytes wait after a collection", n)
		}
		must(b.T, b.control.DeleteRepository(ctx, b.me, b.repo.ID))
		if n, want := pending(), int64(len("garbage")+len("kept")); n != want {
			b.Errorf("%d bytes wait after the repository was deleted, want %d", n, want)
		}
		b.gates.broken.Store(false)
		must(b.T, b.registry.Tidy(ctx))
		if n := pending(); n != 0 {
			b.Errorf("%d bytes wait in the end", n)
		}
	})
}

func TestPreviewExpires(t *testing.T) {
	eachBench(t, func(b *bench) {
		ctx := b.Context()
		b.tagged("a1", "a2", "a3")
		b.later.Store(int64(48 * time.Hour))
		_, _, err := b.control.SetRetentionPolicy(ctx, b.me, b.repo.ID, RetentionChoice{Rule: &domain.RetentionRule{KeepLastTags: 1}, Expected: 1})
		must(b.T, err)
		_, p, err := b.control.PreviewRetention(ctx, b.me, b.repo.ID, nil, Page{Size: 1})
		must(b.T, err)
		stale := func(err error, field string) {
			b.Helper()
			var s *domain.StaleError
			if !errors.As(err, &s) || s.Field != field {
				b.Errorf("got %v, want a stale %s", err, field)
			}
		}
		b.later.Add(int64(previewTTL - time.Minute))
		_, _, err = b.control.PreviewRetention(ctx, b.me, b.repo.ID, nil, Page{Size: 1, Token: p.Next})
		must(b.T, err)
		b.later.Add(int64(time.Minute))
		_, _, err = b.control.PreviewRetention(ctx, b.me, b.repo.ID, nil, Page{Size: 1, Token: p.Next})
		stale(err, "page_token")
		_, _, _, err = b.control.ApplyRetention(ctx, b.me, b.repo.ID, p.Token, true, "k")
		stale(err, "preview_token")
		if got := b.tags(b.repo.ID); got != "a1 a2 a3" {
			b.Errorf("left: %s", got)
		}
	})
}
