// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"slices"
	"time"

	"github.com/Work-Fort/Factory/internal/domain"
)

// stepBytes is how much of an upload may arrive before it is counted against
// the quotas, so also how far an upload can go over them on the disk.
const stepBytes = 8 << 20

// Stores are the ports that Registry works on. Remote is nil without object
// storage, and Cipher without a key ring. Local and Staging are nil without a
// disk: then there are only the modes StorageS3 and StorageDB.
type Stores struct {
	Repos     domain.RepositoryResolver
	Settings  domain.SettingsReader
	Uploads   domain.UploadStore
	Blobs     domain.BlobStore
	Manifests domain.ManifestStore
	Removals  domain.RemovalStore
	Trash     domain.GarbageStore
	Queue     domain.ReplicationStore
	Retention domain.RetentionStore
	Staging   domain.UploadStaging
	Local     domain.LocalContent
	Remote    domain.RemoteContent
	Database  domain.DatabaseContent
	Cipher    domain.BlobCipher
}

// Registry does what /v2/ asks for. One process works on a storage at a time:
// its locks keep content from being collected while it is being pushed.
type Registry struct {
	Stores
	auth    *Authorizer
	tokens  domain.RegistryTokens
	repos   *locks
	uploads *locks
	slots   slots
	barrier *barrier
	now     func() time.Time

	transfers *transfers
	counts    counts
}

// patience is how long a change waits while garbage is collected, before the
// client is told to come back.
const patience = 10 * time.Second

// NewRegistry returns a Registry.
func NewRegistry(s Stores, auth *Authorizer, tokens domain.RegistryTokens, now func() time.Time) *Registry {
	return &Registry{Stores: s, auth: auth, tokens: tokens, repos: newLocks(), uploads: newLocks(), now: now,
		barrier: &barrier{patience: patience}, transfers: newTransfers()}
}

// Target is a repository that a token's bearer may use as it asked to.
type Target struct {
	Repo   domain.ImageRepository
	claims domain.RegistryClaims
}

func (t Target) key(d domain.Digest) domain.BlobKey {
	return domain.BlobKey{NamespaceID: t.Repo.NamespaceID, RepoID: t.Repo.ID, Digest: d}
}

// Check checks a token without using it for anything.
func (r *Registry) Check(token string) (domain.RegistryClaims, error) { return r.tokens.Check(token) }

// Authorize lets token do action on the repository that has the name now. The
// token must have been made for that same repository, by its immutable IDs, and
// its bearer must still have the grant.
func (r *Registry) Authorize(ctx context.Context, token, fullName string, action domain.Action) (Target, error) {
	claims, err := r.tokens.Check(token)
	if err != nil {
		return Target{}, err
	}
	return r.authorize(ctx, claims, fullName, action)
}

func (r *Registry) authorize(ctx context.Context, claims domain.RegistryClaims, fullName string, action domain.Action) (Target, error) {
	slug, name, ok := domain.SplitFullName(fullName)
	if !ok {
		return Target{}, fmt.Errorf("%w repository name", domain.ErrInvalid)
	}
	repo, err := r.Repos.ResolveRepository(ctx, slug, name)
	if errors.Is(err, domain.ErrNotFound) {
		return Target{}, domain.ErrInsufficientScope
	}
	if err != nil {
		return Target{}, err
	}
	if !slices.ContainsFunc(claims.Access, func(a domain.Access) bool {
		return a.NamespaceID == repo.NamespaceID && a.RepoID == repo.ID && slices.Contains(a.Actions, action)
	}) {
		return Target{}, domain.ErrInsufficientScope
	}
	rights, err := r.auth.Of(ctx, claims.Principal)
	if err != nil {
		return Target{}, err
	}
	if !rights.OnRepository(repo, capabilityFor[action]) {
		return Target{}, fmt.Errorf("%w: the grant was taken away", domain.ErrForbidden)
	}
	return Target{repo, claims}, nil
}

// Begin takes one of the slots for requests, or fails with ErrBusy.
func (r *Registry) Begin(ctx context.Context) (done func(), err error) {
	set, err := r.Settings.Settings(ctx)
	if err != nil {
		return nil, err
	}
	return r.slots.take(set.MaxConcurrentTransfers)
}

