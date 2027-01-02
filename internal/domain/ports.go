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
	// queues blobs that object storage lacks for StorageDual, and with
	// EncryptRemoteBlobs also those that it has in plain. Without, it takes back
	// what was still to be encrypted, and leaves encrypted copies as they are. It
	// refuses StorageS3 with ErrInUse while object storage lacks a blob, or has it
	// encrypted. It also refuses with ErrInUse to change to StorageDB, or from
	// it, while there are blobs: their bytes would stay where nobody looks.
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
	// replication in the same step. A copy that object storage has of the same
	// blob stays on record until then.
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

// RetentionStore keeps the rules by which tags and manifests are deleted, and does
// so. Everything about one repository is read and changed in one step.
//
// grace is the time since when pushes are too recent for their manifests to be
// deleted.
type RetentionStore interface {
	RetentionDefault(ctx context.Context) (RetentionDefault, error)
	// SetRetentionDefault fails with a StaleRevisionError as in PinStore.
	SetRetentionDefault(ctx context.Context, rule RetentionRule, expected int64) (RetentionDefault, error)
	RetentionPolicy(ctx context.Context, repo ImageRepoID) (RetentionPolicy, error)
	// SetRetentionPolicy goes back to the default without custom, and only if that
	// is still at the revision expectedDefault. It fails with a StaleError.
	SetRetentionPolicy(ctx context.Context, repo ImageRepoID, custom *RetentionRule, expected, expectedDefault int64) (RetentionPolicy, error)

	// PreviewRetention keeps what rule would delete at the time asOf, or the
	// effective rule without one, until expires.
	PreviewRetention(ctx context.Context, repo ImageRepoID, caller string, rule *RetentionRule, asOf, grace, expires time.Time) (RetentionSnapshot, error)
	// RetentionSnapshot fails with ErrNotFound if it was dropped.
	RetentionSnapshot(ctx context.Context, repo ImageRepoID, caller, id string) (RetentionSnapshot, error)
	// ApplyRetention deletes what is left of a snapshot, or nothing: it fails with
	// a StaleError if a part of it no longer qualifies or it has expired at now, and
	// with ErrForbidden if none of the grants is there any more. Blobs stay for
	// garbage collection.
	ApplyRetention(ctx context.Context, repo ImageRepoID, id string, idem Idempotency, grants []string, now, grace time.Time) (RetentionOutcome, error)

	// AutomaticRetention names the repositories whose effective rule is enabled.
	AutomaticRetention(ctx context.Context) ([]ImageRepository, error)
	// PruneRepository deletes up to limit tags and limit manifests by the effective
	// rule, or nothing if that isn't enabled.
	PruneRepository(ctx context.Context, repo ImageRepoID, now, grace time.Time, limit int) (PrunedBatch, error)

	// RepositoryUse looks at other repositories only for effects.
	RepositoryUse(ctx context.Context, repo ImageRepoID, now, grace time.Time, effects bool) (RepositoryUse, error)
	StorageUse(ctx context.Context) (StorageUse, error)
	// Reclaimable estimates what the effective rule and then a garbage collection
	// would free in each repository alone. Those without a criterion are left out.
	Reclaimable(ctx context.Context, repos []ImageRepoID, now, grace time.Time) (map[ImageRepoID]int64, error)
}

// ImageStore shows the manifests of a repository with their tags and pins.
type ImageStore interface {
	Image(ctx context.Context, repo ImageRepoID, d Digest) (Image, error)
	// Images returns up to limit images after a place, the last pushed first.
	// Children of an index are left out, unless they have a tag or pin.
	Images(ctx context.Context, repo ImageRepoID, search string, after *ImageCursor, limit int) ([]Image, error)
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
	// BlobRemovalDone also forgets its ObjectRemovals.
	BlobRemovalDone(ctx context.Context, key BlobKey) error
	// RemovedObjects names what object storage may have of a blob that is to be
	// removed, besides its plain path.
	RemovedObjects(ctx context.Context, key BlobKey) ([]string, error)

	// ObjectRemovals are the objects that nothing needs, of all blobs.
	ObjectRemovals(ctx context.Context) ([]ObjectRemoval, error)
	// ObjectRemovalsOf are those of one blob.
	ObjectRemovalsOf(ctx context.Context, key BlobKey) ([]ObjectRemoval, error)
	ObjectRemovalPending(ctx context.Context, key RemoteKey) (bool, error)
	ObjectRemovalDone(ctx context.Context, key RemoteKey) error
	ObjectRemovalFailed(ctx context.Context, key RemoteKey, cause string) error
}

