// SPDX-License-Identifier: Apache-2.0

package domain

import (
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"fmt"
	"hash"
	"regexp"
	"strings"
	"time"
)

// Immutable IDs. Storage, grants and tokens are bound to these, never to a
// slug or name, which can be changed and used again.
type (
	FactoryID   string
	NamespaceID string
	ImageRepoID string
)

// Namespace groups image repositories. It has nothing to do with Git.
type Namespace struct {
	FactoryID  FactoryID
	ID         NamespaceID
	Slug       string
	ProjectID  string // of Hive; "" means only explicit grants to callers apply
	QuotaBytes int64  // 0: the default from Settings
	UsedBytes  int64
	CreatedAt  time.Time
}

// ImageRepository holds images under <namespace slug>/<name>.
type ImageRepository struct {
	FactoryID     FactoryID
	ID            ImageRepoID
	NamespaceID   NamespaceID
	NamespaceSlug string
	ProjectID     string // of the namespace
	Name          string
	QuotaBytes    int64 // 0: the default from Settings
	UsedBytes     int64
	CreatedAt     time.Time
}

// FullName is what clients call the repository.
func (r ImageRepository) FullName() string { return r.NamespaceSlug + "/" + r.Name }

const maxFullName = 255

var (
	component = `[a-z0-9]+(?:(?:\.|_|__|-+)[a-z0-9]+)*`
	slugRE    = regexp.MustCompile(`^` + component + `$`)
	nameRE    = regexp.MustCompile(`^` + component + `(?:/` + component + `)*$`)
	tagRE     = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9._-]{0,127}$`)
	digestRE  = regexp.MustCompile(`^(?:sha256:[a-f0-9]{64}|sha512:[a-f0-9]{128})$`)
)

// CheckSlug checks a namespace's slug.
func CheckSlug(slug string) error {
	if len(slug) > 63 || !slugRE.MatchString(slug) {
		return Invalid("slug", "%q is no path component of a repository name", slug)
	}
	return nil
}

// CheckRepoName checks a repository's name within its namespace.
func CheckRepoName(name string) error {
	if len(name) > maxFullName-64 || !nameRE.MatchString(name) {
		return Invalid("name", "%q is no repository name", name)
	}
	return nil
}

// SplitFullName splits <namespace slug>/<name>.
func SplitFullName(full string) (slug, name string, ok bool) {
	slug, name, _ = strings.Cut(full, "/")
	return slug, name, CheckSlug(slug) == nil && CheckRepoName(name) == nil
}

// ValidTag reports whether tag is a well-formed tag.
func ValidTag(tag string) bool { return tagRE.MatchString(tag) }

// Digest is a checked "sha256:<hex>" or "sha512:<hex>".
type Digest string

// ParseDigest checks s.
func ParseDigest(s string) (Digest, error) {
	if !digestRE.MatchString(s) {
		return "", fmt.Errorf("%w: %q", ErrUnsupportedDigest, s)
	}
	return Digest(s), nil
}

// Algorithm is the part before the hash.
func (d Digest) Algorithm() string {
	algorithm, _, _ := strings.Cut(string(d), ":")
	return algorithm
}

// Hex is the hash.
func (d Digest) Hex() string {
	_, hash, _ := strings.Cut(string(d), ":")
	return hash
}

// Hash returns a new hash of d's algorithm.
func (d Digest) Hash() hash.Hash {
	if d.Algorithm() == "sha512" {
		return sha512.New()
	}
	return sha256.New()
}

// Fits reports whether h, one of d.Hash that has read the content, matches d.
func (d Digest) Fits(h hash.Hash) bool { return hex.EncodeToString(h.Sum(nil)) == d.Hex() }

// Settings are the runtime settings, kept in the database.
type Settings struct {
	MaxManifestBytes       int64
	MaxBlobBytes           int64
	RepositoryQuotaBytes   int64 // 0: no limit of its own
	NamespaceQuotaBytes    int64 // 0: no limit of its own
	GlobalQuotaBytes       int64
	MaxConcurrentTransfers int
	TokenTTL               time.Duration
	SignedURLTTL           time.Duration
	UploadTTL              time.Duration
	GCGrace                time.Duration
}

const gib = 1 << 30

// DefaultSettings are those of a new database.
func DefaultSettings() Settings {
	return Settings{
		MaxManifestBytes: 4 << 20, MaxBlobBytes: 10 * gib,
		NamespaceQuotaBytes: 100 * gib, GlobalQuotaBytes: 500 * gib, MaxConcurrentTransfers: 64,
		TokenTTL: 5 * time.Minute, SignedURLTTL: 5 * time.Minute,
		UploadTTL: 24 * time.Hour, GCGrace: 24 * time.Hour,
	}
}

// Check refuses settings that would break the service or its limits.
func (s Settings) Check() error {
	bad := func(what string) error { return fmt.Errorf("%w setting: %s", ErrInvalid, what) }
	switch {
	case s.MaxManifestBytes < 1<<10 || s.MaxManifestBytes > 32<<20:
		return bad("max_manifest_bytes must be between 1 KiB and 32 MiB")
	case s.MaxBlobBytes < 1:
		return bad("max_blob_bytes must be positive")
	case s.RepositoryQuotaBytes < 0 || s.NamespaceQuotaBytes < 0:
		return bad("quotas can't be negative")
	case s.GlobalQuotaBytes < 1:
		return bad("global_quota_bytes must be positive")
	case s.MaxConcurrentTransfers < 1:
		return bad("max_concurrent_transfers must be positive")
	case s.TokenTTL < time.Minute || s.TokenTTL > time.Hour:
		return bad("token_ttl_seconds must be between a minute and an hour")
	case s.SignedURLTTL < 10*time.Second || s.SignedURLTTL > time.Hour:
		return bad("signed_url_ttl_seconds must be between 10 seconds and an hour")
	case s.UploadTTL < time.Minute || s.GCGrace < time.Minute:
		return bad("upload_ttl_seconds and gc_grace_seconds must be at least a minute")
	}
	return nil
}
