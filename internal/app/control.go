// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Work-Fort/Factory/internal/domain"
)

// ControlStores are the ports that Control works on.
type ControlStores struct {
	Namespaces   domain.NamespaceStore
	Repositories domain.RepositoryStore
	Grants       domain.GrantStore
	Keys         domain.KeyStore
	Settings     domain.SettingsStore
	Pins         domain.PinStore
	Policies     domain.TagPolicyStore
	Images       domain.ImageStore
}

// Control manages namespaces, repositories, pins, grants, keys and settings.
type Control struct {
	stores   ControlStores
	auth     *Authorizer
	registry *Registry
	now      func() time.Time
	pages    pages
	settings sync.Mutex
}

// NewControl returns a Control. It signs page tokens with pageKey.
func NewControl(s ControlStores, auth *Authorizer, registry *Registry, now func() time.Time, pageKey []byte) *Control {
	return &Control{stores: s, auth: auth, registry: registry, now: now, pages: pages{pageKey}}
}

func changed(c domain.Caller, what string, args ...any) {
	slog.Info(what, append([]any{"by", c.String()}, args...)...)
}

func (c *Control) namespace(ctx context.Context, id domain.NamespaceID) (domain.Namespace, error) {
	n, err := c.stores.Namespaces.Namespace(ctx, id)
	if errors.Is(err, domain.ErrNotFound) {
		err = domain.ErrNamespaceNotFound
	}
	return n, err
}

func (c *Control) repository(ctx context.Context, id domain.ImageRepoID) (domain.ImageRepository, error) {
	r, err := c.stores.Repositories.Repository(ctx, id)
	if errors.Is(err, domain.ErrNotFound) {
		err = domain.ErrRepositoryNotFound
	}
	return r, err
}

func (c *Control) serviceAdmin(ctx context.Context, by domain.Caller) error {
	rights, err := c.auth.Of(ctx, by.Principal)
	if err == nil && !rights.Service() {
		return fmt.Errorf("%w: only a service admin may do this", domain.ErrForbidden)
	}
	return err
}

// deny says "forbidden" only to who may know that the thing exists. To others
// it is hidden, as if it was missing.
func deny(visible bool, hidden error, need domain.Capability) error {
	if !visible {
		return hidden
	}
	return fmt.Errorf("%w: this needs %s", domain.ErrForbidden, need)
}

// manageNamespace returns the namespace if by may manage it.
func (c *Control) manageNamespace(ctx context.Context, by domain.Caller, id domain.NamespaceID) (domain.Namespace, Rights, error) {
	n, err := c.namespace(ctx, id)
	if err != nil {
		return n, Rights{}, err
	}
	rights, err := c.auth.Of(ctx, by.Principal)
	if err == nil && !rights.Service() && !rights.OnNamespace(n, domain.CapAdmin) {
		err = deny(rights.readsNamespace(n), domain.ErrNamespaceNotFound, domain.CapAdmin)
	}
	return n, rights, err
}

func (c *Control) manageRepository(ctx context.Context, by domain.Caller, id domain.ImageRepoID) (domain.ImageRepository, error) {
	r, err := c.repository(ctx, id)
	if err != nil {
		return r, err
	}
	rights, err := c.auth.Of(ctx, by.Principal)
	if err == nil && !rights.Service() && !rights.OnRepository(r, domain.CapAdmin) {
		err = deny(rights.readsRepository(r), domain.ErrRepositoryNotFound, domain.CapAdmin)
	}
	return r, err
}

func checkQuota(quota int64) error {
	if quota < 0 {
		return domain.Invalid("quota_bytes", "it can't be negative")
	}
	return nil
}

