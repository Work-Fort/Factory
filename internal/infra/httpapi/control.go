// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	factoryv1 "github.com/Work-Fort/Proto/gen/go/workfort/factory/v1"

	"github.com/Work-Fort/Factory/internal/domain"
)

const maxControlBody = 64 << 10

// namespaceJSON and repositoryJSON are the messages of the contract, with the
// quota and use added.
type namespaceJSON struct {
	FactoryID   domain.FactoryID   `json:"factory_id"`
	NamespaceID domain.NamespaceID `json:"namespace_id"`
	Slug        string             `json:"slug"`
	ProjectID   string             `json:"project_id,omitempty"`
	*namespaceUse
}

// namespaceUse is missing for who only reads repositories in the namespace.
// The quota and use are not in the contract.
type namespaceUse struct {
	QuotaBytes int64     `json:"quota_bytes"`
	UsedBytes  int64     `json:"used_bytes"`
	CreatedAt  time.Time `json:"created_at"`
}

func toNamespace(n domain.Namespace) namespaceJSON {
	out := namespaceJSON{n.FactoryID, n.ID, n.Slug, n.ProjectID, nil}
	if !n.CreatedAt.IsZero() {
		out.namespaceUse = &namespaceUse{n.QuotaBytes, n.UsedBytes, n.CreatedAt}
	}
	return out
}

type repositoryJSON struct {
	FactoryID   domain.FactoryID   `json:"factory_id"`
	ImageRepoID domain.ImageRepoID `json:"image_repo_id"`
	NamespaceID domain.NamespaceID `json:"namespace_id"`
	Name        string             `json:"name"`
	FullName    string             `json:"full_name"`
	QuotaBytes  int64              `json:"quota_bytes"`
	UsedBytes   int64              `json:"used_bytes"`
	CreatedAt   time.Time          `json:"created_at"`
}

func toRepository(r domain.ImageRepository) repositoryJSON {
	return repositoryJSON{r.FactoryID, r.ID, r.NamespaceID, r.Name, r.FullName(), r.QuotaBytes, r.UsedBytes, r.CreatedAt}
}

type grantJSON struct {
	GrantID     string             `json:"grant_id"`
	Principal   string             `json:"principal"`
	Capability  domain.Capability  `json:"capability"`
	NamespaceID domain.NamespaceID `json:"namespace_id,omitempty"`
	ImageRepoID domain.ImageRepoID `json:"image_repo_id,omitempty"`
	PinPrefix   string             `json:"pin_prefix,omitempty"`
	CreatedBy   string             `json:"created_by"`
	CreatedAt   time.Time          `json:"created_at"`
}

func toGrant(g domain.Grant) grantJSON {
	return grantJSON{g.ID, g.Principal.String(), g.Capability, g.NamespaceID, g.RepoID, g.PinPrefix, g.CreatedBy, g.CreatedAt}
}

