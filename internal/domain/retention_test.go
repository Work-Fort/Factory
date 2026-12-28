// SPDX-License-Identifier: Apache-2.0

package domain

import "testing"

func TestPatterns(t *testing.T) {
	for _, c := range []struct {
		pattern, tag string
		want         bool
	}{
		{"v*", "v1", true}, {"v*", "v", true}, {"v*", "dev", false}, {"v1", "v1", true}, {"v1", "v1.0", false},
		{"*", "anything", true}, {"*-rc", "v1-rc", true}, {"*-rc", "v1-rc2", false}, {"v*.*", "v1", false}, {"v*.*", "v1.2", true},
		{"a*a", "a", false}, {"a*a", "aa", true}, {"a*b*c", "abbc", true}, {"a*b*c", "acb", false}, {"*b*b", "ab", false},
		{"v.*", "v1", false}, {"**", "x", true}, {"V*", "v1", false},
	} {
		if got := (TagPolicy{Patterns: []string{"never", c.pattern}}).Protects(c.tag); got != c.want {
			t.Errorf("%q on %q: %v", c.pattern, c.tag, got)
		}
	}
	for _, bad := range []string{"", "a b", "v?", "é", "a/b"} {
		if CheckPatterns([]string{bad}) == nil {
			t.Errorf("%q was taken", bad)
		}
	}
}
