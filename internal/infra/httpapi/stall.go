// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"io"
	"net/http"
	"time"
)

// stallTimeout is how long a transfer may stand still. A whole one has no time
// limit, as blobs can be large.
func (a *API) stallTimeout() time.Duration {
	if a.StallTimeout > 0 {
		return a.StallTimeout
	}
	return time.Minute
}

// bodyDeadline gives every request with a body a deadline from the start. The
// server reads what a handler left of the body before it answers, so without
// one a refused client could hold its connection for good by sending nothing.
func (a *API) bodyDeadline(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength != 0 {
			_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(a.stallTimeout()))
		}
		next.ServeHTTP(w, r)
	})
}

// stallReader puts the deadline off at every read, and lifts it at the end:
// the server goes on reading, to notice a client that leaves, and a deadline
// that passed then would cancel the request while its blob is being checked.
type stallReader struct {
	io.Reader
	deadline func(time.Time) error // fails where there are none, which is fine
	timeout  time.Duration
}

func (s stallReader) Read(p []byte) (int, error) {
	_ = s.deadline(time.Now().Add(s.timeout))
	n, err := s.Reader.Read(p)
	if err == io.EOF {
		_ = s.deadline(time.Time{})
	}
	return n, err
}

type stallSeeker struct {
	stallReader
	io.Seeker
}
