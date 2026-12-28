-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
-- What object storage has of a blob, whatever the settings want now.
-- remote_format is '' (nothing), 'plain' or 'enc'; remote_synced is 1 unless it
-- is ''. remote_key_id names the key of an 'enc' copy. remote_object is the end
-- of the object's name, after <algorithm>/<hash>: '' for the plain path, and else
-- .enc.<uuid> or .plain.<uuid>, which are never used twice. plain_object is 1 if
-- there may be an object at the plain path, also from an upload that failed.
ALTER TABLE blobs ADD COLUMN remote_format TEXT NOT NULL DEFAULT '';
ALTER TABLE blobs ADD COLUMN remote_key_id TEXT NOT NULL DEFAULT '';
ALTER TABLE blobs ADD COLUMN remote_object TEXT NOT NULL DEFAULT '';
ALTER TABLE blobs ADD COLUMN plain_object SMALLINT NOT NULL DEFAULT 0;
UPDATE blobs SET remote_format = 'plain' WHERE remote_synced = 1;
UPDATE blobs SET plain_object = 1 WHERE remote_synced = 1
	OR EXISTS (SELECT 1 FROM blob_replications q WHERE q.repo_id = blobs.repo_id AND q.digest = blobs.digest);
CREATE INDEX blobs_remote_format ON blobs (remote_format, remote_key_id);

ALTER TABLE blob_replications ADD COLUMN target_format TEXT NOT NULL DEFAULT 'plain';

-- The same of the blob that was deleted.
ALTER TABLE blob_removals ADD COLUMN remote_object TEXT NOT NULL DEFAULT '';
ALTER TABLE blob_removals ADD COLUMN plain_object SMALLINT NOT NULL DEFAULT 1;

-- Objects that are to be deleted while their blob may live on: another copy took
-- their place, or their upload was begun and never recorded as done. object_key
-- is as blobs.remote_object.
CREATE TABLE remote_object_removals (
	repo_id      TEXT NOT NULL,
	digest       TEXT NOT NULL,
	object_key   TEXT NOT NULL,
	namespace_id TEXT NOT NULL,
	format       TEXT NOT NULL,
	queued_at    BIGINT NOT NULL,
	attempts     BIGINT NOT NULL DEFAULT 0,
	last_error   TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (repo_id, digest, object_key)
);

-- +goose Down
-- Earlier versions know only the plain path: to them, other copies are missing.
-- What only they have is lost to these versions, so decrypt everything first.
UPDATE blobs SET remote_synced = 0 WHERE remote_format = 'enc' OR remote_object <> '';
DELETE FROM blob_replications WHERE EXISTS (SELECT 1 FROM blobs b
	WHERE b.repo_id = blob_replications.repo_id AND b.digest = blob_replications.digest AND b.remote_synced = 1);
DROP TABLE remote_object_removals;
ALTER TABLE blob_removals DROP COLUMN plain_object;
ALTER TABLE blob_removals DROP COLUMN remote_object;
ALTER TABLE blob_replications DROP COLUMN target_format;
DROP INDEX blobs_remote_format;
ALTER TABLE blobs DROP COLUMN plain_object;
ALTER TABLE blobs DROP COLUMN remote_object;
ALTER TABLE blobs DROP COLUMN remote_key_id;
ALTER TABLE blobs DROP COLUMN remote_format;