// ObjectRemoval is an object that is to be deleted though its blob may live on:
// another copy took its place, or its upload was never recorded as done.
type ObjectRemoval struct {
	RemoteKey
	Format RemoteFormat
}

// BlobKey says where a blob's bytes are, by immutable IDs only.
type BlobKey struct {
	NamespaceID NamespaceID
	RepoID      ImageRepoID
	Digest      Digest
}

// RemoteKey names one object of a blob in object storage.
type RemoteKey struct {
	BlobKey
	Object string // as in RemoteCopy
}

// Replication is a blob that object storage doesn't have yet, or not as Target.
type Replication struct {
	BlobKey
	Size       int64
	Generation int64
	Target     RemoteFormat
	Attempts   int // that failed
}

// Amount is a number of blobs and their size.
type Amount struct{ Blobs, Bytes int64 }

// Holdings are the live blobs, by what object storage really has of them.
type Holdings struct {
	Total, Encrypted, Plain, Unsynced Amount
	// PlainRemovals are the plain objects that are still to be deleted, and
	// FailedPlainRemovals those of them where that failed.
	PlainRemovals, FailedPlainRemovals int64
}

// StoredBlob is a blob that object storage has.
type StoredBlob struct {
	BlobKey
	Size       int64
	Generation int64
}

// Backlog is what waits to be replicated.
type Backlog struct {
	Blobs  int64
	Bytes  int64
	Oldest time.Time // since when the first of them waits; zero without any
	// Encrypt counts those to be encrypted, Decrypt the encrypted ones that are to
	// become plain, and Failed those whose last attempt failed.
	Encrypt, Decrypt, Failed int64
}

// ReplicationStore keeps which blobs are still to be copied to object storage.
type ReplicationStore interface {
	// StartStorage chooses first as the storage mode of a database that has none
	// yet, and queues what StorageDual lacks in object storage. Blobs that were
	// there before StorageS3 was chosen this way count as being there.
	StartStorage(ctx context.Context, first StorageMode) (StorageMode, error)
	// Replications returns up to limit that are due, the oldest first.
	Replications(ctx context.Context, due time.Time, limit int) ([]Replication, error)
	// BeginReplication chooses the object for an attempt, and records that it may
	// exist from now on. It fails with ErrFenced if the blob is no longer there at
	// that generation, and with ErrNotFound if it no longer waits for that target.
	BeginReplication(ctx context.Context, r Replication, keyID string) (RemoteCopy, error)
	// MarkBlobReplicated puts to in the place of the copy that is on record, and
	// leaves an ObjectRemoval for that one. It fails with ErrFenced unless the blob
	// is still there at that generation and waits for a copy of that format.
	MarkBlobReplicated(ctx context.Context, key BlobKey, generation int64, to RemoteCopy) error
	// ReplicationFailed puts off the next attempt.
	ReplicationFailed(ctx context.Context, r Replication, next time.Time, cause string) error
	Backlog(ctx context.Context) (Backlog, error)
	Holdings(ctx context.Context) (Holdings, error)
	// RemoteKeyIDs names the keys that the encrypted copies of live blobs need.
	RemoteKeyIDs(ctx context.Context) ([]string, error)
	// QueueDecryption queues every encrypted copy to be replaced by a plain one,
	// and says how many wait for that. It fails with ErrInUse unless the mode is
	// StorageDual without EncryptRemoteBlobs.
	QueueDecryption(ctx context.Context) (Amount, error)
	// StoredBlobs returns the live blobs that object storage has.
	StoredBlobs(ctx context.Context) ([]StoredBlob, error)
}

