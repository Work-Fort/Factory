// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"encoding/json"
	"net/http"
	"time"
)

// GrantRequest says who may do what, and where: on a repository, on a namespace,
// or on the service if both are "".
type GrantRequest struct {
	Principal   string `json:"principal"`
	Capability  string `json:"capability"`
	NamespaceID string `json:"namespace_id,omitempty"`
	ImageRepoID string `json:"image_repo_id,omitempty"`
	PinPrefix   string `json:"pin_prefix,omitempty"`
}

// Grant is a grant that was made.
type Grant struct {
	GrantRequest
	GrantID   string    `json:"grant_id"`
	CreatedBy string    `json:"created_by"`
	CreatedAt time.Time `json:"created_at"`
}

// GrantList is a page of grants.
type GrantList struct {
	Grants        []Grant `json:"grants"`
	NextPageToken string  `json:"next_page_token"`
}

// APIKey is what is known about a key. Only the answer that made it has the Key.
type APIKey struct {
	KeyID     string     `json:"key_id"`
	Name      string     `json:"name"`
	Principal string     `json:"principal"`
	CreatedBy string     `json:"created_by"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at"` // nil: never
	Key       string     `json:"key"`
}

// APIKeyList is a page of keys.
type APIKeyList struct {
	APIKeys       []APIKey `json:"api_keys"`
	NextPageToken string   `json:"next_page_token"`
}

// Grants lists the grants that the caller may change.
func (c *Client) Grants(ctx context.Context, page Page) (Answer[GrantList], error) {
	return ask[GrantList](ctx, c, http.MethodGet, []string{"grants"}, page.values(), nil)
}

// CreateGrant makes a grant. Unless replaces is "", it takes the place of the
// grant with that ID, in one step.
func (c *Client) CreateGrant(ctx context.Context, grant GrantRequest, replaces string) (Answer[Grant], error) {
	body, err := json.Marshal(struct {
		GrantRequest
		Replaces string `json:"replaces_grant_id,omitempty"`
	}{grant, replaces})
	if err != nil {
		return Answer[Grant]{}, err
	}
	return ask[Grant](ctx, c, http.MethodPost, []string{"grants"}, nil, body)
}

// DeleteGrant takes a grant away.
func (c *Client) DeleteGrant(ctx context.Context, id string) error {
	_, err := c.call(ctx, http.MethodDelete, []string{"grants", id}, nil, nil)
	return err
}

// APIKeys lists the caller's own keys, or all for a service admin.
func (c *Client) APIKeys(ctx context.Context, page Page) (Answer[APIKeyList], error) {
	return ask[APIKeyList](ctx, c, http.MethodGet, []string{"api-keys"}, page.values(), nil)
}

// CreateAPIKey makes a key that signs in as the caller if it is personal, and
// else as a principal of its own. expires is nil for never.
func (c *Client) CreateAPIKey(ctx context.Context, name string, personal bool, expires *time.Time) (Answer[APIKey], error) {
	body, err := json.Marshal(struct {
		Name      string     `json:"name"`
		Personal  bool       `json:"personal"`
		ExpiresAt *time.Time `json:"expires_at,omitempty"`
	}{name, personal, expires})
	if err != nil {
		return Answer[APIKey]{}, err
	}
	return ask[APIKey](ctx, c, http.MethodPost, []string{"api-keys"}, nil, body)
}

// DeleteAPIKey deletes a key, which can't sign in from then on.
func (c *Client) DeleteAPIKey(ctx context.Context, id string) error {
	_, err := c.call(ctx, http.MethodDelete, []string{"api-keys", id}, nil, nil)
	return err
}
