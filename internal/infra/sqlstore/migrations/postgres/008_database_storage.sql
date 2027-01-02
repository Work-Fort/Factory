-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
-- Whether the bytes of an upload wait in the database.
ALTER TABLE uploads ADD COLUMN staged_db SMALLINT NOT NULL DEFAULT 0;

-- The bytes of blobs and uploads that are kept in the database, in pieces of
-- 4 MiB: only the last of a content is shorter. A content has the ID of the upload
-- that brought it, and never changes once a blob has it.
CREATE TABLE content_chunks (
	content_id  TEXT NOT NULL,
	chunk_index BIGINT NOT NULL,
	data        BYTEA NOT NULL,
	PRIMARY KEY (content_id, chunk_index)
);
-- Layers are compressed already.
ALTER TABLE content_chunks ALTER COLUMN data SET STORAGE EXTERNAL;

-- Which content is that of a blob. Blobs that were mounted share one. As with
-- files, there is a row before the blob is on record, and until its bytes are
-- deleted, so nothing here refers to the other tables.
CREATE TABLE stored_blobs (
	repo_id      TEXT NOT NULL,
	digest       TEXT NOT NULL,
	namespace_id TEXT NOT NULL,
	content_id   TEXT NOT NULL,
	size         BIGINT NOT NULL,
	stored_at    BIGINT NOT NULL,
	PRIMARY KEY (repo_id, digest)
);
CREATE INDEX stored_blobs_content ON stored_blobs (content_id);

-- +goose Down
-- Earlier versions can't keep blobs in the database: what is only there is lost.
DROP TABLE stored_blobs;
DROP TABLE content_chunks;
ALTER TABLE uploads DROP COLUMN staged_db;
