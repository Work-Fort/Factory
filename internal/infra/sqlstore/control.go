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

	"github.com/Work-Fort/Factory/internal/domain"
)

// idempotent runs create, unless idem was used before for the same request: then
// it returns what create did at that time.
func idempotent[T any](ctx context.Context, q querier, idem domain.Idempotency, request []any, create func() (T, error)) (out T, err error) {
	if idem.Key == "" {
		return create()
	}
	body, err := json.Marshal(request)
	if err != nil {
		return out, err
	}
	var was, answer string
	err = q.row(ctx, `SELECT request, answer FROM idempotency WHERE caller = ? AND route = ? AND key = ?`, idem.Caller, idem.Route, idem.Key).Scan(&was, &answer)
	if err == nil {
		if was != string(body) {
			return out, domain.ErrIdempotencyMismatch
		}
		return out, json.Unmarshal([]byte(answer), &out)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return out, err
	}
	if out, err = create(); err != nil {
		return out, err
	}
	done, err := json.Marshal(out)
	if err != nil {
		return out, err
	}
	return out, q.exec(ctx, `INSERT INTO idempotency (caller, route, key, request, answer, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		idem.Caller, idem.Route, idem.Key, string(body), string(done), now())
}

const selectNamespace = `SELECT n.id, n.slug, n.project_id, n.quota_bytes, n.created_at,
	CAST(COALESCE((SELECT SUM(r.used_bytes) FROM repositories r WHERE r.namespace_id = n.id), 0) AS BIGINT) FROM namespaces n`

func (s *Store) scanNamespace(scan func(...any) error) (domain.Namespace, error) {
	n, created := domain.Namespace{FactoryID: s.id}, int64(0)
	err := scan(&n.ID, &n.Slug, &n.ProjectID, &n.QuotaBytes, &created, &n.UsedBytes)
	n.CreatedAt = at(created)
	return n, notFound(err)
}

func (q querier) namespace(ctx context.Context, id domain.NamespaceID) (domain.Namespace, error) {
	return q.s.scanNamespace(q.row(ctx, selectNamespace+` WHERE n.id = ?`, id).Scan)
}

// CreateNamespace implements domain.NamespaceStore.
func (s *Store) CreateNamespace(ctx context.Context, n domain.Namespace, idem domain.Idempotency) (out domain.Namespace, err error) {
	err = s.tx(ctx, func(q querier) (err error) {
		out, err = idempotent(ctx, q, idem, []any{n.Slug, n.ProjectID, n.QuotaBytes}, func() (domain.Namespace, error) {
			if err := q.slugFree(ctx, n.Slug); err != nil {
				return n, err
			}
			id := domain.NamespaceID(newID("ns"))
			if err := q.exec(ctx, `INSERT INTO namespaces (id, slug, project_id, quota_bytes, created_at) VALUES (?, ?, ?, ?, ?)`,
				id, n.Slug, n.ProjectID, n.QuotaBytes, now()); err != nil {
				return n, err
			}
			return q.namespace(ctx, id)
		})
		return err
	})
	return out, err
}

func (q querier) slugFree(ctx context.Context, slug string) error {
	taken, err := q.exists(ctx, `SELECT id FROM namespaces WHERE slug = ?`, slug)
	if err == nil && taken {
		return fmt.Errorf("namespace %q %w", slug, domain.ErrConflict)
	}
	return err
}

// Namespace implements domain.NamespaceStore.
func (s *Store) Namespace(ctx context.Context, id domain.NamespaceID) (domain.Namespace, error) {
	return s.reader().namespace(ctx, id)
}

// Namespaces implements domain.NamespaceStore.
func (s *Store) Namespaces(ctx context.Context) ([]domain.Namespace, error) {
	return all(ctx, s.reader(), s.scanNamespace, selectNamespace+` ORDER BY n.slug`)
}

// UpdateNamespace implements domain.NamespaceStore.
func (s *Store) UpdateNamespace(ctx context.Context, id domain.NamespaceID, slug *string, quota *int64) (out domain.Namespace, err error) {
	err = s.tx(ctx, func(q querier) error {
		if out, err = q.namespace(ctx, id); err != nil {
			return err
		}
		if slug != nil && *slug != out.Slug {
			if err := q.slugFree(ctx, *slug); err != nil {
				return err
			}
			out.Slug = *slug
		}
		if quota != nil {
			out.QuotaBytes = *quota
		}
		return q.exec(ctx, `UPDATE namespaces SET slug = ?, quota_bytes = ? WHERE id = ?`, out.Slug, out.QuotaBytes, id)
	})
	return out, err
}

// DeleteNamespace implements domain.NamespaceStore.
func (s *Store) DeleteNamespace(ctx context.Context, id domain.NamespaceID) error {
	return s.tx(ctx, func(q querier) error {
		used, err := q.exists(ctx, `SELECT id FROM repositories WHERE namespace_id = ?`, id)
		if err != nil {
			return err
		}
		if used {
			return fmt.Errorf("the namespace has repositories: %w", domain.ErrInUse)
		}
		return q.execOne(ctx, `DELETE FROM namespaces WHERE id = ?`, id)
	})
}

const selectRepository = `SELECT r.id, r.namespace_id, n.slug, n.project_id, r.name, r.quota_bytes, r.used_bytes, r.created_at
	FROM repositories r JOIN namespaces n ON n.id = r.namespace_id`

func (s *Store) scanRepository(scan func(...any) error) (domain.ImageRepository, error) {
	r, created := domain.ImageRepository{FactoryID: s.id}, int64(0)
	err := scan(&r.ID, &r.NamespaceID, &r.NamespaceSlug, &r.ProjectID, &r.Name, &r.QuotaBytes, &r.UsedBytes, &created)
	r.CreatedAt = at(created)
	return r, notFound(err)
}

func (q querier) repository(ctx context.Context, id domain.ImageRepoID) (domain.ImageRepository, error) {
	return q.s.scanRepository(q.row(ctx, selectRepository+` WHERE r.id = ?`, id).Scan)
}

func (q querier) nameFree(ctx context.Context, ns domain.NamespaceID, name string) error {
	taken, err := q.exists(ctx, `SELECT id FROM repositories WHERE namespace_id = ? AND name = ?`, ns, name)
	if err == nil && taken {
		return fmt.Errorf("repository %q %w", name, domain.ErrConflict)
	}
	return err
}

// CreateRepository implements domain.RepositoryStore.
func (s *Store) CreateRepository(ctx context.Context, r domain.ImageRepository, idem domain.Idempotency) (out domain.ImageRepository, err error) {
	err = s.tx(ctx, func(q querier) (err error) {
		out, err = idempotent(ctx, q, idem, []any{r.NamespaceID, r.Name, r.QuotaBytes}, func() (domain.ImageRepository, error) {
			if _, err := q.namespace(ctx, r.NamespaceID); err != nil {
				return r, err
			}
			if err := q.nameFree(ctx, r.NamespaceID, r.Name); err != nil {
				return r, err
			}
			id := domain.ImageRepoID(newID("img"))
			if err := q.exec(ctx, `INSERT INTO repositories (id, namespace_id, name, quota_bytes, created_at) VALUES (?, ?, ?, ?, ?)`,
				id, r.NamespaceID, r.Name, r.QuotaBytes, now()); err != nil {
				return r, err
			}
			return q.repository(ctx, id)
		})
		return err
	})
	return out, err
}

// Repository implements domain.RepositoryStore.
func (s *Store) Repository(ctx context.Context, id domain.ImageRepoID) (domain.ImageRepository, error) {
	return s.reader().repository(ctx, id)
}

// ResolveRepository implements domain.RepositoryResolver.
func (s *Store) ResolveRepository(ctx context.Context, slug, name string) (domain.ImageRepository, error) {
	return s.scanRepository(s.reader().row(ctx, selectRepository+` WHERE n.slug = ? AND r.name = ?`, slug, name).Scan)
}

// Repositories implements domain.RepositoryStore.
func (s *Store) Repositories(ctx context.Context, ns domain.NamespaceID) ([]domain.ImageRepository, error) {
	return all(ctx, s.reader(), s.scanRepository, selectRepository+` WHERE r.namespace_id = ? ORDER BY r.name`, ns)
}

// UpdateRepository implements domain.RepositoryStore.
func (s *Store) UpdateRepository(ctx context.Context, id domain.ImageRepoID, name *string, quota *int64) (out domain.ImageRepository, err error) {
	err = s.tx(ctx, func(q querier) error {
		if out, err = q.repository(ctx, id); err != nil {
			return err
		}
		if name != nil && *name != out.Name {
			if err := q.nameFree(ctx, out.NamespaceID, *name); err != nil {
				return err
			}
			out.Name = *name
		}
		if quota != nil {
			out.QuotaBytes = *quota
		}
		return q.exec(ctx, `UPDATE repositories SET name = ?, quota_bytes = ? WHERE id = ?`, out.Name, out.QuotaBytes, id)
	})
	return out, err
}

// DeleteRepository implements domain.RepositoryStore.
func (s *Store) DeleteRepository(ctx context.Context, id domain.ImageRepoID) error {
	return s.tx(ctx, func(q querier) error {
		if err := q.unprotected(ctx, id); err != nil {
			return err
		}
		// Before the records of blobs that were deleted earlier go: their bytes are
		// still there too.
		if err := q.exec(ctx, `INSERT INTO removals (repo_id, namespace_id, size) SELECT r.id, r.namespace_id, CAST(
			(SELECT COALESCE(SUM(b.size), 0) FROM blobs b WHERE b.repo_id = r.id) +
			(SELECT COALESCE(SUM(b.size), 0) FROM blob_removals b WHERE b.repo_id = r.id) AS BIGINT) FROM repositories r WHERE r.id = ?`, id); err != nil {
			return err
		}
		// Their bytes go with the whole repository.
		for _, table := range []string{"blob_removals", "remote_object_removals"} {
			if err := q.exec(ctx, `DELETE FROM `+table+` WHERE repo_id = ?`, id); err != nil {
				return err
			}
		}
		return q.execOne(ctx, `DELETE FROM repositories WHERE id = ?`, id)
	})
}

// Removals implements domain.RemovalStore.
func (s *Store) Removals(ctx context.Context) ([]domain.Removal, error) {
	return all(ctx, s.reader(), func(scan func(...any) error) (r domain.Removal, err error) {
		return r, scan(&r.RepoID, &r.NamespaceID)
	}, `SELECT repo_id, namespace_id FROM removals`)
}

// RemovalDone implements domain.RemovalStore.
func (s *Store) RemovalDone(ctx context.Context, repo domain.ImageRepoID) error {
	return s.tx(ctx, func(q querier) error { return q.exec(ctx, `DELETE FROM removals WHERE repo_id = ?`, repo) })
}

const selectGrant = `SELECT id, principal, capability, COALESCE(namespace_id, ''), COALESCE(repo_id, ''), pin_prefix, created_by, created_at FROM grants`

func scanGrant(scan func(...any) error) (g domain.Grant, err error) {
	var principal string
	var created int64
	if err := scan(&g.ID, &principal, &g.Capability, &g.NamespaceID, &g.RepoID, &g.PinPrefix, &g.CreatedBy, &created); err != nil {
		return g, notFound(err)
	}
	g.CreatedAt = at(created)
	g.Principal, err = domain.ParsePrincipal(principal)
	return g, err
}

func null[T ~string](s T) any {
	if s == "" {
		return nil
	}
	return string(s)
}

func (q querier) insertGrant(ctx context.Context, g domain.Grant) (domain.Grant, error) {
	taken, err := q.exists(ctx, `SELECT id FROM grants WHERE principal = ? AND capability = ?
		AND COALESCE(namespace_id, '') = ? AND COALESCE(repo_id, '') = ? AND pin_prefix = ?`,
		g.Principal.String(), g.Capability, g.NamespaceID, g.RepoID, g.PinPrefix)
	if err != nil {
		return g, err
	}
	if taken {
		return g, fmt.Errorf("the grant %w", domain.ErrConflict)
	}
	if g.Capability == domain.CapPin {
		others, err := all(ctx, q, scanGrant, selectGrant+` WHERE capability = ? AND namespace_id = ?`, string(domain.CapPin), g.NamespaceID)
		if err != nil {
			return g, err
		}
		if slices.ContainsFunc(others, g.Overlaps) {
			return g, fmt.Errorf("a grant with an overlapping pin_prefix %w", domain.ErrConflict)
		}
	}
	created := now()
	g.ID, g.CreatedAt = newID("grt"), at(created)
	return g, q.exec(ctx, `INSERT INTO grants (id, principal, capability, namespace_id, repo_id, pin_prefix, created_by, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, g.ID, g.Principal.String(), string(g.Capability), null(g.NamespaceID), null(g.RepoID), g.PinPrefix, g.CreatedBy, created)
}

// CreateGrant implements domain.GrantStore. A repository's grant takes the
// repository's own namespace.
func (s *Store) CreateGrant(ctx context.Context, g domain.Grant) (domain.Grant, error) {
	return s.createGrant(ctx, g, func(querier, domain.Grant) error { return nil })
}

// ReplaceGrant implements domain.GrantStore.
func (s *Store) ReplaceGrant(ctx context.Context, old string, g domain.Grant) (domain.Grant, error) {
	return s.createGrant(ctx, g, func(q querier, g domain.Grant) error {
		was, err := scanGrant(q.row(ctx, selectGrant+` WHERE id = ?`, old).Scan)
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			return err
		}
		if err != nil || !g.Replaces(was) {
			// The same for both, so that nobody learns of grants elsewhere.
			return domain.Invalid("replaces_grant_id", "it is no %s grant for the same pin_prefix in the same place", domain.CapPin)
		}
		return q.execOne(ctx, `DELETE FROM grants WHERE id = ?`, old)
	})
}

