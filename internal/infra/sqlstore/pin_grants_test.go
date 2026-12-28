// SPDX-License-Identifier: Apache-2.0

package sqlstore_test

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Work-Fort/Factory/internal/domain"
	"github.com/Work-Fort/Factory/internal/infra/sqlstore"
)

func user(name string) domain.Principal {
	return domain.Principal{Type: domain.PrincipalUser, Name: name}
}

func TestPinPrefixesDoNotOverlap(t *testing.T) {
	contract(t, func(t *testing.T, s *sqlstore.Store) {
		ctx := t.Context()
		x := repo(t, s, "a", "x")
		y, err := s.CreateRepository(ctx, domain.ImageRepository{NamespaceID: x.NamespaceID, Name: "y"}, domain.Idempotency{})
		must(t, err)
		other := repo(t, s, "b", "x")
		inX, inY := domain.Grant{RepoID: x.ID}, domain.Grant{RepoID: y.ID}
		inA, inB := domain.Grant{NamespaceID: x.NamespaceID}, domain.Grant{NamespaceID: other.NamespaceID}
		for _, c := range []struct {
			first       domain.Grant
			prefix      string
			second      domain.Grant
			otherPrefix string
			ok          bool
		}{
			{inX, "a.", inX, "a.", false}, {inX, "a.", inX, "a.b.", false}, {inX, "a.b.", inX, "a.", false}, {inX, "a-", inX, "a-b-", false},
			{inA, "a.", inA, "a.", false}, {inA, "a.", inA, "a.b.", false}, {inA, "a-b-", inA, "a-", false},
			{inA, "a.", inX, "a.", false}, {inA, "a.", inX, "a.b.", false}, {inX, "a.", inA, "a.b.", false}, {inX, "a-b-", inA, "a-", false},
			{inX, "app.", inX, "app2.", true}, {inX, "app.", inX, "app-", true}, {inX, "a_", inX, "ab_", true}, {inA, "app.", inX, "app2.", true},
			{inX, "a.", inY, "a.", true}, {inX, "a.", inY, "a.b.", true}, {inA, "a.", inB, "a.", true},
		} {
			c.first.Principal, c.first.Capability, c.first.PinPrefix = user("one"), domain.CapPin, c.prefix
			first, err := s.CreateGrant(ctx, c.first)
			must(t, err)
			// Whose the second is makes no difference.
			for _, who := range []string{"one", "two"} {
				c.second.Principal, c.second.Capability, c.second.PinPrefix = user(who), domain.CapPin, c.otherPrefix
				second, err := s.CreateGrant(ctx, c.second)
				if c.ok {
					must(t, err)
					must(t, s.DeleteGrant(ctx, second.ID))
				} else {
					want(t, err, domain.ErrConflict)
				}
			}
			must(t, s.DeleteGrant(ctx, first.ID))
		}

		// The database itself refuses these.
		for _, g := range []domain.Grant{
			{Capability: domain.CapPin, PinPrefix: "a."},
			{Capability: domain.CapPin, NamespaceID: x.NamespaceID},
			{Capability: domain.CapRead, NamespaceID: x.NamespaceID, PinPrefix: "a."},
			{Capability: domain.CapAdmin, PinPrefix: "a."},
		} {
			g.Principal = user("one")
			if _, err := s.CreateGrant(ctx, g); err == nil {
				t.Errorf("the database took %+v", g)
			}
		}

		// Of many at the same time, one gets the prefix.
		var wg sync.WaitGroup
		var worked atomic.Int64
		for range 8 {
			wg.Go(func() {
				if _, err := s.CreateGrant(ctx, domain.Grant{Principal: user("one"), Capability: domain.CapPin, RepoID: x.ID, PinPrefix: "a."}); err == nil {
					worked.Add(1)
				}
			})
		}
		wg.Wait()
		if worked.Load() != 1 {
			t.Fatalf("%d grants have one prefix", worked.Load())
		}
	})
}

