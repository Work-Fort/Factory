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
