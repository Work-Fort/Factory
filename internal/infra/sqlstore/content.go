// SPDX-License-Identifier: Apache-2.0

package sqlstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Work-Fort/Factory/internal/domain"
)

// use adds bytes to what repo uses, if its quota, its namespace's and the
// service's all have room for them. A negative number gives bytes back.
func (q querier) use(ctx context.Context, repo domain.ImageRepoID, bytes int64) error {
	if bytes > 0 {
		set, err := q.settings(ctx)
		if err != nil {
			return err
		}
		r, err := q.repository(ctx, repo)
		if err != nil {
			return err
		}
		n, err := q.namespace(ctx, r.NamespaceID)
		if err != nil {
			return err
		}
		var total int64
		if err := q.row(ctx, `SELECT CAST(COALESCE(SUM(used_bytes), 0) AS BIGINT) FROM repositories`).Scan(&total); err != nil {
			return err
		}
		for _, limit := range []struct {
			of               string
			own, usual, used int64
		}{
			{"repository", r.QuotaBytes, set.RepositoryQuotaBytes, r.UsedBytes},
			{"namespace", n.QuotaBytes, set.NamespaceQuotaBytes, n.UsedBytes},
			{"registry", 0, set.GlobalQuotaBytes, total},
		} {
			quota := limit.own
			if quota == 0 {
				quota = limit.usual
			}
			if quota > 0 && bytes > quota-limit.used {
				return fmt.Errorf("%w for the %s", domain.ErrQuotaExceeded, limit.of)
			}
		}
	}
	return q.execOne(ctx, `UPDATE repositories SET used_bytes = used_bytes + ? WHERE id = ?`, bytes, repo)
}

const selectUpload = `SELECT u.id, r.namespace_id, u.repo_id, u.principal, u.size FROM uploads u JOIN repositories r ON r.id = u.repo_id`

func scanUpload(scan func(...any) error) (u domain.Upload, err error) {
	return u, notFound(scan(&u.ID, &u.NamespaceID, &u.RepoID, &u.Principal, &u.Offset))
}

// CreateUpload implements domain.UploadStore.
func (s *Store) CreateUpload(ctx context.Context, u domain.Upload) (domain.Upload, error) {
	u.ID = newID("up")
	return u, s.tx(ctx, func(q querier) error {
		if _, err := q.repository(ctx, u.RepoID); err != nil {
			return err
		}
		return q.exec(ctx, `INSERT INTO uploads (id, repo_id, principal, updated_at) VALUES (?, ?, ?, ?)`, u.ID, u.RepoID, u.Principal, now())
	})
}

// Upload implements domain.UploadStore.
func (s *Store) Upload(ctx context.Context, repo domain.ImageRepoID, id string) (domain.Upload, error) {
	return scanUpload(s.reader().row(ctx, selectUpload+` WHERE u.repo_id = ? AND u.id = ?`, repo, id).Scan)
}

// AdvanceUpload implements domain.UploadStore.
func (s *Store) AdvanceUpload(ctx context.Context, id string, from, to int64) error {
	return s.tx(ctx, func(q querier) error {
		u, err := scanUpload(q.row(ctx, selectUpload+` WHERE u.id = ?`, id).Scan)
		if err != nil {
			return err
		}
		if u.Offset != from || to < from {
			return domain.ErrOffset
		}
		if err := q.use(ctx, u.RepoID, to-from); err != nil {
			return err
		}
		return q.exec(ctx, `UPDATE uploads SET size = ?, updated_at = ? WHERE id = ?`, to, now(), id)
	})
}

// DeleteUpload implements domain.UploadStore.
func (s *Store) DeleteUpload(ctx context.Context, id string) error {
	return s.tx(ctx, func(q querier) error {
		u, err := scanUpload(q.row(ctx, selectUpload+` WHERE u.id = ?`, id).Scan)
		if err != nil {
			return err
		}
		if err := q.use(ctx, u.RepoID, -u.Offset); err != nil {
			return err
		}
		return q.exec(ctx, `DELETE FROM uploads WHERE id = ?`, id)
	})
}

