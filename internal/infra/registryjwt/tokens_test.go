// SPDX-License-Identifier: Apache-2.0

package registryjwt

import (
	"errors"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/Work-Fort/Factory/internal/domain"
)

func TestOnlyOwnLiveTokensPass(t *testing.T) {
	now := time.Now()
	clock := func() time.Time { return now }
	pem, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	tokens := func(id domain.FactoryID, pem string) *Tokens {
		out, err := New(id, pem, clock)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	own := tokens("fac_1", pem)
	claims := domain.RegistryClaims{Principal: domain.Principal{Type: domain.PrincipalUser, Name: "a"}, IssuedAt: now, ExpiresAt: now.Add(time.Minute),
		Access: []domain.Access{{NamespaceID: "ns_1", RepoID: "img_1", Name: "a/x", Actions: []domain.Action{domain.ActionPull}}}}
	mint := func(by *Tokens) string {
		out, err := by.Mint(claims)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	good := mint(own)
	got, err := own.Check(good)
	if err != nil || got.Principal != claims.Principal || len(got.Access) != 1 || got.Access[0].RepoID != "img_1" || got.Access[0].Actions[0] != domain.ActionPull {
		t.Fatalf("%+v %v", got, err)
	}

	otherKey, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	// Signed with the right key and claims, but not typed as a registry token.
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: own.key}, (&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		t.Fatal(err)
	}
	untyped, err := jwt.Signed(signer).Claims(jwt.Claims{Issuer: "fac_1", Subject: "user:a", Audience: jwt.Audience{Audience("fac_1")},
		Expiry: jwt.NewNumericDate(now.Add(time.Minute))}).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	for name, token := range map[string]string{
		"nothing": "", "garbage": "a.b.c", "an unsigned token": "eyJhbGciOiJub25lIn0.e30.",
		"another instance's": mint(tokens("fac_2", pem)), "another key's": mint(tokens("fac_1", otherKey)), "an untyped token": untyped,
	} {
		if _, err := own.Check(token); !errors.Is(err, domain.ErrUnauthenticated) {
			t.Errorf("%s: %v", name, err)
		}
	}
	now = now.Add(time.Minute + time.Second)
	if _, err := own.Check(good); !errors.Is(err, domain.ErrUnauthenticated) {
		t.Errorf("expired: %v", err)
	}
}
