// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Work-Fort/Factory/internal/domain"
)

// Page says which part of a list is asked for.
type Page struct {
	Size  int    // 0: the usual
	Token string // "": the first
	Query string // only what has this text in a name; "": everything
}

// maxQuery is the longest text to search for, in bytes.
const maxQuery = 255

func (p Page) check() error {
	if len(p.Query) > maxQuery || !utf8.ValidString(p.Query) || strings.ContainsRune(p.Query, 0) {
		return domain.Invalid("q", "want text of up to %d bytes", maxQuery)
	}
	return nil
}

// path is what the page's token is good for: one search of one list.
func (p Page) path(list string) string {
	if p.Query == "" {
		return list
	}
	return list + "?q=" + p.Query
}

// has reports whether one of names has the text that is searched for, in any case.
func (p Page) has(names ...string) bool {
	q := strings.ToLower(p.Query)
	return slices.ContainsFunc(names, func(n string) bool { return strings.Contains(strings.ToLower(n), q) })
}

const (
	usualPage = 50
	maxPage   = 200
)

func (p Page) limit() (int, error) {
	switch {
	case p.Size < 0:
		return 0, domain.Invalid("page_size", "want 1 to %d", maxPage)
	case p.Size == 0:
		return usualPage, nil
	}
	return min(p.Size, maxPage), nil
}

// pages makes page tokens: the place where a page ended, signed together with
// the caller and the path it is for. A token gives no access.
type pages struct{ key []byte }

func (p pages) sign(by domain.Caller, path, place string) []byte {
	body, _ := json.Marshal([]string{by.String(), path, place}) // strings always encode
	mac := hmac.New(sha256.New, p.key)
	_, _ = mac.Write(body) // never fails
	return mac.Sum(nil)
}

func (p pages) token(by domain.Caller, path, place string) string {
	return base64.RawURLEncoding.EncodeToString(append(p.sign(by, path, place), place...))
}