// Transfers is how many requests hold a slot.
func (r *Registry) Transfers() int { return r.slots.count() }

// Blob returns a blob's record.
func (r *Registry) Blob(ctx context.Context, t Target, d domain.Digest) (domain.Blob, error) {
	return r.Blobs.Blob(ctx, t.Repo.ID, d)
}

// Download is a blob's content, or a link to it.
type Download struct {
	Blob    domain.Blob
	URL     string
	Content io.ReadSeekCloser // nil with a URL
}

// Download finds a blob's content. While it is only in object storage, and
// encrypted there, it fails with ErrHydrating: clients can't use what a link would
// give them, and the bytes of blobs don't go through here.
func (r *Registry) Download(ctx context.Context, t Target, d domain.Digest) (Download, error) {
	set, err := r.Settings.Settings(ctx)
	if err != nil {
		return Download{}, err
	}
	key := t.key(d)
	b, content, here, err := find(ctx, r, set, key, func(from domain.ServedContent) (io.ReadSeekCloser, error) {
		return from.Open(ctx, key)
	})
	if err != nil || here {
		return Download{Blob: b, Content: content}, err
	}
	if b.Remote.Format != domain.RemotePlain {
		return Download{Blob: b}, domain.ErrHydrating
	}
	url, err := r.Remote.SignedURL(ctx, domain.RemoteKey{BlobKey: key, Object: b.Remote.Object}, set.SignedURLTTL)
	return Download{Blob: b, URL: url}, err
}

// DeleteBlob deletes a blob that no manifest refers to.
func (r *Registry) DeleteBlob(ctx context.Context, t Target, d domain.Digest) error {
	key := t.key(d)
	if err := r.forgetBlob(ctx, key); err != nil {
		return err
	}
	r.dropBlob(ctx, key)
	return nil
}

func (r *Registry) forgetBlob(ctx context.Context, key domain.BlobKey) error {
	leave, err := r.barrier.enter(ctx)
	if err != nil {
		return err
	}
	defer leave()
	defer r.repos.alone(string(key.RepoID))()
	return r.Blobs.DeleteBlob(ctx, key.RepoID, key.Digest)
}

// dropBlob deletes the bytes of a blob whose record is gone. If that fails,
// Tidy tries again.
func (r *Registry) dropBlob(ctx context.Context, key domain.BlobKey) {
	if _, err := r.removeBlob(context.WithoutCancel(ctx), key); err != nil {
		slog.Warn("the content of a deleted blob is still there", "image_repo_id", key.RepoID, "digest", key.Digest, "err", err)
	}
}

// StartUpload begins an upload. Its bytes wait where the storage mode wants the
// blob, and stay there if the mode changes meanwhile.
func (r *Registry) StartUpload(ctx context.Context, t Target) (domain.Upload, error) {
	set, err := r.Settings.Settings(ctx)
	if err != nil {
		return domain.Upload{}, err
	}
	mode := r.mode(set)
	return r.Uploads.CreateUpload(ctx, domain.Upload{NamespaceID: t.Repo.NamespaceID, RepoID: t.Repo.ID,
		Principal: t.claims.Principal.String(), Remote: mode == domain.StorageS3, Database: mode == domain.StorageDB})
}

// staging is where the bytes of an upload wait, or nil if that storage is no
// longer configured.
func (r *Registry) staging(u domain.Upload) domain.UploadStaging {
	switch {
	case u.Database:
		return r.Database
	case u.Remote:
		return r.Remote
	}
	return r.Staging
}

// discard deletes the bytes of an upload, if they can be reached.
func (r *Registry) discard(ctx context.Context, u domain.Upload) error {
	var errs []error
	if s := r.staging(u); s != nil {
		errs = append(errs, s.Discard(ctx, u))
	}
	if u.Remote && r.Staging != nil { // see fetchUpload
		errs = append(errs, r.Staging.Discard(ctx, u))
	}
	return errors.Join(errs...)
}