// createGrant runs before in the same transaction, with the namespace filled in.
func (s *Store) createGrant(ctx context.Context, g domain.Grant, before func(querier, domain.Grant) error) (out domain.Grant, err error) {
	err = s.tx(ctx, func(q querier) error {
		if g.RepoID != "" {
			r, err := q.repository(ctx, g.RepoID)
			if err != nil {
				return err
			}
			g.NamespaceID = r.NamespaceID
		} else if g.NamespaceID != "" {
			if _, err := q.namespace(ctx, g.NamespaceID); err != nil {
				return err
			}
		}
		if err := before(q, g); err != nil {
			return err
		}
		out, err = q.insertGrant(ctx, g)
		return err
	})
	return out, err
}

// Grant implements domain.GrantStore.
func (s *Store) Grant(ctx context.Context, id string) (domain.Grant, error) {
	return scanGrant(s.reader().row(ctx, selectGrant+` WHERE id = ?`, id).Scan)
}

// Grants implements domain.GrantStore.
func (s *Store) Grants(ctx context.Context) ([]domain.Grant, error) {
	return all(ctx, s.reader(), scanGrant, selectGrant+` ORDER BY created_at, id`)
}

// GrantsOf implements domain.GrantReader.
func (s *Store) GrantsOf(ctx context.Context, principals []domain.Principal) ([]domain.Grant, error) {
	if len(principals) == 0 {
		return nil, nil
	}
	args := make([]any, len(principals))
	for i, p := range principals {
		args[i] = p.String()
	}
	return all(ctx, s.reader(), scanGrant,
		selectGrant+` WHERE principal IN (?`+strings.Repeat(`, ?`, len(args)-1)+`)`, args...)
}

