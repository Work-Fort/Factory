-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
-- Creates keep their answer now, and a key counts per route. Keys from before
-- are dropped: repeating such a create fails because the name is taken.
DROP TABLE idempotency;
CREATE TABLE idempotency (
	caller     TEXT NOT NULL,
	route      TEXT NOT NULL,
	key        TEXT NOT NULL,
	request    TEXT NOT NULL,
	answer     TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	PRIMARY KEY (caller, route, key)
);

-- registry:gc can be granted on the service too.
CREATE TABLE grants_new (
	id           TEXT PRIMARY KEY,
	principal    TEXT NOT NULL,
	capability   TEXT NOT NULL,
	namespace_id TEXT REFERENCES namespaces (id) ON DELETE CASCADE,
	repo_id      TEXT REFERENCES repositories (id) ON DELETE CASCADE,
	created_by   TEXT NOT NULL,
	created_at   INTEGER NOT NULL,
	CHECK (repo_id IS NULL OR namespace_id IS NOT NULL),
	CHECK (namespace_id IS NOT NULL OR capability IN ('registry:admin', 'registry:gc'))
);
INSERT INTO grants_new SELECT id, principal, capability, namespace_id, repo_id, created_by, created_at FROM grants;
DROP TABLE grants;
ALTER TABLE grants_new RENAME TO grants;
CREATE INDEX grants_principal ON grants (principal);

-- created_at is the first push and touched_at the last. config is what the
-- image's config says about it, or '' if that was not read yet.
ALTER TABLE manifests ADD COLUMN pushed_by TEXT NOT NULL DEFAULT '';
ALTER TABLE manifests ADD COLUMN touched_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE manifests ADD COLUMN config TEXT NOT NULL DEFAULT '';
UPDATE manifests SET touched_at = created_at;
CREATE INDEX manifests_created ON manifests (repo_id, created_at);
ALTER TABLE tags ADD COLUMN pushed_by TEXT NOT NULL DEFAULT '';
ALTER TABLE tags ADD COLUMN updated_at INTEGER NOT NULL DEFAULT 0;

-- What keeps what: source keeps target. manifest is the one that says so: an
-- index is the source of its children, a referrer the target of its subject.
CREATE TABLE manifest_edges (
	repo_id  TEXT NOT NULL,
	manifest TEXT NOT NULL,
	source   TEXT NOT NULL,
	target   TEXT NOT NULL,
	PRIMARY KEY (repo_id, manifest, source, target),
	FOREIGN KEY (repo_id, manifest) REFERENCES manifests (repo_id, digest) ON DELETE CASCADE
);
CREATE INDEX manifest_edges_source ON manifest_edges (repo_id, source);
CREATE INDEX manifest_edges_target ON manifest_edges (repo_id, target);

-- Without a cascade: the database itself refuses to delete a pinned manifest.
CREATE TABLE pins (
	repo_id    TEXT NOT NULL,
	name       TEXT NOT NULL,
	digest     TEXT NOT NULL,
	kind       TEXT NOT NULL,
	note       TEXT NOT NULL,
	revision   INTEGER NOT NULL,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	updated_by TEXT NOT NULL,
	PRIMARY KEY (repo_id, name),
	FOREIGN KEY (repo_id, digest) REFERENCES manifests (repo_id, digest)
);
CREATE INDEX pins_digest ON pins (repo_id, digest);

-- The last revision of deleted pins, which a new one goes on from.
CREATE TABLE retired_pins (
	repo_id  TEXT NOT NULL REFERENCES repositories (id) ON DELETE CASCADE,
	name     TEXT NOT NULL,
	revision INTEGER NOT NULL,
	PRIMARY KEY (repo_id, name)
);

CREATE TABLE tag_policies (
	repo_id    TEXT PRIMARY KEY REFERENCES repositories (id) ON DELETE CASCADE,
	patterns   TEXT NOT NULL,
	revision   INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);

-- Collected blobs whose stored bytes may still be there.
CREATE TABLE blob_removals (
	repo_id      TEXT NOT NULL,
	digest       TEXT NOT NULL,
	namespace_id TEXT NOT NULL,
	size         INTEGER NOT NULL,
	PRIMARY KEY (repo_id, digest)
);

-- +goose Down
DROP TABLE blob_removals;
DROP TABLE tag_policies;
DROP TABLE retired_pins;
DROP TABLE pins;
DROP TABLE manifest_edges;
DELETE FROM meta WHERE key = 'manifest_edges';
ALTER TABLE tags DROP COLUMN updated_at;
ALTER TABLE tags DROP COLUMN pushed_by;
DROP INDEX manifests_created;
ALTER TABLE manifests DROP COLUMN config;
ALTER TABLE manifests DROP COLUMN touched_at;
ALTER TABLE manifests DROP COLUMN pushed_by;
DELETE FROM grants WHERE namespace_id IS NULL AND capability <> 'registry:admin';
DROP TABLE idempotency;
CREATE TABLE idempotency (
	caller      TEXT NOT NULL,
	key         TEXT NOT NULL,
	request     TEXT NOT NULL,
	resource_id TEXT NOT NULL,
	created_at  INTEGER NOT NULL,
	PRIMARY KEY (caller, key)
);
