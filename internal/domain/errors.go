// SPDX-License-Identifier: Apache-2.0

// Package domain holds Factory's core types and the ports its adapters
// implement. It imports only the standard library.
package domain

import "errors"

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
	ErrUnsupportedDigest   = errors.New("unsupported or malformed digest")
	ErrManifestInvalid     = errors.New("invalid manifest")
	ErrManifestBlobUnknown = errors.New("the manifest names content that is not in the repository")
)
