// SPDX-License-Identifier: Apache-2.0

package sqlstore

import (
	"io/fs"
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
