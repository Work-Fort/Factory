-- SPDX-License-Identifier: Apache-2.0
-- +goose Up
CREATE TABLE meta (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);

CREATE TABLE namespaces (
	id          TEXT PRIMARY KEY,
	slug        TEXT NOT NULL UNIQUE,
	project_id  TEXT NOT NULL DEFAULT '',
	quota_bytes INTEGER NOT NULL DEFAULT 0,
	created_at  INTEGER NOT NULL
);

CREATE TABLE repositories (
	id           TEXT PRIMARY KEY,
	namespace_id TEXT NOT NULL REFERENCES namespaces (id),
	name         TEXT NOT NULL,
	quota_bytes  INTEGER NOT NULL DEFAULT 0,
	used_bytes   INTEGER NOT NULL DEFAULT 0,
	created_at   INTEGER NOT NULL,
	UNIQUE (namespace_id, name)
);

CREATE TABLE idempotency (
	caller      TEXT NOT NULL,
	key         TEXT NOT NULL,
	request     TEXT NOT NULL,
	resource_id TEXT NOT NULL,
	created_at  INTEGER NOT NULL,
	PRIMARY KEY (caller, key)
);

-- A grant without a namespace is on the service.
CREATE TABLE grants (
	id           TEXT PRIMARY KEY,
	principal    TEXT NOT NULL,
	capability   TEXT NOT NULL,
	namespace_id TEXT REFERENCES namespaces (id) ON DELETE CASCADE,
	repo_id      TEXT REFERENCES repositories (id) ON DELETE CASCADE,
	created_by   TEXT NOT NULL,
	created_at   INTEGER NOT NULL,
	CHECK (repo_id IS NULL OR namespace_id IS NOT NULL),
	CHECK (namespace_id IS NOT NULL OR capability = 'registry:admin')
);
CREATE INDEX grants_principal ON grants (principal);

CREATE TABLE api_keys (
	id         TEXT PRIMARY KEY,
	name       TEXT NOT NULL,
	principal  TEXT NOT NULL,
	hash       TEXT NOT NULL UNIQUE,
	created_by TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE uploads (
	id         TEXT PRIMARY KEY,
	repo_id    TEXT NOT NULL REFERENCES repositories (id) ON DELETE CASCADE,
	principal  TEXT NOT NULL,
	size       INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL
);

CREATE TABLE blobs (
	repo_id   TEXT NOT NULL REFERENCES repositories (id) ON DELETE CASCADE,
	digest    TEXT NOT NULL,
	size      INTEGER NOT NULL,
	pushed_at INTEGER NOT NULL,
	PRIMARY KEY (repo_id, digest)
);

CREATE TABLE manifests (
	repo_id       TEXT NOT NULL REFERENCES repositories (id) ON DELETE CASCADE,
	digest        TEXT NOT NULL,
	media_type    TEXT NOT NULL,
	artifact_type TEXT NOT NULL DEFAULT '',
	annotations   TEXT NOT NULL DEFAULT '',
	subject       TEXT NOT NULL DEFAULT '',
	body          BLOB NOT NULL,
	created_at    INTEGER NOT NULL,
	PRIMARY KEY (repo_id, digest)
);
CREATE INDEX manifests_subject ON manifests (repo_id, subject);

-- The blobs that a manifest needs.
CREATE TABLE manifest_blobs (
	repo_id  TEXT NOT NULL,
	manifest TEXT NOT NULL,
	blob     TEXT NOT NULL,
	PRIMARY KEY (repo_id, manifest, blob),
	FOREIGN KEY (repo_id, manifest) REFERENCES manifests (repo_id, digest) ON DELETE CASCADE
);
CREATE INDEX manifest_blobs_blob ON manifest_blobs (repo_id, blob);

CREATE TABLE tags (
	repo_id TEXT NOT NULL,
	name    TEXT NOT NULL,
	digest  TEXT NOT NULL,
	PRIMARY KEY (repo_id, name),
	FOREIGN KEY (repo_id, digest) REFERENCES manifests (repo_id, digest) ON DELETE CASCADE
);
CREATE INDEX tags_digest ON tags (repo_id, digest);

-- Deleted repositories whose stored bytes may still be there.
CREATE TABLE removals (
	repo_id      TEXT PRIMARY KEY,
	namespace_id TEXT NOT NULL
);

-- +goose Down
DROP TABLE removals;
DROP TABLE tags;
DROP TABLE manifest_blobs;
DROP TABLE manifests;
DROP TABLE blobs;
DROP TABLE uploads;
DROP TABLE api_keys;
DROP TABLE grants;
DROP TABLE idempotency;
DROP TABLE repositories;
DROP TABLE namespaces;
DROP TABLE meta;
