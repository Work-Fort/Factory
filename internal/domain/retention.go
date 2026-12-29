// SPDX-License-Identifier: Apache-2.0

package domain

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// PinKind says why an image is kept. Every kind protects in the same way.
type PinKind string

// The kinds of pins.
const (
	PinDeployed PinKind = "deployed" // runs now
	PinRollback PinKind = "rollback" // kept to go back to
	PinRelease  PinKind = "release"  // a release that is kept
)

// Pin keeps one manifest, and everything reachable from it, until the pin is
// moved or deleted. The revisions of a name only go up, also over deletions.
type Pin struct {
	RepoID    ImageRepoID
	Name      string
	Digest    Digest
	Kind      PinKind
	Note      string
	Revision  int64
	CreatedAt time.Time
	UpdatedAt time.Time
	UpdatedBy string
	// OwnerScope is the PinPrefix of the grants that may change the pin. Without
	// one only admins may, whatever the name of the pin.
	OwnerScope string
}

const maxNote = 4 << 10

var (
	pinRE     = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}$`)
	patternRE = regexp.MustCompile(`^[A-Za-z0-9_.*-]{1,128}$`)
)

// Check checks what a caller says about a pin.
func (p Pin) Check() error {
	switch {
	case !pinRE.MatchString(p.Name):
		return Invalid("pin_name", "want 1 to 128 of a-z, 0-9, '.', '_' and '-', starting with a letter or digit")
	case !digestRE.MatchString(string(p.Digest)):
		return Invalid("digest", "want the digest of a manifest, not a tag")
	case p.Kind != PinDeployed && p.Kind != PinRollback && p.Kind != PinRelease:
		return Invalid("kind", "missing or unknown")
	case len(p.Note) > maxNote || strings.ContainsRune(p.Note, 0):
		return Invalid("note", "want text of up to %d bytes", maxNote)
	}
	return nil
}

// TagPolicy says which tags of a repository can't be moved or deleted. One that
// was never set has revision 1 and no patterns.
type TagPolicy struct {
	RepoID    ImageRepoID
	Patterns  []string
	Revision  int64
	UpdatedAt time.Time // zero: never set
}

const maxPatterns = 100

// CheckPatterns checks the patterns of a tag policy.
func CheckPatterns(patterns []string) error {
	if len(patterns) > maxPatterns {
		return Invalid("immutable_patterns", "more than %d", maxPatterns)
	}
	for _, p := range patterns {
		if !patternRE.MatchString(p) {
			return Invalid("immutable_patterns", "%q can't match a tag", p)
		}
	}
	return nil
}

// Protects reports whether tag is immutable.
func (p TagPolicy) Protects(tag string) bool {
	for _, pattern := range p.Patterns {
		if matches(pattern, tag) {
			return true
		}
	}
	return false
}

// matches reports whether pattern fits all of tag. "*" is any characters, also
// none.
func matches(pattern, tag string) bool {
	parts := strings.Split(pattern, "*")
	last := len(parts) - 1
	if last == 0 {
		return pattern == tag
	}
	rest, ok := strings.CutPrefix(tag, parts[0])
	if !ok {
		return false
	}
	for _, part := range parts[1:last] {
		_, after, found := strings.Cut(rest, part)
		if !found {
			return false
		}
		rest = after
	}
	return strings.HasSuffix(rest, parts[last])
}

// Tag is a tag and what is known about it.
type Tag struct {
	Name      string
	Protected bool      // by the tag policy, now
	UpdatedAt time.Time // when it was last pointed to a manifest
	PushedBy  string
}

// Platform is a child of an index, or the platform of a single image.
type Platform struct {
	Digest    Digest
	MediaType string
	Size      int64 // of everything reachable from it
	PlatformSpec
}

// PlatformSpec is what an image runs on, as OCI has it.
type PlatformSpec struct {
	OS           string `json:"os,omitempty"`
	Architecture string `json:"architecture,omitempty"`
	Variant      string `json:"variant,omitempty"`
}

// ImageConfig is what an image's config says about it. Its client wrote that.
type ImageConfig struct {
	PlatformSpec
	Labels map[string]string `json:"labels,omitempty"`
}

// Image is a manifest or index with what a repository knows about it.
type Image struct {
	*Manifest
	Size      int64 // of everything reachable from it, each blob once
	Tags      []Tag
	Pins      []Pin
	Platforms []Platform
	// ImportRef and ImportDigest are what a client said about where it copied the
	// image from. Nobody checked them.
	ImportRef    string
	ImportDigest string
}

// ImageCursor is a place in a list of images, the last pushed first.
type ImageCursor struct {
	CreatedAt time.Time
	Digest    Digest
}

// How a client records an import without changing the digest of the image: an
// artifact of this type whose subject is the image, with these annotations.
const (
	ArtifactImport         = "application/vnd.workfort.import.v1+json"
	AnnotationImportRef    = "dev.workfort.import.source.ref"
	AnnotationImportDigest = "dev.workfort.import.source.digest"
)

// Garbage is what a collection of the whole service found. Blobs count once in
// each repository that has them, as its storage and quota do.
type Garbage struct {
	Manifests     int64
	ManifestBytes int64
	Blobs         int64
	BlobBytes     int64
	PinnedDigests int64
	ProtectedTags int64
}

// Invalid returns an ErrInvalid that names the field of the request.
func Invalid(field, format string, args ...any) error {
	return &FieldError{field, fmt.Sprintf(format, args...)}
}

// FieldError is an ErrInvalid about one field of a request.
type FieldError struct{ Field, Problem string }

func (e *FieldError) Error() string { return "invalid " + e.Field + ": " + e.Problem }

// Is makes it an ErrInvalid.
func (e *FieldError) Is(target error) bool { return target == ErrInvalid }

// StaleRevisionError says that a change was based on an old revision.
type StaleRevisionError struct{ Current int64 }

func (e *StaleRevisionError) Error() string {
	return fmt.Sprintf("the revision is %d now: read again and decide again", e.Current)
}

// StaleError says that something no longer holds that a change was based on, and
// names the field of the request that says it.
type StaleError struct {
	Field, Problem string
	Current        int64 // the revision, if it is about one
}

func (e *StaleError) Error() string { return e.Problem }