// CreateNamespace makes a new namespace. Nobody but service admins may use it
// until there are grants.
func (c *Control) CreateNamespace(ctx context.Context, by domain.Caller, n domain.Namespace, key string) (domain.Namespace, error) {
	if err := c.serviceAdmin(ctx, by); err != nil {
		return n, err
	}
	if err := domain.CheckSlug(n.Slug); err != nil {
		return n, err
	}
	if len(n.ProjectID) > 255 || n.ProjectID != strings.TrimSpace(n.ProjectID) || strings.ContainsRune(n.ProjectID, 0) {
		return n, domain.Invalid("project_id", "it is no ID of a project")
	}
	if err := checkQuota(n.QuotaBytes); err != nil {
		return n, err
	}
	idem, err := idempotency(by, "namespaces", key)
	if err != nil {
		return n, err
	}
	n, err = c.stores.Namespaces.CreateNamespace(ctx, n, idem)
	if err == nil {
		changed(by, "namespace created", "namespace_id", n.ID, "slug", n.Slug)
	}
	return n, err
}

// visible returns what the caller may know of n: nothing but its names if it
// only reads repositories in it. Then CreatedAt is zero.
func visible(rights Rights, n domain.Namespace) (domain.Namespace, bool) {
	switch {
	case rights.readsNamespace(n):
		return n, true
	case rights.readsInside(n):
		return domain.Namespace{FactoryID: n.FactoryID, ID: n.ID, Slug: n.Slug}, true
	}
	return domain.Namespace{}, false
}

// Namespace returns a namespace that by may see.
func (c *Control) Namespace(ctx context.Context, by domain.Caller, id domain.NamespaceID) (domain.Namespace, error) {
	n, err := c.namespace(ctx, id)
	if err != nil {
		return n, err
	}
	rights, err := c.auth.Of(ctx, by.Principal)
	if err != nil {
		return n, err
	}
	n, ok := visible(rights, n)
	if !ok {
		return n, domain.ErrNamespaceNotFound
	}
	return n, nil
}

// Namespaces lists the namespaces that by may see, by slug.
func (c *Control) Namespaces(ctx context.Context, by domain.Caller, page Page) ([]domain.Namespace, string, error) {
	rights, err := c.auth.Of(ctx, by.Principal)
	if err != nil {
		return nil, "", err
	}
	every, err := c.stores.Namespaces.Namespaces(ctx)
	if err != nil {
		return nil, "", err
	}
	var out []domain.Namespace
	for _, n := range every {
		if n, ok := visible(rights, n); ok {
			out = append(out, n)
		}
	}
	return cut(c.pages, by, "namespaces", page, out, func(n domain.Namespace) string { return n.Slug })
}

// UpdateNamespace renames a namespace or changes its quota, which only service
// admins may.
func (c *Control) UpdateNamespace(ctx context.Context, by domain.Caller, id domain.NamespaceID, slug *string, quota *int64) (domain.Namespace, error) {
	n, rights, err := c.manageNamespace(ctx, by, id)
	if err != nil {
		return n, err
	}
	if slug != nil {
		if err := domain.CheckSlug(*slug); err != nil {
			return n, err
		}
	}
	if quota != nil {
		if !rights.Service() {
			return n, fmt.Errorf("%w: only a service admin may change a namespace's quota", domain.ErrForbidden)
		}
		if err := checkQuota(*quota); err != nil {
			return n, err
		}
	}
	n, err = c.stores.Namespaces.UpdateNamespace(ctx, id, slug, quota)
	if err == nil {
		changed(by, "namespace updated", "namespace_id", n.ID, "slug", n.Slug, "quota_bytes", n.QuotaBytes)
	}
	return n, err
}

// DeleteNamespace deletes an empty namespace and its grants.
func (c *Control) DeleteNamespace(ctx context.Context, by domain.Caller, id domain.NamespaceID) error {
	if _, _, err := c.manageNamespace(ctx, by, id); err != nil {
		return err
	}
	err := c.stores.Namespaces.DeleteNamespace(ctx, id)
	if err == nil {
		changed(by, "namespace deleted", "namespace_id", id)
	}
	return err
}

// CreateRepository makes a new, empty repository.
func (c *Control) CreateRepository(ctx context.Context, by domain.Caller, r domain.ImageRepository, key string) (domain.ImageRepository, error) {
	if _, _, err := c.manageNamespace(ctx, by, r.NamespaceID); err != nil {
		return r, err
	}
	if err := domain.CheckRepoName(r.Name); err != nil {
		return r, err
	}
	if err := checkQuota(r.QuotaBytes); err != nil {
		return r, err
	}
	idem, err := idempotency(by, "namespaces/"+string(r.NamespaceID)+"/repositories", key)
	if err != nil {
		return r, err
	}
	r, err = c.stores.Repositories.CreateRepository(ctx, r, idem)
	if err == nil {
		changed(by, "repository created", "image_repo_id", r.ID, "name", r.FullName())
	}
	return r, err
}