// DeleteGrant implements domain.GrantStore.
func (s *Store) DeleteGrant(ctx context.Context, id string) error {
	return s.tx(ctx, func(q querier) error { return q.execOne(ctx, `DELETE FROM grants WHERE id = ?`, id) })
}

// ImportBootstrapAdmins makes admins service admins, once per database, so
// that one whose grant was taken away doesn't get it back at a restart.
func (s *Store) ImportBootstrapAdmins(ctx context.Context, admins []domain.Principal) (imported bool, err error) {
	if len(admins) == 0 {
		return false, nil
	}
	err = s.tx(ctx, func(q querier) error {
		done, err := q.exists(ctx, `SELECT key FROM meta WHERE key = ?`, "bootstrapped")
		if err != nil || done {
			return err
		}
		for _, p := range admins {
			_, err := q.insertGrant(ctx, domain.Grant{Principal: p, Capability: domain.CapAdmin, CreatedBy: "bootstrap"})
			if err != nil && !errors.Is(err, domain.ErrConflict) {
				return err
			}
		}
		imported = true
		return q.exec(ctx, `INSERT INTO meta (key, value) VALUES (?, ?)`, "bootstrapped", "true")
	})
	return imported, err
}

const selectKey = `SELECT id, name, principal, created_by, created_at, expires_at FROM api_keys`

