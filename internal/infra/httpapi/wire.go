// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	factoryv1 "github.com/Work-Fort/Proto/gen/go/workfort/factory/v1"
	"github.com/Work-Fort/Proto/wire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Work-Fort/Factory/internal/app"
	"github.com/Work-Fort/Factory/internal/domain"
)

// readBody reads a JSON body. Asking for the content type keeps web pages of
// other origins from sending one without a preflight.
func readBody(r *http.Request) ([]byte, error) {
	if kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || kind != "application/json" {
		return nil, domain.Invalid("body", "it must be application/json")
	}
	body, err := io.ReadAll(r.Body)
	var large *http.MaxBytesError
	if errors.As(err, &large) {
		return nil, domain.Invalid("body", "it is larger than %d bytes", large.Limit)
	}
	return body, err
}

// readMessage decodes a message of the contract, and also returns the body, for
// fields that the contract doesn't have.
func readMessage(r *http.Request, m proto.Message) ([]byte, error) {
	body, err := readBody(r)
	if err != nil {
		return nil, err
	}
	if err := wire.Unmarshal(body, m); err != nil {
		// Its text varies on purpose, and quotes the request.
		return nil, domain.Invalid("body", "it is no %s", m.ProtoReflect().Descriptor().Name())
	}
	return body, nil
}

func message(status int, m proto.Message) (answer, error) {
	body, err := wire.Marshal(m)
	return answer{status: status, body: json.RawMessage(body)}, err
}

