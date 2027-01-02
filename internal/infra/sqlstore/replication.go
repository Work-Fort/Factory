// SPDX-License-Identifier: Apache-2.0

package sqlstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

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
	// What object storage has of the same blob stays on record: a copy that is
	// still good must not be forgotten before there is a new one.
	if err := q.exec(ctx, `INSERT INTO blobs (repo_id, digest, size, pushed_at, generation) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (repo_id, digest) DO UPDATE SET pushed_at = excluded.pushed_at, generation = excluded.generation`,
		repo, d, size, now(), generation); err != nil {
		return false, err
	}
	if err := q.keepBlob(ctx, repo, d); err != nil {
		return false, err
	}
	switch set.StorageMode {
	case domain.StorageS3:
		return known, q.setRemote(ctx, repo, d, domain.RemoteCopy{Format: domain.RemotePlain})
	case domain.StorageDual:
		return known, q.enqueueBlob(ctx, repo, d, set.EncryptRemoteBlobs, was.Remote.Format)
	}
	return known, nil
}

// keepBlob takes a blob that was pushed again off the list of those to remove.
// Its bytes may still be in object storage, so that is noted elsewhere.
func (q querier) keepBlob(ctx context.Context, repo domain.ImageRepoID, d domain.Digest) error {
	var object string
	var plain int
	err := notFound(q.row(ctx, `SELECT remote_object, plain_object FROM blob_removals WHERE repo_id = ? AND digest = ?`, repo, d).Scan(&object, &plain))
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err == nil && object != "" {
		format := domain.RemotePlain
		if strings.HasPrefix(object, encryptedObject) {
			format = domain.RemoteEncrypted
		}
		err = q.retire(ctx, repo, d, object, format)
	}
	if err == nil && plain != 0 {
		err = q.exec(ctx, `UPDATE blobs SET plain_object = 1 WHERE repo_id = ? AND digest = ?`, repo, d)
	}
	if err != nil {
		return err
	}
	return q.exec(ctx, `DELETE FROM blob_removals WHERE repo_id = ? AND digest = ?`, repo, d)
}

// How the names of objects end that are not at the plain path.
const (
	encryptedObject = ".enc."
	plainObject     = ".plain."
)

// retire notes that an object is to be deleted.
func (q querier) retire(ctx context.Context, repo domain.ImageRepoID, d domain.Digest, object string, format domain.RemoteFormat) error {
	return q.exec(ctx, `INSERT INTO remote_object_removals (repo_id, digest, object_key, namespace_id, format, queued_at)
		SELECT id, CAST(? AS TEXT), CAST(? AS TEXT), namespace_id, CAST(? AS TEXT), CAST(? AS BIGINT) FROM repositories WHERE id = ?
		ON CONFLICT DO NOTHING`, d, object, format, now(), repo)
}

// setRemote records the copy that object storage has now, and retires the others.
func (q querier) setRemote(ctx context.Context, repo domain.ImageRepoID, d domain.Digest, to domain.RemoteCopy) error {
	was, err := q.blob(ctx, repo, d)
	if err != nil {
		return err
	}
	var plain int
	if err := q.row(ctx, `SELECT plain_object FROM blobs WHERE repo_id = ? AND digest = ?`, repo, d).Scan(&plain); err != nil {
		return err
	}
	if to.Object == "" {
		plain = 1
	} else if plain != 0 {
		// Also after an upload whose end nobody recorded: it may have arrived.
		if err := q.retire(ctx, repo, d, "", domain.RemotePlain); err != nil {
			return err
		}
		plain = 0
	}
	if was.Remote.Object != "" && was.Remote.Object != to.Object {
		if err := q.retire(ctx, repo, d, was.Remote.Object, was.Remote.Format); err != nil {
			return err
		}
	}
	if err := q.exec(ctx, `DELETE FROM remote_object_removals WHERE repo_id = ? AND digest = ? AND object_key = ?`, repo, d, to.Object); err != nil {
		return err
	}
	return q.exec(ctx, `UPDATE blobs SET remote_synced = 1, remote_format = ?, remote_key_id = ?, remote_object = ?, plain_object = ?
		WHERE repo_id = ? AND digest = ?`, to.Format, to.KeyID, to.Object, plain, repo, d)
}

