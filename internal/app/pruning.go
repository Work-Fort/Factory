// SPDX-License-Identifier: Apache-2.0

package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Work-Fort/Factory/internal/domain"
)

// totals reports whether the caller may know what the whole service stores.
func (r Rights) totals() bool { return r.Service() || r.onService(domain.CapGC) }

func (r Rights) manages(repo domain.ImageRepository) bool {
	return r.Service() || r.OnRepository(repo, domain.CapAdmin)
}

// effects reports whether the caller may know what deleting from repo does to
// the storage. That depends on repositories that it may not see, so it is
// decided by grants alone, and never by what there is.
func (r Rights) effects(repo domain.ImageRepository) bool { return r.manages(repo) && r.totals() }

// managing are the IDs of the grants by which the caller manages repo.
func (r Rights) managing(repo domain.ImageRepository) (ids []string) {
	for _, g := range r.grants {
		if g.Capability == domain.CapAdmin && ((Rights{[]domain.Grant{g}}).manages(repo)) {
			ids = append(ids, g.ID)
		}
	}
	return ids
}

// grace is the time since when pushes are too recent to be deleted.
func (r *Registry) grace(ctx context.Context, now time.Time) (time.Time, error) {
	set, err := r.Settings.Settings(ctx)
	return now.Add(-set.GCGrace), err
}

// RetentionDefault returns the rule of all repositories without their own.
func (c *Control) RetentionDefault(ctx context.Context, by domain.Caller) (domain.RetentionDefault, error) {
	if err := c.serviceAdmin(ctx, by); err != nil {
		return domain.RetentionDefault{}, err
	}
	return c.registry.Retention.RetentionDefault(ctx)
}

// SetRetentionDefault replaces that rule, if it is still at the expected
// revision.
func (c *Control) SetRetentionDefault(ctx context.Context, by domain.Caller, rule *domain.RetentionRule, expected int64) (domain.RetentionDefault, error) {
	var none domain.RetentionDefault
	if err := c.serviceAdmin(ctx, by); err != nil {
		return none, err
	}
	if rule == nil {
		return none, domain.Invalid("rule", "it is missing")
	}
	if err := rule.Check("rule"); err != nil {
		return none, err
	}
	if err := checkRevision(expected); err != nil {
		return none, err
	}
	leave, err := c.registry.barrier.enter(ctx)
	if err != nil {
		return none, err
	}
	defer leave()
	out, err := c.registry.Retention.SetRetentionDefault(ctx, *rule, expected)
	if err == nil {
		changed(by, "default retention changed", "enabled", rule.Enabled, "keep_last_tags", rule.KeepLastTags, "max_age_days", rule.MaxAgeDays, "revision", out.Revision)
	}
	return out, err
}

// RetentionPolicy returns the retention policy of a repository.
func (c *Control) RetentionPolicy(ctx context.Context, by domain.Caller, id domain.ImageRepoID) (domain.ImageRepository, domain.RetentionPolicy, error) {
	r, err := c.Repository(ctx, by, id)
	if err != nil {
		return r, domain.RetentionPolicy{}, err
	}
	p, err := c.registry.Retention.RetentionPolicy(ctx, id)
	return r, p, err
}

// RetentionChoice is what is asked for a repository: a rule of its own, or the
// default as it was at a revision.
type RetentionChoice struct {
	Unknown                   bool // it says neither
	Default                   bool
	Rule                      *domain.RetentionRule
	Expected, ExpectedDefault int64
}

func (c RetentionChoice) check() error {
	if c.Unknown {
		return domain.Invalid("source", "missing or unknown")
	}
	if err := checkRevision(c.Expected); err != nil {
		return err
	}
	switch {
	case c.Default && c.Rule != nil:
		return domain.Invalid("rule", "leave it out for the Fort default")
	case c.Default && c.ExpectedDefault <= 0:
		return domain.Invalid("expected_fort_default_revision", "want the revision of the Fort default that the choice is based on, above 0")
	case c.Default:
		return nil
	case c.Rule == nil:
		return domain.Invalid("rule", "it is missing")
	case c.ExpectedDefault != 0:
		return domain.Invalid("expected_fort_default_revision", "leave it out for a rule of its own")
	}
	return c.Rule.Check("rule")
}

