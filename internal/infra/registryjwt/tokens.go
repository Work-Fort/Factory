// SPDX-License-Identifier: Apache-2.0

// Package registryjwt makes and checks the tokens of /v2/. Their audience and
// type are the registry's own, so that no other API takes them for its tokens,
// and the registry takes no other tokens.
package registryjwt

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/Work-Fort/Factory/internal/domain"
)

// tokenType is the typ header of registry tokens.
const tokenType = "factory-registry+jwt"

// NewKey makes a signing key, in PEM.
func NewKey() (string, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), nil
}

// Audience is the service name that clients ask tokens for.
func Audience(id domain.FactoryID) string { return "factory-registry/" + string(id) }

// Tokens implements domain.RegistryTokens.
type Tokens struct {
	issuer   string
	audience string
	key      *ecdsa.PrivateKey
	signer   jose.Signer
	now      func() time.Time
}

var _ domain.RegistryTokens = (*Tokens)(nil)

// New returns the Tokens of one instance, signed with a key of NewKey.
func New(id domain.FactoryID, keyPEM string, now func() time.Time) (*Tokens, error) {
	block, _ := pem.Decode([]byte(keyPEM))
	if block == nil {
		return nil, errors.New("the registry signing key is not PEM")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("the registry signing key can't be read")
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok {
		return nil, errors.New("the registry signing key is of another type")
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: key}, (&jose.SignerOptions{}).WithType(tokenType))
	if err != nil {
		return nil, err
	}
	return &Tokens{string(id), Audience(id), key, signer, now}, nil
}

type access struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Actions     []domain.Action `json:"actions"`
	NamespaceID string          `json:"namespace_id"`
	ImageRepoID string          `json:"image_repo_id"`
}

type private struct {
	Access []access `json:"access"`
}

// Mint implements domain.RegistryTokens.
func (t *Tokens) Mint(c domain.RegistryClaims) (string, error) {
	p := private{Access: []access{}}
	for _, a := range c.Access {
		p.Access = append(p.Access, access{"repository", a.Name, a.Actions, string(a.NamespaceID), string(a.RepoID)})
	}
	return jwt.Signed(t.signer).Claims(jwt.Claims{
		Issuer: t.issuer, Audience: jwt.Audience{t.audience}, Subject: c.Principal.String(), ID: rand.Text(),
		IssuedAt: jwt.NewNumericDate(c.IssuedAt), NotBefore: jwt.NewNumericDate(c.IssuedAt), Expiry: jwt.NewNumericDate(c.ExpiresAt),
	}).Claims(p).Serialize()
}

// Check implements domain.RegistryTokens.
func (t *Tokens) Check(token string) (domain.RegistryClaims, error) {
	var out domain.RegistryClaims
	refuse := func(err error) (domain.RegistryClaims, error) {
		return domain.RegistryClaims{}, fmt.Errorf("%w: %w", domain.ErrUnauthenticated, err)
	}
	tok, err := jwt.ParseSigned(token, []jose.SignatureAlgorithm{jose.ES256})
	if err != nil {
		return refuse(err)
	}
	if typ, _ := tok.Headers[0].ExtraHeaders[jose.HeaderType].(string); typ != tokenType {
		return refuse(errors.New("not a registry token"))
	}
	var claims jwt.Claims
	var p private
	if err := tok.Claims(t.key.Public(), &claims, &p); err != nil {
		return refuse(err)
	}
	if claims.Expiry == nil {
		return refuse(errors.New("the token never expires"))
	}
	if err := claims.ValidateWithLeeway(jwt.Expected{
		Issuer: t.issuer, AnyAudience: jwt.Audience{t.audience}, Time: t.now(),
	}, 0); err != nil {
		return refuse(err)
	}
	if out.Principal, err = domain.ParsePrincipal(claims.Subject); err != nil {
		return refuse(err)
	}
	out.ExpiresAt = claims.Expiry.Time()
	for _, a := range p.Access {
		if a.Type == "repository" {
			out.Access = append(out.Access, domain.Access{NamespaceID: domain.NamespaceID(a.NamespaceID),
				RepoID: domain.ImageRepoID(a.ImageRepoID), Name: a.Name, Actions: a.Actions})
		}
	}
	return out, nil
}
