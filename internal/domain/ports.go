// SPDX-License-Identifier: Apache-2.0

package domain

import (
	"context"
	"io"
	"time"
)

// Pinger says whether the database answers.
type Pinger interface {
	Ping(ctx context.Context) error
}

// Idempotency lets a create be repeated safely. Without a Key it is off.
type Idempotency struct {
	Caller string
	Key    string
}

// NamespaceStore keeps namespaces. A create fails with ErrConflict when the
// slug is taken; repeating one with its idempotency key returns the original.
type NamespaceStore interface {
	CreateNamespace(ctx context.Context, n Namespace, idem Idempotency) (Namespace, error)
	Namespace(ctx context.Context, id NamespaceID) (Namespace, error)
	Namespaces(ctx context.Context) ([]Namespace, error)
	UpdateNamespace(ctx context.Context, id NamespaceID, slug *string, quota *int64) (Namespace, error)
	// DeleteNamespace refuses with ErrInUse while there are repositories.
	DeleteNamespace(ctx context.Context, id NamespaceID) error
}

// RepositoryStore keeps image repositories.
type RepositoryStore interface {
	CreateRepository(ctx context.Context, r ImageRepository, idem Idempotency) (ImageRepository, error)
	Repository(ctx context.Context, id ImageRepoID) (ImageRepository, error)
	Repositories(ctx context.Context, ns NamespaceID) ([]ImageRepository, error)
	UpdateRepository(ctx context.Context, id ImageRepoID, name *string, quota *int64) (ImageRepository, error)
	// DeleteRepository deletes its content records and grants too.
	DeleteRepository(ctx context.Context, id ImageRepoID) error
}

// RepositoryResolver finds a repository by its current name.
type RepositoryResolver interface {
	ResolveRepository(ctx context.Context, slug, name string) (ImageRepository, error)
}

// GrantStore keeps grants.
type GrantStore interface {
	CreateGrant(ctx context.Context, g Grant) (Grant, error)
	Grant(ctx context.Context, id string) (Grant, error)
	Grants(ctx context.Context) ([]Grant, error)
	DeleteGrant(ctx context.Context, id string) error
}

// GrantReader finds the grants of the principals given.
type GrantReader interface {
	GrantsOf(ctx context.Context, principals []Principal) ([]Grant, error)
}

// ProjectDirectory names the Hive projects whose member p is.
type ProjectDirectory interface {
	ProjectsOf(p Principal) []string
}

// KeyStore keeps API keys by the SHA-256 of the key.
type KeyStore interface {
	CreateKey(ctx context.Context, k APIKey, hash string) (APIKey, error)
	Keys(ctx context.Context) ([]APIKey, error)
	DeleteKey(ctx context.Context, id string) error
}

// KeyFinder finds a key's record by the SHA-256 of the key.
type KeyFinder interface {
	KeyByHash(ctx context.Context, hash string) (APIKey, error)
}

// SettingsReader reads the runtime settings.
type SettingsReader interface {
	Settings(ctx context.Context) (Settings, error)
}

// SettingsStore also changes them.
type SettingsStore interface {
	SettingsReader
	SaveSettings(ctx context.Context, s Settings) error
}

// UploadStore keeps where uploads stand. Bytes of uploads count as used.
type UploadStore interface {
	CreateUpload(ctx context.Context, u Upload) (Upload, error)
	Upload(ctx context.Context, repo ImageRepoID, id string) (Upload, error)
	// AdvanceUpload moves the offset, or fails with ErrQuotaExceeded.
	AdvanceUpload(ctx context.Context, id string, from, to int64) error
	DeleteUpload(ctx context.Context, id string) error
	// FinishUpload turns the upload into a blob of its repository.
	FinishUpload(ctx context.Context, u Upload, d Digest) error
	// StaleUploads returns uploads that nothing has arrived for since before.
	StaleUploads(ctx context.Context, before time.Time) ([]Upload, error)
}