// Repository returns a repository that by may see.
func (c *Control) Repository(ctx context.Context, by domain.Caller, id domain.ImageRepoID) (domain.ImageRepository, error) {
	r, err := c.repository(ctx, id)
	if err != nil {
		return r, err
	}
	rights, err := c.auth.Of(ctx, by.Principal)
	if err == nil && !rights.readsRepository(r) {
		err = domain.ErrRepositoryNotFound
	}
	return r, err
}

// Repositories lists the repositories of a namespace that by may see, by name.
func (c *Control) Repositories(ctx context.Context, by domain.Caller, ns domain.NamespaceID, page Page) ([]domain.ImageRepository, string, error) {
	n, err := c.namespace(ctx, ns)
	if err != nil {
		return nil, "", err
	}
	rights, err := c.auth.Of(ctx, by.Principal)
	if err != nil {
		return nil, "", err
	}
	if !rights.readsInside(n) {
		return nil, "", domain.ErrNamespaceNotFound
	}
	every, err := c.stores.Repositories.Repositories(ctx, ns)
	if err != nil {
		return nil, "", err
	}
	every = slices.DeleteFunc(every, func(r domain.ImageRepository) bool { return !rights.readsRepository(r) })
	return cut(c.pages, by, "namespaces/"+string(ns)+"/repositories", page, every, func(r domain.ImageRepository) string { return r.Name })
}

// UpdateRepository renames a repository or changes its quota, which only the
// namespace's admins may.
func (c *Control) UpdateRepository(ctx context.Context, by domain.Caller, id domain.ImageRepoID, name *string, quota *int64) (domain.ImageRepository, error) {
	r, err := c.manageRepository(ctx, by, id)
	if err != nil {
		return r, err
	}
	if name != nil {
		if err := domain.CheckRepoName(*name); err != nil {
			return r, err
		}
	}
	if quota != nil {
		if _, _, err := c.manageNamespace(ctx, by, r.NamespaceID); err != nil {
			return r, err
		}
		if err := checkQuota(*quota); err != nil {
			return r, err
		}
	}
	r, err = c.stores.Repositories.UpdateRepository(ctx, id, name, quota)
	if err == nil {
		changed(by, "repository updated", "image_repo_id", r.ID, "name", r.FullName(), "quota_bytes", r.QuotaBytes)
	}
	return r, err
}

// DeleteRepository deletes a repository with its content and grants, unless a
// pin or an immutable tag protects something in it. The
// content goes last: if that fails, Tidy tries again.
func (c *Control) DeleteRepository(ctx context.Context, by domain.Caller, id domain.ImageRepoID) error {
	r, err := c.manageRepository(ctx, by, id)
	if err != nil {
		return err
	}
	if err := c.deleteRecords(ctx, id); err != nil {
		return err
	}
	changed(by, "repository deleted", "image_repo_id", id, "name", r.FullName())
	m := domain.Removal{NamespaceID: r.NamespaceID, RepoID: id}
	if err := c.registry.remove(context.WithoutCancel(ctx), m); err != nil {
		slog.Warn("the content of a deleted repository is still there", "image_repo_id", id, "err", err)
	}
	return nil
}

func (c *Control) deleteRecords(ctx context.Context, id domain.ImageRepoID) error {
	leave, err := c.registry.barrier.enter(ctx)
	if err != nil {
		return err
	}
	defer leave()
	defer c.registry.repos.alone(string(id))()
	return c.stores.Repositories.DeleteRepository(ctx, id)
}