func stamp(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

func pageOf(r *http.Request) (app.Page, error) {
	q := r.URL.Query()
	page := app.Page{Token: q.Get("page_token"), Query: q.Get("q")}
	if size := q.Get("page_size"); size != "" {
		n, err := strconv.ParseInt(size, 10, 32)
		if err != nil {
			return page, domain.Invalid("page_size", "it is no number")
		}
		page.Size = int(n)
	}
	return page, nil
}

var pinKinds = map[domain.PinKind]factoryv1.ImagePinKind{
	domain.PinDeployed: factoryv1.ImagePinKind_IMAGE_PIN_KIND_DEPLOYED,
	domain.PinRollback: factoryv1.ImagePinKind_IMAGE_PIN_KIND_ROLLBACK,
	domain.PinRelease:  factoryv1.ImagePinKind_IMAGE_PIN_KIND_RELEASE,
}

// pinKind returns "" for what is not a kind.
func pinKind(k factoryv1.ImagePinKind) domain.PinKind {
	for own, theirs := range pinKinds {
		if theirs == k {
			return own
		}
	}
	return ""
}

func toPin(r domain.ImageRepository, p domain.Pin) *factoryv1.ImagePin {
	return &factoryv1.ImagePin{FactoryId: string(r.FactoryID), NamespaceId: string(r.NamespaceID), ImageRepoId: string(r.ID),
		PinName: p.Name, Digest: string(p.Digest), Kind: pinKinds[p.Kind], Note: p.Note, Revision: p.Revision,
		CreatedAt: stamp(p.CreatedAt), UpdatedAt: stamp(p.UpdatedAt), UpdatedBy: p.UpdatedBy}
}

func toPolicy(r domain.ImageRepository, p domain.TagPolicy) *factoryv1.TagPolicy {
	return &factoryv1.TagPolicy{FactoryId: string(r.FactoryID), NamespaceId: string(r.NamespaceID), ImageRepoId: string(r.ID),
		ImmutablePatterns: p.Patterns, Revision: p.Revision, UpdatedAt: stamp(p.UpdatedAt)}
}

// base is where clients find this listener.
func (l *listener) base(r *http.Request) string {
	if base := strings.TrimRight(l.PublicURL, "/"); base != "" {
		return base
	}
	if r.TLS != nil {
		return "https://" + r.Host
	}
	return "http://" + r.Host
}

// origin is the host, and port if needed, in pull references.
func (l *listener) origin(r *http.Request) string {
	if u, err := url.Parse(l.base(r)); err == nil {
		return u.Host
	}
	return r.Host
}

func toImage(origin string, r domain.ImageRepository, i domain.Image) *factoryv1.ImageManifest {
	name := origin + "/" + r.FullName()
	out := &factoryv1.ImageManifest{FactoryId: string(r.FactoryID), ImageRepoId: string(r.ID), NamespaceId: string(r.NamespaceID),
		FullName: r.FullName(), Digest: string(i.Digest), MediaType: i.MediaType, SizeBytes: i.Size,
		PushedAt: stamp(i.CreatedAt), PushedBy: i.PushedBy, PullRef: name + "@" + string(i.Digest)}
	for _, t := range i.Tags {
		out.Tags = append(out.Tags, &factoryv1.ImageTag{Name: t.Name, PullRef: name + ":" + t.Name, Protected: t.Protected,
			UpdatedAt: stamp(t.UpdatedAt), PushedBy: t.PushedBy})
	}
	for _, p := range i.Platforms {
		out.Platforms = append(out.Platforms, &factoryv1.ImagePlatform{Digest: string(p.Digest), Os: p.OS, Architecture: p.Architecture,
			Variant: p.Variant, SizeBytes: p.Size, MediaType: p.MediaType})
	}
	for _, p := range i.Pins {
		out.Pins = append(out.Pins, toPin(r, p))
	}
	claims := &factoryv1.UntrustedClientMetadata{Annotations: i.Annotations}
	if i.Config != nil {
		claims.Labels = i.Config.Labels
	}
	if i.ImportRef != "" {
		claims.ImportSourceRef = &i.ImportRef
	}
	if i.ImportDigest != "" {
		claims.ImportSourceDigest = &i.ImportDigest
	}
	if proto.Size(claims) > 0 {
		out.ClientMetadata = claims
	}
	return out
}

// factoryError says why a control operation was refused, and with which status.
func factoryError(r *http.Request, err error) (int, *factoryv1.FactoryError) {
	var stale *domain.StaleRevisionError
	if errors.As(err, &stale) {
		return http.StatusConflict, &factoryv1.FactoryError{Code: factoryv1.FactoryErrorCode_FACTORY_ERROR_CODE_STALE_REVISION,
			Message: err.Error(), CurrentRevision: stale.Current}
	}
	var old *domain.StaleError
	if errors.As(err, &old) {
		return http.StatusConflict, &factoryv1.FactoryError{Code: factoryv1.FactoryErrorCode_FACTORY_ERROR_CODE_STALE_REVISION,
			Message: err.Error(), Field: old.Field, CurrentRevision: old.Current}
	}
	for _, known := range []struct {
		err    error
		status int
		code   factoryv1.FactoryErrorCode
		field  string
	}{
		{domain.ErrCollecting, http.StatusConflict, factoryv1.FactoryErrorCode_FACTORY_ERROR_CODE_GC_IN_PROGRESS, ""},
		{domain.ErrInvalidGCMode, http.StatusBadRequest, factoryv1.FactoryErrorCode_FACTORY_ERROR_CODE_INVALID_GC_MODE, "mode"},
		{domain.ErrIdempotencyMismatch, http.StatusConflict, factoryv1.FactoryErrorCode_FACTORY_ERROR_CODE_IDEMPOTENCY_CONFLICT, ""},
		{domain.ErrManifestIncomplete, http.StatusConflict, factoryv1.FactoryErrorCode_FACTORY_ERROR_CODE_MANIFEST_INCOMPLETE, ""},
		{domain.ErrConflict, http.StatusConflict, factoryv1.FactoryErrorCode_FACTORY_ERROR_CODE_ALREADY_EXISTS, ""},
		{domain.ErrNamespaceNotFound, http.StatusNotFound, factoryv1.FactoryErrorCode_FACTORY_ERROR_CODE_NAMESPACE_NOT_FOUND, ""},
		{domain.ErrRepositoryNotFound, http.StatusNotFound, factoryv1.FactoryErrorCode_FACTORY_ERROR_CODE_REPOSITORY_NOT_FOUND, ""},
		{domain.ErrManifestNotFound, http.StatusNotFound, factoryv1.FactoryErrorCode_FACTORY_ERROR_CODE_MANIFEST_NOT_FOUND, ""},
		{domain.ErrPinNotFound, http.StatusNotFound, factoryv1.FactoryErrorCode_FACTORY_ERROR_CODE_PIN_NOT_FOUND, ""},
	} {
		if errors.Is(err, known.err) {
			return known.status, &factoryv1.FactoryError{Code: known.code, Message: err.Error(), Field: known.field}
		}
	}
	status, msg := statusOf(r, err)
	out := &factoryv1.FactoryError{Message: msg}
	switch status {
	case http.StatusBadRequest:
		out.Code, out.Field = factoryv1.FactoryErrorCode_FACTORY_ERROR_CODE_INVALID_ARGUMENT, "body"
		var bad *domain.FieldError
		if errors.As(err, &bad) {
			out.Field = bad.Field
		}
	case http.StatusUnauthorized:
		out.Code = factoryv1.FactoryErrorCode_FACTORY_ERROR_CODE_UNAUTHENTICATED
	case http.StatusForbidden:
		out.Code = factoryv1.FactoryErrorCode_FACTORY_ERROR_CODE_PERMISSION_DENIED
	case http.StatusInternalServerError:
		out.Code = factoryv1.FactoryErrorCode_FACTORY_ERROR_CODE_INTERNAL
	case http.StatusServiceUnavailable:
		out.Code = factoryv1.FactoryErrorCode_FACTORY_ERROR_CODE_UNAVAILABLE
	}
	return status, out
}

// refuseControl answers a control operation that failed.
func refuseControl(w http.ResponseWriter, r *http.Request, err error) {
	status, body := factoryError(r, err)
	switch {
	case status == http.StatusUnauthorized:
		w.Header().Set("WWW-Authenticate", "Bearer")
	case status == http.StatusServiceUnavailable, errors.Is(err, domain.ErrCollecting):
		w.Header().Set("Retry-After", "1")
	}
	raw, err := wire.Marshal(body)
	if err != nil {
		slog.Error("encode an error", "err", err)
		raw = []byte("{}")
	}
	writeJSON(w, status, json.RawMessage(raw))
}

// ownerJSON is what an admin can say about a pin beyond the contract. Pins are
// answered as the contract has them, without it.
type ownerJSON struct {
	OwnerScope *string `json:"owner_scope"`
}

type handler = func(pattern string, run func(*http.Request, domain.Caller) (answer, error))

// retentionRoutes are the images, pins and tag policies of a repository, and
// the garbage collection of all.
func (l *listener) retentionRoutes(handle handler) {
	const repo = "/api/v1/repositories/{id}"
	c := l.Control
	id := func(r *http.Request) domain.ImageRepoID { return domain.ImageRepoID(r.PathValue("id")) }

	handle("GET "+repo+"/images", func(r *http.Request, by domain.Caller) (answer, error) {
		page, err := pageOf(r)
		if err != nil {
			return answer{}, err
		}
		in, found, next, err := c.Images(r.Context(), by, id(r), page)
		if err != nil {
			return answer{}, err
		}
		origin := l.origin(r)
		out := &factoryv1.ListImagesResponse{FactoryId: string(in.FactoryID), RegistryOrigin: origin, NextPageToken: next}
		for _, i := range found {
			out.Images = append(out.Images, toImage(origin, in, i))
		}
		return message(http.StatusOK, out)
	})
	handle("GET "+repo+"/images/{digest}", func(r *http.Request, by domain.Caller) (answer, error) {
		in, i, err := c.Image(r.Context(), by, id(r), r.PathValue("digest"))
		if err != nil {
			return answer{}, err
		}
		return message(http.StatusOK, toImage(l.origin(r), in, i))
	})

	handle("GET "+repo+"/pins", func(r *http.Request, by domain.Caller) (answer, error) {
		page, err := pageOf(r)
		if err != nil {
			return answer{}, err
		}
		in, found, next, err := c.Pins(r.Context(), by, id(r), page)
		if err != nil {
			return answer{}, err
		}
		out := &factoryv1.ListPinsResponse{FactoryId: string(in.FactoryID), NextPageToken: next}
		for _, p := range found {
			out.Pins = append(out.Pins, toPin(in, p))
		}
		return message(http.StatusOK, out)
	})
	handle("POST "+repo+"/pins", func(r *http.Request, by domain.Caller) (answer, error) {
		var m factoryv1.CreatePinRequest
		body, err := readMessage(r, &m)
		if err != nil {
			return answer{}, err
		}
		more, err := extras[ownerJSON](body)
		if err != nil {
			return answer{}, err
		}
		in, p, err := c.CreatePin(r.Context(), by, domain.Pin{RepoID: id(r), Name: m.PinName, Digest: domain.Digest(m.Digest),
			Kind: pinKind(m.Kind), Note: m.Note}, more.OwnerScope, m.IdempotencyKey)
		if err != nil {
			return answer{}, err
		}
		return message(http.StatusCreated, toPin(in, p))
	})
	handle("PUT "+repo+"/pins/{pin}", func(r *http.Request, by domain.Caller) (answer, error) {
		var m factoryv1.UpdatePinRequest
		body, err := readMessage(r, &m)
		if err != nil {
			return answer{}, err
		}
		more, err := extras[ownerJSON](body)
		if err != nil {
			return answer{}, err
		}
		in, p, err := c.UpdatePin(r.Context(), by, domain.Pin{RepoID: id(r), Name: r.PathValue("pin"), Digest: domain.Digest(m.Digest),
			Kind: pinKind(m.Kind), Note: m.Note}, more.OwnerScope, m.ExpectedRevision)
		if err != nil {
			return answer{}, err
		}
		return message(http.StatusOK, toPin(in, p))
	})
	handle("POST "+repo+"/pins/{pin}/delete", func(r *http.Request, by domain.Caller) (answer, error) {
		var m factoryv1.DeletePinRequest
		if _, err := readMessage(r, &m); err != nil {
			return answer{}, err
		}
		in, err := c.DeletePin(r.Context(), by, id(r), r.PathValue("pin"), m.ExpectedRevision)
		if err != nil {
			return answer{}, err
		}
		return message(http.StatusOK, &factoryv1.DeletePinResponse{FactoryId: string(in.FactoryID), ImageRepoId: string(in.ID),
			PinName: r.PathValue("pin"), DeletedRevision: m.ExpectedRevision})
	})

	handle("GET "+repo+"/tag-policy", func(r *http.Request, by domain.Caller) (answer, error) {
		in, p, err := c.TagPolicy(r.Context(), by, id(r))
		if err != nil {
			return answer{}, err
		}
		return message(http.StatusOK, toPolicy(in, p))
	})
	handle("PUT "+repo+"/tag-policy", func(r *http.Request, by domain.Caller) (answer, error) {
		var m factoryv1.UpdateTagPolicyRequest
		if _, err := readMessage(r, &m); err != nil {
			return answer{}, err
		}
		in, p, err := c.SetTagPolicy(r.Context(), by, id(r), m.ImmutablePatterns, m.ExpectedRevision)
		if err != nil {
			return answer{}, err
		}
		return message(http.StatusOK, toPolicy(in, p))
	})

	handle("POST /api/v1/gc", func(r *http.Request, by domain.Caller) (answer, error) {
		var m factoryv1.RunGCRequest
		if _, err := readMessage(r, &m); err != nil {
			return answer{}, err
		}
		modes := map[factoryv1.GCMode]app.GCMode{factoryv1.GCMode_GC_MODE_DRY_RUN: app.GCDryRun, factoryv1.GCMode_GC_MODE_SWEEP: app.GCSweep}
		out, err := c.CollectAll(r.Context(), by, modes[m.Mode])
		if err != nil {
			return answer{}, err
		}
		return message(http.StatusOK, &factoryv1.RunGCResponse{FactoryId: string(l.FactoryID), Mode: m.Mode,
			UnreferencedManifests: out.Found.Manifests, UnreferencedManifestBytes: out.Found.ManifestBytes,
			UnreferencedBlobs: out.Found.Blobs, UnreferencedBlobBytes: out.Found.BlobBytes,
			DeletedManifests: out.Deleted.Manifests, DeletedManifestBytes: out.Deleted.ManifestBytes,
			DeletedBlobs: out.Deleted.Blobs, DeletedBlobBytes: out.Deleted.BlobBytes,
			PinnedDigests: out.Found.PinnedDigests, ProtectedTags: out.Found.ProtectedTags,
			WritesPausedMs: out.Paused.Milliseconds()})
	})
}

// extras reads fields of a body that the contract doesn't have.
func extras[T any](body []byte) (T, error) {
	var v T
	if err := json.Unmarshal(body, &v); err != nil {
		return v, fmt.Errorf("%w body: %v", domain.ErrInvalid, err)
	}
	return v, nil
}