// SetRetentionPolicy replaces the choice for a repository.
func (c *Control) SetRetentionPolicy(ctx context.Context, by domain.Caller, id domain.ImageRepoID, choice RetentionChoice) (domain.ImageRepository, domain.RetentionPolicy, error) {
	var none domain.RetentionPolicy
	r, err := c.manageRepository(ctx, by, id)
	if err != nil {
		return r, none, err
	}
	if err := choice.check(); err != nil {
		return r, none, err
	}
	leave, err := c.registry.barrier.enter(ctx)
	if err != nil {
		return r, none, err
	}
	defer leave()
	p, err := c.registry.Retention.SetRetentionPolicy(ctx, id, choice.Rule, choice.Expected, choice.ExpectedDefault)
	if err == nil {
		rule := p.Effective()
		changed(by, "retention policy changed", "image_repo_id", id, "default", choice.Default, "enabled", rule.Enabled,
			"keep_last_tags", rule.KeepLastTags, "max_age_days", rule.MaxAgeDays, "revision", p.Revision)
	}
	return r, p, err
}

// RepositoryStorage says what a repository uses, at the time that is returned.
func (c *Control) RepositoryStorage(ctx context.Context, by domain.Caller, id domain.ImageRepoID) (r domain.ImageRepository, use domain.RepositoryUse, at time.Time, err error) {
	at = c.now()
	if r, err = c.Repository(ctx, by, id); err != nil {
		return r, use, at, err
	}
	rights, err := c.auth.Of(ctx, by.Principal)
	if err != nil {
		return r, use, at, err
	}
	grace, err := c.registry.grace(ctx, at)
	if err != nil {
		return r, use, at, err
	}
	use, err = c.registry.Retention.RepositoryUse(ctx, id, at, grace, rights.effects(r))
	return r, use, at, err
}

// previewTTL is how long a preview can be paged through and applied.
const previewTTL = 15 * time.Minute

// Preview is a page of a snapshot.
type Preview struct {
	domain.RetentionSnapshot
	Tags      []domain.TagBinding // of this page
	Manifests []domain.ManifestRecord
	Effects   bool   // whether the caller may know what is reclaimable
	Next      string // the token of the next page
	Token     string // to apply the whole snapshot with, or ""
}

func previewPath(id domain.ImageRepoID) string { return "retention/" + string(id) + "/apply" }
func previewPages(id domain.ImageRepoID) string {
	return "retention/" + string(id) + "/preview"
}

// previewPlace is where a token of a preview leads to.
type previewPlace struct {
	snapshot string
	expires  int64 // in milliseconds
	offset   int
}

func (p previewPlace) String() string {
	return fmt.Sprintf("%s|%d|%d", p.snapshot, p.expires, p.offset)
}

// previewPlace reads a token, called field in the request, that is still good.
func (c *Control) previewPlace(by domain.Caller, path, field, token string) (p previewPlace, err error) {
	raw, err := c.pages.place(by, path, token)
	parts := strings.Split(raw, "|")
	if err != nil || len(parts) != 3 {
		return p, domain.Invalid(field, "it is not from a preview of this repository by the same caller")
	}
	p.snapshot = parts[0]
	if p.expires, err = strconv.ParseInt(parts[1], 10, 64); err == nil {
		p.offset, err = strconv.Atoi(parts[2])
	}
	return p, err
}

