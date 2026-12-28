-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
-- generation goes up with every push of any blob. remote_synced is 1 if object
-- storage has the blob. For blobs from before, the first start decides that,
-- since only it knows where they are.
ALTER TABLE blobs ADD COLUMN generation INTEGER NOT NULL DEFAULT 0;
ALTER TABLE blobs ADD COLUMN remote_synced INTEGER NOT NULL DEFAULT 0;

-- One row: the last generation that was given out.
CREATE TABLE blob_generation (
	last INTEGER NOT NULL
);
INSERT INTO blob_generation (last) VALUES (0);

-- Blobs that are still to be copied to object storage.
CREATE TABLE blob_replications (
	repo_id      TEXT NOT NULL,
	digest       TEXT NOT NULL,
	namespace_id TEXT NOT NULL,
	size         INTEGER NOT NULL,
	generation   INTEGER NOT NULL,
	queued_at    INTEGER NOT NULL,
	attempts     INTEGER NOT NULL DEFAULT 0,
	next_at      INTEGER NOT NULL DEFAULT 0,
	last_error   TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (repo_id, digest),
	FOREIGN KEY (repo_id, digest) REFERENCES blobs (repo_id, digest) ON DELETE CASCADE
);
CREATE INDEX blob_replications_queued ON blob_replications (queued_at);

-- +goose Down
DROP TABLE blob_replications;
DROP TABLE blob_generation;
ALTER TABLE blobs DROP COLUMN remote_synced;
ALTER TABLE blobs DROP COLUMN generation;