func scanKey(scan func(...any) error) (k domain.APIKey, err error) {
	var principal string
	var created, expires int64
	if err := scan(&k.ID, &k.Name, &principal, &k.CreatedBy, &created, &expires); err != nil {
		return k, notFound(err)
	}
	k.CreatedAt, k.ExpiresAt = at(created), at(expires)
	k.Principal, err = domain.ParsePrincipal(principal)
	return k, err
}

// CreateKey implements domain.KeyStore. A key without a principal is a robot of
// its own, named by the new ID.
func (s *Store) CreateKey(ctx context.Context, k domain.APIKey, hash string) (domain.APIKey, error) {
	created, expires := now(), int64(0)
	k.ID, k.CreatedAt = newID("key"), at(created)
	if k.Principal == (domain.Principal{}) {
		k.Principal = domain.Principal{Type: domain.PrincipalKey, Name: k.ID}
	}
	if !k.ExpiresAt.IsZero() {
		expires = k.ExpiresAt.UnixMilli()
	}
	return k, s.tx(ctx, func(q querier) error {
		return q.exec(ctx, `INSERT INTO api_keys (id, name, principal, hash, created_by, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			k.ID, k.Name, k.Principal.String(), hash, k.CreatedBy, created, expires)
	})
}

// Keys implements domain.KeyStore.
func (s *Store) Keys(ctx context.Context) ([]domain.APIKey, error) {
	return all(ctx, s.reader(), scanKey, selectKey+` ORDER BY created_at, id`)
}

// KeyByHash implements domain.KeyFinder.
func (s *Store) KeyByHash(ctx context.Context, hash string) (domain.APIKey, error) {
	return scanKey(s.reader().row(ctx, selectKey+` WHERE hash = ?`, hash).Scan)
}

// DeleteKey implements domain.KeyStore. The grants of a robot go with it.
func (s *Store) DeleteKey(ctx context.Context, id string) error {
	return s.tx(ctx, func(q querier) error {
		if err := q.exec(ctx, `DELETE FROM grants WHERE principal = ?`, domain.Principal{Type: domain.PrincipalKey, Name: id}.String()); err != nil {
			return err
		}
		return q.execOne(ctx, `DELETE FROM api_keys WHERE id = ?`, id)
	})
}

func (q querier) settings(ctx context.Context) (domain.Settings, error) {
	out := domain.DefaultSettings()
	var body string
	err := q.row(ctx, `SELECT value FROM meta WHERE key = ?`, "settings").Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	return out, json.Unmarshal([]byte(body), &out) // settings added later keep their defaults
}

// Settings implements domain.SettingsReader.
func (s *Store) Settings(ctx context.Context) (domain.Settings, error) {
	return s.reader().settings(ctx)
}

// SaveSettings implements domain.SettingsStore.
func (s *Store) SaveSettings(ctx context.Context, v domain.Settings) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(q querier) error {
		if err := q.sameDatabase(ctx, v.StorageMode); err != nil {
			return err
		}
		if err := q.exec(ctx, `INSERT INTO meta (key, value) VALUES (?, ?)
			ON CONFLICT (key) DO UPDATE SET value = excluded.value`, "settings", string(body)); err != nil {
			return err
		}
		return q.applyStorage(ctx, v)
	})
}