// FinishUpload implements domain.UploadStore. The bytes were counted as they
// arrived, so they are given back if the blob was there already.
func (s *Store) FinishUpload(ctx context.Context, u domain.Upload, d domain.Digest) error {
	return s.tx(ctx, func(q querier) error {
		if err := q.execOne(ctx, `DELETE FROM uploads WHERE id = ? AND repo_id = ? AND size = ?`, u.ID, u.RepoID, u.Offset); err != nil {
			return err
		}
		known, err := q.touchBlob(ctx, u.RepoID, d)
		if err != nil {
			return err
		}
		if known {
			return q.use(ctx, u.RepoID, -u.Offset)
		}
		if err := q.keepBlob(ctx, u.RepoID, d); err != nil {
			return err
		}
		return q.exec(ctx, `INSERT INTO blobs (repo_id, digest, size, pushed_at) VALUES (?, ?, ?, ?)`, u.RepoID, d, u.Offset, now())
	})
}

func (q querier) touchBlob(ctx context.Context, repo domain.ImageRepoID, d domain.Digest) (known bool, err error) {
	err = q.execOne(ctx, `UPDATE blobs SET pushed_at = ? WHERE repo_id = ? AND digest = ?`, now(), repo, d)
	if errors.Is(err, domain.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// StaleUploads implements domain.UploadStore.
func (s *Store) StaleUploads(ctx context.Context, before time.Time) ([]domain.Upload, error) {
	return all(ctx, s.reader(), scanUpload, selectUpload+` WHERE u.updated_at < ?`, before.UnixMilli())
}

func scanBlob(scan func(...any) error) (b domain.Blob, err error) {
	return b, notFound(scan(&b.Digest, &b.Size))
}

func (q querier) blob(ctx context.Context, repo domain.ImageRepoID, d domain.Digest) (domain.Blob, error) {
	return scanBlob(q.row(ctx, `SELECT digest, size FROM blobs WHERE repo_id = ? AND digest = ?`, repo, d).Scan)
}

// Blob implements domain.BlobStore.
func (s *Store) Blob(ctx context.Context, repo domain.ImageRepoID, d domain.Digest) (domain.Blob, error) {
	return s.reader().blob(ctx, repo, d)
}

// AddBlob implements domain.BlobStore.
func (s *Store) AddBlob(ctx context.Context, repo domain.ImageRepoID, b domain.Blob) error {
	return s.tx(ctx, func(q querier) error {
		if known, err := q.touchBlob(ctx, repo, b.Digest); err != nil || known {
			return err
		}
		if err := q.use(ctx, repo, b.Size); err != nil {
			return err
		}
		if err := q.keepBlob(ctx, repo, b.Digest); err != nil {
			return err
		}
		return q.exec(ctx, `INSERT INTO blobs (repo_id, digest, size, pushed_at) VALUES (?, ?, ?, ?)`, repo, b.Digest, b.Size, now())
	})
}

// DeleteBlob implements domain.BlobStore.
func (s *Store) DeleteBlob(ctx context.Context, repo domain.ImageRepoID, d domain.Digest) error {
	return s.tx(ctx, func(q querier) error {
		b, err := q.blob(ctx, repo, d)
		if err != nil {
			return err
		}
		used, err := q.exists(ctx, `SELECT blob FROM manifest_blobs WHERE repo_id = ? AND blob = ?`, repo, d)
		if err != nil {
			return err
		}
		if used {
			if err := q.free(ctx, repo, `SELECT manifest FROM manifest_blobs WHERE repo_id = ? AND blob = ?`, repo, d); err != nil {
				return err
			}
			return fmt.Errorf("the blob is %w by a manifest", domain.ErrInUse)
		}
		if err := q.use(ctx, repo, -b.Size); err != nil {
			return err
		}
		return q.exec(ctx, `DELETE FROM blobs WHERE repo_id = ? AND digest = ?`, repo, d)
	})
}

// UnusedBlobs implements domain.BlobStore.
func (s *Store) UnusedBlobs(ctx context.Context, repo domain.ImageRepoID, before time.Time) ([]domain.Blob, error) {
	return all(ctx, s.reader(), scanBlob, `SELECT b.digest, b.size FROM blobs b WHERE b.repo_id = ? AND b.pushed_at < ?
		AND NOT EXISTS (SELECT 1 FROM manifest_blobs m WHERE m.repo_id = b.repo_id AND m.blob = b.digest)`, repo, before.UnixMilli())
}

// PutManifest implements domain.ManifestStore.
func (s *Store) PutManifest(ctx context.Context, repo domain.ImageRepoID, m *domain.Manifest, tag string) error {
	annotations, err := json.Marshal(m.Annotations)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(q querier) error {
		if _, err := q.repository(ctx, repo); err != nil {
			return err
		}
		known, err := q.exists(ctx, `SELECT digest FROM manifests WHERE repo_id = ? AND digest = ?`, repo, m.Digest)
		if err != nil {
			return err
		}
		if known {
			err = q.exec(ctx, `UPDATE manifests SET touched_at = ? WHERE repo_id = ? AND digest = ?`, now(), repo, m.Digest)
		} else {
			err = q.insertManifest(ctx, repo, m, string(annotations))
		}
		if err != nil || tag == "" {
			return err
		}
		var was domain.Digest
		err = notFound(q.row(ctx, `SELECT digest FROM tags WHERE repo_id = ? AND name = ?`, repo, tag).Scan(&was))
		if err == nil {
			if was == m.Digest {
				return nil
			}
			err = q.tagFree(ctx, repo, tag)
		}
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			return err
		}
		return q.exec(ctx, `INSERT INTO tags (repo_id, name, digest, pushed_by, updated_at) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (repo_id, name) DO UPDATE SET digest = excluded.digest, pushed_by = excluded.pushed_by, updated_at = excluded.updated_at`,
			repo, tag, m.Digest, m.PushedBy, now())
	})
}

