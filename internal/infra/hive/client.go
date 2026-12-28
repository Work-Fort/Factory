// SPDX-License-Identifier: Apache-2.0

// Package hive follows Hive's team directory, to know who is in which project.
// Factory works without it: only grants to projects need it.
package hive

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	hivev1 "github.com/Work-Fort/Proto/gen/go/workfort/hive/v1"
	"github.com/Work-Fort/Proto/wire"

	"github.com/Work-Fort/Factory/internal/domain"
)

const (
	fetchTimeout = 10 * time.Second
	maxBody      = 16 << 20
	syncEvery    = time.Minute
	maxAge       = 15 * time.Minute
)

// Config says where Hive is and how to sign in to it.
type Config struct {
	URL        string
	CACertFile string // more authorities for Hive's HTTPS
	CertFile   string // client certificate; it needs Hive's team:read
	KeyFile    string
}

// Client implements domain.ProjectDirectory.
type Client struct {
	url    string
	client *http.Client
	now    func() time.Time

	mu       sync.Mutex
	etag     string
	projects map[domain.Principal][]string
	checked  time.Time // when Hive last said that projects holds
}

var _ domain.ProjectDirectory = (*Client)(nil)

// New returns a Client. The client certificate is read for each connection, so
// that a renewed one is used without a restart.
func New(cfg Config) (*Client, error) {
	conf := &tls.Config{MinVersion: tls.VersionTLS12}
	if cfg.CACertFile != "" {
		pool, err := x509.SystemCertPool()
		if err != nil {
			pool = x509.NewCertPool()
		}
		pem, err := os.ReadFile(cfg.CACertFile)
		if err != nil {
			return nil, fmt.Errorf("read Hive's CA: %w", err)
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("no certificates in %s", cfg.CACertFile)
		}
		conf.RootCAs = pool
	}
	if cfg.CertFile != "" {
		load := func() (*tls.Certificate, error) {
			cert, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
			return &cert, err
		}
		if _, err := load(); err != nil {
			return nil, fmt.Errorf("load the client certificate for Hive: %w", err)
		}
		conf.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return load() }
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = conf
	transport.IdleConnTimeout = 30 * time.Second // less than between two fetches
	return &Client{
		now: time.Now,
		url: strings.TrimRight(cfg.URL, "/") + "/v1/directory/teams",
		client: &http.Client{
			Transport: transport,
			Timeout:   fetchTimeout,
			// Hive doesn't redirect; whoever does must not be believed.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// Run follows Hive until ctx ends. When Hive can't be asked, what it said last
// goes on for maxAge.
func (c *Client) Run(ctx context.Context) {
	ticker := time.NewTicker(syncEvery)
	defer ticker.Stop()
	for {
		if err := c.Sync(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("hive: could not read the team directory", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// ProjectsOf implements domain.ProjectDirectory.
func (c *Client) ProjectsOf(p domain.Principal) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if age := c.now().Sub(c.checked); age > maxAge || age < -maxAge {
		return nil
	}
	return c.projects[p]
}

// Sync asks Hive once.
func (c *Client) Sync(ctx context.Context) error {
	c.mu.Lock()
	etag := c.etag
	c.mu.Unlock()
	at := c.now() // before asking, so that an answer never seems newer than it is
	answer, next, err := c.fetch(ctx, etag)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if answer != nil {
		c.projects, c.etag = projectsIn(answer), next
	}
	c.checked = at
	return nil
}

// fetch returns nil when nothing changed since etag.
func (c *Client) fetch(ctx context.Context, etag string) (*hivev1.TeamDirectory, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
	if err != nil {
		return nil, "", err
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	res, err := c.client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer res.Body.Close() //nolint:errcheck // only read
	if res.StatusCode == http.StatusNotModified && etag != "" {
		return nil, "", nil
	}
	if res.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("hive answered %s", res.Status)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil {
		return nil, "", err
	}
	if len(body) > maxBody {
		return nil, "", errors.New("hive's directory is too large")
	}
	var answer hivev1.TeamDirectory
	if err := wire.Unmarshal(body, &answer); err != nil {
		return nil, "", fmt.Errorf("read Hive's directory: %w", err)
	}
	if answer.TeamCount != nil && int(answer.GetTeamCount()) != len(answer.GetTeams()) {
		return nil, "", fmt.Errorf("hive's directory has %d teams, not the %d it says", len(answer.GetTeams()), answer.GetTeamCount())
	}
	return &answer, res.Header.Get("ETag"), nil
}

// projectsIn lists each member's projects: those that its teams own.
func projectsIn(answer *hivev1.TeamDirectory) map[domain.Principal][]string {
	out := map[domain.Principal][]string{}
	for _, t := range answer.GetTeams() {
		for _, m := range t.GetMembers() {
			var p domain.Principal
			switch m.GetKind() {
			case "agent":
				p = domain.Principal{Type: domain.PrincipalMTLS, Name: strings.ToLower(m.GetPrincipal())}
			case "user":
				p = domain.Principal{Type: domain.PrincipalUser, Name: m.GetPrincipal()}
			}
			if p.Name == "" {
				continue
			}
			for _, project := range t.GetProjects() {
				if id := project.GetId(); id != "" {
					out[p] = append(out[p], id)
				}
			}
		}
	}
	return out
}