// Collect removes a repository's unused blobs.
func (c *Control) Collect(ctx context.Context, by domain.Caller, id domain.ImageRepoID) (Collected, error) {
	r, err := c.repository(ctx, id)
	if err != nil {
		return Collected{}, err
	}
	rights, err := c.auth.Of(ctx, by.Principal)
	if err != nil {
		return Collected{}, err
	}
	if !rights.OnRepository(r, domain.CapGC) {
		return Collected{}, deny(rights.readsRepository(r), domain.ErrRepositoryNotFound, domain.CapGC)
	}
	out, err := c.registry.collect(ctx, r)
	changed(by, "garbage collected", "image_repo_id", id, "blobs", out.Blobs, "bytes", out.Bytes)
	return out, err
}

// mayGrant returns the project of the place that a grant is for, if by may
// change grants there.
func (c *Control) mayGrant(ctx context.Context, by domain.Caller, ns domain.NamespaceID, repo domain.ImageRepoID) (project string, err error) {
	switch {
	case repo != "":
		r, err := c.manageRepository(ctx, by, repo)
		if err == nil && ns != "" && ns != r.NamespaceID {
			err = domain.Invalid("namespace_id", "the repository is in another namespace")
		}
		return r.ProjectID, err
	case ns != "":
		n, _, err := c.manageNamespace(ctx, by, ns)
		return n.ProjectID, err
	}
	return "", c.serviceAdmin(ctx, by)
}

// CreateGrant gives a capability. With replaces, the ID of a grant for the same
// pins, it takes that one away in the same step.
func (c *Control) CreateGrant(ctx context.Context, by domain.Caller, g domain.Grant, replaces string) (domain.Grant, error) {
	if !g.Capability.Valid() {
		return g, domain.Invalid("capability", "%q is unknown", g.Capability)
	}
	project, err := c.mayGrant(ctx, by, g.NamespaceID, g.RepoID)
	if err != nil {
		return g, err
	}
	if err := g.Check(); err != nil {
		return g, err
	}
	if g.Principal.Type == domain.PrincipalProject && (project == "" || g.Principal.Name != project) {
		return g, domain.Invalid("principal", "a project can be granted access only to its own namespaces")
	}
	g.CreatedBy = by.String()
	if replaces == "" {
		g, err = c.stores.Grants.CreateGrant(ctx, g)
	} else {
		// It is in the same place as g, where by may change grants.
		g, err = c.stores.Grants.ReplaceGrant(ctx, replaces, g)
	}
	if err == nil {
		changed(by, "grant created", "grant_id", g.ID, "principal", g.Principal.String(), "capability", g.Capability,
			"namespace_id", g.NamespaceID, "image_repo_id", g.RepoID, "pin_prefix", g.PinPrefix, "replaces", replaces)
	}
	return g, err
}

// GrantPage lists a page of the grants that by may change, by principal. A search
// looks at all that they say.
func (c *Control) GrantPage(ctx context.Context, by domain.Caller, page Page) ([]domain.Grant, string, error) {
	every, err := c.Grants(ctx, by)
	if err != nil {
		return nil, "", err
	}
	return cut(c.pages, by, "grants", page, every, func(g domain.Grant) string { return g.Principal.String() + " " + g.ID },
		func(g domain.Grant) []string {
			return []string{string(g.Capability), string(g.NamespaceID), string(g.RepoID), g.PinPrefix}
		})
}

// Grants lists the grants that by may change.
func (c *Control) Grants(ctx context.Context, by domain.Caller) ([]domain.Grant, error) {
	rights, err := c.auth.Of(ctx, by.Principal)
	if err != nil {
		return nil, err
	}
	every, err := c.stores.Grants.Grants(ctx)
	if err != nil || rights.Service() {
		return every, err
	}
	var out []domain.Grant
	for _, g := range every {
		if g.Service() {
			continue
		}
		n, err := c.stores.Namespaces.Namespace(ctx, g.NamespaceID)
		if err != nil {
			return nil, err
		}
		here := domain.ImageRepository{ID: g.RepoID, NamespaceID: n.ID, ProjectID: n.ProjectID}
		if rights.OnNamespace(n, domain.CapAdmin) || (g.RepoID != "" && rights.OnRepository(here, domain.CapAdmin)) {
			out = append(out, g)
		}
	}
	return out, nil
}

