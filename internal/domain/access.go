// SPDX-License-Identifier: Apache-2.0

package domain

import (
	"fmt"
	"strings"
	"time"
)

// PrincipalType says how a principal proves its name. The same name under two
// types is two principals.
type PrincipalType string

const (
	// PrincipalUser is named by the sub claim of an OIDC token.
	PrincipalUser PrincipalType = "user"
	// PrincipalMTLS is named by a DNS SAN of a client certificate.
	PrincipalMTLS PrincipalType = "mtls"
	// PrincipalKey is a robot API key, named by the ID of the key.
	PrincipalKey PrincipalType = "key"
	// PrincipalProject is no caller but the subject of a grant: the members of a
	// Hive project. Such a grant works only in a namespace of that same project.
	PrincipalProject PrincipalType = "project"
)

// Principal is an authenticated caller, or the subject of a grant.
type Principal struct {
	Type PrincipalType
	Name string
}

func (p Principal) String() string { return string(p.Type) + ":" + p.Name }

// ParsePrincipal reads "<type>:<name>".
func ParsePrincipal(s string) (Principal, error) {
	kind, name, _ := strings.Cut(s, ":")
	p := Principal{Type: PrincipalType(kind), Name: name}
	switch p.Type {
	case PrincipalUser, PrincipalKey, PrincipalProject:
	case PrincipalMTLS:
		p.Name = strings.ToLower(p.Name) // DNS names ignore case
	default:
		p.Name = ""
	}
	// Spaces around a name are refused, not dropped: that would make it another's.
	if p.Name == "" || p.Name != strings.TrimSpace(p.Name) || len(p.Name) > 255 {
		return Principal{}, fmt.Errorf("%w principal %q: want user:<sub>, mtls:<name>, key:<id> or project:<id>", ErrInvalid, s)
	}
	return p, nil
}

// Caller is an authenticated principal and how it signed in.
type Caller struct {
	Principal
	ViaKey bool // with an API key, which may not make further keys
}

// Capability is one thing a grant allows. None implies another.
type Capability string

// The capabilities.
const (
	CapRead  Capability = "registry:read"  // pull
	CapWrite Capability = "registry:write" // push
	CapAdmin Capability = "registry:admin" // manage, and delete content
	CapGC    Capability = "registry:gc"    // collect garbage
)

// Valid reports whether c is a known capability.
func (c Capability) Valid() bool {
	return c == CapRead || c == CapWrite || c == CapAdmin || c == CapGC
}

// Grant gives a principal a capability on one repository, on a namespace with
// all its repositories (no RepoID), or on the service (neither ID). A service
// grant is CapAdmin or CapGC. CapAdmin covers managing everything and seeing
// what there is, but never pulling or pushing. CapGC covers collecting the
// garbage of all repositories.
type Grant struct {
	ID          string
	Principal   Principal
	Capability  Capability
	NamespaceID NamespaceID
	RepoID      ImageRepoID
	CreatedBy   string
	CreatedAt   time.Time
}

// Service reports whether g is on the service as a whole.
func (g Grant) Service() bool { return g.NamespaceID == "" && g.RepoID == "" }

// APIKey is a key's record. The key itself is never kept, only its hash.
type APIKey struct {
	ID        string
	Name      string
	Principal Principal // whom the key signs in as
	CreatedBy string
	CreatedAt time.Time
	ExpiresAt time.Time // zero: never
}
