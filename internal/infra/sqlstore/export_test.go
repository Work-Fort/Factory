// SPDX-License-Identifier: Apache-2.0

package sqlstore

import "context"

// CountChunks returns how many chunks the database has, or -1.
func (s *Store) CountChunks(ctx context.Context) int {
	n := -1
	_ = s.reader().row(ctx, `SELECT COUNT(*) FROM content_chunks`).Scan(&n)
	return n
}