// PreviewRetention lists what the effective rule would delete, or rule, which is
// not saved. Further pages are of the same snapshot.
func (c *Control) PreviewRetention(ctx context.Context, by domain.Caller, id domain.ImageRepoID, rule *domain.RetentionRule, page Page) (domain.ImageRepository, Preview, error) {
	var out Preview
	r, err := c.manageRepository(ctx, by, id)
	if err != nil {
		return r, out, err
	}
	rights, err := c.auth.Of(ctx, by.Principal)
	if err != nil {
		return r, out, err
	}
	limit, err := page.limit()
	if err != nil {
		return r, out, err
	}
	if rule != nil {
		if err := rule.Check("candidate_rule"); err != nil {
			return r, out, err
		}
	}
	now, offset := c.now(), 0
	if page.Token == "" {
		grace, err := c.registry.grace(ctx, now)
		if err != nil {
			return r, out, err
		}
		if out.RetentionSnapshot, err = c.registry.Retention.PreviewRetention(ctx, id, by.String(), rule, now, grace, now.Add(previewTTL)); err != nil {
			return r, out, err
		}
	} else {
		place, err := c.previewPlace(by, previewPages(id), "page_token", page.Token)
		if err != nil {
			return r, out, err
		}
		expired := &domain.StaleError{Field: "page_token", Problem: "the preview has expired: make a new one"}
		if now.UnixMilli() >= place.expires {
			return r, out, expired
		}
		offset = place.offset
		out.RetentionSnapshot, err = c.registry.Retention.RetentionSnapshot(ctx, id, by.String(), place.snapshot)
		if errors.Is(err, domain.ErrNotFound) {
			err = expired
		}
		if err != nil {
			return r, out, err
		}
		if out.Unsaved != (rule != nil) || (rule != nil && *rule != out.Rule) {
			return r, out, domain.Invalid("candidate_rule", "repeat what the request for the first page had")
		}
	}
	snap := out.RetentionSnapshot
	tags := len(snap.Tags)
	total := tags + len(snap.Manifests)
	end := min(offset+limit, total)
	out.Tags = snap.Tags[min(offset, tags):min(end, tags)]
	out.Manifests = snap.Manifests[max(offset-tags, 0):max(end-tags, 0)]
	out.Effects = rights.effects(r)
	place := previewPlace{snap.ID, snap.ExpiresAt.UnixMilli(), end}
	if end < total {
		out.Next = c.pages.token(by, previewPages(id), place.String())
	}
	if !snap.Unsaved && total > 0 {
		place.offset = 0
		out.Token = c.pages.token(by, previewPath(id), place.String())
	}
	return r, out, nil
}

// ApplyRetention deletes what a preview listed, on all its pages, and nothing
// else. What was moved, pushed again or protected since is skipped. It fails with
// a StaleError if the preview has expired or the policy has changed. effects says whether the caller may know which blobs that leaves unused.
func (c *Control) ApplyRetention(ctx context.Context, by domain.Caller, id domain.ImageRepoID, token string, confirm bool, key string) (r domain.ImageRepository, out domain.RetentionOutcome, effects bool, err error) {
	if r, err = c.manageRepository(ctx, by, id); err != nil {
		return r, out, false, err
	}
	place, err := c.previewPlace(by, previewPath(id), "preview_token", token)
	if err != nil {
		return r, out, false, err
	}
	if !confirm {
		return r, out, false, domain.Invalid("confirm", "it must be true: this can't be undone")
	}
	idem, err := idempotency(by, "repositories/"+string(id)+"/retention/apply", key)
	if err != nil {
		return r, out, false, err
	}
	leave, err := c.registry.barrier.enter(ctx)
	if err != nil {
		return r, out, false, err
	}
	defer leave()
	// Again, since that may have waited.
	if r, err = c.manageRepository(ctx, by, id); err != nil {
		return r, out, false, err
	}
	rights, err := c.auth.Of(ctx, by.Principal)
	if err != nil {
		return r, out, false, err
	}
	now := c.now()
	grace, err := c.registry.grace(ctx, now)
	if err != nil {
		return r, out, false, err
	}
	out, err = c.registry.Retention.ApplyRetention(ctx, id, place.snapshot, idem, rights.managing(r), now, grace)
	if err == nil {
		changed(by, "retention applied", "image_repo_id", id, "preview", place.snapshot, "tags", out.Tags, "manifests", out.Manifests,
			"bytes", out.ManifestBytes, "skipped_tags", out.SkippedTags.Total, "skipped_manifests", out.SkippedManifests.Total)
	}
	return r, out, rights.effects(r), err
}

const (
	// pruneBatch is how many tags, and how many manifests, go in one step.
	// Everything else that changes the database waits for it.
	pruneBatch = 500
	// pruneBatches is how many steps a repository gets each time.
	pruneBatches = 10
)

