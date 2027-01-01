// SPDX-License-Identifier: Apache-2.0

package app

import (
	"slices"
	"testing"

	"github.com/Work-Fort/Factory/internal/domain"
)

// future stands for a capability that a later version adds: no grant names it
// and no list has it.
const future = domain.Capability("registry:future_upgrade_cap")

func TestRightsByScope(t *testing.T) {
	user := domain.Principal{Type: domain.PrincipalUser, Name: "u"}
	project := domain.Principal{Type: domain.PrincipalProject, Name: "prj_1"}
	home := domain.Namespace{ID: "ns_1", ProjectID: "prj_1"}
	other := domain.Namespace{ID: "ns_2", ProjectID: "prj_2"}
	x := domain.ImageRepository{ID: "img_x", NamespaceID: home.ID, ProjectID: home.ProjectID}
	y := domain.ImageRepository{ID: "img_y", NamespaceID: home.ID, ProjectID: home.ProjectID}
	z := domain.ImageRepository{ID: "img_z", NamespaceID: other.ID, ProjectID: other.ProjectID}
	existing := []domain.Capability{domain.CapRead, domain.CapWrite, domain.CapAdmin, domain.CapGC, domain.CapPin}

	type test struct {
		name  string
		grant domain.Grant
		all   bool     // every capability everywhere
		in    []string // otherwise, the only places where the granted capability counts
	}
	tests := []test{
		{name: "stranger"},
		{name: "service admin", grant: domain.Grant{Principal: user, Capability: domain.CapAdmin}, all: true},
		{name: "service gc", grant: domain.Grant{Principal: user, Capability: domain.CapGC}, in: []string{"service"}},
		{name: "project on the service", grant: domain.Grant{Principal: project, Capability: domain.CapAdmin}},
	}
	for _, c := range existing {
		tests = append(tests,
			test{name: "namespace " + string(c), grant: domain.Grant{Principal: user, Capability: c, NamespaceID: home.ID}, in: []string{"home", "x", "y"}},
			test{name: "project " + string(c), grant: domain.Grant{Principal: project, Capability: c, NamespaceID: home.ID}, in: []string{"home", "x", "y"}},
			test{name: "project elsewhere " + string(c), grant: domain.Grant{Principal: project, Capability: c, NamespaceID: other.ID}},
			test{name: "repository " + string(c), grant: domain.Grant{Principal: user, Capability: c, NamespaceID: home.ID, RepoID: x.ID}, in: []string{"x"}})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var r Rights
			if tt.grant.Capability != "" {
				r.grants = []domain.Grant{tt.grant}
			}
			if r.Service() != tt.all {
				t.Errorf("service admin: %v, want %v", r.Service(), tt.all)
			}
			for _, c := range append(slices.Clone(existing), future) {
				for place, got := range map[string]bool{
					"service": r.onService(c),
					"home":    r.OnNamespace(home, c),
					"other":   r.OnNamespace(other, c),
					"x":       r.OnRepository(x, c),
					"y":       r.OnRepository(y, c),
					"z":       r.OnRepository(z, c),
				} {
					want := tt.all || (c == tt.grant.Capability && slices.Contains(tt.in, place))
					if got != want {
						t.Errorf("%s on %s: %v, want %v", c, place, got, want)
					}
				}
			}
		})
	}
}
