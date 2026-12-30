// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"

	commonv1 "github.com/Work-Fort/Proto/gen/go/workfort/common/v1"
	factoryv1 "github.com/Work-Fort/Proto/gen/go/workfort/factory/v1"
)

// The messages of the contract about old tags, garbage and storage.
type (
	RetentionRule        = factoryv1.RetentionRule
	FortRetentionPolicy  = factoryv1.FortRetentionPolicy
	RetentionPolicy      = factoryv1.RetentionPolicy
	RetentionPreview     = factoryv1.PreviewRetentionResponse
	RetentionResult      = factoryv1.ApplyRetentionResponse
	RepositoryStorage    = factoryv1.RepositoryStorage
	Garbage              = factoryv1.RunGCResponse
	StorageUsage         = commonv1.StorageUsage
	retentionSource      = factoryv1.RetentionPolicySource
	fortRetentionRequest = factoryv1.UpdateFortRetentionPolicyRequest
)

const sourcePrefix = "RETENTION_POLICY_SOURCE_"

func sourceOf(name string) (retentionSource, error) {
	source := retentionSource(factoryv1.RetentionPolicySource_value[sourcePrefix+strings.ToUpper(name)])
	if source == factoryv1.RetentionPolicySource_RETENTION_POLICY_SOURCE_UNSPECIFIED {
		return source, fmt.Errorf("%q is not default or custom", name)
	}
	return source, nil
}

// RetentionSourceName is default or custom.
func RetentionSourceName(source retentionSource) string {
	return strings.ToLower(strings.TrimPrefix(source.String(), sourcePrefix))
}

// FortRetention returns the rule of all repositories without one of their own.
func (c *Client) FortRetention(ctx context.Context) (Answer[*FortRetentionPolicy], error) {
	return askFor(ctx, c, &FortRetentionPolicy{}, http.MethodGet, []string{"retention-policy"}, nil, nil)
}

// SetFortRetention replaces that rule, if revision is still its newest.
func (c *Client) SetFortRetention(ctx context.Context, rule *RetentionRule, revision int64) (Answer[*FortRetentionPolicy], error) {
	out := &FortRetentionPolicy{}
	body, err := encode(&fortRetentionRequest{Rule: rule, ExpectedRevision: revision}, nil)
	if err != nil {
		return Answer[*FortRetentionPolicy]{Body: out}, err
	}
	return askFor(ctx, c, out, http.MethodPut, []string{"retention-policy"}, nil, body)
}

// Retention returns which rule a repository has.
func (c *Client) Retention(ctx context.Context, repo string) (Answer[*RetentionPolicy], error) {
	return askFor(ctx, c, &RetentionPolicy{}, http.MethodGet, []string{"repositories", repo, "retention-policy"}, nil, nil)
}

// RetentionChoice is a rule for one repository, if Source is custom, or that of
// the Fort as it was at FortRevision, if it is default.
type RetentionChoice struct {
	Source       string
	Rule         *RetentionRule
	Revision     int64
	FortRevision int64
}

// SetRetention replaces the rule of a repository, if the revisions are still the
// newest.
func (c *Client) SetRetention(ctx context.Context, repo string, choice RetentionChoice) (Answer[*RetentionPolicy], error) {
	out := &RetentionPolicy{}
	source, err := sourceOf(choice.Source)
	if err != nil {
		return Answer[*RetentionPolicy]{Body: out}, err
	}
	body, err := encode(&factoryv1.UpdateRetentionPolicyRequest{Source: source, Rule: choice.Rule,
		ExpectedRevision: choice.Revision, ExpectedFortDefaultRevision: choice.FortRevision}, nil)
	if err != nil {
		return Answer[*RetentionPolicy]{Body: out}, err
	}
	return askFor(ctx, c, out, http.MethodPut, []string{"repositories", repo, "retention-policy"}, nil, body)
}

// PreviewRetention lists what the rule of a repository would delete, or else
// what candidate would, which is not saved. page has no query.
func (c *Client) PreviewRetention(ctx context.Context, repo string, candidate *RetentionRule, page Page) (Answer[*RetentionPreview], error) {
	out := &RetentionPreview{}
	if page.Size > math.MaxInt32 || page.Size < math.MinInt32 {
		return Answer[*RetentionPreview]{Body: out}, fmt.Errorf("%d is no size of a page", page.Size)
	}
	body, err := encode(&factoryv1.PreviewRetentionRequest{CandidateRule: candidate, PageSize: int32(page.Size), PageToken: page.Token}, nil)
	if err != nil {
		return Answer[*RetentionPreview]{Body: out}, err
	}
	return askFor(ctx, c.patient(), out, http.MethodPost, []string{"repositories", repo, "retention", "preview"}, nil, body)
}

// ApplyRetention deletes all that a preview listed. The caller has confirmed
// that. For key see CreateNamespace.
func (c *Client) ApplyRetention(ctx context.Context, repo, preview, key string) (Answer[*RetentionResult], error) {
	out := &RetentionResult{}
	body, err := encode(&factoryv1.ApplyRetentionRequest{PreviewToken: preview, Confirm: true, IdempotencyKey: idempotencyKey(key)}, nil)
	if err != nil {
		return Answer[*RetentionResult]{Body: out}, err
	}
	return askFor(ctx, c.patient(), out, http.MethodPost, []string{"repositories", repo, "retention", "apply"}, nil, body)
}

// RepositoryStorage says what a repository uses.
func (c *Client) RepositoryStorage(ctx context.Context, repo string) (Answer[*RepositoryStorage], error) {
	return askFor(ctx, c, &RepositoryStorage{}, http.MethodGet, []string{"repositories", repo, "storage"}, nil, nil)
}