func (p pages) place(by domain.Caller, path, token string) (string, error) {
	if token == "" {
		return "", nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(raw) <= sha256.Size || !hmac.Equal(raw[:sha256.Size], p.sign(by, path, string(raw[sha256.Size:]))) {
		return "", domain.Invalid("page_token", "it is not from the previous page of this list")
	}
	return string(raw[sha256.Size:]), nil
}

// cut returns the page of items, ordered by their unique names. A search looks
// at the names, and at what more returns.
func cut[T any](p pages, by domain.Caller, path string, page Page, items []T, name func(T) string, more ...func(T) []string) ([]T, string, error) {
	if err := page.check(); err != nil {
		return nil, "", err
	}
	path = page.path(path)
	if page.Query != "" {
		items = slices.DeleteFunc(items, func(v T) bool {
			names := []string{name(v)}
			for _, f := range more {
				names = append(names, f(v)...)
			}
			return !page.has(names...)
		})
	}
	limit, err := page.limit()
	if err != nil {
		return nil, "", err
	}
	after, err := p.place(by, path, page.Token)
	if err != nil {
		return nil, "", err
	}
	items = slices.DeleteFunc(items, func(v T) bool { return name(v) <= after })
	slices.SortFunc(items, func(a, b T) int { return strings.Compare(name(a), name(b)) })
	if len(items) <= limit {
		return items, "", nil
	}
	return items[:limit], p.token(by, path, name(items[limit-1])), nil
}

const maxIdempotencyKey = 128

func idempotency(by domain.Caller, route, key string) (domain.Idempotency, error) {
	if key == "" || utf8.RuneCountInString(key) > maxIdempotencyKey || strings.ContainsRune(key, 0) {
		return domain.Idempotency{}, domain.Invalid("idempotency_key", "want 1 to %d characters", maxIdempotencyKey)
	}
	return domain.Idempotency{Caller: by.String(), Route: route, Key: key}, nil
}

func checkRevision(expected int64) error {
	if expected <= 0 {
		return domain.Invalid("expected_revision", "want the revision that the change is based on, above 0")
	}
	return nil
}

// maxConfig is the largest image config that is read.
const maxConfig = 4 << 20

// readConfig says what m's config tells, or nil if m is no image or its config
// can't be read now.
func (r *Registry) readConfig(ctx context.Context, repo domain.ImageRepository, m *domain.Manifest) *domain.ImageConfig {
	if !m.IsImage() {
		return nil
	}
	// By the repository's own record: a manifest may name what it doesn't have.
	b, err := r.Blobs.Blob(ctx, repo.ID, m.Blobs[0].Digest)
	if err != nil {
		return nil
	}
	if b.Size > maxConfig {
		return &domain.ImageConfig{}
	}
	body, err := r.read(ctx, domain.BlobKey{NamespaceID: repo.NamespaceID, RepoID: repo.ID, Digest: b.Digest}, maxConfig)
	if err != nil {
		slog.Warn("could not read an image config", "image_repo_id", repo.ID, "digest", b.Digest, "err", err)
		return nil
	}
	return domain.ParseConfig(body)
}

// describe adds the platform of a single image.
func (c *Control) describe(ctx context.Context, r domain.ImageRepository, i domain.Image) domain.Image {
	if !i.IsImage() {
		return i
	}
	if i.Config == nil {
		i.Config = c.registry.readConfig(ctx, r, i.Manifest)
	}
	p := domain.Platform{Digest: i.Digest, MediaType: i.MediaType, Size: i.Size}
	if i.Config != nil {
		p.PlatformSpec = i.Config.PlatformSpec
	}
	i.Platforms = []domain.Platform{p}
	return i
}

// Images lists the images of a repository, the last pushed first. A search looks
// at their digests and tags.
func (c *Control) Images(ctx context.Context, by domain.Caller, id domain.ImageRepoID, page Page) (domain.ImageRepository, []domain.Image, string, error) {
	r, err := c.Repository(ctx, by, id)
	if err != nil {
		return r, nil, "", err
	}
	limit, err := page.limit()
	if err != nil {
		return r, nil, "", err
	}
	if err := page.check(); err != nil {
		return r, nil, "", err
	}
	path := page.path("images/" + string(id))
	place, err := c.pages.place(by, path, page.Token)
	if err != nil {
		return r, nil, "", err
	}
	var after *domain.ImageCursor
	if ms, digest, ok := strings.Cut(place, "|"); ok {
		n, err := strconv.ParseInt(ms, 10, 64)
		if err != nil {
			return r, nil, "", err
		}
		after = &domain.ImageCursor{CreatedAt: time.UnixMilli(n), Digest: domain.Digest(digest)}
	}
	found, err := c.stores.Images.Images(ctx, id, page.Query, after, limit+1) // one more, to see if there are more
	if err != nil {
		return r, nil, "", err
	}
	next := ""
	if len(found) > limit {
		found = found[:limit]
		last := found[limit-1]
		next = c.pages.token(by, path, strconv.FormatInt(last.CreatedAt.UnixMilli(), 10)+"|"+string(last.Digest))
	}
	for i := range found {
		found[i] = c.describe(ctx, r, found[i])
	}
	return r, found, next, nil
}

// Image returns one manifest or index of a repository.
func (c *Control) Image(ctx context.Context, by domain.Caller, id domain.ImageRepoID, digest string) (domain.ImageRepository, domain.Image, error) {
	r, err := c.Repository(ctx, by, id)
	if err != nil {
		return r, domain.Image{}, err
	}
	d, err := domain.ParseDigest(digest)
	if err != nil {
		return r, domain.Image{}, domain.Invalid("digest", "want a digest, not a tag")
	}
	i, err := c.stores.Images.Image(ctx, id, d)
	if errors.Is(err, domain.ErrNotFound) {
		err = domain.ErrManifestNotFound
	}
	if err != nil {
		return r, i, err
	}
	return r, c.describe(ctx, r, i), nil
}

// Pins lists the pins of a repository by name.
func (c *Control) Pins(ctx context.Context, by domain.Caller, id domain.ImageRepoID, page Page) (domain.ImageRepository, []domain.Pin, string, error) {
	r, err := c.Repository(ctx, by, id)
	if err != nil {
		return r, nil, "", err
	}
	every, err := c.stores.Pins.Pins(ctx, id)
	if err != nil {
		return r, nil, "", err
	}
	out, next, err := cut(c.pages, by, "pins/"+string(id), page, every, func(p domain.Pin) string { return p.Name })
	return r, out, next, err
}

// managePin returns the repository, and by what right by may change pins with
// this name in it. Whether that covers a pin that exists, only the store can say.
func (c *Control) managePin(ctx context.Context, by domain.Caller, id domain.ImageRepoID, name string) (domain.ImageRepository, domain.PinAuthority, error) {
	var none domain.PinAuthority
	r, err := c.repository(ctx, id)
	if err != nil {
		return r, none, err
	}
	rights, err := c.auth.Of(ctx, by.Principal)
	if err != nil {
		return r, none, err
	}
	if rights.Service() || rights.OnRepository(r, domain.CapAdmin) {
		return r, domain.PinAuthority{Admin: true}, nil
	}
	if g, ok := rights.onPin(r, name); ok {
		return r, domain.PinAuthority{Grant: g}, nil
	}
	if !rights.readsRepository(r) {
		return r, none, domain.ErrRepositoryNotFound
	}
	return r, none, fmt.Errorf("%w: this needs %s, or %s with a pin_prefix that the pin's name is below",
		domain.ErrForbidden, domain.CapAdmin, domain.CapPin)
}

// checkOwner checks the owner scope that a caller asks for, if any. Only admins
// choose it; others may at most name their own.
func checkOwner(as domain.PinAuthority, name string, owner *string) error {
	switch {
	case owner == nil:
		return nil
	case as.Admin:
		return domain.CheckOwnerScope(name, *owner)
	case *owner != as.Grant.PinPrefix:
		return fmt.Errorf("%w: only an admin may choose another owner_scope", domain.ErrForbidden)
	}
	return nil
}

// CreatePin pins an image under a new name. The pin of an admin is for admins
// only, unless owner says whose it is. That of others belongs to their prefix.
func (c *Control) CreatePin(ctx context.Context, by domain.Caller, p domain.Pin, owner *string, key string) (domain.ImageRepository, domain.Pin, error) {
	r, as, err := c.managePin(ctx, by, p.RepoID, p.Name)
	if err != nil {
		return r, p, err
	}
	if err := p.Check(); err != nil {
		return r, p, err
	}
	if err := checkOwner(as, p.Name, owner); err != nil {
		return r, p, err
	}
	p.OwnerScope = as.Grant.PinPrefix
	if owner != nil {
		p.OwnerScope = *owner
	}
	idem, err := idempotency(by, "repositories/"+string(p.RepoID)+"/pins", key)
	if err != nil {
		return r, p, err
	}
	leave, err := c.registry.barrier.enter(ctx)
	if err != nil {
		return r, p, err
	}
	defer leave()
	p.UpdatedBy = by.String()
	p, err = c.stores.Pins.CreatePin(ctx, p, idem, as)
	if err == nil {
		changed(by, "pin created", "image_repo_id", p.RepoID, "pin", p.Name, "digest", p.Digest, "kind", p.Kind, "revision", p.Revision, "owner_scope", p.OwnerScope)
	}
	return r, p, err
}

// UpdatePin replaces what a pin says, if it is still at the expected revision.
// Its owner scope stays, unless an admin gives another as owner.
func (c *Control) UpdatePin(ctx context.Context, by domain.Caller, p domain.Pin, owner *string, expected int64) (domain.ImageRepository, domain.Pin, error) {
	r, as, err := c.managePin(ctx, by, p.RepoID, p.Name)
	if err != nil {
		return r, p, err
	}
	if err := p.Check(); err != nil {
		return r, p, err
	}
	if err := checkOwner(as, p.Name, owner); err != nil {
		return r, p, err
	}
	if err := checkRevision(expected); err != nil {
		return r, p, err
	}
	leave, err := c.registry.barrier.enter(ctx)
	if err != nil {
		return r, p, err
	}
	defer leave()
	p.UpdatedBy = by.String()
	p, err = c.stores.Pins.UpdatePin(ctx, p, owner, expected, as)
	if err == nil {
		changed(by, "pin updated", "image_repo_id", p.RepoID, "pin", p.Name, "digest", p.Digest, "kind", p.Kind, "revision", p.Revision, "owner_scope", p.OwnerScope)
	}
	return r, p, err
}

// DeletePin deletes a pin, if it is still at the expected revision.
func (c *Control) DeletePin(ctx context.Context, by domain.Caller, id domain.ImageRepoID, name string, expected int64) (domain.ImageRepository, error) {
	r, as, err := c.managePin(ctx, by, id, name)
	if err != nil {
		return r, err
	}
	if err := checkRevision(expected); err != nil {
		return r, err
	}
	leave, err := c.registry.barrier.enter(ctx)
	if err != nil {
		return r, err
	}
	defer leave()
	err = c.stores.Pins.DeletePin(ctx, id, name, expected, as)
	if err == nil {
		changed(by, "pin deleted", "image_repo_id", id, "pin", name, "revision", expected)
	}
	return r, err
}

// TagPolicy says which tags of a repository are immutable.
func (c *Control) TagPolicy(ctx context.Context, by domain.Caller, id domain.ImageRepoID) (domain.ImageRepository, domain.TagPolicy, error) {
	r, err := c.Repository(ctx, by, id)
	if err != nil {
		return r, domain.TagPolicy{}, err
	}
	p, err := c.stores.Policies.TagPolicy(ctx, id)
	return r, p, err
}

// SetTagPolicy replaces the patterns, if they are still at the expected
// revision. It works on the tags that are there at once.
func (c *Control) SetTagPolicy(ctx context.Context, by domain.Caller, id domain.ImageRepoID, patterns []string, expected int64) (domain.ImageRepository, domain.TagPolicy, error) {
	r, err := c.manageRepository(ctx, by, id)
	if err != nil {
		return r, domain.TagPolicy{}, err
	}
	if err := domain.CheckPatterns(patterns); err != nil {
		return r, domain.TagPolicy{}, err
	}
	if err := checkRevision(expected); err != nil {
		return r, domain.TagPolicy{}, err
	}
	leave, err := c.registry.barrier.enter(ctx)
	if err != nil {
		return r, domain.TagPolicy{}, err
	}
	defer leave()
	p, err := c.stores.Policies.SetTagPolicy(ctx, id, patterns, expected)
	if err == nil {
		changed(by, "tag policy changed", "image_repo_id", id, "patterns", patterns, "revision", p.Revision)
	}
	return r, p, err
}

// GCMode says whether a collection deletes. Its zero value is no mode.
type GCMode int

// The modes.
const (
	GCDryRun GCMode = iota + 1 // only counts
	GCSweep                    // deletes
)

// Collection is the result of a garbage collection.
type Collection struct {
	Found   domain.Garbage
	Deleted domain.Garbage // only manifests and blobs
	Paused  time.Duration  // how long changes were held back
}

// CollectAll collects the garbage of all repositories.
func (c *Control) CollectAll(ctx context.Context, by domain.Caller, mode GCMode) (Collection, error) {
	rights, err := c.auth.Of(ctx, by.Principal)
	if err != nil {
		return Collection{}, err
	}
	if !rights.onService(domain.CapGC) {
		return Collection{}, fmt.Errorf("%w: this needs %s on the service", domain.ErrForbidden, domain.CapGC)
	}
	if mode != GCDryRun && mode != GCSweep {
		return Collection{}, domain.ErrInvalidGCMode
	}
	out, err := c.registry.collectAll(ctx, mode == GCSweep)
	if err == nil {
		changed(by, "all garbage collected", "sweep", mode == GCSweep, "manifests", out.Deleted.Manifests, "blobs", out.Deleted.Blobs,
			"bytes", out.Deleted.ManifestBytes+out.Deleted.BlobBytes, "paused", out.Paused.String())
	}
	return out, err
}

// collectAll marks and sweeps with all changes held back. The records go in one
// step, so a run that is cut off leaves no half of it and no marks. The bytes
// follow; what can't be deleted now, Tidy tries again.
func (r *Registry) collectAll(ctx context.Context, sweep bool) (out Collection, err error) {
	set, err := r.Settings.Settings(ctx)
	if err != nil {
		return out, err
	}
	start := time.Now()
	open, err := r.barrier.close(ctx)
	if err != nil {
		return out, err
	}
	reopen := sync.OnceFunc(func() {
		open()
		out.Paused = time.Since(start)
	})
	defer reopen()
	if out.Found, err = r.Trash.Garbage(ctx, r.now().Add(-set.GCGrace), sweep); err != nil || !sweep {
		return out, err
	}
	out.Deleted.Manifests, out.Deleted.ManifestBytes = out.Found.Manifests, out.Found.ManifestBytes
	// The records are gone, so it goes on also when the caller doesn't wait.
	ctx = context.WithoutCancel(ctx)
	removals, err := r.Trash.BlobRemovals(ctx)
	if err != nil {
		return out, err
	}
	if r.Remote != nil {
		// Object storage may be slow or away, and nothing else has to wait for it:
		// each removal checks again that its blob wasn't pushed meanwhile.
		reopen()
	}
	failures := 0
	for _, b := range removals {
		removed, err := r.removeBlob(ctx, b.BlobKey)
		if err != nil {
			slog.Warn("the content of a collected blob is still there", "image_repo_id", b.RepoID, "digest", b.Digest, "err", err)
			if failures++; failures == maxFailures && r.Remote != nil {
				break
			}
		}
		if !removed || err != nil {
			continue
		}
		out.Deleted.Blobs++
		out.Deleted.BlobBytes += b.Size
	}
	return out, nil
}

// removeTimeout is how long object storage may take to delete a blob. Pushes to
// the repository wait meanwhile.
const removeTimeout = 15 * time.Second

// removeBlob deletes the bytes of a blob that is to be removed, everywhere. It
// reports false if it no longer is.
func (r *Registry) removeBlob(ctx context.Context, key domain.BlobKey) (bool, error) {
	// Before the lock, which a transfer may need to end.
	cut, release := r.transfers.stop(scope{key.RepoID, key.Digest})
	defer release()
	defer r.repos.alone(string(key.RepoID))()
	// Read with the lock: it may have been pushed again since it was listed.
	pending, err := r.Trash.BlobRemovalPending(ctx, key)
	if err != nil || !pending {
		return false, err
	}
	if r.Local != nil {
		err = r.Local.Delete(ctx, key)
	}
	if r.Database != nil {
		err = errors.Join(err, r.Database.Delete(ctx, key))
	}
	if r.Remote != nil {
		within, cancel := context.WithTimeout(ctx, removeTimeout)
		defer cancel()
		objects, listErr := r.Trash.RemovedObjects(ctx, key)
		err = errors.Join(err, listErr)
		for _, object := range append(objects, "") {
			err = errors.Join(err, r.Remote.Delete(within, domain.RemoteKey{BlobKey: key, Object: object}))
		}
	}
	if err != nil {
		return false, err
	}
	if cut {
		// Object storage may have all of an upload that was cut off, and still be
		// working on it. So Tidy deletes the blob once more.
		return true, nil
	}
	return true, r.Trash.BlobRemovalDone(ctx, key)
}

// retireObject deletes an object that another took the place of. The caller has
// made sure that it is not being written.
func (r *Registry) retireObject(ctx context.Context, m domain.ObjectRemoval) error {
	if m.Object == "" {
		// Pushes in the s3 mode write to the plain path; no other object is used twice.
		defer r.repos.alone(string(m.RepoID))()
	}
	pending, err := r.Trash.ObjectRemovalPending(ctx, m.RemoteKey)
	if err != nil || !pending {
		return err
	}
	within, cancel := context.WithTimeout(ctx, removeTimeout)
	defer cancel()
	if err := r.Remote.Delete(within, m.RemoteKey); err != nil {
		return errors.Join(err, r.Trash.ObjectRemovalFailed(ctx, m.RemoteKey, err.Error()))
	}
	return r.Trash.ObjectRemovalDone(ctx, m.RemoteKey)
}

// finishObjectRemovals deletes the objects that were left behind.
func (r *Registry) finishObjectRemovals(ctx context.Context) error {
	if r.Remote == nil {
		return nil
	}
	removals, err := r.Trash.ObjectRemovals(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, m := range removals {
		// One that is being written is listed too, until it is recorded as done.
		if r.transfers.replicating(m.BlobKey) {
			continue
		}
		if err := r.retireObject(ctx, m); err != nil {
			errs = append(errs, err)
		}
		if len(errs) == maxFailures {
			break
		}
	}
	return errors.Join(errs...)
}

// finishBlobRemovals deletes the bytes that were left behind.
func (r *Registry) finishBlobRemovals(ctx context.Context) error {
	removals, err := r.Trash.BlobRemovals(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, b := range removals {
		if _, err := r.removeBlob(ctx, b.BlobKey); err != nil {
			errs = append(errs, err)
		}
		if len(errs) == maxFailures {
			break
		}
	}
	return errors.Join(errs...)
}
