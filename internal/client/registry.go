// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	factoryv1 "github.com/Work-Fort/Proto/gen/go/workfort/factory/v1"
	"github.com/google/uuid"
)

// The messages of the contract that callers read.
type (
	Image      = factoryv1.ImageManifest
	ImageList  = factoryv1.ListImagesResponse
	Pin        = factoryv1.ImagePin
	PinList    = factoryv1.ListPinsResponse
	DeletedPin = factoryv1.DeletePinResponse
	TagPolicy  = factoryv1.TagPolicy
)

// Page asks for a part of a list. Its zero value is the first page of all.
type Page struct {
	Query string
	Token string
	Size  int // 0 leaves it to the server
}

func (p Page) values() url.Values {
	q := url.Values{}
	if p.Query != "" {
		q.Set("q", p.Query)
	}
	if p.Token != "" {
		q.Set("page_token", p.Token)
	}
	if p.Size != 0 {
		q.Set("page_size", strconv.Itoa(p.Size))
	}
	return q
}

// Instance says which Factory answers.
type Instance struct {
	FactoryID       string `json:"factory_id"`
	Version         string `json:"version"`
	RegistryService string `json:"registry_service"`
}

// Namespace has no quota, use and time for who only reads repositories in it.
type Namespace struct {
	NamespaceID string     `json:"namespace_id"`
	Slug        string     `json:"slug"`
	ProjectID   string     `json:"project_id"`
	QuotaBytes  *int64     `json:"quota_bytes"`
	UsedBytes   *int64     `json:"used_bytes"`
	CreatedAt   *time.Time `json:"created_at"`
}

// NamespaceList is a page of namespaces.
type NamespaceList struct {
	Namespaces    []Namespace `json:"namespaces"`
	NextPageToken string      `json:"next_page_token"`
}

// Repository is an image repository.
type Repository struct {
	ImageRepoID string    `json:"image_repo_id"`
	NamespaceID string    `json:"namespace_id"`
	Name        string    `json:"name"`
	FullName    string    `json:"full_name"`
	QuotaBytes  int64     `json:"quota_bytes"`
	UsedBytes   int64     `json:"used_bytes"`
	CreatedAt   time.Time `json:"created_at"`
}

// RepositoryList is a page of repositories.
type RepositoryList struct {
	Repositories  []Repository `json:"repositories"`
	NextPageToken string       `json:"next_page_token"`
}

// idempotencyKey returns key, or a new one.
func idempotencyKey(key string) string {
	if key == "" {
		return uuid.NewString()
	}
	return key
}

func withQuota(quota *int64) map[string]any {
	if quota == nil {
		return nil
	}
	return map[string]any{"quota_bytes": *quota}
}

// Instance asks which Factory this is.
func (c *Client) Instance(ctx context.Context) (Answer[Instance], error) {
	return ask[Instance](ctx, c, http.MethodGet, []string{"instance"}, nil, nil)
}

// Namespaces lists the namespaces that the caller may see.
func (c *Client) Namespaces(ctx context.Context, page Page) (Answer[NamespaceList], error) {
	return ask[NamespaceList](ctx, c, http.MethodGet, []string{"namespaces"}, page.values(), nil)
}

// Namespace returns one namespace.
func (c *Client) Namespace(ctx context.Context, id string) (Answer[Namespace], error) {
	return ask[Namespace](ctx, c, http.MethodGet, []string{"namespaces", id}, nil, nil)
}

// CreateNamespace makes a namespace. project and quota are optional, and so is
// key: the same request with the same key gets its original answer.
func (c *Client) CreateNamespace(ctx context.Context, slug, project string, quota *int64, key string) (Answer[Namespace], error) {
	in := &factoryv1.CreateNamespaceRequest{Slug: slug, IdempotencyKey: idempotencyKey(key)}
	if project != "" {
		in.ProjectId = &project
	}
	body, err := encode(in, withQuota(quota))
	if err != nil {
		return Answer[Namespace]{}, err
	}
	return ask[Namespace](ctx, c, http.MethodPost, []string{"namespaces"}, nil, body)
}

// UpdateNamespace changes what is not nil.
func (c *Client) UpdateNamespace(ctx context.Context, id string, slug *string, quota *int64) (Answer[Namespace], error) {
	body, err := json.Marshal(struct {
		Slug       *string `json:"slug,omitempty"`
		QuotaBytes *int64  `json:"quota_bytes,omitempty"`
	}{slug, quota})
	if err != nil {
		return Answer[Namespace]{}, err
	}
	return ask[Namespace](ctx, c, http.MethodPatch, []string{"namespaces", id}, nil, body)
}

// DeleteNamespace deletes an empty namespace.
func (c *Client) DeleteNamespace(ctx context.Context, id string) error {
	_, err := c.call(ctx, http.MethodDelete, []string{"namespaces", id}, nil, nil)
	return err
}

// Repositories lists the repositories of a namespace.
func (c *Client) Repositories(ctx context.Context, namespace string, page Page) (Answer[RepositoryList], error) {
	return ask[RepositoryList](ctx, c, http.MethodGet, []string{"namespaces", namespace, "repositories"}, page.values(), nil)
}

// Repository returns one repository.
func (c *Client) Repository(ctx context.Context, id string) (Answer[Repository], error) {
	return ask[Repository](ctx, c, http.MethodGet, []string{"repositories", id}, nil, nil)
}

// CreateRepository makes a repository; see CreateNamespace.
func (c *Client) CreateRepository(ctx context.Context, namespace, name string, quota *int64, key string) (Answer[Repository], error) {
	body, err := encode(&factoryv1.CreateImageRepositoryRequest{Name: name, IdempotencyKey: idempotencyKey(key)}, withQuota(quota))
	if err != nil {
		return Answer[Repository]{}, err
	}
	return ask[Repository](ctx, c, http.MethodPost, []string{"namespaces", namespace, "repositories"}, nil, body)
}

