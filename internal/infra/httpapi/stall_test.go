// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Factory/internal/app"
	"github.com/Work-Fort/Factory/internal/domain"
)

type noTokens struct{ domain.RegistryTokens }

func (noTokens) Check(string) (domain.RegistryClaims, error) {
	return domain.RegistryClaims{}, domain.ErrUnauthenticated
}

func TestRefusedClientCantHoldItsConnection(t *testing.T) {
	a := &API{Registry: app.NewRegistry(app.Stores{}, nil, noTokens{}, time.Now),
		Credentials: app.NewCredentials(nil, nil, time.Now), StallTimeout: 100 * time.Millisecond}
	a.Metrics = NewMetrics("test", nil, a.Registry.Transfers)
	server := httptest.NewServer(a.Server(Listener{}).Handler)
	defer server.Close()
	for _, path := range []string{"/v2/a/x/blobs/uploads/up_1", "/api/v1/namespaces", "/v2/token", "/elsewhere"} {
		c, err := net.Dial("tcp", server.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		// It announces a body, and never sends it.
		if _, err := fmt.Fprintf(c, "POST %s HTTP/1.1\r\nHost: x\r\nContent-Length: 10\r\n\r\n", path); err != nil {
			t.Fatal(err)
		}
		if err := c.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
			t.Fatal(err)
		}
		r := bufio.NewReader(c)
		if res, err := http.ReadResponse(r, nil); err != nil {
			t.Errorf("%s: no answer: %v", path, err)
		} else if _, err := io.Copy(io.Discard, res.Body); err != nil {
			t.Errorf("%s: %v", path, err)
		}
		if _, err := r.ReadByte(); err != io.EOF {
			t.Errorf("%s: the connection is still open: %v", path, err)
		}
		_ = c.Close()
	}
}

func TestStallReaderLiftsTheDeadlineAtTheEnd(t *testing.T) {
	var last time.Time
	r := stallReader{strings.NewReader("abc"), func(at time.Time) error { last = at; return nil }, time.Minute}
	if _, err := r.Read(make([]byte, 2)); err != nil || time.Until(last) < 50*time.Second {
		t.Fatalf("while reading: %v %v", last, err)
	}
	if _, err := io.Copy(io.Discard, r); err != nil || !last.IsZero() {
		t.Fatalf("at the end: %v %v", last, err)
	}
}
