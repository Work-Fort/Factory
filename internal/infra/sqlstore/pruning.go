// SPDX-License-Identifier: Apache-2.0

package sqlstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Work-Fort/Factory/internal/domain"
)

// view runs fn with reads that all see the same state.
func (s *Store) view(ctx context.Context, fn func(querier) error) error {
	opts := &sql.TxOptions{ReadOnly: true}
	if s.postgres {
		opts.Isolation = sql.LevelRepeatableRead
	}
	tx, err := s.read.BeginTx(ctx, opts)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // it changed nothing
	return fn(querier{s, tx})
}

func flag(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func (q querier) retentionDefault(ctx context.Context) (d domain.RetentionDefault, err error) {
	var updated int64
	err = q.row(ctx, `SELECT enabled, keep_last_tags, max_age_days, revision, updated_at FROM retention_default`).
		Scan(&d.Rule.Enabled, &d.Rule.KeepLastTags, &d.Rule.MaxAgeDays, &d.Revision, &updated)
	d.UpdatedAt = at(updated)
	return d, err
}

// RetentionDefault implements domain.RetentionStore.
func (s *Store) RetentionDefault(ctx context.Context) (domain.RetentionDefault, error) {
	return s.reader().retentionDefault(ctx)
}

// SetRetentionDefault implements domain.RetentionStore.
func (s *Store) SetRetentionDefault(ctx context.Context, rule domain.RetentionRule, expected int64) (out domain.RetentionDefault, err error) {
	err = s.tx(ctx, func(q querier) (err error) {
		if out, err = q.retentionDefault(ctx); err != nil {
			return err
		}
		if out.Revision != expected {
			return &domain.StaleRevisionError{Current: out.Revision}
		}
		updated := now()
		out = domain.RetentionDefault{Rule: rule, Revision: expected + 1, UpdatedAt: at(updated)}
		return q.exec(ctx, `UPDATE retention_default SET enabled = ?, keep_last_tags = ?, max_age_days = ?, revision = ?, updated_at = ?`,
			flag(rule.Enabled), rule.KeepLastTags, rule.MaxAgeDays, out.Revision, updated)
	})
	return out, err
}

func (q querier) retentionPolicy(ctx context.Context, repo domain.ImageRepoID) (domain.RetentionPolicy, error) {
	p := domain.RetentionPolicy{RepoID: repo, Revision: 1}
	var err error
	if p.Default, err = q.retentionDefault(ctx); err != nil {
		return p, err
	}
	var custom bool
	var rule domain.RetentionRule
	var updated int64
	err = q.row(ctx, `SELECT custom, enabled, keep_last_tags, max_age_days, revision, updated_at FROM retention_policies WHERE repo_id = ?`, repo).
		Scan(&custom, &rule.Enabled, &rule.KeepLastTags, &rule.MaxAgeDays, &p.Revision, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return p, nil
	}
	if custom {
		p.Custom = &rule
	}
	p.UpdatedAt = at(updated)
	return p, err
}

// RetentionPolicy implements domain.RetentionStore.
func (s *Store) RetentionPolicy(ctx context.Context, repo domain.ImageRepoID) (out domain.RetentionPolicy, err error) {
	err = s.view(ctx, func(q querier) (err error) {
		out, err = q.retentionPolicy(ctx, repo)
		return err
	})
	return out, err
}

// SetRetentionPolicy implements domain.RetentionStore.
func (s *Store) SetRetentionPolicy(ctx context.Context, repo domain.ImageRepoID, custom *domain.RetentionRule, expected, expectedDefault int64) (out domain.RetentionPolicy, err error) {
	err = s.tx(ctx, func(q querier) (err error) {
		if _, err := q.repository(ctx, repo); err != nil {
			return err
		}
		if out, err = q.retentionPolicy(ctx, repo); err != nil {
			return err
		}
		if out.Revision != expected {
			return &domain.StaleError{Field: "expected_revision", Current: out.Revision,
				Problem: "the policy of the repository has changed: read again and decide again"}
		}
		if custom == nil && out.Default.Revision != expectedDefault {
			return &domain.StaleError{Field: "expected_fort_default_revision", Current: out.Default.Revision,
				Problem: "the Fort default has changed: read again and decide again"}
		}
		updated := now()
		out.Custom, out.Revision, out.UpdatedAt = custom, expected+1, at(updated)
		var rule domain.RetentionRule
		if custom != nil {
			rule = *custom
		}
		return q.exec(ctx, `INSERT INTO retention_policies (repo_id, custom, enabled, keep_last_tags, max_age_days, revision, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT (repo_id) DO UPDATE SET custom = excluded.custom, enabled = excluded.enabled,
			keep_last_tags = excluded.keep_last_tags, max_age_days = excluded.max_age_days, revision = excluded.revision, updated_at = excluded.updated_at`,
			repo, flag(custom != nil), flag(rule.Enabled), rule.KeepLastTags, rule.MaxAgeDays, out.Revision, updated)
	})
	return out, err
}

type pair struct{ from, to domain.Digest }

func scanPair(scan func(...any) error) (p pair, err error) { return p, scan(&p.from, &p.to) }

func scanDigest(scan func(...any) error) (d domain.Digest, err error) { return d, scan(&d) }

func (q querier) contents(ctx context.Context, repo domain.ImageRepoID) (*domain.Contents, error) {
	c := &domain.Contents{Manifests: map[domain.Digest]domain.ManifestRecord{}, Keeps: map[domain.Digest][]domain.Digest{},
		Needs: map[domain.Digest][]domain.Digest{}, Blobs: map[domain.Digest]domain.BlobRecord{}}
	var err error
	if c.Tags, err = all(ctx, q, func(scan func(...any) error) (t domain.TagBinding, err error) {
		var updated int64
		err = scan(&t.Name, &t.Digest, &updated)
		t.UpdatedAt = at(updated)
		return t, err
	}, `SELECT name, digest, updated_at FROM tags WHERE repo_id = ?`, repo); err != nil {
		return nil, err
	}
	if c.Pins, err = all(ctx, q, scanDigest, `SELECT DISTINCT digest FROM pins WHERE repo_id = ?`, repo); err != nil {
		return nil, err
	}
	if c.Policy, err = q.tagPolicy(ctx, repo); err != nil {
		return nil, err
	}
	manifests, err := all(ctx, q, func(scan func(...any) error) (m domain.ManifestRecord, err error) {
		var touched int64
		err = scan(&m.Digest, &m.MediaType, &m.Size, &touched)
		m.TouchedAt = at(touched)
		return m, err
	}, `SELECT digest, media_type, LENGTH(body), touched_at FROM manifests WHERE repo_id = ?`, repo)
	if err != nil {
		return nil, err
	}
	for _, m := range manifests {
		c.Manifests[m.Digest] = m
	}
	for query, into := range map[string]map[domain.Digest][]domain.Digest{
		`SELECT DISTINCT source, target FROM manifest_edges WHERE repo_id = ?`: c.Keeps,
		`SELECT manifest, blob FROM manifest_blobs WHERE repo_id = ?`:          c.Needs,
	} {
		pairs, err := all(ctx, q, scanPair, query, repo)
		if err != nil {
			return nil, err
		}
		for _, p := range pairs {
			into[p.from] = append(into[p.from], p.to)
		}
	}
	type blob struct {
		digest domain.Digest
		domain.BlobRecord
	}
	blobs, err := all(ctx, q, func(scan func(...any) error) (b blob, err error) {
		var pushed int64
		err = scan(&b.digest, &b.Size, &pushed)
		b.PushedAt = at(pushed)
		return b, err
	}, `SELECT digest, size, pushed_at FROM blobs WHERE repo_id = ?`, repo)
	if err != nil {
		return nil, err
	}
	for _, b := range blobs {
		c.Blobs[b.digest] = b.BlobRecord
	}
	c.Uploading, err = q.exists(ctx, `SELECT id FROM uploads WHERE repo_id = ?`, repo)
	return c, err
}

// holders says for blobs which repositories need them, by the rules of Garbage.
// The first and the last are enough to tell whether another one does.
type holders map[domain.Digest]struct{ first, last domain.ImageRepoID }

func (h holders) besides(repo domain.ImageRepoID) func(domain.Digest) bool {
	return func(d domain.Digest) bool {
		by, ok := h[d]
		return ok && (by.first != repo || by.last != repo)
	}
}

// holders looks at the blobs that one of repos has.
func (q querier) holders(ctx context.Context, grace time.Time, repos ...domain.ImageRepoID) (holders, error) {
	args := []any{grace.UnixMilli()}
	for _, r := range repos {
		args = append(args, r)
	}
	type holder struct {
		digest      domain.Digest
		first, last domain.ImageRepoID
	}
	found, err := all(ctx, q, func(scan func(...any) error) (h holder, err error) { return h, scan(&h.digest, &h.first, &h.last) },
		`WITH RECURSIVE live (repo_id, digest) AS (
			SELECT repo_id, digest FROM (SELECT repo_id, digest FROM tags UNION SELECT repo_id, digest FROM pins
				UNION SELECT repo_id, digest FROM manifests WHERE touched_at >= ?) roots
			UNION SELECT e.repo_id, e.target FROM live l JOIN manifest_edges e ON e.repo_id = l.repo_id AND e.source = l.digest
		) SELECT n.blob, MIN(l.repo_id), MAX(l.repo_id) FROM live l JOIN manifest_blobs n ON n.repo_id = l.repo_id AND n.manifest = l.digest
			WHERE n.blob IN (SELECT digest FROM blobs WHERE repo_id IN (`+marks(len(repos))+`)) GROUP BY n.blob`, args...)
	if err != nil {
		return nil, err
	}
	out := holders{}
	for _, h := range found {
		out[h.digest] = struct{ first, last domain.ImageRepoID }{h.first, h.last}
	}
	return out, nil
}

// marks is a list of n placeholders.
func marks(n int) string { return strings.TrimSuffix(strings.Repeat("?, ", n), ", ") }

// reclaimable is what rule and then a garbage collection would free.
func reclaimable(c *domain.Contents, rule domain.RetentionRule, now, grace time.Time, elsewhere func(domain.Digest) bool) int64 {
	gone := c.Without(c.Surplus(rule, rule.Cutoff(now))).Unneeded(grace)
	freed, _ := c.Freed(gone, grace, elsewhere)
	for _, m := range gone {
		freed.Bytes += m.Size
	}
	return freed.Bytes
}

const (
	// keptPreviews is how many a caller has at a time in a repository.
	keptPreviews = 10
	// maxDeletes is how many rows one statement deletes.
	maxDeletes = 500
)

// PreviewRetention implements domain.RetentionStore.
func (s *Store) PreviewRetention(ctx context.Context, repo domain.ImageRepoID, caller string, rule *domain.RetentionRule, asOf, grace, expires time.Time) (out domain.RetentionSnapshot, err error) {
	// The database keeps milliseconds, and so do the times that are compared.
	asOf, grace, expires = at(asOf.UnixMilli()), at(grace.UnixMilli()), at(expires.UnixMilli())
	err = s.tx(ctx, func(q querier) error {
		policy, err := q.retentionPolicy(ctx, repo)
		if err != nil {
			return err
		}
		out = domain.RetentionSnapshot{ID: newID("rpv"), RepoID: repo, Rule: policy.Effective(), Revision: policy.Revision,
			DefaultRevision: policy.Default.Revision, AsOf: asOf, Grace: grace, ExpiresAt: expires}
		if rule != nil {
			out.Unsaved, out.Rule = true, *rule
		}
		if !out.Rule.HasCriterion() {
			return domain.Invalid("candidate_rule", "the rule has neither keep_last_tags nor max_age_days")
		}
		out.Cutoff = out.Rule.Cutoff(asOf)
		c, err := q.contents(ctx, repo)
		if err != nil {
			return err
		}
		held, err := q.holders(ctx, grace, repo)
		if err != nil {
			return err
		}
		out.Tags = c.Surplus(out.Rule, out.Cutoff)
		out.Manifests = c.Without(out.Tags).Unneeded(grace)
		for _, m := range out.Manifests {
			out.ManifestBytes += m.Size
		}
		out.Reclaimable = reclaimable(c, out.Rule, asOf, grace, held.besides(repo))
		body, err := json.Marshal(out)
		if err != nil {
			return err
		}
		if err := q.exec(ctx, `DELETE FROM retention_previews WHERE expires_at <= ?`, asOf.UnixMilli()); err != nil {
			return err
		}
		if err := q.exec(ctx, `DELETE FROM retention_previews WHERE repo_id = ? AND caller = ? AND id NOT IN
			(SELECT id FROM retention_previews WHERE repo_id = ? AND caller = ? ORDER BY created_at DESC, id LIMIT ?)`,
			repo, caller, repo, caller, keptPreviews-1); err != nil {
			return err
		}
		return q.exec(ctx, `INSERT INTO retention_previews (id, repo_id, caller, created_at, expires_at, snapshot) VALUES (?, ?, ?, ?, ?, ?)`,
			out.ID, repo, caller, asOf.UnixMilli(), expires.UnixMilli(), string(body))
	})
	return out, err
}

func (q querier) snapshot(ctx context.Context, repo domain.ImageRepoID, caller, id string) (out domain.RetentionSnapshot, err error) {
	var body string
	if err := q.row(ctx, `SELECT snapshot FROM retention_previews WHERE id = ? AND repo_id = ? AND caller = ?`, id, repo, caller).Scan(&body); err != nil {
		return out, notFound(err)
	}
	return out, json.Unmarshal([]byte(body), &out)
}

// RetentionSnapshot implements domain.RetentionStore.
func (s *Store) RetentionSnapshot(ctx context.Context, repo domain.ImageRepoID, caller, id string) (domain.RetentionSnapshot, error) {
	return s.reader().snapshot(ctx, repo, caller, id)
}

// ApplyRetention implements domain.RetentionStore.
func (s *Store) ApplyRetention(ctx context.Context, repo domain.ImageRepoID, id string, idem domain.Idempotency, grants []string, now, grace time.Time) (out domain.RetentionOutcome, err error) {
	err = s.tx(ctx, func(q querier) (err error) {
		// They may have been taken away since the caller's rights were read.
		args := make([]any, len(grants))
		for i, g := range grants {
			args[i] = g
		}
		allowed := false
		if len(grants) > 0 {
			if allowed, err = q.exists(ctx, `SELECT id FROM grants WHERE id IN (`+marks(len(args))+`)`, args...); err != nil {
				return err
			}
		}
		if !allowed {
			return fmt.Errorf("%w: the grant was taken away", domain.ErrForbidden)
		}
		out, err = idempotent(ctx, q, idem, []any{id}, func() (out domain.RetentionOutcome, err error) {
			snap, err := q.snapshot(ctx, repo, idem.Caller, id)
			if errors.Is(err, domain.ErrNotFound) || (err == nil && !now.Before(snap.ExpiresAt)) {
				return out, &domain.StaleError{Field: "preview_token", Problem: "the preview has expired: make a new one"}
			}
			if err != nil {
				return out, err
			}
			policy, err := q.retentionPolicy(ctx, repo)
			if err != nil {
				return out, err
			}
			c, err := q.contents(ctx, repo)
			if err != nil {
				return out, err
			}
			tags, manifests, err := snap.Recheck(c, policy, at(grace.UnixMilli()))
			if err != nil {
				return out, err
			}
			out = snap.Outcome(tags, manifests)
			out.Queued, err = q.prune(ctx, repo, c, tags, manifests, grace)
			return out, err
		})
		return err
	})
	return out, err
}

// prune deletes tags and manifests of c, which nothing else may need, and says
// which blobs only they needed. Those stay, for garbage collection: how many that
// are depends on other repositories, so the use of this one must not show it.
func (q querier) prune(ctx context.Context, repo domain.ImageRepoID, c *domain.Contents, tags []domain.TagBinding, manifests []domain.ManifestRecord, grace time.Time) (domain.Amount, error) {
	names, digests, size := make([]string, len(tags)), make([]string, len(manifests)), int64(0)
	for i, t := range tags {
		names[i] = t.Name
	}
	for i, m := range manifests {
		digests[i], size = string(m.Digest), size+m.Size
	}
	for _, d := range []struct {
		query string
		keys  []string
	}{{`DELETE FROM tags WHERE repo_id = ? AND name IN (`, names}, {`DELETE FROM manifests WHERE repo_id = ? AND digest IN (`, digests}} {
		for some := range slices.Chunk(d.keys, maxDeletes) {
			args := []any{repo}
			for _, k := range some {
				args = append(args, k)
			}
			if err := q.exec(ctx, d.query+marks(len(some))+`)`, args...); err != nil {
				return domain.Amount{}, err
			}
		}
	}
	if err := q.use(ctx, repo, -size); err != nil {
		return domain.Amount{}, err
	}
	held, err := q.holders(ctx, grace, repo)
	if err != nil {
		return domain.Amount{}, err
	}
	_, theirs := c.Freed(manifests, grace, held.besides(repo))
	return theirs, nil
}

// AutomaticRetention implements domain.RetentionStore.
func (s *Store) AutomaticRetention(ctx context.Context) ([]domain.ImageRepository, error) {
	return all(ctx, s.reader(), s.scanRepository, selectRepository+` LEFT JOIN retention_policies p ON p.repo_id = r.id AND p.custom = 1
		WHERE COALESCE(p.enabled, (SELECT enabled FROM retention_default)) = 1 ORDER BY r.id`)
}

// PruneRepository implements domain.RetentionStore.
func (s *Store) PruneRepository(ctx context.Context, repo domain.ImageRepoID, now, grace time.Time, limit int) (out domain.PrunedBatch, err error) {
	now, grace = at(now.UnixMilli()), at(grace.UnixMilli())
	err = s.tx(ctx, func(q querier) error {
		policy, err := q.retentionPolicy(ctx, repo)
		if err != nil {
			return err
		}
		rule := policy.Effective()
		out.Policy, out.Cutoff = policy, rule.Cutoff(now)
		if !rule.Enabled || !rule.HasCriterion() {
			return nil
		}
		c, err := q.contents(ctx, repo)
		if err != nil {
			return err
		}
		surplus := c.Surplus(rule, out.Cutoff)
		tags := surplus[:min(len(surplus), limit)]
		unneeded := c.Without(tags).Unneeded(grace)
		manifests := c.Outermost(unneeded, limit)
		out.More = len(tags) < len(surplus) || len(manifests) < len(unneeded)
		if len(tags)+len(manifests) == 0 {
			return nil
		}
		snap := domain.RetentionSnapshot{Rule: rule, Revision: policy.Revision, DefaultRevision: policy.Default.Revision,
			Cutoff: out.Cutoff, Grace: grace, Tags: tags, Manifests: manifests}
		// The same check as before a manual deletion.
		if tags, manifests, err = snap.Recheck(c, policy, grace); err != nil {
			return err
		}
		out.RetentionOutcome = snap.Outcome(tags, manifests)
		for _, t := range tags[:min(len(tags), 20)] {
			out.First = append(out.First, t.Name)
		}
		out.Queued, err = q.prune(ctx, repo, c, tags, manifests, grace)
		return err
	})
	return out, err
}

// RepositoryUse implements domain.RetentionStore.
func (s *Store) RepositoryUse(ctx context.Context, repo domain.ImageRepoID, now, grace time.Time, effects bool) (out domain.RepositoryUse, err error) {
	err = s.view(ctx, func(q querier) error {
		r, err := q.repository(ctx, repo)
		if err != nil {
			return err
		}
		if out.Policy, err = q.retentionPolicy(ctx, repo); err != nil {
			return err
		}
		c, err := q.contents(ctx, repo)
		if err != nil {
			return err
		}
		out.Used, out.Breakdown = r.UsedBytes, c.Breakdown()
		if rule := out.Policy.Effective(); effects && rule.HasCriterion() {
			held, err := q.holders(ctx, grace, repo)
			if err != nil {
				return err
			}
			n := reclaimable(c, rule, now, grace, held.besides(repo))
			out.Reclaimable = &n
		}
		return nil
	})
	return out, err
}

// Reclaimable implements domain.RetentionStore.
func (s *Store) Reclaimable(ctx context.Context, repos []domain.ImageRepoID, now, grace time.Time) (map[domain.ImageRepoID]int64, error) {
	out := map[domain.ImageRepoID]int64{}
	err := s.view(ctx, func(q querier) error {
		rules := map[domain.ImageRepoID]domain.RetentionRule{}
		for _, repo := range repos {
			p, err := q.retentionPolicy(ctx, repo)
			if err != nil {
				return err
			}
			if rule := p.Effective(); rule.HasCriterion() {
				rules[repo] = rule
			}
		}
		if len(rules) == 0 {
			return nil
		}
		held, err := q.holders(ctx, grace, repos...)
		if err != nil {
			return err
		}
		for repo, rule := range rules {
			c, err := q.contents(ctx, repo)
			if err != nil {
				return err
			}
			out[repo] = reclaimable(c, rule, now, grace, held.besides(repo))
		}
		return nil
	})
	return out, err
}

// StorageUse implements domain.RetentionStore.
func (s *Store) StorageUse(ctx context.Context) (out domain.StorageUse, err error) {
	err = s.view(ctx, func(q querier) error {
		if out.Repositories, err = all(ctx, q, s.scanRepository, selectRepository); err != nil {
			return err
		}
		var pending, unknown int64
		if err := q.row(ctx, `SELECT CAST((SELECT COALESCE(SUM(size), 0) FROM blob_removals) + (SELECT COALESCE(SUM(size), 0) FROM removals) AS BIGINT),
			(SELECT COUNT(*) FROM removals WHERE size IS NULL)`).Scan(&pending, &unknown); err != nil {
			return err
		}
		if unknown == 0 {
			out.PendingRemoval = &pending
		}
		return nil
	})
	return out, err
}