func TestReplaceGrant(t *testing.T) {
	contract(t, func(t *testing.T, s *sqlstore.Store) {
		ctx := t.Context()
		x := repo(t, s, "a", "x")
		grant := func(who string, c domain.Capability, repo domain.ImageRepoID, prefix string) domain.Grant {
			return domain.Grant{Principal: user(who), Capability: c, NamespaceID: x.NamespaceID, RepoID: repo, PinPrefix: prefix}
		}
		old, err := s.CreateGrant(ctx, grant("old", domain.CapPin, x.ID, "a."))
		must(t, err)
		reader, err := s.CreateGrant(ctx, grant("old", domain.CapRead, x.ID, ""))
		must(t, err)
		for id, g := range map[string]domain.Grant{
			"grt_none": grant("new", domain.CapPin, x.ID, "a."),
			reader.ID:  grant("new", domain.CapPin, x.ID, "a."),
			old.ID:     grant("new", domain.CapPin, x.ID, "a.b."),
		} {
			_, err := s.ReplaceGrant(ctx, id, g)
			want(t, err, domain.ErrInvalid)
		}
		_, err = s.ReplaceGrant(ctx, old.ID, grant("new", domain.CapPin, "", "a.")) // wider
		want(t, err, domain.ErrInvalid)
		_, err = s.ReplaceGrant(ctx, reader.ID, grant("new", domain.CapRead, x.ID, ""))
		want(t, err, domain.ErrInvalid)
		if _, err := s.Grant(ctx, old.ID); err != nil {
			t.Fatalf("a refused replacement took the grant away: %v", err)
		}
		next, err := s.ReplaceGrant(ctx, old.ID, grant("new", domain.CapPin, x.ID, "a."))
		must(t, err)
		_, err = s.Grant(ctx, old.ID)
		want(t, err, domain.ErrNotFound)
		got, err := s.Grant(ctx, next.ID)
		must(t, err)
		if got != next || got.PinPrefix != "a." || got.Principal != user("new") {
			t.Fatalf("got %+v, want %+v", got, next)
		}
	})
}

func TestPinOwners(t *testing.T) {
	contract(t, func(t *testing.T, s *sqlstore.Store) {
		ctx := t.Context()
		r := repo(t, s, "a", "x")
		d := put(t, s, r.ID, "1", "", "")
		as := func(prefix string) domain.PinAuthority {
			g, err := s.CreateGrant(ctx, domain.Grant{Principal: user("one"), Capability: domain.CapPin, RepoID: r.ID, PinPrefix: prefix})
			must(t, err)
			return domain.PinAuthority{Grant: g}
		}
		app, app2 := as("app."), as("app2.")
		pin := domain.Pin{RepoID: r.ID, Name: "app.x", Digest: d, Kind: domain.PinDeployed, UpdatedBy: "user:one", OwnerScope: "app."}
		idem := domain.Idempotency{Caller: "user:one", Route: "pins", Key: "k"}
		first, err := s.CreatePin(ctx, pin, idem, app)
		must(t, err)
		if first.OwnerScope != "app." {
			t.Fatalf("made %+v", first)
		}
		// The scope is part of what the key was used for.
		unowned := pin
		unowned.OwnerScope = ""
		_, err = s.CreatePin(ctx, unowned, idem, asAdmin)
		want(t, err, domain.ErrIdempotencyMismatch)

		// Refused before the revision is looked at.
		for _, revision := range []int64{1, 7} {
			_, err = s.UpdatePin(ctx, pin, nil, revision, app2)
			want(t, err, domain.ErrForbidden)
			want(t, s.DeletePin(ctx, r.ID, pin.Name, revision, app2), domain.ErrForbidden)
		}
		away := "app2."
		_, err = s.UpdatePin(ctx, pin, &away, 1, app)
		want(t, err, domain.ErrForbidden)
		got, err := s.UpdatePin(ctx, pin, nil, 1, asAdmin)
		must(t, err)
		if got.OwnerScope != "app." {
			t.Fatalf("an admin's change took the scope: %+v", got)
		}
		none := ""
		_, err = s.UpdatePin(ctx, pin, &none, 2, asAdmin)
		must(t, err)
		_, err = s.UpdatePin(ctx, pin, nil, 9, app)
		want(t, err, domain.ErrForbidden)
		scope := "app."
		_, err = s.UpdatePin(ctx, pin, &scope, 3, asAdmin)
		must(t, err)
		_, err = s.UpdatePin(ctx, pin, nil, 9, app)
		stale(t, err, 4)

		// Rights that were read before the grant was taken away are worth nothing.
		must(t, s.DeleteGrant(ctx, app.Grant.ID))
		_, err = s.CreatePin(ctx, pin, idem, app)
		want(t, err, domain.ErrForbidden)
		_, err = s.UpdatePin(ctx, pin, nil, 4, app)
		want(t, err, domain.ErrForbidden)
		want(t, s.DeletePin(ctx, r.ID, pin.Name, 4, app), domain.ErrForbidden)
		must(t, s.DeletePin(ctx, r.ID, pin.Name, 4, as("app.")))
	})
}