// prune deletes by the rules that are enabled.
func (r *Registry) prune(ctx context.Context) error {
	repos, err := r.Retention.AutomaticRetention(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, repo := range repos {
		if err := r.pruneRepository(ctx, repo); err != nil {
			errs = append(errs, fmt.Errorf("retention of %s: %w", repo.ID, err))
		}
		if ctx.Err() != nil {
			break
		}
	}
	return errors.Join(errs...)
}

func (r *Registry) pruneRepository(ctx context.Context, repo domain.ImageRepository) error {
	step := func() (bool, error) {
		leave, err := r.barrier.enter(ctx)
		if err != nil {
			return false, err
		}
		defer leave()
		now := r.now()
		grace, err := r.grace(ctx, now)
		if err != nil {
			return false, err
		}
		b, err := r.Retention.PruneRepository(ctx, repo.ID, now, grace, pruneBatch)
		if err != nil || b.Tags+b.Manifests == 0 {
			return false, err
		}
		rule := b.Policy.Effective()
		slog.Info("retention applied", "by", "retention policy", "image_repo_id", repo.ID, "name", repo.FullName(), "tags", b.Tags,
			"manifests", b.Manifests, "bytes", b.ManifestBytes, "first_tags", b.First, "keep_last_tags", rule.KeepLastTags,
			"max_age_days", rule.MaxAgeDays, "cutoff", b.Cutoff, "default", b.Policy.Custom == nil, "revision", b.Policy.Revision,
			"default_revision", b.Policy.Default.Revision, "more", b.More)
		return b.More, nil
	}
	for range pruneBatches {
		if more, err := step(); err != nil || !more {
			return err
		}
	}
	return nil
}

// bucketRepository is the kind of the only buckets that there are.
const bucketRepository = "repo"

// Usage is what the service stores, as a caller may know it.
type Usage struct {
	AsOf    time.Time
	Totals  *UsageTotals // nil: withheld
	Visible *int64       // of all repositories that the caller sees; nil: too much to count
	Page    []domain.ImageRepository
	// Reclaimable has only repositories of the page about which the caller may know.
	Reclaimable map[domain.ImageRepoID]int64
	Next        string
}

// UsageTotals are those of the whole service.
type UsageTotals struct {
	Live      *int64 // nil: too much to count
	PendingGC *int64 // nil: unknown
}

// used adds up what repositories use, or returns nil if an int64 can't hold it.
func used(repos []domain.ImageRepository) *int64 {
	var n int64
	for _, r := range repos {
		if r.UsedBytes > math.MaxInt64-n {
			return nil
		}
		n += r.UsedBytes
	}
	return &n
}

func byUse(a, b domain.ImageRepository) int {
	return cmp.Or(cmp.Compare(b.UsedBytes, a.UsedBytes), cmp.Compare(a.ID, b.ID))
}

// StorageUsage says what is stored, and lists the repositories that by sees, the
// largest first. Those that it doesn't see change nothing but the totals.
func (c *Control) StorageUsage(ctx context.Context, by domain.Caller, kind string, page Page) (Usage, error) {
	out := Usage{AsOf: c.now()}
	limit, err := page.limit()
	if err != nil {
		return out, err
	}
	path := "storage/usage?kind=" + kind
	place, err := c.pages.place(by, path, page.Token)
	if err != nil {
		return out, err
	}
	rights, err := c.auth.Of(ctx, by.Principal)
	if err != nil {
		return out, err
	}
	use, err := c.registry.Retention.StorageUse(ctx)
	if err != nil {
		return out, err
	}
	if rights.totals() {
		out.Totals = &UsageTotals{used(use.Repositories), use.PendingRemoval}
	}
	seen := slices.DeleteFunc(use.Repositories, func(r domain.ImageRepository) bool { return !rights.readsRepository(r) })
	out.Visible = used(seen)
	if kind != "" && kind != bucketRepository {
		return out, nil
	}
	if bytes, id, ok := strings.Cut(place, "|"); ok {
		last := domain.ImageRepository{ID: domain.ImageRepoID(id)}
		if last.UsedBytes, err = strconv.ParseInt(bytes, 10, 64); err != nil {
			return out, err
		}
		seen = slices.DeleteFunc(seen, func(r domain.ImageRepository) bool { return byUse(r, last) <= 0 })
	}
	slices.SortFunc(seen, byUse)
	if len(seen) > limit {
		seen = seen[:limit]
		last := seen[limit-1]
		out.Next = c.pages.token(by, path, strconv.FormatInt(last.UsedBytes, 10)+"|"+string(last.ID))
	}
	out.Page = seen
	var known []domain.ImageRepoID
	for _, r := range seen {
		if rights.effects(r) {
			known = append(known, r.ID)
		}
	}
	if len(known) == 0 {
		return out, nil
	}
	grace, err := c.registry.grace(ctx, out.AsOf)
	if err != nil {
		return out, err
	}
	out.Reclaimable, err = c.registry.Retention.Reclaimable(ctx, known, out.AsOf, grace)
	for _, r := range seen {
		// It was read a moment later, and must not be more than all.
		if n, ok := out.Reclaimable[r.ID]; ok {
			out.Reclaimable[r.ID] = min(n, r.UsedBytes)
		}
	}
	return out, err
}
