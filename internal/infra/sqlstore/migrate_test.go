// SPDX-License-Identifier: Apache-2.0

package sqlstore

import (
	"io/fs"
	"slices"
	"testing"

	"github.com/pressly/goose/v3"

	"github.com/Work-Fort/Factory/internal/infra/dbtest"
)

// TestMigrationsGoBack takes the last one back and applies it again.
func TestMigrationsGoBack(t *testing.T) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, dsn string) {
		s, err := Open(t.Context(), dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close() //nolint:errcheck // test cleanup
		dir, dialect := "migrations/sqlite", goose.DialectSQLite3
		if s.postgres {
			dir, dialect = "migrations/postgres", goose.DialectPostgres
		}
		files, err := fs.Sub(migrations, dir)
		if err != nil {
			t.Fatal(err)
		}
		p, err := goose.NewProvider(dialect, s.write, files)
		if err != nil {
			t.Fatal(err)
		}
		exec := func(q string) {
			t.Helper()
			if _, err := s.write.ExecContext(t.Context(), q); err != nil {
				t.Fatalf("%v in %s", err, q)
			}
		}
		count := func(q string) (n int) {
			t.Helper()
			if err := s.write.QueryRowContext(t.Context(), q).Scan(&n); err != nil {
				t.Fatalf("%v in %s", err, q)
			}
			return n
		}
		// Pins survive, but whose they were is forgotten: only admins have them then.
		exec(`INSERT INTO namespaces (id, slug, created_at) VALUES ('ns_1', 'a', 1)`)
		exec(`INSERT INTO repositories (id, namespace_id, name, created_at) VALUES ('img_1', 'ns_1', 'x', 1)`)
		exec(`INSERT INTO manifests (repo_id, digest, media_type, body, created_at) VALUES ('img_1', 'd', 'm', '{}', 1)`)
		exec(`INSERT INTO pins (repo_id, name, digest, kind, note, revision, created_at, updated_at, updated_by, owner_scope)
			VALUES ('img_1', 'app.x', 'd', 'deployed', '', 1, 1, 1, 'user:a', 'app.')`)
		exec(`INSERT INTO grants (id, principal, capability, namespace_id, pin_prefix, created_by, created_at)
			VALUES ('grt_1', 'user:a', 'registry:pin', 'ns_1', 'app.', 't', 1), ('grt_2', 'user:a', 'registry:read', 'ns_1', '', 't', 1)`)
		if _, err := p.DownTo(t.Context(), 3); err != nil {
			t.Fatal(err)
		}
		if n := count(`SELECT COUNT(*) FROM grants`); n != 1 {
			t.Errorf("%d grants are left, want the one to read", n)
		}
		for _, q := range []string{`SELECT pin_prefix FROM grants`, `SELECT owner_scope FROM pins`} {
			if _, err := s.write.ExecContext(t.Context(), q); err == nil {
				t.Errorf("%s still works", q)
			}
		}
		if _, err := p.Up(t.Context()); err != nil {
			t.Fatal(err)
		}
		if n := count(`SELECT COUNT(*) FROM pins WHERE name = 'app.x' AND owner_scope = ''`); n != 1 {
			t.Error("the pin was lost, or has an owner that nobody gave it")
		}
		for _, bad := range []string{`'registry:pin', 'ns_1', ''`, `'registry:pin', NULL, 'app.'`, `'registry:read', 'ns_1', 'app.'`} {
			if _, err := s.write.ExecContext(t.Context(), `INSERT INTO grants (id, principal, capability, namespace_id, pin_prefix, created_by, created_at)
				VALUES ('grt_3', 'user:a', `+bad+`, 't', 1)`); err == nil {
				t.Errorf("the database took a grant of %s", bad)
			}
		}
		if _, err := p.DownTo(t.Context(), 2); err != nil {
			t.Fatal(err)
		}
		if _, err := s.write.ExecContext(t.Context(), `SELECT generation FROM blobs`); err == nil {
			t.Error("the columns are still there")
		}
		if _, err := p.Up(t.Context()); err != nil {
			t.Fatal(err)
		}
		if _, err := s.write.ExecContext(t.Context(), `SELECT generation, remote_synced FROM blobs`); err != nil {
			t.Error(err)
		}
	})
}

