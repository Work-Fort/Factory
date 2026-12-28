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

// Idempotency lets a create be repeated safely: the same request with the same
// key gets the original answer, whatever happened to the resource since. A key
// counts per caller and route. Without a Key it is off.
type Idempotency struct {
	Caller string
	Route  string // with the IDs in its path
	Key    string
}

// NamespaceStore keeps namespaces. A create fails with ErrConflict when the
// slug is taken.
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
	// DeleteRepository deletes its content records and grants too. It refuses with
	// ErrInUse while a pin or an immutable tag protects something in it.
	DeleteRepository(ctx context.Context, id ImageRepoID) error
}

// RepositoryResolver finds a repository by its current name.
type RepositoryResolver interface {
	ResolveRepository(ctx context.Context, slug, name string) (ImageRepository, error)
}

// GrantStore keeps grants. No two of them overlap: a create that would make
// them fails with ErrConflict.
type GrantStore interface {
	CreateGrant(ctx context.Context, g Grant) (Grant, error)
	// ReplaceGrant creates g and deletes the grant old in one step. It fails with
	// ErrInvalid unless g replaces old.
	ReplaceGrant(ctx context.Context, old string, g Grant) (Grant, error)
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
	// SaveSettings also does what a new storage mode needs, in the same step. It
	// queues blobs that object storage lacks for StorageDual, and refuses
	// StorageS3 with ErrInUse while there are any.
	SaveSettings(ctx context.Context, s Settings) error
}

// UploadStore keeps where uploads stand. Bytes of uploads count as used.
type UploadStore interface {
	CreateUpload(ctx context.Context, u Upload) (Upload, error)
	Upload(ctx context.Context, repo ImageRepoID, id string) (Upload, error)
	// AdvanceUpload moves the offset, or fails with ErrQuotaExceeded.
	AdvanceUpload(ctx context.Context, id string, from, to int64) error
	DeleteUpload(ctx context.Context, id string) error
	// FinishUpload turns the upload into a blob of its repository, of a new
	// generation. Its bytes must be durable. With StorageDual it queues the
	// replication in the same step.
	FinishUpload(ctx context.Context, u Upload, d Digest) error
	// StaleUploads returns uploads that nothing has arrived for since before.
	StaleUploads(ctx context.Context, before time.Time) ([]Upload, error)
}

// BlobStore keeps which blobs a repository has.
type BlobStore interface {
	Blob(ctx context.Context, repo ImageRepoID, d Digest) (Blob, error)
	// TouchBlob makes a blob count as pushed now.
	TouchBlob(ctx context.Context, repo ImageRepoID, d Digest) error
	// DeleteBlob refuses with ErrInUse while a manifest refers to it, or with
	// ErrProtected if that manifest is protected. It leaves a BlobRemoval.
	DeleteBlob(ctx context.Context, repo ImageRepoID, d Digest) error
	// UnusedBlobs returns blobs that no manifest refers to, last pushed before.
	UnusedBlobs(ctx context.Context, repo ImageRepoID, before time.Time) ([]Blob, error)
}

// ManifestStore keeps manifests and tags. It refuses with ErrProtected to move
// or delete an immutable tag, and to delete a manifest that is reachable from
// one or from a pin.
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

// PinStore keeps pins. A pin is only made or moved to a manifest whose whole
// graph is there: else it fails with ErrManifestNotFound or
// ErrManifestIncomplete. A change that expects another revision than the
// current one fails with a StaleRevisionError.
//
// Changes fail with ErrForbidden if by doesn't own the pin, or its grant is gone.
// That is checked in the same step as the change, and before the revision and
// the idempotency key, about which such a caller learns nothing.
type PinStore interface {
	CreatePin(ctx context.Context, p Pin, idem Idempotency, by PinAuthority) (Pin, error)
	// UpdatePin replaces digest, kind and note, and the owner scope unless owner
	// is nil.
	UpdatePin(ctx context.Context, p Pin, owner *string, expected int64, by PinAuthority) (Pin, error)
	DeletePin(ctx context.Context, repo ImageRepoID, name string, expected int64, by PinAuthority) error
	Pins(ctx context.Context, repo ImageRepoID) ([]Pin, error)
}

// TagPolicyStore keeps tag policies, with revisions as in PinStore.
type TagPolicyStore interface {
	TagPolicy(ctx context.Context, repo ImageRepoID) (TagPolicy, error)
	SetTagPolicy(ctx context.Context, repo ImageRepoID, patterns []string, expected int64) (TagPolicy, error)
}