// DeleteGrant takes a capability away. It works at once, also for tokens that
// were made before. The last service admin stays.
func (c *Control) DeleteGrant(ctx context.Context, by domain.Caller, id string) error {
	g, err := c.stores.Grants.Grant(ctx, id)
	if err != nil {
		return err
	}
	if g.Service() {
		if err := c.serviceAdmin(ctx, by); err != nil {
			return domain.ErrNotFound
		}
		every, err := c.stores.Grants.Grants(ctx)
		if err != nil {
			return err
		}
		admins := 0
		for _, g := range every {
			if g.Service() && g.Capability == domain.CapAdmin {
				admins++
			}
		}
		if g.Capability == domain.CapAdmin && admins < 2 {
			return fmt.Errorf("the last service admin is %w", domain.ErrInUse)
		}
	} else if _, err := c.mayGrant(ctx, by, g.NamespaceID, g.RepoID); err != nil {
		return err
	}
	err = c.stores.Grants.DeleteGrant(ctx, id)
	if err == nil {
		changed(by, "grant deleted", "grant_id", id, "principal", g.Principal.String(), "capability", g.Capability)
	}
	return err
}

// CreateKey makes an API key and returns it, for the only time. A personal key
// signs in as by. Another is a robot of its own, without any grants yet, which
// only service admins may make.
func (c *Control) CreateKey(ctx context.Context, by domain.Caller, name string, personal bool, expires time.Time) (domain.APIKey, string, error) {
	k := domain.APIKey{Name: name, CreatedBy: by.String(), ExpiresAt: expires}
	if by.ViaKey {
		return k, "", fmt.Errorf("%w: an API key can't make another", domain.ErrForbidden)
	}
	if name == "" || len(name) > 255 {
		return k, "", domain.Invalid("name", "a key needs one of up to 255 bytes")
	}
	if !expires.IsZero() && !expires.After(c.now()) {
		return k, "", domain.Invalid("expires_at", "it is in the past")
	}
	if personal {
		k.Principal = by.Principal
	} else if err := c.serviceAdmin(ctx, by); err != nil {
		return k, "", err
	}
	key := newKey()
	k, err := c.stores.Keys.CreateKey(ctx, k, hashKey(key))
	if err != nil {
		return k, "", err
	}
	changed(by, "API key created", "key_id", k.ID, "principal", k.Principal.String())
	return k, key, nil
}

// Keys lists by's own keys, or every key for a service admin.
func (c *Control) Keys(ctx context.Context, by domain.Caller) ([]domain.APIKey, error) {
	rights, err := c.auth.Of(ctx, by.Principal)
	if err != nil {
		return nil, err
	}
	every, err := c.stores.Keys.Keys(ctx)
	var out []domain.APIKey
	for _, k := range every {
		if rights.Service() || k.CreatedBy == by.String() {
			out = append(out, k)
		}
	}
	return out, err
}

// KeyPage lists a page of what Keys does, by name.
func (c *Control) KeyPage(ctx context.Context, by domain.Caller, page Page) ([]domain.APIKey, string, error) {
	every, err := c.Keys(ctx, by)
	if err != nil {
		return nil, "", err
	}
	return cut(c.pages, by, "api-keys", page, every, func(k domain.APIKey) string { return k.Name + " " + k.ID },
		func(k domain.APIKey) []string { return []string{k.Principal.String(), k.CreatedBy} })
}

// DeleteKey revokes a key that Keys lists.
func (c *Control) DeleteKey(ctx context.Context, by domain.Caller, id string) error {
	mine, err := c.Keys(ctx, by)
	if err != nil {
		return err
	}
	for _, k := range mine {
		if k.ID == id {
			changed(by, "API key deleted", "key_id", id)
			return c.stores.Keys.DeleteKey(ctx, id)
		}
	}
	return domain.ErrNotFound
}

// Settings returns the runtime settings.
func (c *Control) Settings(ctx context.Context, by domain.Caller) (domain.Settings, error) {
	if err := c.serviceAdmin(ctx, by); err != nil {
		return domain.Settings{}, err
	}
	s, err := c.stores.Settings.Settings(ctx)
	s.StorageMode = c.registry.mode(s)
	return s, err
}