// BlobCipher encrypts blobs for object storage. What it makes can only be read
// back as the same blob of the same repository and factory.
type BlobCipher interface {
	ActiveKeyID() string // of the key that Encrypt uses
	HasKey(id string) bool
	// Encrypt returns the encrypted form of a blob of size bytes, and its size.
	// Reading it fails unless plaintext has exactly size bytes.
	Encrypt(key BlobKey, size int64, plaintext io.Reader) (io.Reader, int64, error)
	// Decrypt undoes that. It, or reading, fails with ErrCiphertext when anything
	// was changed. Who reads must check the digest too.
	Decrypt(key BlobKey, keyID string, ciphertext io.Reader) (io.Reader, error)
}

// UploadStaging holds the bytes of uploads until they are complete.
type UploadStaging interface {
	// Append writes r at offset, dropping whatever lay beyond it. It fails with
	// fs.ErrNotExist, and reads nothing, if the bytes before that are gone.
	Append(ctx context.Context, u Upload, r io.Reader) (int64, error)
	Discard(ctx context.Context, u Upload) error
}

// RemoteStaging holds the bytes of the uploads that are Remote.
type RemoteStaging interface {
	UploadStaging
	// OpenUpload reads all of an upload, or fails with fs.ErrNotExist if a part of
	// it is gone.
	OpenUpload(ctx context.Context, u Upload) (io.ReadCloser, error)
}

// BlobCommitter turns uploads into blobs.
type BlobCommitter interface {
	// Commit moves a complete upload to key, or fails with ErrDigestMismatch. The
	// bytes are durable then. It may be repeated. In object storage the blob is at
	// its plain path then.
	Commit(ctx context.Context, u Upload, key BlobKey) error
}

// BlobContent holds the bytes of blobs on the disk or in the database.
type BlobContent interface {
	BlobCommitter
	Copy(ctx context.Context, from, to BlobKey) error
	// Read returns a small blob, or fails with ErrTooLarge.
	Read(ctx context.Context, key BlobKey, limit int64) ([]byte, error)
	Delete(ctx context.Context, key BlobKey) error
	DeleteRepository(ctx context.Context, ns NamespaceID, repo ImageRepoID) error
}

// BlobOpener reads blobs that Factory serves itself.
type BlobOpener interface {
	Open(ctx context.Context, key BlobKey) (io.ReadSeekCloser, error)
}

// BlobSigner signs links by which clients download from the storage directly.
type BlobSigner interface {
	SignedURL(ctx context.Context, key RemoteKey, ttl time.Duration) (string, error)
}

// StagedBlob is a checked blob that nobody can read yet.
type StagedBlob interface {
	Publish() error // makes it durable at its key
	Discard() error
}

// ServedContent is storage from which Factory serves blobs itself.
type ServedContent interface {
	BlobContent
	BlobOpener // fails with fs.ErrNotExist, as Read and Copy do
	// Walk calls fn for each blob, with the time that its bytes were written.
	Walk(ctx context.Context, fn func(key BlobKey, written time.Time) error) error
}

// LocalContent is the local disk.
type LocalContent interface {
	ServedContent
	// Stage writes r aside. It fails with ErrDigestMismatch unless r is all of
	// the blob and nothing else.
	Stage(ctx context.Context, key BlobKey, size int64, r io.Reader) (StagedBlob, error)
}

// DatabaseContent is the database as a place for the bytes of blobs, and of the
// uploads that are Database.
type DatabaseContent interface {
	UploadStaging
	ServedContent
	// Sweep deletes bytes that belong to no upload and no blob, which a process
	// that ended while it deleted them left.
	Sweep(ctx context.Context) error
}

// RemoteContent is object storage.
type RemoteContent interface {
	RemoteStaging
	BlobCommitter // also of uploads on the disk
	BlobSigner
	// Copy copies an object to the plain path of another blob.
	Copy(ctx context.Context, from RemoteKey, to BlobKey) error
	// Read returns a small object, or fails with ErrTooLarge.
	Read(ctx context.Context, key RemoteKey, limit int64) ([]byte, error)
	Delete(ctx context.Context, key RemoteKey) error
	// DeleteRepository deletes every object of every blob and upload in it.
	DeleteRepository(ctx context.Context, ns NamespaceID, repo ImageRepoID) error
	// Put stores size bytes of r. When it returns early, it sends no more.
	Put(ctx context.Context, key RemoteKey, size int64, r io.Reader) error
	// Get fails with ErrNotFound if the object is not there.
	Get(ctx context.Context, key RemoteKey) (io.ReadCloser, error)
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