// enqueue is followed by which blobs, all of them live.
const enqueue = `INSERT INTO blob_replications (repo_id, digest, namespace_id, size, generation, queued_at, target_format)
	SELECT b.repo_id, b.digest, r.namespace_id, b.size, b.generation, CAST(? AS BIGINT), CAST(? AS TEXT) FROM blobs b JOIN repositories r ON r.id = b.repo_id
	WHERE `

// enqueueBlob queues a blob that was just pushed, also if object storage has a
// copy: pushing again repairs one that is damaged.
func (q querier) enqueueBlob(ctx context.Context, repo domain.ImageRepoID, d domain.Digest, encrypt bool, has domain.RemoteFormat) error {
	target := domain.RemotePlain
	if encrypt {
		target = domain.RemoteEncrypted
	} else if has == domain.RemoteEncrypted {
		// It stays encrypted, unless it was already to be decrypted.
		decrypting, err := q.exists(ctx, `SELECT digest FROM blob_replications WHERE repo_id = ? AND digest = ? AND target_format = 'plain'`, repo, d)
		if err != nil {
			return err
		}
		if !decrypting {
			target = domain.RemoteEncrypted
		}
	}
	// One that waits already goes on counting from when it began to.
	return q.exec(ctx, enqueue+`b.repo_id = ? AND b.digest = ? ON CONFLICT (repo_id, digest) DO UPDATE
		SET generation = excluded.generation, target_format = excluded.target_format, attempts = 0, next_at = 0, last_error = ''`,
		now(), target, repo, d)
}

// sameDatabase refuses to change to the mode next if that would take the blobs
// that there are into the database, or out of it. Nothing moves their bytes.
func (q querier) sameDatabase(ctx context.Context, next domain.StorageMode) error {
	was, err := q.settings(ctx)
	if err != nil || (was.StorageMode == domain.StorageDB) == (next == domain.StorageDB) {
		return err
	}
	var blobs int64
	if err := q.row(ctx, `SELECT COUNT(*) FROM blobs`).Scan(&blobs); err != nil || blobs == 0 {
		return err
	}
	if next == domain.StorageDB {
		return fmt.Errorf("the storage mode %q is %w: %d blobs are not in the database, and nothing moves them there", was.StorageMode, domain.ErrInUse, blobs)
	}
	return fmt.Errorf("the storage mode %q is %w: %d blobs are only in the database, and nothing moves them out", was.StorageMode, domain.ErrInUse, blobs)
}

// applyStorage makes the queue fit the settings.
func (q querier) applyStorage(ctx context.Context, set domain.Settings) error {
	switch {
	case !set.StorageMode.NeedsObjects():
		return q.exec(ctx, `DELETE FROM blob_replications`)
	case set.StorageMode == domain.StorageS3:
		var encrypted, missing int64
		if err := q.row(ctx, `SELECT (SELECT COUNT(*) FROM blobs WHERE remote_format = 'enc'),
			(SELECT COUNT(*) FROM blobs b WHERE b.remote_format = '' OR b.remote_format = 'plain'
				AND EXISTS (SELECT 1 FROM blob_replications n WHERE n.repo_id = b.repo_id AND n.digest = b.digest))`).Scan(&encrypted, &missing); err != nil {
			return err
		}
		if encrypted > 0 {
			return fmt.Errorf("the local storage is %w: object storage has %d blobs encrypted, which clients can't download from there", domain.ErrInUse, encrypted)
		}
		if missing > 0 {
			return fmt.Errorf("the local storage is %w: object storage lacks %d blobs", domain.ErrInUse, missing)
		}
	case set.StorageMode == domain.StorageDual && set.EncryptRemoteBlobs:
		// What is encrypted stays so.
		if err := q.exec(ctx, `DELETE FROM blob_replications WHERE target_format = 'plain' AND EXISTS (SELECT 1 FROM blobs b
			WHERE b.repo_id = blob_replications.repo_id AND b.digest = blob_replications.digest AND b.remote_format = 'enc')`); err != nil {
			return err
		}
		return q.exec(ctx, enqueue+`b.remote_format <> 'enc' ON CONFLICT (repo_id, digest) DO UPDATE
			SET target_format = excluded.target_format, attempts = 0, next_at = 0, last_error = '' WHERE blob_replications.target_format <> 'enc'`,
			now(), domain.RemoteEncrypted)
	case set.StorageMode == domain.StorageDual:
		// What is plain, or encrypted, stays so.
		if err := q.exec(ctx, `DELETE FROM blob_replications WHERE target_format = 'enc' AND EXISTS (SELECT 1 FROM blobs b
			WHERE b.repo_id = blob_replications.repo_id AND b.digest = blob_replications.digest AND b.remote_format = 'plain')`); err != nil {
			return err
		}
		return q.exec(ctx, enqueue+`b.remote_format = '' ON CONFLICT (repo_id, digest) DO UPDATE
			SET target_format = excluded.target_format, attempts = 0, next_at = 0, last_error = '' WHERE blob_replications.target_format <> 'plain'`,
			now(), domain.RemotePlain)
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
				if err := q.exec(ctx, `UPDATE blobs SET remote_synced = 1, remote_format = 'plain', plain_object = 1 WHERE remote_format = ''`); err != nil {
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
		return q.applyStorage(ctx, set)
	})
	return mode, err
}