// ChangeSettings replaces the runtime settings with what change makes of them,
// one change at a time. They work from the next request.
//
// The storage mode changes while no push is under way, so that every blob is
// where its mode wants it. It fails with ErrCollecting during a collection.
func (c *Control) ChangeSettings(ctx context.Context, by domain.Caller, change func(domain.Settings) (domain.Settings, error)) (domain.Settings, error) {
	c.settings.Lock()
	defer c.settings.Unlock()
	now, err := c.Settings(ctx, by)
	if err != nil {
		return now, err
	}
	next, err := change(now)
	if err != nil {
		return now, err
	}
	if err := next.Check(); err != nil {
		return now, err
	}
	if next.StorageMode != domain.StorageLocal && c.registry.Remote == nil {
		return now, domain.Invalid("storage_mode", "%q needs object storage, which --s3-endpoint configures", next.StorageMode)
	}
	if next.StorageMode != domain.StorageS3 && c.registry.Local == nil {
		return now, domain.Invalid("storage_mode", "%q needs a local disk, which --data-dir configures", next.StorageMode)
	}
	if next.EncryptRemoteBlobs {
		switch {
		case now.EncryptRemoteBlobs && next.StorageMode == domain.StorageS3:
			return now, fmt.Errorf("the local storage is %w: clients can't download from object storage while encrypt_remote_blobs is on", domain.ErrInUse)
		case next.StorageMode != domain.StorageDual:
			return now, domain.Invalid("encrypt_remote_blobs", "it needs the storage_mode %q", domain.StorageDual)
		case c.registry.Cipher == nil:
			return now, domain.Invalid("encrypt_remote_blobs", "it needs a key ring, which --s3-encryption-key-file configures")
		}
	}
	if now.StorageMode != next.StorageMode {
		reopen, err := c.registry.barrier.close(ctx)
		if err != nil {
			return now, err
		}
		defer reopen()
	}
	if err := c.stores.Settings.SaveSettings(ctx, next); err != nil {
		return now, err
	}
	c.registry.transfers.nudge()
	changed(by, "settings changed", "settings", next)
	return next, nil
}

// StorageReport is how blobs are stored, and how they should be.
type StorageReport struct {
	StorageStatus
	Mode      domain.StorageMode
	Encrypt   bool
	KeyRing   bool   // whether there is one
	ActiveKey string // its ID
}

// StorageStatus says how blobs are really stored, whatever the settings ask for.
func (c *Control) StorageStatus(ctx context.Context, by domain.Caller) (StorageReport, error) {
	set, err := c.Settings(ctx, by)
	if err != nil {
		return StorageReport{}, err
	}
	out := StorageReport{Mode: set.StorageMode, Encrypt: set.EncryptRemoteBlobs}
	if cipher := c.registry.Cipher; cipher != nil {
		out.KeyRing, out.ActiveKey = true, cipher.ActiveKeyID()
	}
	out.StorageStatus, err = c.registry.StorageStatus(ctx)
	return out, err
}

// DecryptStorage has every encrypted copy in object storage replaced by a plain
// one, and says how many are. Each stays until its replacement is checked.
func (c *Control) DecryptStorage(ctx context.Context, by domain.Caller, confirm bool) (domain.Amount, error) {
	if err := c.serviceAdmin(ctx, by); err != nil {
		return domain.Amount{}, err
	}
	if !confirm {
		return domain.Amount{}, domain.Invalid("confirm", "it must be true: this stores the backup in plain")
	}
	out, err := c.registry.Queue.QueueDecryption(ctx)
	if err == nil {
		c.registry.transfers.nudge()
		changed(by, "the backup is being decrypted", "blobs", out.Blobs, "bytes", out.Bytes)
	}
	return out, err
}

// RestoreStorage has blobs that are missing on the disk fetched from object
// storage, and says how many are.
func (c *Control) RestoreStorage(ctx context.Context, by domain.Caller) (domain.Amount, error) {
	if err := c.serviceAdmin(ctx, by); err != nil {
		return domain.Amount{}, err
	}
	out, err := c.registry.Restore(ctx)
	if err == nil {
		changed(by, "missing blobs are being fetched", "blobs", out.Blobs, "bytes", out.Bytes)
	}
	return out, err
}
