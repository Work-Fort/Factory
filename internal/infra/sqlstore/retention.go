// SPDX-License-Identifier: Apache-2.0

package sqlstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Work-Fort/Factory/internal/domain"
)

const selectPin = `SELECT repo_id, name, digest, kind, note, revision, created_at, updated_at, updated_by, owner_scope FROM pins`

func scanPin(scan func(...any) error) (p domain.Pin, err error) {
	var created, updated int64
	err = scan(&p.RepoID, &p.Name, &p.Digest, &p.Kind, &p.Note, &p.Revision, &created, &updated, &p.UpdatedBy, &p.OwnerScope)
	p.CreatedAt, p.UpdatedAt = at(created), at(updated)
	if errors.Is(notFound(err), domain.ErrNotFound) {
		err = domain.ErrPinNotFound
	}
	return p, err
}

func notOwned(name string) error {
	return fmt.Errorf("%w: pin %q belongs to others", domain.ErrForbidden, name)
}

// inForce fails with ErrForbidden if the grant behind by was taken away since
// the caller's rights were read.
func (q querier) inForce(ctx context.Context, by domain.PinAuthority) error {
	if by.Admin {
		return nil
	}
	found, err := q.exists(ctx, `SELECT id FROM grants WHERE id = ?`, by.Grant.ID)
	if err == nil && !found {
		err = fmt.Errorf("%w: the grant was taken away", domain.ErrForbidden)
	}
	return err
}

// pin returns a pin that by may change and that is at the expected revision. It
// tells the revision only to who may change the pin.
func (q querier) pin(ctx context.Context, repo domain.ImageRepoID, name string, expected int64, by domain.PinAuthority) (domain.Pin, error) {
	if err := q.inForce(ctx, by); err != nil {
		return domain.Pin{}, err
	}
	p, err := scanPin(q.row(ctx, selectPin+` WHERE repo_id = ? AND name = ?`, repo, name).Scan)
	if err == nil && !by.Owns(p) {
		return domain.Pin{}, notOwned(name)
	}
	if err == nil && p.Revision != expected {
		err = &domain.StaleRevisionError{Current: p.Revision}
	}
	return p, err
}

