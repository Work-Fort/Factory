// SPDX-License-Identifier: Apache-2.0

// Package app holds Factory's rules: who may do what, and in which order the
// stores change. It reaches adapters only through the ports in internal/domain.
package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Work-Fort/Factory/internal/domain"
)

// Authorizer reads what callers may do from the database, at every question.
type Authorizer struct {
	grants   domain.GrantReader
	projects domain.ProjectDirectory
}

// NewAuthorizer returns an Authorizer. Without projects, grants to projects
// apply to nobody.
func NewAuthorizer(grants domain.GrantReader, projects domain.ProjectDirectory) *Authorizer {
	return &Authorizer{grants, projects}
}

// Rights are the grants that apply to one caller now.
type Rights struct{ grants []domain.Grant }

// Of returns p's rights.
func (a *Authorizer) Of(ctx context.Context, p domain.Principal) (Rights, error) {
	subjects := []domain.Principal{p}
	if a.projects != nil {
		for _, id := range a.projects.ProjectsOf(p) {
			subjects = append(subjects, domain.Principal{Type: domain.PrincipalProject, Name: id})
		}
	}
	grants, err := a.grants.GrantsOf(ctx, subjects)
	return Rights{grants}, err
}

// Service reports whether the caller is a service admin. One has every
// capability everywhere, also those that later versions add.
func (r Rights) Service() bool { return r.hasServiceGrant(domain.CapAdmin) }

// onService reports whether the caller has c on the service.
func (r Rights) onService(c domain.Capability) bool { return r.Service() || r.hasServiceGrant(c) }

// hasServiceGrant reports whether a grant on the service names c itself.
func (r Rights) hasServiceGrant(c domain.Capability) bool {
	return slices.ContainsFunc(r.grants, func(g domain.Grant) bool {
		return g.Service() && g.Capability == c && g.Principal.Type != domain.PrincipalProject
	})
}

// applies reports whether g counts in namespace ns of project. A grant to a
// project counts only where the namespace is that project's, so in a namespace
// without a project only grants to the caller itself do.
func applies(g domain.Grant, ns domain.NamespaceID, project string) bool {
	if ns == "" || g.NamespaceID != ns {
		return false
	}
	return g.Principal.Type != domain.PrincipalProject || (project != "" && g.Principal.Name == project)
}

// OnNamespace reports whether the caller has c on all of n, by a grant there or
// as a service admin.
func (r Rights) OnNamespace(n domain.Namespace, c domain.Capability) bool {
	return r.Service() || slices.ContainsFunc(r.grants, func(g domain.Grant) bool {
		return applies(g, n.ID, n.ProjectID) && g.RepoID == "" && g.Capability == c
	})
}

// OnRepository reports whether the caller has c on repo, by a grant there or on
// its namespace, or as a service admin.
func (r Rights) OnRepository(repo domain.ImageRepository, c domain.Capability) bool {
	return r.Service() || slices.ContainsFunc(r.grants, func(g domain.Grant) bool {
		return applies(g, repo.NamespaceID, repo.ProjectID) && (g.RepoID == "" || g.RepoID == repo.ID) && g.Capability == c
	})
}

// onPin returns the grant by which the caller, if no admin, manages pins with
// this name in repo. There is at most one, since prefixes don't overlap.
func (r Rights) onPin(repo domain.ImageRepository, name string) (domain.Grant, bool) {
	i := slices.IndexFunc(r.grants, func(g domain.Grant) bool {
		return applies(g, repo.NamespaceID, repo.ProjectID) && (g.RepoID == "" || g.RepoID == repo.ID) &&
			g.Capability == domain.CapPin && domain.InPinPrefix(name, g.PinPrefix)
	})
	if i < 0 {
		return domain.Grant{}, false
	}
	return r.grants[i], true
}

// shows are the capabilities that include seeing the thing in the control API.
var shows = []domain.Capability{domain.CapRead, domain.CapAdmin, domain.CapPin}

// readsNamespace reports whether the control API shows n to the caller, with
// all its repositories. There, managing a thing includes seeing it. To pull is
// another matter: that takes OnRepository with CapRead.
func (r Rights) readsNamespace(n domain.Namespace) bool {
	return r.Service() || slices.ContainsFunc(shows, func(c domain.Capability) bool { return r.OnNamespace(n, c) })
}

func (r Rights) readsRepository(repo domain.ImageRepository) bool {
	return r.Service() || slices.ContainsFunc(shows, func(c domain.Capability) bool { return r.OnRepository(repo, c) })
}