// Upload returns where an upload stands. Only who started it may go on with it,
// and nobody if its bytes are out of reach, or if the storage mode went to or from
// StorageDB since: the client has to start again.
func (r *Registry) Upload(ctx context.Context, t Target, id string) (domain.Upload, error) {
	u, err := r.Uploads.Upload(ctx, t.Repo.ID, id)
	if err != nil {
		return u, err
	}
	set, err := r.Settings.Settings(ctx)
	if err != nil {
		return domain.Upload{}, err
	}
	if u.Principal != t.claims.Principal.String() || r.staging(u) == nil || u.Database != (r.mode(set) == domain.StorageDB) {
		return domain.Upload{}, domain.ErrNotFound
	}
	return u, nil
}

// Append adds body to an upload. With an offset, the upload must be there. What
// arrived before a failure is kept, so that the client can resume.
func (r *Registry) Append(ctx context.Context, t Target, id string, offset *int64, body io.Reader) (domain.Upload, error) {
	defer r.uploads.alone(id)()
	return r.append(ctx, t, id, offset, body)
}

func (r *Registry) append(ctx context.Context, t Target, id string, offset *int64, body io.Reader) (domain.Upload, error) {
	u, err := r.Upload(ctx, t, id)
	if err != nil {
		return u, err
	}
	if offset != nil && *offset != u.Offset {
		return u, domain.ErrOffset
	}
	set, err := r.Settings.Settings(ctx)
	if err != nil {
		return u, err
	}
	staging := r.staging(u)
	for {
		room := set.MaxBlobBytes - u.Offset
		step := min(int64(stepBytes), max(room, 0)+1) // one more, to notice a blob that is too large
		n, readErr := staging.Append(ctx, u, io.LimitReader(body, step))
		if n > room {
			r.dropUpload(ctx, u)
			return u, fmt.Errorf("the blob is %w: the limit is %d bytes", domain.ErrTooLarge, set.MaxBlobBytes)
		}
		if n > 0 {
			err := r.Uploads.AdvanceUpload(context.WithoutCancel(ctx), u.ID, u.Offset, u.Offset+n)
			if errors.Is(err, domain.ErrQuotaExceeded) || errors.Is(err, domain.ErrNotFound) {
				r.dropUpload(ctx, u)
			}
			if err != nil {
				return u, err
			}
			u.Offset += n
		}
		if readErr != nil || n < step {
			return u, readErr
		}
	}
}

// dropUpload forgets an upload. Failing is no harm: the janitor tries again.
func (r *Registry) dropUpload(ctx context.Context, u domain.Upload) {
	ctx = context.WithoutCancel(ctx)
	err := r.discard(ctx, u)
	if err == nil {
		err = r.Uploads.DeleteUpload(ctx, u.ID)
	}
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		slog.Warn("could not drop an upload", "upload", u.ID, "err", err)
	}
}

// Finish adds the last of an upload, and makes it the blob d.
func (r *Registry) Finish(ctx context.Context, t Target, id string, offset *int64, body io.Reader, d domain.Digest) error {
	defer r.uploads.alone(id)()
	if _, err := r.append(ctx, t, id, offset, body); errors.Is(err, fs.ErrNotExist) {
		// It may have been committed when the process ended: Commit knows. But
		// then nothing can be added.
		if n, _ := io.ReadFull(body, make([]byte, 1)); n > 0 {
			return err
		}
	} else if err != nil {
		return err
	}
	leave, err := r.barrier.enter(ctx)
	if err != nil {
		return err
	}
	defer leave()
	defer r.repos.shared(string(t.Repo.ID))()
	// Read again with the lock: the repository may have been deleted meanwhile.
	u, err := r.Upload(ctx, t, id)
	if err != nil {
		return err
	}
	if err := r.commit(ctx, u, t.key(d)); err != nil {
		if errors.Is(err, domain.ErrDigestMismatch) {
			r.dropUpload(ctx, u)
		}
		return err
	}
	return r.finish(ctx, u, d)
}