// Replications implements domain.ReplicationStore.
func (s *Store) Replications(ctx context.Context, due time.Time, limit int) ([]domain.Replication, error) {
	return all(ctx, s.reader(), func(scan func(...any) error) (r domain.Replication, err error) {
		return r, scan(&r.NamespaceID, &r.RepoID, &r.Digest, &r.Size, &r.Generation, &r.Target, &r.Attempts)
	}, `SELECT namespace_id, repo_id, digest, size, generation, target_format, attempts FROM blob_replications
		WHERE next_at <= ? ORDER BY queued_at, repo_id, digest LIMIT ?`, due.UnixMilli(), limit)
}

// waiting fails with ErrFenced if the blob is not there at that generation, and
// with ErrNotFound if it doesn't wait for a copy of that format.
func (q querier) waiting(ctx context.Context, key domain.BlobKey, generation int64, target domain.RemoteFormat) (domain.Blob, error) {
	b, err := q.blob(ctx, key.RepoID, key.Digest)
	if errors.Is(err, domain.ErrNotFound) || err == nil && b.Generation != generation {
		return b, domain.ErrFenced
	}
	if err != nil {
		return b, err
	}
	found, err := q.exists(ctx, `SELECT digest FROM blob_replications WHERE repo_id = ? AND digest = ? AND generation = ? AND target_format = ?`,
		key.RepoID, key.Digest, generation, target)
	if err == nil && !found {
		err = domain.ErrNotFound
	}
	return b, err
}

// BeginReplication implements domain.ReplicationStore. Only the first copy, and
// one that takes its own place, go to the plain path: an object that is still to
// be deleted there, or a late request to do it, could take a new one along.
func (s *Store) BeginReplication(ctx context.Context, r domain.Replication, keyID string) (to domain.RemoteCopy, err error) {
	err = s.tx(ctx, func(q querier) error {
		b, err := q.waiting(ctx, r.BlobKey, r.Generation, r.Target)
		if err != nil {
			return err
		}
		if r.Target == domain.RemoteEncrypted {
			to = domain.RemoteCopy{Format: r.Target, KeyID: keyID, Object: encryptedObject + uuid.NewString()}
			return q.retire(ctx, r.RepoID, r.Digest, to.Object, to.Format)
		}
		retiring, err := q.exists(ctx, `SELECT digest FROM remote_object_removals WHERE repo_id = ? AND digest = ? AND object_key = ''`, r.RepoID, r.Digest)
		if err != nil {
			return err
		}
		to = domain.RemoteCopy{Format: domain.RemotePlain}
		if !retiring && b.Remote.Format != domain.RemoteEncrypted && b.Remote.Object == "" {
			return q.exec(ctx, `UPDATE blobs SET plain_object = 1 WHERE repo_id = ? AND digest = ?`, r.RepoID, r.Digest)
		}
		to.Object = plainObject + uuid.NewString()
		return q.retire(ctx, r.RepoID, r.Digest, to.Object, to.Format)
	})
	return to, err
}

