// SPDX-License-Identifier: Apache-2.0

package domain

import (
	"errors"
	"strings"
	"testing"
)

func TestPinPrefixes(t *testing.T) {
	for _, good := range []string{"a.", "a-", "0_", "app.prod-", "a..", strings.Repeat("a", 126) + "."} {
		if err := CheckPinPrefix(good); err != nil {
			t.Errorf("%q: %v", good, err)
		}
	}
	for _, bad := range []string{"", ".", "a", "app", ".a.", "-.", "A.", "a/", "a. ", "a.\n", "é.", "*.", strings.Repeat("a", 127) + "."} {
		if err := CheckPinPrefix(bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q was taken", bad)
		}
	}
	for _, c := range []struct {
		name, prefix string
		want         bool
	}{
		{"app.x", "app.", true}, {"app..", "app.", true}, {"app.", "app.", false}, {"app", "app.", false},
		{"app2.x", "app.", false}, {"app-x", "app.", false}, {"x", "", false},
	} {
		if got := InPinPrefix(c.name, c.prefix); got != c.want {
			t.Errorf("%q below %q: %v", c.name, c.prefix, got)
		}
		if err := CheckOwnerScope(c.name, c.prefix); (err == nil) != (c.want || c.prefix == "") {
			t.Errorf("%q owned by %q: %v", c.name, c.prefix, err)
		}
	}
	if CheckOwnerScope("apple", "app") == nil {
		t.Error("a scope without a delimiter was taken")
	}
}

func TestGrantCheck(t *testing.T) {
	for _, c := range []struct {
		g  Grant
		ok bool
	}{
		{Grant{Capability: CapPin, NamespaceID: "n", PinPrefix: "a."}, true},
		{Grant{Capability: CapPin, NamespaceID: "n", RepoID: "r", PinPrefix: "a."}, true},
		{Grant{Capability: CapPin, RepoID: "r", PinPrefix: "a."}, true}, // the store fills in the namespace
		{Grant{Capability: CapPin, PinPrefix: "a."}, false},
		{Grant{Capability: CapPin, NamespaceID: "n"}, false},
		{Grant{Capability: CapPin, NamespaceID: "n", PinPrefix: "a"}, false},
		{Grant{Capability: CapRead, NamespaceID: "n", PinPrefix: "a."}, false},
		{Grant{Capability: CapWrite, NamespaceID: "n", PinPrefix: "a."}, false},
		{Grant{Capability: CapAdmin, NamespaceID: "n", PinPrefix: "a."}, false},
		{Grant{Capability: CapGC, PinPrefix: "a."}, false},
		{Grant{Capability: CapAdmin}, true}, {Grant{Capability: CapGC}, true}, {Grant{Capability: CapRead}, false},
		{Grant{Capability: "registry:other", NamespaceID: "n"}, false},
	} {
		if err := c.g.Check(); (err == nil) != c.ok {
			t.Errorf("%+v: %v", c.g, err)
		}
	}
}

func TestPinAuthority(t *testing.T) {
	app := PinAuthority{Grant: Grant{Capability: CapPin, PinPrefix: "app."}}
	for _, c := range []struct {
		by          PinAuthority
		name, scope string
		want        bool
	}{
		{app, "app.x", "app.", true}, {app, "app.x", "", false}, {app, "app.x", "app.x.", false}, {app, "app2.x", "app2.", false},
		{app, "other", "app.", false}, {PinAuthority{}, "x", "", false}, {PinAuthority{Admin: true}, "x", "", true},
		{PinAuthority{Grant: Grant{Capability: CapRead, PinPrefix: "app."}}, "app.x", "app.", false},
	} {
		if got := c.by.Owns(Pin{Name: c.name, OwnerScope: c.scope}); got != c.want {
			t.Errorf("%+v on %q of %q: %v", c.by, c.name, c.scope, got)
		}
	}
}
