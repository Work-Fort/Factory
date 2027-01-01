// SPDX-License-Identifier: Apache-2.0

package domain

import (
	"regexp"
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
		return Principal{}, Invalid("principal", "%q is not user:<sub>, mtls:<name>, key:<id> or project:<id>", s)
	}
	return p, nil
}

// Caller is an authenticated principal and how it signed in.
type Caller struct {
	Principal
	ViaKey bool // with an API key, which may not make further keys
}

// Capability is one thing a grant allows. None implies another, except that
// CapAdmin on the service implies all of them everywhere.
type Capability string

// The capabilities.
const (
	CapRead  Capability = "registry:read"  // pull
	CapWrite Capability = "registry:write" // push
	CapAdmin Capability = "registry:admin" // manage, and delete content
	CapGC    Capability = "registry:gc"    // collect garbage
	CapPin   Capability = "registry:pin"   // manage the pins below a prefix
)

// Valid reports whether c is a known capability.
func (c Capability) Valid() bool {
	return c == CapRead || c == CapWrite || c == CapAdmin || c == CapGC || c == CapPin
}

// Grant gives a principal a capability on one repository, on a namespace with
// all its repositories (no RepoID), or on the service (neither ID). A service
// grant is CapAdmin or CapGC. CapAdmin on the service makes a service admin, who
// has every capability on the service and on all namespaces and repositories. On
// a namespace or repository, CapAdmin covers managing it and seeing what there
// is, but not pulling, pushing or collecting garbage. CapGC on the service covers
// collecting the garbage of all repositories. CapPin covers seeing what there is,
// and the pins that PinPrefix owns.
type Grant struct {
	ID          string
	Principal   Principal
	Capability  Capability
	NamespaceID NamespaceID
	RepoID      ImageRepoID
	PinPrefix   string // of a CapPin grant, and only of one
	CreatedBy   string
	CreatedAt   time.Time
}

// Service reports whether g is on the service as a whole.
func (g Grant) Service() bool { return g.NamespaceID == "" && g.RepoID == "" }

// Check checks the capability of g, where it may be and its prefix.
func (g Grant) Check() error {
	switch {
	case !g.Capability.Valid():
		return Invalid("capability", "%q is unknown", g.Capability)
	case g.Service() && g.Capability != CapAdmin && g.Capability != CapGC:
		return Invalid("capability", "%s needs a namespace or repository", g.Capability)
	case g.Capability == CapPin:
		return CheckPinPrefix(g.PinPrefix)
	case g.PinPrefix != "":
		return Invalid("pin_prefix", "only %s has one", CapPin)
	}
	return nil
}

// Overlaps reports whether g and o are CapPin grants that could cover the same
// pin of the same repository.
func (g Grant) Overlaps(o Grant) bool {
	return g.Capability == CapPin && o.Capability == CapPin && g.NamespaceID == o.NamespaceID &&
		(g.RepoID == "" || o.RepoID == "" || g.RepoID == o.RepoID) &&
		(strings.HasPrefix(g.PinPrefix, o.PinPrefix) || strings.HasPrefix(o.PinPrefix, g.PinPrefix))
}

// Replaces reports whether g can take the place of o: both are CapPin grants
// for the same prefix in the same place.
func (g Grant) Replaces(o Grant) bool {
	return g.Capability == CapPin && o.Capability == CapPin &&
		g.NamespaceID == o.NamespaceID && g.RepoID == o.RepoID && g.PinPrefix == o.PinPrefix
}

var pinPrefixRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,125}[._-]$`)

// CheckPinPrefix checks the syntax of a prefix. It ends with a delimiter, so
// that "app." doesn't cover the pins of "app2.".
func CheckPinPrefix(prefix string) error {
	if !pinPrefixRE.MatchString(prefix) {
		return Invalid("pin_prefix", "want 2 to 127 of a-z, 0-9, '.', '_' and '-', starting with a letter or digit and ending with '.', '_' or '-'")
	}
	return nil
}

// InPinPrefix reports whether the pin name is below prefix. The prefix alone is
// not, and nothing is below "".
func InPinPrefix(name, prefix string) bool {
	return prefix != "" && len(name) > len(prefix) && strings.HasPrefix(name, prefix)
}

// CheckOwnerScope checks what an admin says about who owns the pin name: "" for
// admins only, or a prefix that the name is below.
func CheckOwnerScope(name, scope string) error {
	if scope != "" && (CheckPinPrefix(scope) != nil || !InPinPrefix(name, scope)) {
		return Invalid("owner_scope", "want a pin_prefix that the pin's name is below, or nothing for admins only")
	}
	return nil
}

// PinAuthority is by what right a caller changes pins of a repository: as an
// admin, or else by one CapPin grant.
type PinAuthority struct {
	Admin bool
	Grant Grant
}

// Owns reports whether a may change p.
func (a PinAuthority) Owns(p Pin) bool {
	return a.Admin || (a.Grant.Capability == CapPin && p.OwnerScope == a.Grant.PinPrefix && InPinPrefix(p.Name, a.Grant.PinPrefix))
}

// APIKey is a key's record. The key itself is never kept, only its hash.
type APIKey struct {
	ID        string
	Name      string
	Principal Principal // whom the key signs in as
	CreatedBy string
	CreatedAt time.Time
	ExpiresAt time.Time // zero: never
}