// commit makes an upload a blob where the storage mode wants it first. It needs
// the barrier, which the mode changes behind.
func (r *Registry) commit(ctx context.Context, u domain.Upload, key domain.BlobKey) error {
	set, err := r.Settings.Settings(ctx)
	if err != nil {
		return err
	}
	switch r.mode(set) {
	case domain.StorageS3:
		return r.Remote.Commit(ctx, u, key)
	case domain.StorageDB:
		return r.Database.Commit(ctx, u, key)
	}
	if u.Remote {
		if err := r.fetchUpload(ctx, u); err != nil {
			return err
		}
	}
	if err := r.Local.Commit(ctx, u, key); err != nil || !u.Remote {
		return err
	}
	return r.Remote.Discard(ctx, u)
}

// fetchUpload copies an upload to the disk that began before the storage mode
// left StorageS3. If it is gone, Commit knows whether it was committed before.
func (r *Registry) fetchUpload(ctx context.Context, u domain.Upload) error {
	content, err := r.Remote.OpenUpload(ctx, u)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	start := u
	start.Offset = 0
	_, err = r.Staging.Append(ctx, start, content)
	return errors.Join(err, content.Close())
}

func (r *Registry) finish(ctx context.Context, u domain.Upload, d domain.Digest) error {
	err := r.Uploads.FinishUpload(context.WithoutCancel(ctx), u, d)
	if err == nil {
		r.transfers.nudge()
	}
	return err
}

// Cancel drops an upload.
func (r *Registry) Cancel(ctx context.Context, t Target, id string) error {
	defer r.uploads.alone(id)()
	u, err := r.Upload(ctx, t, id)
	if err != nil {
		return err
	}
	if err := r.discard(ctx, u); err != nil {
		return err
	}
	return r.Uploads.DeleteUpload(ctx, id)
}

// Mount puts a blob of the repository from into t without a transfer. It
// reports false, and doesn't say why, unless the token and the live grants both
// allow to read from: then the client has to upload the blob.
func (r *Registry) Mount(ctx context.Context, t Target, from string, d domain.Digest) (bool, error) {
	source, err := r.authorize(ctx, t.claims, from, domain.ActionPull)
	if errors.Is(err, domain.ErrInsufficientScope) || errors.Is(err, domain.ErrForbidden) || errors.Is(err, domain.ErrInvalid) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	leave, err := r.barrier.enter(ctx)
	if err != nil {
		return false, err
	}
	defer leave()
	if source.Repo.ID != t.Repo.ID {
		// Always in the same order, so that two mounts can't wait for each other.
		first, second := source.Repo.ID, t.Repo.ID
		if first > second {
			first, second = second, first
		}
		defer r.repos.shared(string(first))()
		defer r.repos.shared(string(second))()
	}
	b, err := r.Blobs.Blob(ctx, source.Repo.ID, d)
	if errors.Is(err, domain.ErrNotFound) {
		return false, nil
	}
	if err != nil || source.Repo.ID == t.Repo.ID {
		return err == nil, err
	}
	if err := r.Blobs.TouchBlob(ctx, t.Repo.ID, d); !errors.Is(err, domain.ErrNotFound) {
		return err == nil, err // known here already
	}
	err = r.copyBlob(ctx, source.key(d), t, b)
	if errors.Is(err, fs.ErrNotExist) {
		// The source isn't on the disk, so the client has to upload the blob.
		if b.RemoteSynced() && r.Remote != nil && r.Local != nil {
			r.transfers.want(source.key(d), b.Generation)
		}
		return false, nil
	}
	return err == nil, err
}

// copyBlob gives t the blob b. An upload stands for it until its bytes are
// durable: that reserves the quota, and if the process ends Tidy drops it. Only
// plain bytes are copied: an encrypted blob is bound to its repository.
func (r *Registry) copyBlob(ctx context.Context, from domain.BlobKey, t Target, b domain.Blob) error {
	set, err := r.Settings.Settings(ctx)
	if err != nil {
		return err
	}
	u, err := r.StartUpload(ctx, t)
	if err != nil {
		return err
	}
	defer r.uploads.alone(u.ID)()
	if err = r.Uploads.AdvanceUpload(ctx, u.ID, 0, b.Size); err == nil {
		u.Offset = b.Size
		switch mode := r.mode(set); {
		case mode != domain.StorageS3:
			err = r.served(mode).Copy(ctx, from, t.key(b.Digest))
		case b.Remote.Format == domain.RemotePlain:
			err = r.Remote.Copy(ctx, domain.RemoteKey{BlobKey: from, Object: b.Remote.Object}, t.key(b.Digest))
		default:
			err = fs.ErrNotExist
		}
	}
	if err == nil {
		err = r.finish(ctx, u, b.Digest)
	}
	if err != nil {
		r.dropUpload(ctx, u)
	}
	return err
}