// BlobStore keeps which blobs a repository has.
type BlobStore interface {
	Blob(ctx context.Context, repo ImageRepoID, d Digest) (Blob, error)
	// AddBlob records a mounted blob, or fails with ErrQuotaExceeded.
	AddBlob(ctx context.Context, repo ImageRepoID, b Blob) error
	// DeleteBlob refuses with ErrInUse while a manifest refers to it.
	DeleteBlob(ctx context.Context, repo ImageRepoID, d Digest) error
	// UnusedBlobs returns blobs that no manifest refers to, last pushed before.
	UnusedBlobs(ctx context.Context, repo ImageRepoID, before time.Time) ([]Blob, error)
}

// ManifestStore keeps manifests and tags.
type ManifestStore interface {
	// PutManifest stores m, and points tag at it unless that is "". It fails with
	// ErrManifestBlobUnknown when content is missing, or ErrQuotaExceeded.
	PutManifest(ctx context.Context, repo ImageRepoID, m *Manifest, tag string) error
	Manifest(ctx context.Context, repo ImageRepoID, d Digest) (*Manifest, error)
	ManifestByTag(ctx context.Context, repo ImageRepoID, tag string) (*Manifest, error)
	DeleteManifest(ctx context.Context, repo ImageRepoID, d Digest) error
	DeleteTag(ctx context.Context, repo ImageRepoID, tag string) error
	// Tags returns up to limit tags after last, in byte order.
	Tags(ctx context.Context, repo ImageRepoID, last string, limit int) ([]string, error)
	Referrers(ctx context.Context, repo ImageRepoID, subject Digest) ([]*Manifest, error)
}

// Removal is a deleted repository whose stored bytes may still be there.
type Removal struct {
	NamespaceID NamespaceID
	RepoID      ImageRepoID
}

// RemovalStore keeps the removals that DeleteRepository leaves, so that a crash
// between the two doesn't leak storage.
type RemovalStore interface {
	Removals(ctx context.Context) ([]Removal, error)
	RemovalDone(ctx context.Context, repo ImageRepoID) error
}

// BlobKey says where a blob's bytes are, by immutable IDs only.
type BlobKey struct {
	NamespaceID NamespaceID
	RepoID      ImageRepoID
	Digest      Digest
}

// UploadStaging holds the bytes of uploads until they are complete.
type UploadStaging interface {
	// Append writes r at offset, dropping whatever lay beyond it.
	Append(ctx context.Context, u Upload, r io.Reader) (int64, error)
	Discard(ctx context.Context, u Upload) error
}

// BlobContent holds the bytes of blobs.
type BlobContent interface {
	// Commit moves a complete upload to key, or fails with ErrDigestMismatch.
	Commit(ctx context.Context, u Upload, key BlobKey) error
	Copy(ctx context.Context, from, to BlobKey) error
	Delete(ctx context.Context, key BlobKey) error
	DeleteRepository(ctx context.Context, ns NamespaceID, repo ImageRepoID) error
}

// BlobOpener reads blobs that Factory serves itself, from local storage.
type BlobOpener interface {
	Open(ctx context.Context, key BlobKey) (io.ReadSeekCloser, error)
}

// BlobSigner signs links by which clients download from the storage directly.
type BlobSigner interface {
	SignedURL(ctx context.Context, key BlobKey, ttl time.Duration) (string, error)
}

// TokenVerifier checks an OIDC token and names its bearer.
type TokenVerifier interface {
	Verify(token string) (Principal, error)
}

// Action is what a registry token allows on a repository.
type Action string

// The actions of the Docker token protocol.
const (
	ActionPull   Action = "pull"
	ActionPush   Action = "push"
	ActionDelete Action = "delete"
)

// Access is what a registry token allows on one repository, as it was when the
// token was made. The IDs decide; the name is only for the client.
type Access struct {
	NamespaceID NamespaceID
	RepoID      ImageRepoID
	Name        string
	Actions     []Action
}

// RegistryClaims are the contents of a registry token.
type RegistryClaims struct {
	Principal Principal
	Access    []Access
	IssuedAt  time.Time
	ExpiresAt time.Time
}

// RegistryTokens makes and checks registry tokens, which are good for nothing
// but /v2/.
type RegistryTokens interface {
	Mint(c RegistryClaims) (string, error)
	Check(token string) (RegistryClaims, error)
}