func (q querier) insertManifest(ctx context.Context, repo domain.ImageRepoID, m *domain.Manifest, annotations string) error {
	for _, d := range m.Blobs {
		b, err := q.blob(ctx, repo, d.Digest)
		if errors.Is(err, domain.ErrNotFound) {
			return fmt.Errorf("%w: blob %s", domain.ErrManifestBlobUnknown, d.Digest)
		}
		if err != nil {
			return err
		}
		if b.Size != d.Size {
			return fmt.Errorf("%w: blob %s has %d bytes, not %d", domain.ErrManifestInvalid, d.Digest, b.Size, d.Size)
		}
	}
	for _, d := range m.Manifests {
		found, err := q.exists(ctx, `SELECT digest FROM manifests WHERE repo_id = ? AND digest = ?`, repo, d.Digest)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: manifest %s", domain.ErrManifestBlobUnknown, d.Digest)
		}
	}
	if err := q.use(ctx, repo, int64(len(m.Body))); err != nil {
		return err
	}
	config, err := encodeConfig(m.Config)
	if err != nil {
		return err
	}
	created := now()
	if err := q.exec(ctx, `INSERT INTO manifests (repo_id, digest, media_type, artifact_type, annotations, subject, body, created_at, touched_at, pushed_by, config)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, repo, m.Digest, m.MediaType, m.ArtifactType, annotations, m.Subject, m.Body,
		created, created, m.PushedBy, config); err != nil {
		return err
	}
	if err := q.addEdges(ctx, repo, m); err != nil {
		return err
	}
	for _, d := range m.Blobs {
		if err := q.exec(ctx, `INSERT INTO manifest_blobs (repo_id, manifest, blob) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`,
			repo, m.Digest, d.Digest); err != nil {
			return err
		}
	}
	return nil
}

const selectManifest = `SELECT m.digest, m.media_type, m.artifact_type, m.annotations, m.subject, m.body, m.created_at, m.pushed_by, m.config FROM manifests m`

func scanManifest(scan func(...any) error) (*domain.Manifest, error) {
	m := &domain.Manifest{}
	var annotations, config string
	var created int64
	if err := scan(&m.Digest, &m.MediaType, &m.ArtifactType, &annotations, &m.Subject, &m.Body, &created, &m.PushedBy, &config); err != nil {
		return nil, notFound(err)
	}
	m.CreatedAt = at(created)
	var err error
	if m.Config, err = decodeConfig(config); err != nil {
		return nil, err
	}
	return m, json.Unmarshal([]byte(annotations), &m.Annotations)
}

// Manifest implements domain.ManifestStore.
func (s *Store) Manifest(ctx context.Context, repo domain.ImageRepoID, d domain.Digest) (*domain.Manifest, error) {
	return scanManifest(s.reader().row(ctx, selectManifest+` WHERE m.repo_id = ? AND m.digest = ?`, repo, d).Scan)
}

// ManifestByTag implements domain.ManifestStore.
func (s *Store) ManifestByTag(ctx context.Context, repo domain.ImageRepoID, tag string) (*domain.Manifest, error) {
	return scanManifest(s.reader().row(ctx, selectManifest+` JOIN tags t ON t.repo_id = m.repo_id AND t.digest = m.digest
		WHERE t.repo_id = ? AND t.name = ?`, repo, tag).Scan)
}

// DeleteManifest implements domain.ManifestStore. Its tags go with it.
func (s *Store) DeleteManifest(ctx context.Context, repo domain.ImageRepoID, d domain.Digest) error {
	return s.tx(ctx, func(q querier) error {
		var size int64
		if err := q.row(ctx, `SELECT LENGTH(body) FROM manifests WHERE repo_id = ? AND digest = ?`, repo, d).Scan(&size); err != nil {
			return notFound(err)
		}
		if err := q.free(ctx, repo, `SELECT CAST(? AS TEXT)`, d); err != nil {
			return err
		}
		if err := q.use(ctx, repo, -size); err != nil {
			return err
		}
		return q.exec(ctx, `DELETE FROM manifests WHERE repo_id = ? AND digest = ?`, repo, d)
	})
}

// DeleteTag implements domain.ManifestStore.
func (s *Store) DeleteTag(ctx context.Context, repo domain.ImageRepoID, tag string) error {
	return s.tx(ctx, func(q querier) error {
		found, err := q.exists(ctx, `SELECT name FROM tags WHERE repo_id = ? AND name = ?`, repo, tag)
		if err != nil {
			return err
		}
		if !found {
			return domain.ErrNotFound
		}
		if err := q.tagFree(ctx, repo, tag); err != nil {
			return err
		}
		return q.exec(ctx, `DELETE FROM tags WHERE repo_id = ? AND name = ?`, repo, tag)
	})
}

// Tags implements domain.ManifestStore.
func (s *Store) Tags(ctx context.Context, repo domain.ImageRepoID, last string, limit int) ([]string, error) {
	return all(ctx, s.reader(), func(scan func(...any) error) (name string, err error) { return name, scan(&name) },
		`SELECT name FROM tags WHERE repo_id = ? AND name > ? ORDER BY name LIMIT ?`, repo, last, limit)
}

// Referrers implements domain.ManifestStore.
func (s *Store) Referrers(ctx context.Context, repo domain.ImageRepoID, subject domain.Digest) ([]*domain.Manifest, error) {
	return all(ctx, s.reader(), scanManifest, selectManifest+` WHERE m.repo_id = ? AND m.subject = ? ORDER BY m.created_at, m.digest`, repo, subject)
}
