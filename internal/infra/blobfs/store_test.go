// SPDX-License-Identifier: Apache-2.0

package blobfs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Work-Fort/Factory/internal/domain"
)

const (
	ns   = "ns_00000000-0000-0000-0000-000000000001"
	repo = "img_00000000-0000-0000-0000-000000000002"
	up   = "up_00000000-0000-0000-0000-000000000003"
	// The digest of "hello".
	hello = "sha256:2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"
)

func open(t *testing.T) (*Store, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, dir
}

func TestPathsStayBelowTheRoot(t *testing.T) {
	s, dir := open(t)
	outside := filepath.Join(filepath.Dir(dir), "outside")
	if err := os.Mkdir(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "..", "../outside", "ns_x/../..", "/etc", "ns_" + strings.Repeat(".", 36)} {
		key := domain.BlobKey{NamespaceID: domain.NamespaceID(bad), RepoID: repo, Digest: hello}
		if _, err := s.Open(t.Context(), key); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("namespace %q: %v", bad, err)
		}
		if err := s.DeleteRepository(t.Context(), ns, domain.ImageRepoID(bad)); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("repository %q: %v", bad, err)
		}
		if _, err := s.Append(t.Context(), domain.Upload{ID: bad, NamespaceID: ns, RepoID: repo}, strings.NewReader("x")); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("upload %q: %v", bad, err)
		}
	}
	if _, err := s.Open(t.Context(), domain.BlobKey{NamespaceID: ns, RepoID: repo, Digest: "sha256:../../x"}); !errors.Is(err, domain.ErrUnsupportedDigest) {
		t.Errorf("digest: %v", err)
	}
	// Not even by a link that someone put there.
	if err := os.Mkdir(filepath.Join(dir, "uploads"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "uploads", ns)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(t.Context(), domain.Upload{ID: up, NamespaceID: ns, RepoID: repo}, strings.NewReader("x")); err == nil {
		t.Error("followed a link out of the root")
	}
	if left, _ := os.ReadDir(outside); len(left) != 0 {
		t.Errorf("wrote outside: %v", left)
	}
}

func TestBytesPastTheOffsetDontCount(t *testing.T) {
	s, _ := open(t)
	u := domain.Upload{ID: up, NamespaceID: ns, RepoID: repo}
	// A crash came between writing and recording this.
	if _, err := s.Append(t.Context(), u, strings.NewReader("helXXXXXX")); err != nil {
		t.Fatal(err)
	}
	u.Offset = 3
	if _, err := s.Append(t.Context(), u, strings.NewReader("lo")); err != nil {
		t.Fatal(err)
	}
	u.Offset = 5
	key := domain.BlobKey{NamespaceID: ns, RepoID: repo, Digest: hello}
	if err := s.Commit(t.Context(), u, key); err != nil {
		t.Fatal(err)
	}
	f, err := s.Open(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	u.Offset = 100
	if _, err := s.Append(t.Context(), u, strings.NewReader("x")); err == nil {
		t.Error("went on with an upload whose bytes are gone")
	}
}
