// SPDX-License-Identifier: Apache-2.0

// Package client calls the control API of a Factory, for its command line. It
// knows the API by its contract only, and nothing of what serves it.
package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	factoryv1 "github.com/Work-Fort/Proto/gen/go/workfort/factory/v1"
	"github.com/Work-Fort/Proto/wire"
	"google.golang.org/protobuf/proto"
)

const (
	timeout = time.Minute
	// longTimeout is for a request that first waits for what is under way, and
	// then deletes or looks through everything.
	longTimeout = 10 * time.Minute
)

// Options say where a Factory is and how to sign in to it.
type Options struct {
	URL        string
	TokenFile  string // a bearer token or an API key
	CACertFile string // more authorities to trust
	CertFile   string // client certificate
	KeyFile    string
}

// Client calls one Factory.
type Client struct {
	base  *url.URL
	token string
	http  *http.Client
}

// New reads the files that opts names. Its errors never say what is in them.
func New(opts Options) (*Client, error) {
	base, err := url.Parse(opts.URL)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
		return nil, errors.New("the URL of the Factory must start with http:// or https:// and name a host")
	}
	if base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		return nil, errors.New("the URL of the Factory must have no user, query or fragment")
	}
	c := &Client{base: base}
	if opts.TokenFile != "" {
		if c.token, err = readToken(opts.TokenFile); err != nil {
			return nil, err
		}
	}
	conf, err := tlsConfig(opts)
	if err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = conf
	c.http = &http.Client{
		Transport: transport,
		Timeout:   timeout,
		// The API doesn't redirect. Following one could turn a change into a
		// read that seems to have worked.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return c, nil
}

// patient returns the same client with the longTimeout.
func (c *Client) patient() *Client {
	long := *c.http
	long.Timeout = longTimeout
	return &Client{c.base, c.token, &long}
}

func readToken(file string) (string, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return "", fmt.Errorf("read the token: %w", err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return "", fmt.Errorf("no token in %s", file)
	}
	if strings.ContainsFunc(token, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return "", fmt.Errorf("%s must hold one token and nothing else", file)
	}
	return token, nil
}

func tlsConfig(opts Options) (*tls.Config, error) {
	conf := &tls.Config{MinVersion: tls.VersionTLS12}
	if opts.CACertFile != "" {
		pool, err := x509.SystemCertPool()
		if err != nil {
			pool = x509.NewCertPool()
		}
		pem, err := os.ReadFile(opts.CACertFile)
		if err != nil {
			return nil, fmt.Errorf("read the CA certificate: %w", err)
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("no certificates in %s", opts.CACertFile)
		}
		conf.RootCAs = pool
	}
	if (opts.CertFile == "") != (opts.KeyFile == "") {
		return nil, errors.New("the client certificate and its key must be set together")
	}
	if opts.CertFile != "" {
		cert, err := tls.LoadX509KeyPair(opts.CertFile, opts.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("load the client certificate: %w", err)
		}
		conf.Certificates = []tls.Certificate{cert}
	}
	return conf, nil
}

// Exposed reports whether the token can be read on its way to the Factory.
func (c *Client) Exposed() bool {
	ip := net.ParseIP(c.base.Hostname())
	loopback := c.base.Hostname() == "localhost" || (ip != nil && ip.IsLoopback())
	return c.token != "" && c.base.Scheme == "http" && !loopback
}

// Error is an answer that refuses.
type Error struct {
	Status          int
	Code            factoryv1.FactoryErrorCode
	Message         string // "" if it isn't from a Factory, but from a proxy before it
	Field           string
	CurrentRevision int64 // after a change to a stale one
}

func (e *Error) Error() string {
	status := strings.TrimSpace(fmt.Sprintf("%d %s", e.Status, http.StatusText(e.Status)))
	if e.Message == "" {
		return "the server answered " + status
	}
	return fmt.Sprintf("%s (%s)", e.Message, status)
}

// Answer is what the API said, as it was sent and as it was understood.
type Answer[T any] struct {
	Raw  []byte // empty if there was nothing to say
	Body T
}

// path joins escaped segments. None can lead to another route.
func path(segments ...string) (string, error) {
	var out strings.Builder
	out.WriteString("/api/v1")
	for _, s := range segments {
		if s == "" || s == "." || s == ".." {
			return "", fmt.Errorf("%q is no ID or name", s)
		}
		out.WriteString("/" + url.PathEscape(s))
	}
	return out.String(), nil
}

// call sends a request whose body is JSON, or nil, and returns the JSON answer.
func (c *Client) call(ctx context.Context, method string, segments []string, query url.Values, body []byte) ([]byte, error) {
	to, err := path(segments...)
	if err != nil {
		return nil, err
	}
	return c.send(ctx, method, to, query, body)
}

// send is call for an escaped path, which may be outside the control API.
func (c *Client) send(ctx context.Context, method, to string, query url.Values, body []byte) ([]byte, error) {
	target := strings.TrimRight(c.base.String(), "/") + to
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close() //nolint:errcheck // only read
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, fmt.Errorf("read the answer: %w", err)
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		refusal := &Error{Status: res.StatusCode}
		var said factoryv1.FactoryError
		if wire.Unmarshal(raw, &said) == nil {
			refusal.Code, refusal.Message, refusal.Field, refusal.CurrentRevision = said.Code, said.Message, said.Field, said.CurrentRevision
		}
		return nil, refusal
	}
	if len(raw) > 0 && !json.Valid(raw) {
		return nil, errors.New("the answer is not JSON: is this the URL of a Factory?")
	}
	return raw, nil
}

// ask calls the API for a message that the contract doesn't have as a whole.
func ask[T any](ctx context.Context, c *Client, method string, segments []string, query url.Values, body []byte) (Answer[T], error) {
	var out Answer[T]
	raw, err := c.call(ctx, method, segments, query, body)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(raw, &out.Body); err != nil {
		return out, fmt.Errorf("read the answer: %w", err)
	}
	out.Raw = raw
	return out, nil
}

// askFor calls the API for a message of the contract, which it reads into m.
func askFor[M proto.Message](ctx context.Context, c *Client, m M, method string, segments []string, query url.Values, body []byte) (Answer[M], error) {
	raw, err := c.call(ctx, method, segments, query, body)
	return understood(m, raw, err)
}

// understood reads an answer into m, unless there is none because of err.
func understood[M proto.Message](m M, raw []byte, err error) (Answer[M], error) {
	if err != nil {
		return Answer[M]{Body: m}, err
	}
	if err := wire.Unmarshal(raw, m); err != nil {
		return Answer[M]{Body: m}, fmt.Errorf("read the answer: %w", err)
	}
	return Answer[M]{Raw: raw, Body: m}, nil
}

// encode writes a message of the contract, with fields that it doesn't have.
func encode(m proto.Message, more map[string]any) ([]byte, error) {
	raw, err := wire.Marshal(m)
	if err != nil || len(more) == 0 {
		return raw, err
	}
	all := map[string]any{}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := d.Decode(&all); err != nil {
		return nil, err
	}
	for k, v := range more {
		all[k] = v
	}
	return json.Marshal(all)
}
