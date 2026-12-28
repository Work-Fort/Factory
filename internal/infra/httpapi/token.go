// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Work-Fort/Factory/internal/app"
	"github.com/Work-Fort/Factory/internal/domain"
)

const (
	maxScopes   = 32
	maxFormSize = 64 << 10
)

// token exchanges a sign-in for a registry token, as the Docker token protocol
// has it: GET with an Authorization header, or POST with an OAuth2 form.
func (l *listener) token(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxFormSize)
	if err := r.ParseForm(); err != nil {
		writeError(w, http.StatusBadRequest, "malformed request")
		return
	}
	var caller domain.Caller
	var err error
	if r.Method == http.MethodPost && r.PostForm.Get("password") != "" {
		if r.PostForm.Get("grant_type") != "password" {
			writeError(w, http.StatusBadRequest, "unsupported_grant_type")
			return
		}
		caller, err = l.Credentials.SignIn(r.Context(), r.PostForm.Get("password"))
	} else {
		caller, err = l.caller(r, true)
	}
	if err != nil {
		code, msg := statusOf(r, err)
		switch code {
		case http.StatusUnauthorized:
			w.Header().Set("WWW-Authenticate", `Basic realm="factory"`)
		case http.StatusServiceUnavailable:
			w.Header().Set("Retry-After", "1")
		}
		writeError(w, code, msg)
		return
	}
	if service := r.Form.Get("service"); service != "" && service != l.Service {
		writeError(w, http.StatusBadRequest, "unknown service")
		return
	}
	scopes, ok := parseScopes(r.Form["scope"])
	if !ok {
		writeError(w, http.StatusBadRequest, "malformed scope")
		return
	}
	token, claims, err := l.Exchange.Token(r.Context(), caller.Principal, scopes)
	if err != nil {
		code, msg := statusOf(r, err)
		writeError(w, code, msg)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"token": token, "access_token": token, "token_type": "Bearer",
		"expires_in": int(claims.ExpiresAt.Sub(claims.IssuedAt).Seconds()),
		"issued_at":  claims.IssuedAt.UTC().Format(time.RFC3339),
	})
}

// parseScopes reads "repository:<name>:<action>,<action>". Scopes of other
// types are left out of the token, as the protocol has it.
func parseScopes(params []string) ([]app.Scope, bool) {
	var out []app.Scope
	for _, param := range params {
		for s := range strings.FieldsSeq(param) {
			kind, rest, _ := strings.Cut(s, ":")
			i := strings.LastIndexByte(rest, ':')
			if i < 0 {
				return nil, false
			}
			if kind != "repository" {
				continue
			}
			scope := app.Scope{Name: rest[:i]}
			for a := range strings.SplitSeq(rest[i+1:], ",") {
				if a == "*" {
					scope.Actions = append(scope.Actions, domain.ActionPull, domain.ActionPush, domain.ActionDelete)
				} else {
					scope.Actions = append(scope.Actions, domain.Action(a))
				}
			}
			if out = append(out, scope); len(out) > maxScopes {
				return nil, false
			}
		}
	}
	return out, true
}

// challenge tells a client where to get a token, and for what.
func (l *listener) challenge(r *http.Request, scopes []string, insufficient bool) string {
	base := strings.TrimRight(l.PublicURL, "/")
	if base == "" {
		base = "http://" + r.Host
		if r.TLS != nil {
			base = "https://" + r.Host
		}
	}
	out := "Bearer realm=" + strconv.Quote(base+"/v2/token") + ",service=" + strconv.Quote(l.Service)
	if len(scopes) > 0 {
		out += ",scope=" + strconv.Quote(strings.Join(scopes, " "))
	}
	if insufficient {
		out += `,error="insufficient_scope"`
	}
	return out
}
