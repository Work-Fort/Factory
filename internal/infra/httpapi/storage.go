// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"net/http"

	"github.com/Work-Fort/Factory/internal/app"
	"github.com/Work-Fort/Factory/internal/domain"
)

type storageStatusJSON struct {
	StorageMode          domain.StorageMode `json:"storage_mode"`
	EncryptRemoteBlobs   bool               `json:"encrypt_remote_blobs"`
	EncryptionConfigured bool               `json:"encryption_configured"`
	ActiveKeyID          string             `json:"active_key_id"`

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

func toStorageStatus(s app.StorageReport) storageStatusJSON {
	h, b := s.Holdings, s.Backlog
	return storageStatusJSON{
		StorageMode: s.Mode, EncryptRemoteBlobs: s.Encrypt, EncryptionConfigured: s.KeyRing, ActiveKeyID: s.ActiveKey,
		TotalBlobs: h.Total.Blobs, TotalBytes: h.Total.Bytes, EncryptedBlobs: h.Encrypted.Blobs, EncryptedBytes: h.Encrypted.Bytes,
		PlaintextRemoteBlobs: h.Plain.Blobs, PlaintextRemoteBytes: h.Plain.Bytes, UnsyncedBlobs: h.Unsynced.Blobs, UnsyncedBytes: h.Unsynced.Bytes,
		PendingBlobs: b.Blobs, PendingBytes: b.Bytes, PendingEncryptBlobs: b.Encrypt, PendingDecryptBlobs: b.Decrypt,
		FailedReplications: b.Failed, OldestAgeSeconds: int64(s.OldestAge.Seconds()), Stalled: s.Stalled,
		PendingPlaintextRemovals: h.PlainRemovals, FailedPlaintextRemovals: h.FailedPlainRemovals, DurabilityIncidents: s.Incidents,
	}
}

type queuedJSON struct {
	QueuedBlobs int64 `json:"queued_blobs"`
	QueuedBytes int64 `json:"queued_bytes"`
}

func queued(a domain.Amount) answer {
	return answer{status: http.StatusOK, body: queuedJSON{a.Blobs, a.Bytes}}
}

// storageRoutes are for service admins only.
func (l *listener) storageRoutes(handle handler) {
	c := l.Control
	handle("GET /api/v1/storage/status", func(r *http.Request, by domain.Caller) (answer, error) {
		s, err := c.StorageStatus(r.Context(), by)
		return answer{status: http.StatusOK, body: toStorageStatus(s)}, err
	})
	handle("POST /api/v1/storage/decrypt", func(r *http.Request, by domain.Caller) (answer, error) {
		in, err := read[struct {
			Confirm bool `json:"confirm"`
		}](r)
		if err != nil {
			return answer{}, err
		}
		n, err := c.DecryptStorage(r.Context(), by, in.Confirm)
		return queued(n), err
	})
	handle("POST /api/v1/storage/hydrate", func(r *http.Request, by domain.Caller) (answer, error) {
		n, err := c.RestoreStorage(r.Context(), by)
		return queued(n), err
	})
}
