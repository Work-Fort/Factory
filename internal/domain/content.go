// SPDX-License-Identifier: Apache-2.0

package domain

import (
	"encoding/json"
	"fmt"
	"time"
)

// The manifest media types that are taken.
const (
	MediaDockerManifest = "application/vnd.docker.distribution.manifest.v2+json"
	MediaDockerList     = "application/vnd.docker.distribution.manifest.list.v2+json"
	MediaOCIManifest    = "application/vnd.oci.image.manifest.v1+json"
	MediaOCIIndex       = "application/vnd.oci.image.index.v1+json"
)

// The media types of image configs.
const (
	MediaDockerConfig = "application/vnd.docker.container.image.v1+json"
	MediaOCIConfig    = "application/vnd.oci.image.config.v1+json"
)

// Blob is a blob's record in one repository.
type Blob struct {
	Digest Digest
	Size   int64
	// Generation goes up with every push, also over deletions, so that work on
	// an earlier push can't be taken for work on this one.
	Generation int64
	Remote     RemoteCopy
}

// RemoteSynced says that object storage has the blob, in whatever format.
func (b Blob) RemoteSynced() bool { return b.Remote.Format != RemoteNone }

// RemoteFormat is how object storage has a blob.
type RemoteFormat string

// The formats.
const (
	RemoteNone      RemoteFormat = ""      // not at all
	RemotePlain     RemoteFormat = "plain" // as it is
	RemoteEncrypted RemoteFormat = "enc"   // encrypted by a BlobCipher
)

// RemoteCopy is what object storage has of a blob, whatever the settings ask for
// now.
type RemoteCopy struct {
	Format RemoteFormat
	KeyID  string // of the key that an encrypted copy needs
	// Object tells the objects of a blob apart: "" is its plain path, and others
	// are never used twice.
	Object string
}

// Upload is a resumable blob upload. Offset is how much of it has arrived.
type Upload struct {
	ID          string
	NamespaceID NamespaceID
	RepoID      ImageRepoID
	Principal   string
	Offset      int64
	Remote      bool // its bytes wait in object storage, not on the disk
	Database    bool // its bytes wait in the database, not on the disk
}

// Descriptor names content by digest, as OCI and Docker do.
type Descriptor struct {
	MediaType    string            `json:"mediaType"`
	Digest       Digest            `json:"digest"`
	Size         int64             `json:"size"`
	URLs         []string          `json:"urls,omitempty"`
	ArtifactType string            `json:"artifactType,omitempty"`
	Annotations  map[string]string `json:"annotations,omitempty"`
	Platform     *PlatformSpec     `json:"platform,omitempty"`
}

// Manifest is a manifest as it was pushed, and what it refers to.
type Manifest struct {
	Digest       Digest
	MediaType    string
	Body         []byte
	ArtifactType string
	Annotations  map[string]string
	Subject      Digest       // "" without one
	Blobs        []Descriptor // that must be in the repository
	Manifests    []Descriptor // that must be in the repository
	CreatedAt    time.Time
	PushedBy     string
	Config       *ImageConfig // nil: not read, or not an image
}

// IsImage reports whether m is a single container image, whose config says what
// it runs on.
func (m *Manifest) IsImage() bool {
	return len(m.Blobs) > 0 && (m.Blobs[0].MediaType == MediaDockerConfig || m.Blobs[0].MediaType == MediaOCIConfig)
}

// ParseConfig reads an image config. What can't be read is left out, since a
// registry takes any config.
func ParseConfig(body []byte) *ImageConfig {
	var doc struct {
		PlatformSpec
		Config struct{ Labels map[string]string }
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return &ImageConfig{}
	}
	return &ImageConfig{doc.PlatformSpec, doc.Config.Labels}
}

// ParseManifest checks body, pushed as mediaType, and finds what it refers to.
func ParseManifest(digest Digest, mediaType string, body []byte) (*Manifest, error) {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s", ErrManifestInvalid, fmt.Sprintf(format, args...))
	}
	var doc struct {
		SchemaVersion int               `json:"schemaVersion"`
		MediaType     string            `json:"mediaType"`
		ArtifactType  string            `json:"artifactType"`
		Config        *Descriptor       `json:"config"`
		Layers        []Descriptor      `json:"layers"`
		Manifests     []Descriptor      `json:"manifests"`
		Subject       *Descriptor       `json:"subject"`
		Annotations   map[string]string `json:"annotations"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, bad("%v", err)
	}
	if doc.SchemaVersion != 2 {
		return nil, bad("schemaVersion must be 2")
	}
	if mediaType == "" {
		mediaType = doc.MediaType
	}
	if doc.MediaType != "" && doc.MediaType != mediaType {
		return nil, bad("pushed as %q but calls itself %q", mediaType, doc.MediaType)
	}
	m := &Manifest{Digest: digest, MediaType: mediaType, Body: body, ArtifactType: doc.ArtifactType, Annotations: doc.Annotations}
	switch mediaType {
	case MediaDockerManifest, MediaOCIManifest:
		if doc.Config == nil || doc.Manifests != nil {
			return nil, bad("an image manifest has a config and no manifests")
		}
		if m.ArtifactType == "" {
			m.ArtifactType = doc.Config.MediaType
		}
		m.Blobs = append(m.Blobs, *doc.Config)
		for _, l := range doc.Layers {
			// Foreign layers are fetched from their own URLs.
			if len(l.URLs) == 0 {
				m.Blobs = append(m.Blobs, l)
			}
		}
	case MediaDockerList, MediaOCIIndex:
		if doc.Config != nil || doc.Layers != nil {
			return nil, bad("an index has no config or layers")
		}
		m.Manifests = doc.Manifests
	default:
		return nil, bad("unsupported media type %q", mediaType)
	}
	all := append(append([]Descriptor{}, m.Blobs...), m.Manifests...)
	if doc.Subject != nil {
		m.Subject = doc.Subject.Digest
		all = append(all, *doc.Subject)
	}
	for _, d := range all {
		if _, err := ParseDigest(string(d.Digest)); err != nil {
			return nil, bad("%v", err)
		}
		if d.Size < 0 {
			return nil, bad("%s has a negative size", d.Digest)
		}
	}
	return m, nil
}