// TestEncryptionMigration keeps what is known of the copies in object storage, and
// on the way back hides from earlier versions what they can't read.
func TestEncryptionMigration(t *testing.T) {
	t.Parallel()
	dbtest.Each(t, func(t *testing.T, dsn string) {
		s, err := Open(t.Context(), dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close() //nolint:errcheck // test cleanup
		dir, dialect := "migrations/sqlite", goose.DialectSQLite3
		if s.postgres {
			dir, dialect = "migrations/postgres", goose.DialectPostgres
		}
		files, err := fs.Sub(migrations, dir)
		if err != nil {
			t.Fatal(err)
		}
		p, err := goose.NewProvider(dialect, s.write, files)
		if err != nil {
			t.Fatal(err)
		}
		to := func(version int64) {
			t.Helper()
			var err error
			if version == 0 {
				_, err = p.Up(t.Context())
			} else {
				_, err = p.DownTo(t.Context(), version)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		exec := func(q string) {
			t.Helper()
			if _, err := s.write.ExecContext(t.Context(), q); err != nil {
				t.Fatalf("%v in %s", err, q)
			}
		}
		want := func(q string, want ...string) {
			t.Helper()
			got, err := all(t.Context(), s.reader(), scanString, q)
			if err != nil || !slices.Equal(got, want) {
				t.Errorf("%s: %q, %v, want %q", q, got, err, want)
			}
		}
		to(4)
		exec(`INSERT INTO namespaces (id, slug, created_at) VALUES ('ns_1', 'a', 1)`)
		exec(`INSERT INTO repositories (id, namespace_id, name, created_at) VALUES ('img_1', 'ns_1', 'x', 1)`)
		exec(`INSERT INTO blobs (repo_id, digest, size, pushed_at, generation, remote_synced) VALUES
			('img_1', 'local', 1, 1, 1, 0), ('img_1', 'queued', 1, 1, 2, 0), ('img_1', 'synced', 1, 1, 3, 1)`)
		exec(`INSERT INTO blob_replications (repo_id, digest, namespace_id, size, generation, queued_at) VALUES ('img_1', 'queued', 'ns_1', 1, 2, 1)`)
		exec(`INSERT INTO blob_removals (repo_id, digest, namespace_id, size) VALUES ('img_1', 'gone', 'ns_1', 1)`)
		to(0)
		const blobs = `SELECT digest || ':' || remote_format || ':' || plain_object || ':' || remote_synced FROM blobs ORDER BY digest`
		want(blobs, "local::0:0", "queued::1:0", "synced:plain:1:1")
		want(`SELECT digest || ':' || target_format FROM blob_replications`, "queued:plain")
		want(`SELECT digest || remote_object FROM blob_removals`, "gone")

		exec(`UPDATE blobs SET remote_format = 'enc', remote_key_id = 'k', remote_object = '.enc.1', remote_synced = 1 WHERE digest = 'local'`)
		exec(`INSERT INTO blob_replications (repo_id, digest, namespace_id, size, generation, queued_at, target_format) VALUES ('img_1', 'synced', 'ns_1', 1, 3, 1, 'enc')`)
		exec(`INSERT INTO remote_object_removals (repo_id, digest, object_key, namespace_id, format, queued_at) VALUES ('img_1', 'local', '', 'ns_1', 'plain', 1)`)
		to(4)
		want(`SELECT digest || ':' || remote_synced FROM blobs ORDER BY digest`, "local:0", "queued:0", "synced:1")
		want(`SELECT digest FROM blob_replications`, "queued")
		for _, q := range []string{`SELECT remote_format FROM blobs`, `SELECT plain_object FROM blobs`, `SELECT target_format FROM blob_replications`,
			`SELECT remote_object FROM blob_removals`, `SELECT digest FROM remote_object_removals`} {
			if _, err := s.write.ExecContext(t.Context(), q); err == nil {
				t.Errorf("%s still works", q)
			}
		}
		to(0)
		want(blobs, "local::0:0", "queued::1:0", "synced:plain:1:1")
	})
}
