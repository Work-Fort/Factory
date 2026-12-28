// SPDX-License-Identifier: Apache-2.0

// Package domain holds Factory's core types and the ports its adapters
// implement. It imports only the standard library.
package domain

import (
	"errors"
	"fmt"
)

// Sentinel errors. Adapters wrap them with %w; match them with errors.Is.
var (
	ErrUnauthenticated = errors.New("unauthenticated")
	// ErrKeysPending means a token can't be judged yet, because the issuer's
	// keys are being fetched. Asking again shortly may work.
	ErrKeysPending = errors.New("signing keys are not available yet")
	// ErrInsufficientScope means that another registry token may be allowed to do
	// it. It doesn't say whether the repository exists.
	ErrInsufficientScope   = errors.New("the token does not allow this")
	ErrForbidden           = errors.New("forbidden")
	ErrNotFound            = errors.New("not found")
	ErrConflict            = errors.New("already exists")
	ErrIdempotencyMismatch = errors.New("the idempotency key was used for something else")
	ErrInvalid             = errors.New("invalid")
	ErrInUse               = errors.New("still needed")
	ErrQuotaExceeded       = errors.New("storage quota exceeded")
	ErrTooLarge            = errors.New("too large")
	ErrBusy                = errors.New("too many transfers under way")
	ErrOffset              = errors.New("the chunk does not start where the upload ends")
	ErrDigestMismatch      = errors.New("the content does not match its digest")
	// ErrCiphertext means that encrypted content was changed, cut off or moved.
	ErrCiphertext = errors.New("the encrypted content is not authentic")
	// ErrHydrating means that a blob is being brought back to the disk.
	ErrHydrating         = errors.New("the blob is being fetched from the backup: try again shortly")
	ErrUnsupportedDigest = errors.New("unsupported or malformed digest")
	ErrManifestInvalid   = errors.New("invalid manifest")
	// ErrProtected means that a pin or an immutable tag keeps it as it is.
	ErrProtected = errors.New("protected by a pin or the tag policy")
	// ErrFenced means that a blob was deleted or pushed again meanwhile.
	ErrFenced = errors.New("the blob is no longer the one that was asked about")
	// ErrCollecting means that garbage collection holds changes back.
	ErrCollecting          = errors.New("garbage collection is running: try again later")
	ErrInvalidGCMode       = errors.New("the mode must be GC_MODE_DRY_RUN or GC_MODE_SWEEP")
	ErrManifestIncomplete  = errors.New("a child manifest or blob that the manifest needs is missing")
	ErrManifestBlobUnknown = errors.New("the manifest names content that is not in the repository")
)

// Which thing was not found. Each is an ErrNotFound, and also stands for one
// that the caller may not see.
var (
	ErrNamespaceNotFound  = fmt.Errorf("namespace %w", ErrNotFound)
	ErrRepositoryNotFound = fmt.Errorf("image repository %w", ErrNotFound)
	ErrManifestNotFound   = fmt.Errorf("manifest %w", ErrNotFound)
	ErrPinNotFound        = fmt.Errorf("pin %w", ErrNotFound)
)