// MarkBlobReplicated implements domain.ReplicationStore.
func (s *Store) MarkBlobReplicated(ctx context.Context, key domain.BlobKey, generation int64, to domain.RemoteCopy) error {
	return s.tx(ctx, func(q querier) error {
		_, err := q.waiting(ctx, key, generation, to.Format)
		if errors.Is(err, domain.ErrNotFound) {
			return domain.ErrFenced
		}
		if err != nil {
			return err
		}
		if err := q.setRemote(ctx, key.RepoID, key.Digest, to); err != nil {
			return err
		}
		return q.exec(ctx, `DELETE FROM blob_replications WHERE repo_id = ? AND digest = ?`, key.RepoID, key.Digest)
	})
}

const maxCause = 500

// causeText makes text of an error, since PostgreSQL takes nothing else.
func causeText(cause string) string {
	return strings.ReplaceAll(strings.ToValidUTF8(cause[:min(len(cause), maxCause)], ""), "\x00", "")
}

// ReplicationFailed implements domain.ReplicationStore.
func (s *Store) ReplicationFailed(ctx context.Context, r domain.Replication, next time.Time, cause string) error {
	return s.tx(ctx, func(q querier) error {
		return q.exec(ctx, `UPDATE blob_replications SET attempts = attempts + 1, next_at = ?, last_error = ?
			WHERE repo_id = ? AND digest = ? AND generation = ? AND target_format = ?`, next.UnixMilli(), causeText(cause), r.RepoID, r.Digest, r.Generation, r.Target)
	})
}

// Backlog implements domain.ReplicationStore.
func (s *Store) Backlog(ctx context.Context) (b domain.Backlog, err error) {
	var oldest int64
	err = s.reader().row(ctx, `SELECT COUNT(*), CAST(COALESCE(SUM(n.size), 0) AS BIGINT), COALESCE(MIN(n.queued_at), 0),
		COUNT(CASE WHEN n.target_format = 'enc' THEN 1 END), COUNT(CASE WHEN n.target_format = 'plain' AND b.remote_format = 'enc' THEN 1 END),
		COUNT(CASE WHEN n.attempts > 0 THEN 1 END)
		FROM blob_replications n JOIN blobs b ON b.repo_id = n.repo_id AND b.digest = n.digest`).
		Scan(&b.Blobs, &b.Bytes, &oldest, &b.Encrypt, &b.Decrypt, &b.Failed)
	b.Oldest = at(oldest)
	return b, err
}

// Holdings implements domain.ReplicationStore. One statement, so that the
// numbers fit together.
func (s *Store) Holdings(ctx context.Context) (h domain.Holdings, err error) {
	bytes := func(which string) string {
		return `COUNT(CASE WHEN ` + which + ` THEN 1 END), CAST(COALESCE(SUM(CASE WHEN ` + which + ` THEN size END), 0) AS BIGINT)`
	}
	err = s.reader().row(ctx, `SELECT `+bytes(`1 = 1`)+`, `+bytes(`remote_format = 'enc'`)+`, `+bytes(`remote_format = 'plain'`)+`, `+bytes(`remote_format = ''`)+`,
		(SELECT COUNT(*) FROM remote_object_removals WHERE format = 'plain'),
		(SELECT COUNT(*) FROM remote_object_removals WHERE format = 'plain' AND attempts > 0) FROM blobs`).
		Scan(&h.Total.Blobs, &h.Total.Bytes, &h.Encrypted.Blobs, &h.Encrypted.Bytes, &h.Plain.Blobs, &h.Plain.Bytes,
			&h.Unsynced.Blobs, &h.Unsynced.Bytes, &h.PlainRemovals, &h.FailedPlainRemovals)
	return h, err
}

// RemoteKeyIDs implements domain.ReplicationStore.
func (s *Store) RemoteKeyIDs(ctx context.Context) ([]string, error) {
	return all(ctx, s.reader(), scanString, `SELECT DISTINCT remote_key_id FROM blobs WHERE remote_format = 'enc' ORDER BY remote_key_id`)
}