// PutManifest stores a manifest under a tag, a digest or both. Reading body
// stops at the size limit.
func (r *Registry) PutManifest(ctx context.Context, t Target, ref, mediaType string, body io.Reader) (*domain.Manifest, error) {
	set, err := r.Settings.Settings(ctx)
	if err != nil {
		return nil, err
	}
	content, err := io.ReadAll(io.LimitReader(body, set.MaxManifestBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(content)) > set.MaxManifestBytes {
		return nil, fmt.Errorf("the manifest is %w: the limit is %d bytes", domain.ErrTooLarge, set.MaxManifestBytes)
	}
	var digest domain.Digest
	tag := ref
	if domain.ValidTag(ref) {
		sum := sha256.Sum256(content)
		digest = domain.Digest("sha256:" + hex.EncodeToString(sum[:]))
	} else {
		tag = ""
		if digest, err = domain.ParseDigest(ref); err != nil {
			return nil, err
		}
		hash := digest.Hash()
		_, _ = hash.Write(content) // never fails
		if !digest.Fits(hash) {
			return nil, domain.ErrDigestMismatch
		}
	}
	m, err := domain.ParseManifest(digest, mediaType, content)
	if err != nil {
		return nil, err
	}
	m.PushedBy = t.claims.Principal.String()
	m.Config = r.readConfig(ctx, t.Repo, m)
	leave, err := r.barrier.enter(ctx)
	if err != nil {
		return nil, err
	}
	defer leave()
	defer r.repos.shared(string(t.Repo.ID))()
	return m, r.Manifests.PutManifest(ctx, t.Repo.ID, m, tag)
}

// Manifest finds a manifest by tag or digest.
func (r *Registry) Manifest(ctx context.Context, t Target, ref string) (*domain.Manifest, error) {
	if domain.ValidTag(ref) {
		return r.Manifests.ManifestByTag(ctx, t.Repo.ID, ref)
	}
	d, err := domain.ParseDigest(ref)
	if err != nil {
		return nil, err
	}
	return r.Manifests.Manifest(ctx, t.Repo.ID, d)
}

// DeleteManifest deletes a tag, or a manifest with all its tags.
func (r *Registry) DeleteManifest(ctx context.Context, t Target, ref string) error {
	leave, err := r.barrier.enter(ctx)
	if err != nil {
		return err
	}
	defer leave()
	if domain.ValidTag(ref) {
		return r.Manifests.DeleteTag(ctx, t.Repo.ID, ref)
	}
	d, err := domain.ParseDigest(ref)
	if err != nil {
		return err
	}
	return r.Manifests.DeleteManifest(ctx, t.Repo.ID, d)
}

// Tags lists up to limit tags after last.
func (r *Registry) Tags(ctx context.Context, t Target, last string, limit int) ([]string, error) {
	return r.Manifests.Tags(ctx, t.Repo.ID, last, limit)
}

// Referrers lists the manifests whose subject is d.
func (r *Registry) Referrers(ctx context.Context, t Target, d domain.Digest) ([]*domain.Manifest, error) {
	return r.Manifests.Referrers(ctx, t.Repo.ID, d)
}

// Collected is what a garbage collection removed.
type Collected struct {
	Blobs int
	Bytes int64
}

// collect deletes the blobs of repo that no manifest refers to. Those pushed
// within the grace period stay, as their manifest may be on its way.
func (r *Registry) collect(ctx context.Context, repo domain.ImageRepository) (Collected, error) {
	var out Collected
	set, err := r.Settings.Settings(ctx)
	if err != nil {
		return out, err
	}
	unused, err := r.forgetUnused(ctx, repo.ID, r.now().Add(-set.GCGrace))
	for _, b := range unused {
		r.dropBlob(ctx, domain.BlobKey{NamespaceID: repo.NamespaceID, RepoID: repo.ID, Digest: b.Digest})
		out.Blobs++
		out.Bytes += b.Size
	}
	return out, err
}

// forgetUnused deletes the records of unused blobs, and returns those deleted.
func (r *Registry) forgetUnused(ctx context.Context, repo domain.ImageRepoID, before time.Time) ([]domain.Blob, error) {
	leave, err := r.barrier.enter(ctx)
	if err != nil {
		return nil, err
	}
	defer leave()
	defer r.repos.alone(string(repo))()
	unused, err := r.Blobs.UnusedBlobs(ctx, repo, before)
	if err != nil {
		return nil, err
	}
	for i, b := range unused {
		if err := r.Blobs.DeleteBlob(ctx, repo, b.Digest); err != nil {
			return unused[:i], err
		}
	}
	return unused, nil
}

const (
	tidyEvery      = 10 * time.Minute
	reconcileEvery = 6 * time.Hour
)

// Run tidies up regularly until ctx ends.
func (r *Registry) Run(ctx context.Context) {
	ticker := time.NewTicker(tidyEvery)
	defer ticker.Stop()
	var reconciled time.Time
	for {
		if err := r.Tidy(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("could not tidy the storage", "err", err)
		}
		if time.Since(reconciled) >= reconcileEvery {
			if err := r.Reconcile(ctx); err != nil && ctx.Err() == nil {
				slog.Warn("could not look for lost files", "err", err)
			}
			reconciled = time.Now()
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Tidy drops abandoned uploads and what deleted repositories and garbage
// collections left behind, and deletes by the retention rules that are enabled.
func (r *Registry) Tidy(ctx context.Context) error {
	set, err := r.Settings.Settings(ctx)
	if err != nil {
		return err
	}
	before := r.now().Add(-set.UploadTTL)
	stale, err := r.Uploads.StaleUploads(ctx, before)
	if err != nil {
		return err
	}
	for _, u := range stale {
		r.dropStale(ctx, u)
	}
	return errors.Join(r.prune(ctx), r.finishRemovals(ctx), r.finishBlobRemovals(ctx), r.finishObjectRemovals(ctx))
}

func (r *Registry) dropStale(ctx context.Context, u domain.Upload) {
	defer r.uploads.alone(u.ID)()
	// It may have gone on while this waited.
	if last, err := r.Uploads.Upload(ctx, u.RepoID, u.ID); err == nil && last.Offset == u.Offset {
		r.dropUpload(ctx, last)
	}
}

func (r *Registry) finishRemovals(ctx context.Context) error {
	removals, err := r.Removals.Removals(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, m := range removals {
		if err := r.remove(ctx, m); err != nil {
			errs = append(errs, err)
		}
		if len(errs) == maxFailures {
			break
		}
	}
	return errors.Join(errs...)
}

// maxFailures is how many removals may fail before the others wait too: then
// the storage is away, and each takes its time to find that out.
const maxFailures = 3

// clearTimeout is how long one attempt to clear a repository from object storage
// may take. The next goes on where it ended.
const clearTimeout = 2 * time.Minute

// remove deletes the bytes of a deleted repository.
func (r *Registry) remove(ctx context.Context, m domain.Removal) error {
	cut, release := r.transfers.stop(scope{repo: m.RepoID})
	defer release()
	defer r.repos.alone(string(m.RepoID))()
	var err error
	if r.Local != nil {
		err = r.Local.DeleteRepository(ctx, m.NamespaceID, m.RepoID)
	}
	if r.Database != nil {
		err = errors.Join(err, r.Database.DeleteRepository(ctx, m.NamespaceID, m.RepoID))
	}
	if r.Remote != nil {
		within, cancel := context.WithTimeout(ctx, clearTimeout)
		defer cancel()
		err = errors.Join(err, r.Remote.DeleteRepository(within, m.NamespaceID, m.RepoID))
	}
	if err != nil || cut {
		return err // see removeBlob
	}
	return r.Removals.RemovalDone(ctx, m.RepoID)
}