// CollectGarbage counts what no tag or pin leads to in any repository, and
// deletes it if sweep.
func (c *Client) CollectGarbage(ctx context.Context, sweep bool) (Answer[*Garbage], error) {
	out, mode := &Garbage{}, factoryv1.GCMode_GC_MODE_DRY_RUN
	if sweep {
		mode = factoryv1.GCMode_GC_MODE_SWEEP
	}
	body, err := encode(&factoryv1.RunGCRequest{Mode: mode}, nil)
	if err != nil {
		return Answer[*Garbage]{Body: out}, err
	}
	return askFor(ctx, c.patient(), out, http.MethodPost, []string{"gc"}, nil, body)
}

// Collected is what was deleted from one repository.
type Collected struct {
	DeletedBlobs int64 `json:"deleted_blobs"`
	DeletedBytes int64 `json:"deleted_bytes"`
}

// CollectRepository deletes the blobs of a repository that have no manifest
// there. The API can't only count them.
func (c *Client) CollectRepository(ctx context.Context, repo string) (Answer[Collected], error) {
	return ask[Collected](ctx, c.patient(), http.MethodPost, []string{"repositories", repo, "gc"}, nil, nil)
}

// StorageUsage says what the repositories use that the caller may read. page has
// no query.
func (c *Client) StorageUsage(ctx context.Context, page Page) (Answer[*StorageUsage], error) {
	raw, err := c.send(ctx, http.MethodGet, "/v1/storage/usage", page.values(), nil) // the same path in every service
	return understood(&StorageUsage{}, raw, err)
}

// StorageStatus says where the blobs are.
type StorageStatus struct {
	StorageMode          string `json:"storage_mode"`
	EncryptRemoteBlobs   bool   `json:"encrypt_remote_blobs"`
	EncryptionConfigured bool   `json:"encryption_configured"`
	ActiveKeyID          string `json:"active_key_id"`

	TotalBlobs           int64 `json:"total_blobs"`
	TotalBytes           int64 `json:"total_bytes"`
	EncryptedBlobs       int64 `json:"encrypted_blobs"`
	EncryptedBytes       int64 `json:"encrypted_bytes"`
	PlaintextRemoteBlobs int64 `json:"plaintext_remote_blobs"`
	PlaintextRemoteBytes int64 `json:"plaintext_remote_bytes"`
	UnsyncedBlobs        int64 `json:"unsynced_blobs"`
	UnsyncedBytes        int64 `json:"unsynced_bytes"`

	PendingBlobs        int64 `json:"pending_blobs"`
	PendingBytes        int64 `json:"pending_bytes"`
	PendingEncryptBlobs int64 `json:"pending_encrypt_blobs"`
	PendingDecryptBlobs int64 `json:"pending_decrypt_blobs"`
	FailedReplications  int64 `json:"failed_replications"`
	OldestAgeSeconds    int64 `json:"oldest_age_seconds"`
	Stalled             bool  `json:"stalled"`

	PendingPlaintextRemovals int64 `json:"pending_plaintext_removals"`
	FailedPlaintextRemovals  int64 `json:"failed_plaintext_removals"`
	DurabilityIncidents      int64 `json:"durability_incidents"`
}

// StorageStatus asks where the blobs are.
func (c *Client) StorageStatus(ctx context.Context) (Answer[StorageStatus], error) {
	return ask[StorageStatus](ctx, c, http.MethodGet, []string{"storage", "status"}, nil, nil)
}

// Settings are the runtime settings of the service.
type Settings struct {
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

// StorageSettings are the settings to change. What is nil stays as it is.
type StorageSettings struct {
	StorageMode                *string `json:"storage_mode,omitempty"`
	EncryptRemoteBlobs         *bool   `json:"encrypt_remote_blobs,omitempty"`
	ReplicationConcurrency     *int    `json:"replication_concurrency,omitempty"`
	HydrationConcurrency       *int    `json:"hydration_concurrency,omitempty"`
	ReplicationStallAgeSeconds *int64  `json:"replication_stall_age_seconds,omitempty"`
}

// Settings returns the runtime settings.
func (c *Client) Settings(ctx context.Context) (Answer[Settings], error) {
	return ask[Settings](ctx, c, http.MethodGet, []string{"settings"}, nil, nil)
}

// ChangeSettings changes what is not nil, and returns all settings.
func (c *Client) ChangeSettings(ctx context.Context, change StorageSettings) (Answer[Settings], error) {
	body, err := json.Marshal(change)
	if err != nil {
		return Answer[Settings]{}, err
	}
	return ask[Settings](ctx, c, http.MethodPatch, []string{"settings"}, nil, body)
}

// Queued is what the service does from now on.
type Queued struct {
	QueuedBlobs int64 `json:"queued_blobs"`
	QueuedBytes int64 `json:"queued_bytes"`
}

// DecryptStorage has the encrypted copies in object storage replaced by plain
// ones. The caller has confirmed that.
func (c *Client) DecryptStorage(ctx context.Context) (Answer[Queued], error) {
	return ask[Queued](ctx, c, http.MethodPost, []string{"storage", "decrypt"}, nil, []byte(`{"confirm":true}`))
}

// HydrateStorage has blobs that are missing on the disk fetched from object
// storage.
func (c *Client) HydrateStorage(ctx context.Context) (Answer[Queued], error) {
	return ask[Queued](ctx, c.patient(), http.MethodPost, []string{"storage", "hydrate"}, nil, nil)
}