// QueueDecryption implements domain.ReplicationStore.
func (s *Store) QueueDecryption(ctx context.Context) (out domain.Amount, err error) {
	err = s.tx(ctx, func(q querier) error {
		set, err := q.settings(ctx)
		if err != nil {
			return err
		}
		if set.StorageMode != domain.StorageDual || set.EncryptRemoteBlobs {
			return fmt.Errorf("the encryption is %w: decrypting needs storage_mode \"dual\" and encrypt_remote_blobs false", domain.ErrInUse)
		}
		if err := q.exec(ctx, enqueue+`b.remote_format = 'enc' ON CONFLICT (repo_id, digest) DO UPDATE
			SET target_format = excluded.target_format, attempts = 0, next_at = 0, last_error = '' WHERE blob_replications.target_format <> 'plain'`,
			now(), domain.RemotePlain); err != nil {
			return err
		}
		return q.row(ctx, `SELECT COUNT(*), CAST(COALESCE(SUM(size), 0) AS BIGINT) FROM blobs WHERE remote_format = 'enc'`).Scan(&out.Blobs, &out.Bytes)
	})
	return out, err
}

// StoredBlobs implements domain.ReplicationStore.
func (s *Store) StoredBlobs(ctx context.Context) ([]domain.StoredBlob, error) {
	return all(ctx, s.reader(), func(scan func(...any) error) (b domain.StoredBlob, err error) {
		return b, scan(&b.NamespaceID, &b.RepoID, &b.Digest, &b.Size, &b.Generation)
	}, `SELECT r.namespace_id, b.repo_id, b.digest, b.size, b.generation FROM blobs b JOIN repositories r ON r.id = b.repo_id
		WHERE b.remote_format <> '' ORDER BY b.pushed_at DESC, b.repo_id, b.digest`)
}

// RemovedObjects implements domain.GarbageStore.
func (s *Store) RemovedObjects(ctx context.Context, key domain.BlobKey) ([]string, error) {
	return all(ctx, s.reader(), scanString, `SELECT remote_object FROM blob_removals WHERE repo_id = ? AND digest = ? AND remote_object <> ''
		UNION SELECT object_key FROM remote_object_removals WHERE repo_id = ? AND digest = ? AND object_key <> ''`,
		key.RepoID, key.Digest, key.RepoID, key.Digest)
}

const selectObjectRemoval = `SELECT namespace_id, repo_id, digest, object_key, format FROM remote_object_removals`

func scanObjectRemoval(scan func(...any) error) (r domain.ObjectRemoval, err error) {
	return r, scan(&r.NamespaceID, &r.RepoID, &r.Digest, &r.Object, &r.Format)
}

// ObjectRemovals implements domain.GarbageStore. Those that failed come last, so
// that they don't keep the others waiting.
func (s *Store) ObjectRemovals(ctx context.Context) ([]domain.ObjectRemoval, error) {
	return all(ctx, s.reader(), scanObjectRemoval, selectObjectRemoval+` ORDER BY attempts, queued_at, repo_id, digest, object_key`)
}

// ObjectRemovalsOf implements domain.GarbageStore.
func (s *Store) ObjectRemovalsOf(ctx context.Context, key domain.BlobKey) ([]domain.ObjectRemoval, error) {
	return all(ctx, s.reader(), scanObjectRemoval, selectObjectRemoval+` WHERE repo_id = ? AND digest = ? ORDER BY object_key`, key.RepoID, key.Digest)
}

// ObjectRemovalPending implements domain.GarbageStore.
func (s *Store) ObjectRemovalPending(ctx context.Context, key domain.RemoteKey) (bool, error) {
	return s.reader().exists(ctx, `SELECT object_key FROM remote_object_removals WHERE repo_id = ? AND digest = ? AND object_key = ?`, key.RepoID, key.Digest, key.Object)
}

// ObjectRemovalDone implements domain.GarbageStore.
func (s *Store) ObjectRemovalDone(ctx context.Context, key domain.RemoteKey) error {
	return s.tx(ctx, func(q querier) error {
		return q.exec(ctx, `DELETE FROM remote_object_removals WHERE repo_id = ? AND digest = ? AND object_key = ?`, key.RepoID, key.Digest, key.Object)
	})
}

// ObjectRemovalFailed implements domain.GarbageStore.
func (s *Store) ObjectRemovalFailed(ctx context.Context, key domain.RemoteKey, cause string) error {
	return s.tx(ctx, func(q querier) error {
		return q.exec(ctx, `UPDATE remote_object_removals SET attempts = attempts + 1, last_error = ? WHERE repo_id = ? AND digest = ? AND object_key = ?`,
			causeText(cause), key.RepoID, key.Digest, key.Object)
	})
}
