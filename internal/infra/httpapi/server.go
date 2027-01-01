// SPDX-License-Identifier: Apache-2.0

// Package httpapi serves the registry at /v2/, the control API at /api/v1/ and
// the service's health and metrics. Nothing here compresses answers: that would
// change the length, ranges and digests of blobs.
package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"time"

	commonv1 "github.com/Work-Fort/Proto/gen/go/workfort/common/v1"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/Work-Fort/Factory/internal/app"
	"github.com/Work-Fort/Factory/internal/domain"
)

// statusHeadless tells Pylon that the service is up and ships no UI.
const statusHeadless = 267

// API is what the listeners have in common.
type API struct {
	Health      *app.Health
	Metrics     *Metrics
	Credentials *app.Credentials
	Exchange    *app.Exchange
	Registry    *app.Registry
	Control     *app.Control
	FactoryID   domain.FactoryID
	Service     string // the audience of registry tokens
	Version     string
	// UI is the built web UI, rooted at its remoteEntry.js. Without that file
	// the service says that it has none.
	UI fs.FS
	// StallTimeout is how long a transfer may stand still; 0 is a minute.
	StallTimeout time.Duration
}

// Listener is what differs between them.
type Listener struct {
	Addr string
	// PublicURL is where clients find this listener; "" to go by the request.
	PublicURL string
	// Certificate names the caller by its client certificate. It is nil where
	// clients have none.
	Certificate func(*http.Request) (domain.Principal, error)
}

type listener struct {
	*API
	Listener
}

// Server returns the server of one listener.
func (a *API) Server(l Listener) *http.Server {
	s := &listener{a, l}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", s.health)
	s.uiRoutes(mux)
	mux.Handle("GET /metrics", a.Metrics.handler())
	mux.HandleFunc("GET /v2/token", s.token)
	mux.HandleFunc("POST /v2/token", s.token)
	mux.HandleFunc("/v2/", s.registry)
	s.controlRoutes(mux)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { writeError(w, http.StatusNotFound, "not found") })
	return &http.Server{
		Addr:              l.Addr,
		Handler:           a.Metrics.count(mux, a.bodyDeadline(http.NewCrossOriginProtection().Handler(mux))),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          slog.NewLogLogger(slog.Default().Handler(), slog.LevelDebug),
	}
}

// caller signs a caller in, for everything but /v2/ itself. Credentials that
// were sent count before the client certificate. Only the token exchange takes
// basic authentication: browsers would send it on their own.
func (l *listener) caller(r *http.Request, basic bool) (domain.Caller, error) {
	scheme, value, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	switch {
	case strings.EqualFold(scheme, "Bearer"):
		return l.Credentials.SignIn(r.Context(), strings.TrimSpace(value))
	case basic && strings.EqualFold(scheme, "Basic"):
		// The secret says whose it is, so the user name can be anything.
		_, secret, _ := r.BasicAuth()
		return l.Credentials.SignIn(r.Context(), secret)
	case scheme == "" && l.Certificate != nil:
		p, err := l.Certificate(r)
		return domain.Caller{Principal: p}, err
	}
	return domain.Caller{}, domain.ErrUnauthenticated
}

func (l *listener) health(w http.ResponseWriter, r *http.Request) {
	if !l.Health.OK(r.Context()) {
		writeError(w, http.StatusServiceUnavailable, "the database does not answer")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// manifest answers Pylon. hash names the build of the UI, or is "" without one.
func (l *listener) manifest(w http.ResponseWriter, r *http.Request, hash string) {
	code, status := statusHeadless, "ok"
	var uiHash *string
	if hash != "" {
		code, uiHash = http.StatusOK, &hash
	}
	if !l.Health.OK(r.Context()) {
		code, status = http.StatusServiceUnavailable, "unhealthy"
	}
	body, err := protojson.MarshalOptions{UseProtoNames: true, EmitDefaultValues: true}.Marshal(&commonv1.ServiceManifest{
		Name: "factory", Label: "Container Images", Route: "/factory", Display: "nav", Icon: "package", Version: &l.Version, Status: &status, UiHash: uiHash,
	})
	var compact bytes.Buffer // protojson varies its whitespace on purpose
	if err == nil {
		err = json.Compact(&compact, body)
	}
	if err != nil {
		slog.Error("encode the manifest", "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	// Whether there is a UI is told by the status, and here for people. The
	// contract has no field for it, and its readers skip what they don't know.
	compact.Truncate(compact.Len() - 1)
	fmt.Fprintf(&compact, `,"ui":%t}`, hash != "")
	writeJSON(w, code, json.RawMessage(compact.Bytes()))
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		slog.Error("encode response", "err", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/json")
	}
	if w.Header().Get("Cache-Control") == "" {
		w.Header().Set("Cache-Control", "no-store")
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	_, _ = w.Write(body) // the caller may be gone
}

// statusOf returns the status for err, and what to say. The causes of internal
// errors are logged and not told.
func statusOf(r *http.Request, err error) (int, string) {
	for _, known := range []struct {
		err  error
		code int
	}{
		{domain.ErrKeysPending, http.StatusServiceUnavailable},
		{domain.ErrUnauthenticated, http.StatusUnauthorized},
		{domain.ErrInsufficientScope, http.StatusUnauthorized},
		{domain.ErrForbidden, http.StatusForbidden},
		{domain.ErrProtected, http.StatusForbidden},
		{domain.ErrCollecting, http.StatusServiceUnavailable},
		{domain.ErrHydrating, http.StatusServiceUnavailable},
		{domain.ErrQuotaExceeded, http.StatusForbidden},
		{domain.ErrNotFound, http.StatusNotFound},
		{domain.ErrConflict, http.StatusConflict},
		{domain.ErrIdempotencyMismatch, http.StatusConflict},
		{domain.ErrInUse, http.StatusConflict},
		{domain.ErrTooLarge, http.StatusRequestEntityTooLarge},
		{domain.ErrBusy, http.StatusTooManyRequests},
		{domain.ErrOffset, http.StatusRequestedRangeNotSatisfiable},
		{domain.ErrInvalid, http.StatusBadRequest},
		{domain.ErrDigestMismatch, http.StatusBadRequest},
		{domain.ErrUnsupportedDigest, http.StatusBadRequest},
		{domain.ErrManifestInvalid, http.StatusBadRequest},
		{domain.ErrManifestBlobUnknown, http.StatusNotFound},
	} {
		if errors.Is(err, known.err) {
			return known.code, err.Error()
		}
	}
	if r.Context().Err() != nil {
		return http.StatusServiceUnavailable, "the request was cancelled"
	}
	slog.Error("request failed", "method", r.Method, "path", r.URL.Path, "err", err)
	return http.StatusInternalServerError, "internal error"
}