type keyJSON struct {
	KeyID     string     `json:"key_id"`
	Name      string     `json:"name"`
	Principal string     `json:"principal"`
	CreatedBy string     `json:"created_by"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	Key       string     `json:"key,omitempty"` // only in the answer that made it
}

func toKey(k domain.APIKey) keyJSON {
	out := keyJSON{KeyID: k.ID, Name: k.Name, Principal: k.Principal.String(), CreatedBy: k.CreatedBy, CreatedAt: k.CreatedAt}
	if !k.ExpiresAt.IsZero() {
		out.ExpiresAt = &k.ExpiresAt
	}
	return out
}

type settingsJSON struct {
	MaxManifestBytes       int64 `json:"max_manifest_bytes"`
	MaxBlobBytes           int64 `json:"max_blob_bytes"`
	RepositoryQuotaBytes   int64 `json:"repository_quota_bytes"`
	NamespaceQuotaBytes    int64 `json:"namespace_quota_bytes"`
	GlobalQuotaBytes       int64 `json:"global_quota_bytes"`
	MaxConcurrentTransfers int   `json:"max_concurrent_transfers"`
	TokenTTLSeconds        int64 `json:"token_ttl_seconds"`
	SignedURLTTLSeconds    int64 `json:"signed_url_ttl_seconds"`
	UploadTTLSeconds       int64 `json:"upload_ttl_seconds"`
	GCGraceSeconds         int64 `json:"gc_grace_seconds"`

	StorageMode                string `json:"storage_mode"`
	ReplicationConcurrency     int    `json:"replication_concurrency"`
	HydrationConcurrency       int    `json:"hydration_concurrency"`
	ReplicationStallAgeSeconds int64  `json:"replication_stall_age_seconds"`
	EncryptRemoteBlobs         bool   `json:"encrypt_remote_blobs"`
}

func toSettings(s domain.Settings) settingsJSON {
	seconds := func(d time.Duration) int64 { return int64(d / time.Second) }
	return settingsJSON{s.MaxManifestBytes, s.MaxBlobBytes, s.RepositoryQuotaBytes, s.NamespaceQuotaBytes, s.GlobalQuotaBytes,
		s.MaxConcurrentTransfers, seconds(s.TokenTTL), seconds(s.SignedURLTTL), seconds(s.UploadTTL), seconds(s.GCGrace),
		string(s.StorageMode), s.ReplicationConcurrency, s.HydrationConcurrency, seconds(s.ReplicationStallAge), s.EncryptRemoteBlobs}
}

func (s settingsJSON) settings() (domain.Settings, error) {
	const longest = 10 * 365 * 24 * 60 * 60 // so that no duration overflows
	for _, n := range []int64{s.TokenTTLSeconds, s.SignedURLTTLSeconds, s.UploadTTLSeconds, s.GCGraceSeconds, s.ReplicationStallAgeSeconds} {
		if n < 0 || n > longest {
			return domain.Settings{}, fmt.Errorf("%w setting: a duration is out of range", domain.ErrInvalid)
		}
	}
	d := func(n int64) time.Duration { return time.Duration(n) * time.Second }
	return domain.Settings{MaxManifestBytes: s.MaxManifestBytes, MaxBlobBytes: s.MaxBlobBytes,
		RepositoryQuotaBytes: s.RepositoryQuotaBytes, NamespaceQuotaBytes: s.NamespaceQuotaBytes, GlobalQuotaBytes: s.GlobalQuotaBytes,
		MaxConcurrentTransfers: s.MaxConcurrentTransfers, TokenTTL: d(s.TokenTTLSeconds), SignedURLTTL: d(s.SignedURLTTLSeconds),
		UploadTTL: d(s.UploadTTLSeconds), GCGrace: d(s.GCGraceSeconds),
		StorageMode: domain.StorageMode(s.StorageMode), ReplicationConcurrency: s.ReplicationConcurrency,
		HydrationConcurrency: s.HydrationConcurrency, ReplicationStallAge: d(s.ReplicationStallAgeSeconds), EncryptRemoteBlobs: s.EncryptRemoteBlobs}, nil
}

// answer is what a control operation returns: a status, and a body unless nil.
type answer struct {
	status int
	body   any
	cache  string // the Cache-Control header, if not the usual
}

func list[T, J any](name string, items []T, to func(T) J) answer {
	out := make([]J, 0, len(items))
	for _, v := range items {
		out = append(out, to(v))
	}
	return answer{status: http.StatusOK, body: map[string]any{name: out}}
}

// listPage is a page of a list of the contract.
func listPage[T, J any](factory domain.FactoryID, name string, items []T, next string, to func(T) J) answer {
	a := list(name, items, to)
	body := a.body.(map[string]any)
	body["factory_id"] = factory
	if next != "" {
		body["next_page_token"] = next
	}
	return a
}

// paged reports whether a page is asked for. Grants and keys are otherwise
// listed as a whole, as they were before they had pages.
func paged(r *http.Request) bool {
	q := r.URL.Query()
	return q.Has("page_size") || q.Has("page_token") || q.Has("q")
}

// read decodes a JSON body of a route that the contract doesn't have.
func read[T any](r *http.Request) (T, error) {
	var v T
	err := decode(r, &v)
	return v, err
}

func decode(r *http.Request, v any) error {
	body, err := readBody(r)
	if err != nil {
		return err
	}
	return decodeBody(body, v)
}

func decodeBody(body []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(body))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return fmt.Errorf("%w body: %v", domain.ErrInvalid, err)
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w body: more than one value", domain.ErrInvalid)
	}
	return nil
}

type quotaJSON struct {
	QuotaBytes int64 `json:"quota_bytes"`
}

func (l *listener) controlRoutes(mux *http.ServeMux) {
	handle := func(pattern string, run func(*http.Request, domain.Caller) (answer, error)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			caller, err := l.caller(r, false)
			var a answer
			if err == nil {
				r.Body = http.MaxBytesReader(w, r.Body, maxControlBody)
				a, err = run(r, caller)
			}
			if err != nil {
				refuseControl(w, r, err)
				return
			}
			if a.body == nil {
				w.WriteHeader(a.status)
				return
			}
			if a.cache != "" {
				w.Header().Set("Cache-Control", a.cache)
			}
			writeJSON(w, a.status, a.body)
		})
	}
	nsID := func(r *http.Request) domain.NamespaceID { return domain.NamespaceID(r.PathValue("id")) }
	repoID := func(r *http.Request) domain.ImageRepoID { return domain.ImageRepoID(r.PathValue("id")) }
	c := l.Control
	l.retentionRoutes(handle)
	l.pruningRoutes(handle)
	l.storageRoutes(handle)

	handle("GET /api/v1/instance", func(*http.Request, domain.Caller) (answer, error) {
		return answer{status: http.StatusOK, body: map[string]any{"factory_id": l.FactoryID, "version": l.Version, "registry_service": l.Service}}, nil
	})

	handle("GET /api/v1/namespaces", func(r *http.Request, by domain.Caller) (answer, error) {
		page, err := pageOf(r)
		if err != nil {
			return answer{}, err
		}
		found, next, err := c.Namespaces(r.Context(), by, page)
		return listPage(l.FactoryID, "namespaces", found, next, toNamespace), err
	})
	handle("POST /api/v1/namespaces", func(r *http.Request, by domain.Caller) (answer, error) {
		var in factoryv1.CreateNamespaceRequest
		body, err := readMessage(r, &in)
		if err != nil {
			return answer{}, err
		}
		if in.ProjectId != nil && *in.ProjectId == "" {
			return answer{}, domain.Invalid("project_id", "leave it out for a namespace without a project")
		}
		more, err := extras[quotaJSON](body)
		if err != nil {
			return answer{}, err
		}
		n, err := c.CreateNamespace(r.Context(), by, domain.Namespace{Slug: in.Slug, ProjectID: in.GetProjectId(), QuotaBytes: more.QuotaBytes}, in.IdempotencyKey)
		return answer{status: http.StatusCreated, body: toNamespace(n)}, err
	})
	handle("GET /api/v1/namespaces/{id}", func(r *http.Request, by domain.Caller) (answer, error) {
		n, err := c.Namespace(r.Context(), by, nsID(r))
		return answer{status: http.StatusOK, body: toNamespace(n)}, err
	})
	handle("PATCH /api/v1/namespaces/{id}", func(r *http.Request, by domain.Caller) (answer, error) {
		in, err := read[struct {
			Slug       *string `json:"slug"`
			QuotaBytes *int64  `json:"quota_bytes"`
		}](r)
		if err != nil {
			return answer{}, err
		}
		n, err := c.UpdateNamespace(r.Context(), by, nsID(r), in.Slug, in.QuotaBytes)
		return answer{status: http.StatusOK, body: toNamespace(n)}, err
	})
	handle("DELETE /api/v1/namespaces/{id}", func(r *http.Request, by domain.Caller) (answer, error) {
		return answer{status: http.StatusNoContent}, c.DeleteNamespace(r.Context(), by, nsID(r))
	})

	handle("GET /api/v1/namespaces/{id}/repositories", func(r *http.Request, by domain.Caller) (answer, error) {
		page, err := pageOf(r)
		if err != nil {
			return answer{}, err
		}
		found, next, err := c.Repositories(r.Context(), by, nsID(r), page)
		return listPage(l.FactoryID, "repositories", found, next, toRepository), err
	})
	handle("POST /api/v1/namespaces/{id}/repositories", func(r *http.Request, by domain.Caller) (answer, error) {
		var in factoryv1.CreateImageRepositoryRequest
		body, err := readMessage(r, &in)
		if err != nil {
			return answer{}, err
		}
		more, err := extras[quotaJSON](body)
		if err != nil {
			return answer{}, err
		}
		repo, err := c.CreateRepository(r.Context(), by, domain.ImageRepository{NamespaceID: nsID(r), Name: in.Name, QuotaBytes: more.QuotaBytes}, in.IdempotencyKey)
		return answer{status: http.StatusCreated, body: toRepository(repo)}, err
	})
	handle("GET /api/v1/repositories/{id}", func(r *http.Request, by domain.Caller) (answer, error) {
		repo, err := c.Repository(r.Context(), by, repoID(r))
		return answer{status: http.StatusOK, body: toRepository(repo)}, err
	})
	handle("PATCH /api/v1/repositories/{id}", func(r *http.Request, by domain.Caller) (answer, error) {
		in, err := read[struct {
			Name       *string `json:"name"`
			QuotaBytes *int64  `json:"quota_bytes"`
		}](r)
		if err != nil {
			return answer{}, err
		}
		repo, err := c.UpdateRepository(r.Context(), by, repoID(r), in.Name, in.QuotaBytes)
		return answer{status: http.StatusOK, body: toRepository(repo)}, err
	})
	handle("DELETE /api/v1/repositories/{id}", func(r *http.Request, by domain.Caller) (answer, error) {
		return answer{status: http.StatusNoContent}, c.DeleteRepository(r.Context(), by, repoID(r))
	})
	handle("POST /api/v1/repositories/{id}/gc", func(r *http.Request, by domain.Caller) (answer, error) {
		out, err := c.Collect(r.Context(), by, repoID(r))
		return answer{status: http.StatusOK, body: map[string]any{"deleted_blobs": out.Blobs, "deleted_bytes": out.Bytes}}, err
	})

	handle("GET /api/v1/grants", func(r *http.Request, by domain.Caller) (answer, error) {
		if !paged(r) {
			found, err := c.Grants(r.Context(), by)
			return list("grants", found, toGrant), err
		}
		page, err := pageOf(r)
		if err != nil {
			return answer{}, err
		}
		found, next, err := c.GrantPage(r.Context(), by, page)
		return listPage(l.FactoryID, "grants", found, next, toGrant), err
	})
	handle("POST /api/v1/grants", func(r *http.Request, by domain.Caller) (answer, error) {
		in, err := read[struct {
			Principal   string             `json:"principal"`
			Capability  domain.Capability  `json:"capability"`
			NamespaceID domain.NamespaceID `json:"namespace_id"`
			ImageRepoID domain.ImageRepoID `json:"image_repo_id"`
			PinPrefix   string             `json:"pin_prefix"`
			Replaces    string             `json:"replaces_grant_id"`
		}](r)
		if err != nil {
			return answer{}, err
		}
		p, err := domain.ParsePrincipal(in.Principal)
		if err != nil {
			return answer{}, err
		}
		g, err := c.CreateGrant(r.Context(), by, domain.Grant{Principal: p, Capability: in.Capability, NamespaceID: in.NamespaceID,
			RepoID: in.ImageRepoID, PinPrefix: in.PinPrefix}, in.Replaces)
		return answer{status: http.StatusCreated, body: toGrant(g)}, err
	})
	handle("DELETE /api/v1/grants/{id}", func(r *http.Request, by domain.Caller) (answer, error) {
		return answer{status: http.StatusNoContent}, c.DeleteGrant(r.Context(), by, r.PathValue("id"))
	})

	handle("GET /api/v1/api-keys", func(r *http.Request, by domain.Caller) (answer, error) {
		if !paged(r) {
			found, err := c.Keys(r.Context(), by)
			return list("api_keys", found, toKey), err
		}
		page, err := pageOf(r)
		if err != nil {
			return answer{}, err
		}
		found, next, err := c.KeyPage(r.Context(), by, page)
		return listPage(l.FactoryID, "api_keys", found, next, toKey), err
	})
	handle("POST /api/v1/api-keys", func(r *http.Request, by domain.Caller) (answer, error) {
		in, err := read[struct {
			Name      string    `json:"name"`
			Personal  bool      `json:"personal"`
			ExpiresAt time.Time `json:"expires_at"`
		}](r)
		if err != nil {
			return answer{}, err
		}
		k, key, err := c.CreateKey(r.Context(), by, in.Name, in.Personal, in.ExpiresAt)
		out := toKey(k)
		out.Key = key
		return answer{status: http.StatusCreated, body: out}, err
	})
	handle("DELETE /api/v1/api-keys/{id}", func(r *http.Request, by domain.Caller) (answer, error) {
		return answer{status: http.StatusNoContent}, c.DeleteKey(r.Context(), by, r.PathValue("id"))
	})

	handle("GET /api/v1/settings", func(r *http.Request, by domain.Caller) (answer, error) {
		s, err := c.Settings(r.Context(), by)
		return answer{status: http.StatusOK, body: toSettings(s)}, err
	})
	// A setting that is left out stays as it is.
	handle("PATCH /api/v1/settings", func(r *http.Request, by domain.Caller) (answer, error) {
		body, err := readBody(r)
		if err != nil {
			return answer{}, err
		}
		s, err := c.ChangeSettings(r.Context(), by, func(now domain.Settings) (domain.Settings, error) {
			in := toSettings(now)
			if err := decodeBody(body, &in); err != nil {
				return now, err
			}
			return in.settings()
		})
		return answer{status: http.StatusOK, body: toSettings(s)}, err
	})
}