// readsInside reports whether the caller reads n or a repository in it.
func (r Rights) readsInside(n domain.Namespace) bool {
	return r.readsNamespace(n) || slices.ContainsFunc(r.grants, func(g domain.Grant) bool {
		return applies(g, n.ID, n.ProjectID) && slices.Contains(shows, g.Capability)
	})
}

// keyPrefix starts every API key, so that one is recognised where it leaks.
const keyPrefix = "fak_"

func newKey() string { return keyPrefix + rand.Text() + rand.Text() }

func hashKey(key string) string {
	sum := sha256.Sum256([]byte(key)) // keys are random, so a slow hash adds nothing
	return hex.EncodeToString(sum[:])
}

// Credentials signs callers in by API key or OIDC token.
type Credentials struct {
	keys   domain.KeyFinder
	tokens domain.TokenVerifier
	now    func() time.Time
}

// NewCredentials returns Credentials. Without tokens only API keys work.
func NewCredentials(keys domain.KeyFinder, tokens domain.TokenVerifier, now func() time.Time) *Credentials {
	return &Credentials{keys, tokens, now}
}

// SignIn names the owner of secret.
func (c *Credentials) SignIn(ctx context.Context, secret string) (domain.Caller, error) {
	if strings.HasPrefix(secret, keyPrefix) {
		k, err := c.keys.KeyByHash(ctx, hashKey(secret))
		if errors.Is(err, domain.ErrNotFound) || (err == nil && !k.ExpiresAt.IsZero() && !c.now().Before(k.ExpiresAt)) {
			return domain.Caller{}, fmt.Errorf("%w: unknown or expired API key", domain.ErrUnauthenticated)
		}
		return domain.Caller{Principal: k.Principal, ViaKey: true}, err
	}
	if c.tokens == nil || secret == "" {
		return domain.Caller{}, domain.ErrUnauthenticated
	}
	p, err := c.tokens.Verify(secret)
	return domain.Caller{Principal: p}, err
}

var capabilityFor = map[domain.Action]domain.Capability{
	domain.ActionPull:   domain.CapRead,
	domain.ActionPush:   domain.CapWrite,
	domain.ActionDelete: domain.CapAdmin,
}

// Scope is what a client asks a token for.
type Scope struct {
	Name    string // <namespace slug>/<repository name>
	Actions []domain.Action
}

// Exchange turns a sign-in into registry tokens.
type Exchange struct {
	auth     *Authorizer
	repos    domain.RepositoryResolver
	settings domain.SettingsReader
	tokens   domain.RegistryTokens
	now      func() time.Time
}

// NewExchange returns an Exchange.
func NewExchange(auth *Authorizer, repos domain.RepositoryResolver, settings domain.SettingsReader,
	tokens domain.RegistryTokens, now func() time.Time) *Exchange {
	return &Exchange{auth, repos, settings, tokens, now}
}

// Token returns a token for those of the asked actions that p has the rights to.
// What was left out is not said, as the protocol has it.
func (e *Exchange) Token(ctx context.Context, p domain.Principal, scopes []Scope) (string, domain.RegistryClaims, error) {
	var claims domain.RegistryClaims
	set, err := e.settings.Settings(ctx)
	if err != nil {
		return "", claims, err
	}
	rights, err := e.auth.Of(ctx, p)
	if err != nil {
		return "", claims, err
	}
	at := e.now().Truncate(time.Second)
	claims = domain.RegistryClaims{Principal: p, IssuedAt: at, ExpiresAt: at.Add(set.TokenTTL)}
	for _, s := range scopes {
		slug, name, ok := domain.SplitFullName(s.Name)
		if !ok {
			continue
		}
		repo, err := e.repos.ResolveRepository(ctx, slug, name)
		if errors.Is(err, domain.ErrNotFound) {
			continue
		}
		if err != nil {
			return "", claims, err
		}
		access := domain.Access{NamespaceID: repo.NamespaceID, RepoID: repo.ID, Name: s.Name}
		for _, action := range s.Actions {
			c, known := capabilityFor[action]
			if known && rights.OnRepository(repo, c) && !slices.Contains(access.Actions, action) {
				access.Actions = append(access.Actions, action)
			}
		}
		if len(access.Actions) > 0 {
			claims.Access = append(claims.Access, access)
		}
	}
	token, err := e.tokens.Mint(claims)
	return token, claims, err
}
