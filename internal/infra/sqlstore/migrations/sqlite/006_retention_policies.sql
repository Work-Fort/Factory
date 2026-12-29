-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
-- One row: the rule of all repositories without one of their own. 0 turns a
-- criterion off. updated_at is 0 if it was never set.
CREATE TABLE retention_default (
	enabled        SMALLINT NOT NULL,
	keep_last_tags BIGINT NOT NULL,
	max_age_days   BIGINT NOT NULL,
	revision       BIGINT NOT NULL,
	updated_at     BIGINT NOT NULL
);
INSERT INTO retention_default (enabled, keep_last_tags, max_age_days, revision, updated_at) VALUES (0, 0, 0, 1, 0);

-- custom is 0 if the repository went back to the default, which keeps its
-- revision going up. One without a row never had a rule of its own.
CREATE TABLE retention_policies (
	repo_id        TEXT PRIMARY KEY REFERENCES repositories (id) ON DELETE CASCADE,
	custom         SMALLINT NOT NULL,
	enabled        SMALLINT NOT NULL,
	keep_last_tags BIGINT NOT NULL,
	max_age_days   BIGINT NOT NULL,
	revision       BIGINT NOT NULL,
	updated_at     BIGINT NOT NULL
);

-- What was shown to a caller, who may then have exactly that deleted.
CREATE TABLE retention_previews (
	id         TEXT PRIMARY KEY,
	repo_id    TEXT NOT NULL REFERENCES repositories (id) ON DELETE CASCADE,
	caller     TEXT NOT NULL,
	created_at BIGINT NOT NULL,
	expires_at BIGINT NOT NULL,
	snapshot   TEXT NOT NULL
);
CREATE INDEX retention_previews_caller ON retention_previews (repo_id, caller, created_at);
CREATE INDEX retention_previews_expires ON retention_previews (expires_at);

-- The size of the blobs of a deleted repository; NULL if it was deleted before
-- this was kept.
ALTER TABLE removals ADD COLUMN size BIGINT;

-- +goose Down
ALTER TABLE removals DROP COLUMN size;
DROP TABLE retention_previews;
DROP TABLE retention_policies;
DROP TABLE retention_default;