// CreatePin implements domain.PinStore.
func (s *Store) CreatePin(ctx context.Context, p domain.Pin, idem domain.Idempotency, by domain.PinAuthority) (out domain.Pin, err error) {
	if !by.Owns(p) {
		return out, notOwned(p.Name)
	}
	request := []any{p.Name, p.Digest, p.Kind, p.Note}
	if p.OwnerScope != "" { // left out otherwise, as in keys from before there were scopes
		request = append(request, p.OwnerScope)
	}
	err = s.tx(ctx, func(q querier) (err error) {
		if err := q.inForce(ctx, by); err != nil {
			return err
		}
		out, err = idempotent(ctx, q, idem, request, func() (domain.Pin, error) {
			taken, err := q.exists(ctx, `SELECT name FROM pins WHERE repo_id = ? AND name = ?`, p.RepoID, p.Name)
			if err == nil && taken {
				err = fmt.Errorf("pin %q %w", p.Name, domain.ErrConflict)
			}
			if err == nil {
				err = q.complete(ctx, p.RepoID, p.Digest)
			}
			if err != nil {
				return p, err
			}
			var last int64
			if err := q.row(ctx, `SELECT COALESCE(MAX(revision), 0) FROM retired_pins WHERE repo_id = ? AND name = ?`, p.RepoID, p.Name).Scan(&last); err != nil {
				return p, err
			}
			created := now()
			p.Revision, p.CreatedAt, p.UpdatedAt = last+1, at(created), at(created)
			return p, q.exec(ctx, `INSERT INTO pins (repo_id, name, digest, kind, note, revision, created_at, updated_at, updated_by, owner_scope)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, p.RepoID, p.Name, p.Digest, string(p.Kind), p.Note, p.Revision, created, created, p.UpdatedBy, p.OwnerScope)
		})
		return err
	})
	return out, err
}

// UpdatePin implements domain.PinStore.
func (s *Store) UpdatePin(ctx context.Context, p domain.Pin, owner *string, expected int64, by domain.PinAuthority) (out domain.Pin, err error) {
	err = s.tx(ctx, func(q querier) (err error) {
		if out, err = q.pin(ctx, p.RepoID, p.Name, expected, by); err != nil {
			return err
		}
		if err := q.complete(ctx, p.RepoID, p.Digest); err != nil {
			return err
		}
		updated := now()
		out.Digest, out.Kind, out.Note, out.UpdatedBy = p.Digest, p.Kind, p.Note, p.UpdatedBy
		out.Revision, out.UpdatedAt = expected+1, at(updated)
		if owner != nil {
			out.OwnerScope = *owner
		}
		if !by.Owns(out) { // nor may it be given away
			return notOwned(p.Name)
		}
		return q.exec(ctx, `UPDATE pins SET digest = ?, kind = ?, note = ?, revision = ?, updated_at = ?, updated_by = ?, owner_scope = ? WHERE repo_id = ? AND name = ?`,
			out.Digest, string(out.Kind), out.Note, out.Revision, updated, out.UpdatedBy, out.OwnerScope, p.RepoID, p.Name)
	})
	return out, err
}

// DeletePin implements domain.PinStore.
func (s *Store) DeletePin(ctx context.Context, repo domain.ImageRepoID, name string, expected int64, by domain.PinAuthority) error {
	return s.tx(ctx, func(q querier) error {
		if _, err := q.pin(ctx, repo, name, expected, by); err != nil {
			return err
		}
		if err := q.exec(ctx, `INSERT INTO retired_pins (repo_id, name, revision) VALUES (?, ?, ?)
			ON CONFLICT (repo_id, name) DO UPDATE SET revision = excluded.revision`, repo, name, expected); err != nil {
			return err
		}
		return q.exec(ctx, `DELETE FROM pins WHERE repo_id = ? AND name = ?`, repo, name)
	})
}

// Pins implements domain.PinStore.
func (s *Store) Pins(ctx context.Context, repo domain.ImageRepoID) ([]domain.Pin, error) {
	return all(ctx, s.reader(), scanPin, selectPin+` WHERE repo_id = ?`, repo)
}

// down is everything that a manifest of a repository needs, itself included;
// up is everything that needs a manifest. Both take the digest first, then the
// repository.
const (
	down = `WITH RECURSIVE reach (digest) AS (SELECT CAST(? AS TEXT) UNION
		SELECT e.target FROM reach r JOIN manifest_edges e ON e.source = r.digest WHERE e.repo_id = ? AND e.manifest = e.source) `
	up = ` UNION SELECT e.source FROM reach r JOIN manifest_edges e ON e.target = r.digest WHERE e.repo_id = ? AND e.manifest = e.source) `
)

// complete checks that a manifest is there with everything it needs.
func (q querier) complete(ctx context.Context, repo domain.ImageRepoID, d domain.Digest) error {
	found, err := q.exists(ctx, `SELECT digest FROM manifests WHERE repo_id = ? AND digest = ?`, repo, d)
	if err != nil {
		return err
	}
	if !found {
		return domain.ErrManifestNotFound
	}
	var missing int
	err = q.row(ctx, down+`SELECT
		(SELECT COUNT(*) FROM reach r WHERE NOT EXISTS (SELECT 1 FROM manifests m WHERE m.repo_id = ? AND m.digest = r.digest)) +
		(SELECT COUNT(*) FROM reach r JOIN manifest_blobs n ON n.manifest = r.digest WHERE n.repo_id = ?
			AND NOT EXISTS (SELECT 1 FROM blobs b WHERE b.repo_id = n.repo_id AND b.digest = n.blob))`, d, repo, repo, repo).Scan(&missing)
	if err == nil && missing > 0 {
		err = domain.ErrManifestIncomplete
	}
	return err
}

// free fails with ErrProtected if a pin or an immutable tag leads to one of the
// manifests that the query from selects.
func (q querier) free(ctx context.Context, repo domain.ImageRepoID, from string, args ...any) error {
	reach := `WITH RECURSIVE reach (digest) AS (` + from + up
	args = append(args, repo, repo)
	pinned, err := all(ctx, q, scanString, reach+`SELECT p.name FROM pins p JOIN reach r ON r.digest = p.digest WHERE p.repo_id = ? LIMIT 1`, args...)
	if err != nil {
		return err
	}
	if len(pinned) > 0 {
		return fmt.Errorf("%w: pin %q", domain.ErrProtected, pinned[0])
	}
	policy, err := q.tagPolicy(ctx, repo)
	if err != nil || len(policy.Patterns) == 0 {
		return err
	}
	tags, err := all(ctx, q, scanString, reach+`SELECT t.name FROM tags t JOIN reach r ON r.digest = t.digest WHERE t.repo_id = ?`, args...)
	if i := slices.IndexFunc(tags, policy.Protects); err == nil && i >= 0 {
		err = fmt.Errorf("%w: tag %q", domain.ErrProtected, tags[i])
	}
	return err
}

func scanString(scan func(...any) error) (s string, err error) { return s, scan(&s) }

// tagFree fails with ErrProtected if tag exists and is immutable.
func (q querier) tagFree(ctx context.Context, repo domain.ImageRepoID, tag string) error {
	policy, err := q.tagPolicy(ctx, repo)
	if err == nil && policy.Protects(tag) {
		err = fmt.Errorf("%w: tag %q", domain.ErrProtected, tag)
	}
	return err
}

func scanPolicy(scan func(...any) error) (p domain.TagPolicy, err error) {
	var patterns string
	var updated int64
	if err := scan(&p.RepoID, &patterns, &p.Revision, &updated); err != nil {
		return p, notFound(err)
	}
	p.UpdatedAt = at(updated)
	return p, json.Unmarshal([]byte(patterns), &p.Patterns)
}

const selectPolicy = `SELECT repo_id, patterns, revision, updated_at FROM tag_policies`

func (q querier) tagPolicy(ctx context.Context, repo domain.ImageRepoID) (domain.TagPolicy, error) {
	p, err := scanPolicy(q.row(ctx, selectPolicy+` WHERE repo_id = ?`, repo).Scan)
	if errors.Is(err, domain.ErrNotFound) {
		return domain.TagPolicy{RepoID: repo, Revision: 1}, nil
	}
	return p, err
}

// TagPolicy implements domain.TagPolicyStore.
func (s *Store) TagPolicy(ctx context.Context, repo domain.ImageRepoID) (domain.TagPolicy, error) {
	return s.reader().tagPolicy(ctx, repo)
}

// SetTagPolicy implements domain.TagPolicyStore.
func (s *Store) SetTagPolicy(ctx context.Context, repo domain.ImageRepoID, patterns []string, expected int64) (out domain.TagPolicy, err error) {
	body, err := json.Marshal(patterns)
	if err != nil {
		return out, err
	}
	err = s.tx(ctx, func(q querier) (err error) {
		if _, err := q.repository(ctx, repo); err != nil {
			return err
		}
		if out, err = q.tagPolicy(ctx, repo); err != nil {
			return err
		}
		if out.Revision != expected {
			return &domain.StaleRevisionError{Current: out.Revision}
		}
		updated := now()
		out.Patterns, out.Revision, out.UpdatedAt = patterns, expected+1, at(updated)
		return q.exec(ctx, `INSERT INTO tag_policies (repo_id, patterns, revision, updated_at) VALUES (?, ?, ?, ?)
			ON CONFLICT (repo_id) DO UPDATE SET patterns = excluded.patterns, revision = excluded.revision, updated_at = excluded.updated_at`,
			repo, string(body), out.Revision, updated)
	})
	return out, err
}

// unprotected refuses with ErrInUse while anything in repo is protected.
func (q querier) unprotected(ctx context.Context, repo domain.ImageRepoID) error {
	pinned, err := q.exists(ctx, `SELECT name FROM pins WHERE repo_id = ?`, repo)
	if err != nil {
		return err
	}
	if pinned {
		return fmt.Errorf("the repository has pins: %w", domain.ErrInUse)
	}
	n, err := q.protectedTags(ctx, selectPolicy+` WHERE repo_id = ?`, repo)
	if err == nil && n > 0 {
		err = fmt.Errorf("the repository has immutable tags: %w", domain.ErrInUse)
	}
	return err
}

// protectedTags counts the immutable tags under the policies that a query finds.
func (q querier) protectedTags(ctx context.Context, policies string, args ...any) (n int64, err error) {
	found, err := all(ctx, q, scanPolicy, policies, args...)
	if err != nil {
		return 0, err
	}
	for _, p := range found {
		if len(p.Patterns) == 0 {
			continue
		}
		tags, err := all(ctx, q, scanString, `SELECT name FROM tags WHERE repo_id = ?`, p.RepoID)
		if err != nil {
			return 0, err
		}
		for _, tag := range tags {
			if p.Protects(tag) {
				n++
			}
		}
	}
	return n, nil
}

// Image implements domain.ImageStore.
func (s *Store) Image(ctx context.Context, repo domain.ImageRepoID, d domain.Digest) (domain.Image, error) {
	m, err := s.Manifest(ctx, repo, d)
	if err != nil {
		return domain.Image{}, err
	}
	policy, err := s.TagPolicy(ctx, repo)
	if err != nil {
		return domain.Image{}, err
	}
	return s.reader().image(ctx, repo, m, policy)
}

// likeEscaper has LIKE take a text as it is.
var likeEscaper = strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")

// Images implements domain.ImageStore.
func (s *Store) Images(ctx context.Context, repo domain.ImageRepoID, search string, after *domain.ImageCursor, limit int) ([]domain.Image, error) {
	where, args := ` WHERE m.repo_id = ?`, []any{repo}
	if after != nil {
		ms := after.CreatedAt.UnixMilli()
		where, args = where+` AND (m.created_at < ? OR (m.created_at = ? AND m.digest > ?))`, append(args, ms, ms, after.Digest)
	}
	if search != "" {
		like := "%" + likeEscaper.Replace(strings.ToLower(search)) + "%"
		where, args = where+` AND (LOWER(m.digest) LIKE ? ESCAPE '!' OR EXISTS (SELECT 1 FROM tags t
			WHERE t.repo_id = m.repo_id AND t.digest = m.digest AND LOWER(t.name) LIKE ? ESCAPE '!'))`, append(args, like, like)
	}
	q := s.reader()
	found, err := all(ctx, q, scanManifest, selectManifest+where+` AND (
			NOT EXISTS (SELECT 1 FROM manifest_edges e WHERE e.repo_id = m.repo_id AND e.target = m.digest AND e.manifest = e.source)
			OR EXISTS (SELECT 1 FROM tags t WHERE t.repo_id = m.repo_id AND t.digest = m.digest)
			OR EXISTS (SELECT 1 FROM pins p WHERE p.repo_id = m.repo_id AND p.digest = m.digest))
		ORDER BY m.created_at DESC, m.digest LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	policy, err := q.tagPolicy(ctx, repo)
	if err != nil {
		return nil, err
	}
	out := make([]domain.Image, len(found))
	for i, m := range found {
		if out[i], err = q.image(ctx, repo, m, policy); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (q querier) image(ctx context.Context, repo domain.ImageRepoID, m *domain.Manifest, policy domain.TagPolicy) (domain.Image, error) {
	out := domain.Image{Manifest: m}
	parsed, err := domain.ParseManifest(m.Digest, m.MediaType, m.Body)
	if err != nil {
		return out, err
	}
	m.Blobs, m.Manifests = parsed.Blobs, parsed.Manifests
	if out.Size, err = q.size(ctx, repo, m.Digest); err != nil {
		return out, err
	}
	for _, d := range m.Manifests {
		p := domain.Platform{Digest: d.Digest, MediaType: d.MediaType}
		if d.Platform != nil {
			p.PlatformSpec = *d.Platform
		}
		if p.Size, err = q.size(ctx, repo, d.Digest); err != nil {
			return out, err
		}
		out.Platforms = append(out.Platforms, p)
	}
	if out.Tags, err = all(ctx, q, func(scan func(...any) error) (t domain.Tag, err error) {
		var updated int64
		err = scan(&t.Name, &t.PushedBy, &updated)
		t.Protected, t.UpdatedAt = policy.Protects(t.Name), at(updated)
		return t, err
	}, `SELECT name, pushed_by, updated_at FROM tags WHERE repo_id = ? AND digest = ? ORDER BY name`, repo, m.Digest); err != nil {
		return out, err
	}
	if out.Pins, err = all(ctx, q, scanPin, selectPin+` WHERE repo_id = ? AND digest = ? ORDER BY name`, repo, m.Digest); err != nil {
		return out, err
	}
	notes, err := all(ctx, q, scanManifest, selectManifest+` WHERE m.repo_id = ? AND m.subject = ? AND m.artifact_type = ?
		ORDER BY m.created_at DESC, m.digest LIMIT 1`, repo, m.Digest, domain.ArtifactImport)
	for _, from := range append(notes, m) {
		if out.ImportRef == "" && out.ImportDigest == "" {
			out.ImportRef, out.ImportDigest = from.Annotations[domain.AnnotationImportRef], from.Annotations[domain.AnnotationImportDigest]
		}
	}
	return out, err
}

// size counts the bytes of everything that a manifest needs, each once.
func (q querier) size(ctx context.Context, repo domain.ImageRepoID, d domain.Digest) (n int64, err error) {
	return n, q.row(ctx, down+`SELECT CAST(
		(SELECT COALESCE(SUM(LENGTH(m.body)), 0) FROM manifests m WHERE m.repo_id = ? AND m.digest IN (SELECT digest FROM reach)) +
		(SELECT COALESCE(SUM(b.size), 0) FROM blobs b WHERE b.repo_id = ? AND b.digest IN
			(SELECT n.blob FROM manifest_blobs n JOIN reach r ON r.digest = n.manifest WHERE n.repo_id = ?)) AS BIGINT)`, d, repo, repo, repo, repo).Scan(&n)
}

// addEdges records what m keeps and what keeps m.
func (q querier) addEdges(ctx context.Context, repo domain.ImageRepoID, m *domain.Manifest) error {
	add := func(source, target domain.Digest) error {
		return q.exec(ctx, `INSERT INTO manifest_edges (repo_id, manifest, source, target) VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING`,
			repo, m.Digest, source, target)
	}
	for _, d := range m.Manifests {
		if err := add(m.Digest, d.Digest); err != nil {
			return err
		}
	}
	if m.Subject == "" {
		return nil
	}
	return add(m.Subject, m.Digest)
}

// indexEdges records the edges of manifests from before there was a table for
// them, once per database.
func (s *Store) indexEdges(ctx context.Context) error {
	return s.tx(ctx, func(q querier) error {
		done, err := q.exists(ctx, `SELECT key FROM meta WHERE key = ?`, "manifest_edges")
		if err != nil || done {
			return err
		}
		type place struct {
			repo domain.ImageRepoID
			d    domain.Digest
		}
		places, err := all(ctx, q, func(scan func(...any) error) (p place, err error) { return p, scan(&p.repo, &p.d) },
			`SELECT repo_id, digest FROM manifests WHERE subject <> '' OR media_type IN (?, ?)`, domain.MediaOCIIndex, domain.MediaDockerList)
		if err != nil {
			return err
		}
		for _, p := range places {
			m, err := scanManifest(q.row(ctx, selectManifest+` WHERE m.repo_id = ? AND m.digest = ?`, p.repo, p.d).Scan)
			if err == nil {
				m, err = domain.ParseManifest(m.Digest, m.MediaType, m.Body)
			}
			if err == nil {
				err = q.addEdges(ctx, p.repo, m)
			}
			if err != nil {
				return fmt.Errorf("index manifest %s: %w", p.d, err)
			}
		}
		return q.exec(ctx, `INSERT INTO meta (key, value) VALUES (?, ?)`, "manifest_edges", "true")
	})
}

// Garbage implements domain.GarbageStore. The marks are in tables that last no
// longer than the transaction.
//
// Kept are: tagged and pinned manifests and those pushed lately, all they need,
// and what refers to them, such as signatures; the blobs of these, in every
// repository; blobs pushed lately; and blobs without any manifest where an
// upload is under way, as their manifest may come when it ends.
func (s *Store) Garbage(ctx context.Context, before time.Time, sweep bool) (out domain.Garbage, err error) {
	since := before.UnixMilli()
	err = s.tx(ctx, func(q querier) error {
		for _, step := range []struct {
			query string
			args  []any
		}{
			{`CREATE TEMPORARY TABLE gc_live (repo_id TEXT NOT NULL, digest TEXT NOT NULL, PRIMARY KEY (repo_id, digest))`, nil},
			{`INSERT INTO gc_live WITH RECURSIVE live (repo_id, digest) AS (
				SELECT repo_id, digest FROM (SELECT repo_id, digest FROM tags UNION SELECT repo_id, digest FROM pins
					UNION SELECT repo_id, digest FROM manifests WHERE touched_at >= ?) roots
				UNION SELECT e.repo_id, e.target FROM live l JOIN manifest_edges e ON e.repo_id = l.repo_id AND e.source = l.digest
			) SELECT repo_id, digest FROM live`, []any{since}},
			{`CREATE TEMPORARY TABLE gc_live_blobs (digest TEXT PRIMARY KEY)`, nil},
			{`INSERT INTO gc_live_blobs SELECT DISTINCT n.blob FROM gc_live l JOIN manifest_blobs n ON n.repo_id = l.repo_id AND n.manifest = l.digest`, nil},
			{`CREATE TEMPORARY TABLE gc_dead (repo_id TEXT NOT NULL, digest TEXT NOT NULL, size BIGINT NOT NULL, PRIMARY KEY (repo_id, digest))`, nil},
			{`INSERT INTO gc_dead SELECT m.repo_id, m.digest, LENGTH(m.body) FROM manifests m
				WHERE NOT EXISTS (SELECT 1 FROM gc_live l WHERE l.repo_id = m.repo_id AND l.digest = m.digest)`, nil},
			{`CREATE TEMPORARY TABLE gc_dead_blobs (repo_id TEXT NOT NULL, digest TEXT NOT NULL, size BIGINT NOT NULL, PRIMARY KEY (repo_id, digest))`, nil},
			{`INSERT INTO gc_dead_blobs SELECT b.repo_id, b.digest, b.size FROM blobs b WHERE b.pushed_at < ?
				AND NOT EXISTS (SELECT 1 FROM gc_live_blobs l WHERE l.digest = b.digest)
				AND (EXISTS (SELECT 1 FROM manifest_blobs n WHERE n.repo_id = b.repo_id AND n.blob = b.digest)
					OR NOT EXISTS (SELECT 1 FROM uploads u WHERE u.repo_id = b.repo_id))`, []any{since}},
		} {
			if err := q.exec(ctx, step.query, step.args...); err != nil {
				return err
			}
		}
		if err := q.row(ctx, `SELECT (SELECT COUNT(*) FROM gc_dead), (SELECT CAST(COALESCE(SUM(size), 0) AS BIGINT) FROM gc_dead),
			(SELECT COUNT(*) FROM gc_dead_blobs), (SELECT CAST(COALESCE(SUM(size), 0) AS BIGINT) FROM gc_dead_blobs),
			(SELECT COUNT(*) FROM (SELECT DISTINCT repo_id, digest FROM pins) p)`).
			Scan(&out.Manifests, &out.ManifestBytes, &out.Blobs, &out.BlobBytes, &out.PinnedDigests); err != nil {
			return err
		}
		if out.ProtectedTags, err = q.protectedTags(ctx, selectPolicy); err != nil {
			return err
		}
		var steps []string
		if sweep {
			steps = []string{
				`INSERT INTO blob_removals (repo_id, digest, namespace_id, size, remote_object, plain_object)
					SELECT d.repo_id, d.digest, r.namespace_id, d.size, b.remote_object, b.plain_object FROM gc_dead_blobs d
					JOIN repositories r ON r.id = d.repo_id JOIN blobs b ON b.repo_id = d.repo_id AND b.digest = d.digest
					WHERE 1 = 1 ON CONFLICT DO NOTHING`,
				`UPDATE repositories SET used_bytes = used_bytes
					- (SELECT CAST(COALESCE(SUM(d.size), 0) AS BIGINT) FROM gc_dead d WHERE d.repo_id = repositories.id)
					- (SELECT CAST(COALESCE(SUM(d.size), 0) AS BIGINT) FROM gc_dead_blobs d WHERE d.repo_id = repositories.id)
					WHERE id IN (SELECT repo_id FROM gc_dead UNION SELECT repo_id FROM gc_dead_blobs)`,
				`DELETE FROM manifests WHERE EXISTS (SELECT 1 FROM gc_dead d WHERE d.repo_id = manifests.repo_id AND d.digest = manifests.digest)`,
				`DELETE FROM blobs WHERE EXISTS (SELECT 1 FROM gc_dead_blobs d WHERE d.repo_id = blobs.repo_id AND d.digest = blobs.digest)`,
			}
		}
		for _, query := range append(steps, `DROP TABLE gc_dead_blobs`, `DROP TABLE gc_dead`, `DROP TABLE gc_live_blobs`, `DROP TABLE gc_live`) {
			if err := q.exec(ctx, query); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

// BlobRemovals implements domain.GarbageStore.
func (s *Store) BlobRemovals(ctx context.Context) ([]domain.BlobRemoval, error) {
	return all(ctx, s.reader(), func(scan func(...any) error) (r domain.BlobRemoval, err error) {
		return r, scan(&r.RepoID, &r.Digest, &r.NamespaceID, &r.Size)
	}, `SELECT repo_id, digest, namespace_id, size FROM blob_removals ORDER BY repo_id, digest`)
}

// BlobRemovalPending implements domain.GarbageStore.
func (s *Store) BlobRemovalPending(ctx context.Context, key domain.BlobKey) (bool, error) {
	return s.reader().exists(ctx, `SELECT digest FROM blob_removals WHERE repo_id = ? AND digest = ?`, key.RepoID, key.Digest)
}

// BlobRemovalDone implements domain.GarbageStore.
func (s *Store) BlobRemovalDone(ctx context.Context, key domain.BlobKey) error {
	return s.tx(ctx, func(q querier) error {
		if err := q.exec(ctx, `DELETE FROM remote_object_removals WHERE repo_id = ? AND digest = ?
			AND EXISTS (SELECT 1 FROM blob_removals b WHERE b.repo_id = remote_object_removals.repo_id AND b.digest = remote_object_removals.digest)`,
			key.RepoID, key.Digest); err != nil {
			return err
		}
		return q.exec(ctx, `DELETE FROM blob_removals WHERE repo_id = ? AND digest = ?`, key.RepoID, key.Digest)
	})
}

// encodeConfig and decodeConfig keep what is known of an image's config; ”
// stands for nothing.
func encodeConfig(c *domain.ImageConfig) (string, error) {
	if c == nil {
		return "", nil
	}
	body, err := json.Marshal(c)
	return string(body), err
}

func decodeConfig(s string) (c *domain.ImageConfig, err error) {
	if s == "" {
		return nil, nil
	}
	return c, json.Unmarshal([]byte(s), &c)
}
