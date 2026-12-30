// SPDX-License-Identifier: Apache-2.0

package client

import (
	"os"
	"path/filepath"
	"testing"
)

// Plain HTTP to another host works, for who runs a Factory that way, but the
// command line warns about it.
func TestPlainHTTPIsAllowedAndExposed(t *testing.T) {
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("fac_x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		url, token string
		want       bool
	}{
		{"http://factory.example", token, true},
		{"http://factory.example", "", false},
		{"https://factory.example", token, false},
		{"http://127.0.0.1:17400", token, false},
		{"http://[::1]:17400", token, false},
		{"http://localhost:17400", token, false},
	} {
		got, err := New(Options{URL: c.url, TokenFile: c.token})
		if err != nil {
			t.Fatal(err)
		}
		if got.Exposed() != c.want {
			t.Errorf("%s: exposed is %t", c.url, got.Exposed())
		}
	}
}