// UpdateRepository changes what is not nil.
func (c *Client) UpdateRepository(ctx context.Context, id string, name *string, quota *int64) (Answer[Repository], error) {
	body, err := json.Marshal(struct {
		Name       *string `json:"name,omitempty"`
		QuotaBytes *int64  `json:"quota_bytes,omitempty"`
	}{name, quota})
	if err != nil {
		return Answer[Repository]{}, err
	}
	return ask[Repository](ctx, c, http.MethodPatch, []string{"repositories", id}, nil, body)
}

// DeleteRepository deletes a repository with its images.
func (c *Client) DeleteRepository(ctx context.Context, id string) error {
	_, err := c.call(ctx, http.MethodDelete, []string{"repositories", id}, nil, nil)
	return err
}

// Images lists the images of a repository.
func (c *Client) Images(ctx context.Context, repo string, page Page) (Answer[*ImageList], error) {
	return askFor(ctx, c, &ImageList{}, http.MethodGet, []string{"repositories", repo, "images"}, page.values(), nil)
}

// Image returns one image.
func (c *Client) Image(ctx context.Context, repo, digest string) (Answer[*Image], error) {
	return askFor(ctx, c, &Image{}, http.MethodGet, []string{"repositories", repo, "images", digest}, nil, nil)
}

// PinChange is what a pin says.
type PinChange struct {
	Digest string
	Kind   string // see PinKind
	Note   string
}

const pinKindPrefix = "IMAGE_PIN_KIND_"

// PinKind returns the kind of pin that people call deployed, rollback or release.
func PinKind(name string) (factoryv1.ImagePinKind, error) {
	kind := factoryv1.ImagePinKind(factoryv1.ImagePinKind_value[pinKindPrefix+strings.ToUpper(name)])
	if kind == factoryv1.ImagePinKind_IMAGE_PIN_KIND_UNSPECIFIED {
		return kind, fmt.Errorf("%q is not deployed, rollback or release", name)
	}
	return kind, nil
}

// PinKindName is the reverse of PinKind.
func PinKindName(kind factoryv1.ImagePinKind) string {
	return strings.ToLower(strings.TrimPrefix(kind.String(), pinKindPrefix))
}

// Pins lists the pins of a repository.
func (c *Client) Pins(ctx context.Context, repo string, page Page) (Answer[*PinList], error) {
	return askFor(ctx, c, &PinList{}, http.MethodGet, []string{"repositories", repo, "pins"}, page.values(), nil)
}

// CreatePin pins an image. owner is the prefix of the grants that may change
// the pin, or nil for that of the caller. For key see CreateNamespace.
func (c *Client) CreatePin(ctx context.Context, repo, name string, pin PinChange, owner *string, key string) (Answer[*Pin], error) {
	out := &Pin{}
	kind, err := PinKind(pin.Kind)
	if err != nil {
		return Answer[*Pin]{Body: out}, err
	}
	var more map[string]any
	if owner != nil {
		more = map[string]any{"owner_scope": *owner}
	}
	body, err := encode(&factoryv1.CreatePinRequest{PinName: name, Digest: pin.Digest, Kind: kind, Note: pin.Note,
		IdempotencyKey: idempotencyKey(key)}, more)
	if err != nil {
		return Answer[*Pin]{Body: out}, err
	}
	return askFor(ctx, c, out, http.MethodPost, []string{"repositories", repo, "pins"}, nil, body)
}

// UpdatePin replaces all that a pin says, if revision is still its newest.
func (c *Client) UpdatePin(ctx context.Context, repo, name string, pin PinChange, revision int64) (Answer[*Pin], error) {
	out := &Pin{}
	kind, err := PinKind(pin.Kind)
	if err != nil {
		return Answer[*Pin]{Body: out}, err
	}
	body, err := encode(&factoryv1.UpdatePinRequest{Digest: pin.Digest, Kind: kind, Note: pin.Note, ExpectedRevision: revision}, nil)
	if err != nil {
		return Answer[*Pin]{Body: out}, err
	}
	return askFor(ctx, c, out, http.MethodPut, []string{"repositories", repo, "pins", name}, nil, body)
}

// DeletePin deletes a pin, if revision is still its newest.
func (c *Client) DeletePin(ctx context.Context, repo, name string, revision int64) (Answer[*DeletedPin], error) {
	out := &DeletedPin{}
	body, err := encode(&factoryv1.DeletePinRequest{ExpectedRevision: revision}, nil)
	if err != nil {
		return Answer[*DeletedPin]{Body: out}, err
	}
	return askFor(ctx, c, out, http.MethodPost, []string{"repositories", repo, "pins", name, "delete"}, nil, body)
}

// TagPolicy returns which tags of a repository are immutable.
func (c *Client) TagPolicy(ctx context.Context, repo string) (Answer[*TagPolicy], error) {
	return askFor(ctx, c, &TagPolicy{}, http.MethodGet, []string{"repositories", repo, "tag-policy"}, nil, nil)
}

// SetTagPolicy replaces all patterns, if revision is still the policy's newest.
func (c *Client) SetTagPolicy(ctx context.Context, repo string, patterns []string, revision int64) (Answer[*TagPolicy], error) {
	out := &TagPolicy{}
	body, err := encode(&factoryv1.UpdateTagPolicyRequest{ImmutablePatterns: patterns, ExpectedRevision: revision}, nil)
	if err != nil {
		return Answer[*TagPolicy]{Body: out}, err
	}
	return askFor(ctx, c, out, http.MethodPut, []string{"repositories", repo, "tag-policy"}, nil, body)
}
