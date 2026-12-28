// SPDX-License-Identifier: Apache-2.0

package sqlstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Work-Fort/Factory/internal/domain"
)

// publishBlob records a push of a blob whose bytes are where the storage mode
// wants them. The mode is read here, in the transaction, so that no blob can
// miss the queue.
func (q querier) publishBlob(ctx context.Context, repo domain.ImageRepoID, d domain.Digest, size int64) (known bool, err error) {
	set, err := q.settings(ctx)
	if err != nil {
		return false, err
	}
	if err := q.exec(ctx, `UPDATE blob_generation SET last = last + 1`); err != nil {
		return false, err
	}
	var generation int64
	if err := q.row(ctx, `SELECT last FROM blob_generation`).Scan(&generation); err != nil {
		return false, err
	}
	was, err := q.blob(ctx, repo, d)
	known = err == nil
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return false, err
	}
	synced := 0
	// A local push doesn't change what object storage has.
	if set.StorageMode == domain.StorageS3 || set.StorageMode != domain.StorageDual && was.RemoteSynced {
		synced = 1
	}
	if err := q.keepBlob(ctx, repo, d); err != nil {
		return false, err
	}
	if err := q.exec(ctx, `INSERT INTO blobs (repo_id, digest, size, pushed_at, generation, remote_synced) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (repo_id, digest) DO UPDATE SET pushed_at = excluded.pushed_at, generation = excluded.generation, remote_synced = excluded.remote_synced`,
		repo, d, size, now(), generation, synced); err != nil || set.StorageMode != domain.StorageDual {
		return known, err
	}
	// One that waits already goes on counting from when it began to.
	return known, q.exec(ctx, enqueue+` AND b.repo_id = ? AND b.digest = ? ON CONFLICT (repo_id, digest) DO UPDATE
		SET generation = excluded.generation, attempts = 0, next_at = 0, last_error = ''`, now(), repo, d)
}

const enqueue = `INSERT INTO blob_replications (repo_id, digest, namespace_id, size, generation, queued_at)
	SELECT b.repo_id, b.digest, r.namespace_id, b.size, b.generation, CAST(? AS BIGINT) FROM blobs b JOIN repositories r ON r.id = b.repo_id
	WHERE b.remote_synced = 0`

// enterMode makes the queue fit the storage mode.
func (q querier) enterMode(ctx context.Context, mode domain.StorageMode) error {
	switch mode {
	case domain.StorageDual:
		return q.exec(ctx, enqueue+` ON CONFLICT DO NOTHING`, now())
	case domain.StorageS3:
		var missing int64
		if err := q.row(ctx, `SELECT COUNT(*) FROM blobs WHERE remote_synced = 0`).Scan(&missing); err != nil {
			return err
		}
		if missing > 0 {
			return fmt.Errorf("the local storage is %w: object storage lacks %d blobs", domain.ErrInUse, missing)
		}
	case domain.StorageLocal:
		return q.exec(ctx, `DELETE FROM blob_replications`)
	}
	return nil
}

// StartStorage implements domain.ReplicationStore.
func (s *Store) StartStorage(ctx context.Context, first domain.StorageMode) (mode domain.StorageMode, err error) {
	err = s.tx(ctx, func(q querier) error {
		set, err := q.settings(ctx)
		if err != nil {
			return err
		}
		if set.StorageMode == "" {
			set.StorageMode = first
			if first == domain.StorageS3 {
				if err := q.exec(ctx, `UPDATE blobs SET remote_synced = 1`); err != nil {
					return err
				}
			}
			body, err := json.Marshal(set)
			if err != nil {
				return err
			}
			if err := q.exec(ctx, `INSERT INTO meta (key, value) VALUES (?, ?)
				ON CONFLICT (key) DO UPDATE SET value = excluded.value`, "settings", string(body)); err != nil {
				return err
			}
		}
		if mode = set.StorageMode; mode != domain.StorageDual {
			return nil
		}
		return q.enterMode(ctx, mode)
	})
	return mode, err
}

// Replications implements domain.ReplicationStore.
func (s *Store) Replications(ctx context.Context, due time.Time, limit int) ([]domain.Replication, error) {
	return all(ctx, s.reader(), func(scan func(...any) error) (r domain.Replication, err error) {
		return r, scan(&r.NamespaceID, &r.RepoID, &r.Digest, &r.Size, &r.Generation, &r.Attempts)
	}, `SELECT namespace_id, repo_id, digest, size, generation, attempts FROM blob_replications
		WHERE next_at <= ? ORDER BY queued_at, repo_id, digest LIMIT ?`, due.UnixMilli(), limit)
}

// MarkBlobReplicated implements domain.ReplicationStore.
func (s *Store) MarkBlobReplicated(ctx context.Context, key domain.BlobKey, generation int64) error {
	return s.tx(ctx, func(q querier) error {
		err := q.execOne(ctx, `UPDATE blobs SET remote_synced = 1 WHERE repo_id = ? AND digest = ? AND generation = ?`, key.RepoID, key.Digest, generation)
		if errors.Is(err, domain.ErrNotFound) {
			return domain.ErrFenced
		}
		if err != nil {
			return err
		}
		return q.exec(ctx, `DELETE FROM blob_replications WHERE repo_id = ? AND digest = ? AND generation = ?`, key.RepoID, key.Digest, generation)
	})
}

const maxCause = 500

// ReplicationFailed implements domain.ReplicationStore.
func (s *Store) ReplicationFailed(ctx context.Context, r domain.Replication, next time.Time, cause string) error {
	// PostgreSQL takes only valid text.
	cause = strings.ReplaceAll(strings.ToValidUTF8(cause[:min(len(cause), maxCause)], ""), "\x00", "")
	return s.tx(ctx, func(q querier) error {
		return q.exec(ctx, `UPDATE blob_replications SET attempts = attempts + 1, next_at = ?, last_error = ?
			WHERE repo_id = ? AND digest = ? AND generation = ?`, next.UnixMilli(), cause, r.RepoID, r.Digest, r.Generation)
	})
}

// Backlog implements domain.ReplicationStore.
func (s *Store) Backlog(ctx context.Context) (b domain.Backlog, err error) {
	var oldest int64
	err = s.reader().row(ctx, `SELECT COUNT(*), CAST(COALESCE(SUM(size), 0) AS BIGINT), COALESCE(MIN(queued_at), 0) FROM blob_replications`).
		Scan(&b.Blobs, &b.Bytes, &oldest)
	b.Oldest = at(oldest)
	return b, err
}