// ImageStore shows the manifests of a repository with their tags and pins.
type ImageStore interface {
	Image(ctx context.Context, repo ImageRepoID, d Digest) (Image, error)
	// Images returns up to limit images after a place, the last pushed first.
	// Children of an index are left out, unless they have a tag or pin.
	Images(ctx context.Context, repo ImageRepoID, after *ImageCursor, limit int) ([]Image, error)
}

// BlobRemoval is a deleted blob whose bytes may still be there.
type BlobRemoval struct {
	BlobKey
	Size int64
}

// GarbageStore finds and forgets what nothing needs in any repository.
type GarbageStore interface {
	// Garbage counts what no tag, pin or manifest pushed since before leads to.
	// With sweep it deletes the records in the same step, and leaves a
	// BlobRemoval for each blob. All or nothing happens.
	Garbage(ctx context.Context, before time.Time, sweep bool) (Garbage, error)
	BlobRemovals(ctx context.Context) ([]BlobRemoval, error)
	// BlobRemovalPending says whether the bytes are still to be deleted. A blob
	// that was pushed again is no longer removed.
	BlobRemovalPending(ctx context.Context, key BlobKey) (bool, error)
	BlobRemovalDone(ctx context.Context, key BlobKey) error
}

// BlobKey says where a blob's bytes are, by immutable IDs only.
type BlobKey struct {
	NamespaceID NamespaceID
	RepoID      ImageRepoID
	Digest      Digest
}

// Replication is a blob that object storage doesn't have yet.
type Replication struct {
	BlobKey
	Size       int64
	Generation int64
	Attempts   int // that failed
}

// Backlog is what waits to be replicated.
type Backlog struct {
	Blobs  int64
	Bytes  int64
	Oldest time.Time // since when the first of them waits; zero without any
}

// ReplicationStore keeps which blobs are still to be copied to object storage.
type ReplicationStore interface {
	// StartStorage chooses first as the storage mode of a database that has none
	// yet, and queues what StorageDual lacks in object storage. Blobs that were
	// there before StorageS3 was chosen this way count as being there.
	StartStorage(ctx context.Context, first StorageMode) (StorageMode, error)
	// Replications returns up to limit that are due, the oldest first.
	Replications(ctx context.Context, due time.Time, limit int) ([]Replication, error)
	// MarkBlobReplicated fails with ErrFenced unless the blob is still there at
	// that generation.
	MarkBlobReplicated(ctx context.Context, key BlobKey, generation int64) error
	// ReplicationFailed puts off the next attempt.
	ReplicationFailed(ctx context.Context, r Replication, next time.Time, cause string) error
	Backlog(ctx context.Context) (Backlog, error)
}

// UploadStaging holds the bytes of uploads until they are complete.
type UploadStaging interface {
	// Append writes r at offset, dropping whatever lay beyond it. It fails with
	// fs.ErrNotExist, and reads nothing, if the bytes before that are gone.
	Append(ctx context.Context, u Upload, r io.Reader) (int64, error)
	Discard(ctx context.Context, u Upload) error
}

// BlobContent holds the bytes of blobs.
type BlobContent interface {
	// Commit moves a complete upload to key, or fails with ErrDigestMismatch. The
	// bytes are durable then. It may be repeated.
	Commit(ctx context.Context, u Upload, key BlobKey) error
	Copy(ctx context.Context, from, to BlobKey) error
	// Read returns a small blob, or fails with ErrTooLarge.
	Read(ctx context.Context, key BlobKey, limit int64) ([]byte, error)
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

// StagedBlob is a checked blob that nobody can read yet.
type StagedBlob interface {
	Publish() error // makes it durable at its key
	Discard() error
}

// LocalContent is the local disk.
type LocalContent interface {
	BlobContent
	BlobOpener // fails with fs.ErrNotExist, as Read and Copy do
	// Stage writes r aside. It fails with ErrDigestMismatch unless r is all of
	// the blob and nothing else.
	Stage(ctx context.Context, key BlobKey, size int64, r io.Reader) (StagedBlob, error)
	// Walk calls fn for each blob, with the time that its bytes were written.
	Walk(ctx context.Context, fn func(key BlobKey, written time.Time) error) error
}

// RemoteContent is object storage.
type RemoteContent interface {
	BlobContent
	BlobSigner
	// Put stores size bytes of r. When it returns early, it sends no more.
	Put(ctx context.Context, key BlobKey, size int64, r io.Reader) error
	// Get fails with ErrNotFound if the object is not there.
	Get(ctx context.Context, key BlobKey) (io.ReadCloser, error)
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
