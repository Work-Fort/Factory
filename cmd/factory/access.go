// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	"github.com/Work-Fort/Factory/internal/client"
)

// placeOf says where a grant is.
func placeOf(g client.Grant) string {
	switch {
	case g.ImageRepoID != "":
		return "repository " + printable(g.ImageRepoID)
	case g.NamespaceID != "":
		return "namespace " + printable(g.NamespaceID)
	}
	return "service"
}

func printGrant(w io.Writer, g client.Grant) {
	row(w, "Grant ID", printable(g.GrantID))
	row(w, "Principal", printable(g.Principal))
	row(w, "Capability", printable(g.Capability))
	row(w, "On", placeOf(g))
	row(w, "Pin prefix", printable(g.PinPrefix))
	row(w, "Created", formatTime(g.CreatedAt))
	row(w, "Created by", printable(g.CreatedBy))
}

func grantsCommand() *cobra.Command {
	list := &cobra.Command{Use: "list", Short: "List the grants that you may change", Args: cobra.NoArgs}
	page := pageFlags(list, "only those with this text in what they say")
	list.RunE = calling(func(cmd *cobra.Command, c *client.Client, _ []string) error {
		answer, err := c.Grants(cmd.Context(), *page)
		return show(cmd, answer, err, func(w io.Writer, l client.GrantList) {
			row(w, "GRANT ID", "PRINCIPAL", "CAPABILITY", "ON", "PIN PREFIX", "CREATED")
			for _, g := range l.Grants {
				row(w, printable(g.GrantID), printable(g.Principal), printable(g.Capability), placeOf(g), printable(g.PinPrefix), formatTime(g.CreatedAt))
			}
			more(cmd, l.NextPageToken)
		})
	})

	grantFlags := func(cmd *cobra.Command) func() (client.GrantRequest, error) {
		g := &client.GrantRequest{}
		cmd.Flags().StringVar(&g.Principal, "principal", "", "who gets it: user:<sub>, mtls:<name>, key:<id> or project:<id>")
		cmd.Flags().StringVar(&g.Capability, "capability", "", "registry:read, registry:write, registry:admin, registry:gc or registry:pin")
		cmd.Flags().StringVar(&g.NamespaceID, "namespace", "", "ID of the namespace that it is on; without this and --repo it is on the service")
		cmd.Flags().StringVar(&g.ImageRepoID, "repo", "", "ID of the repository that it is on")
		cmd.Flags().StringVar(&g.PinPrefix, "pin-prefix", "", "which pins registry:pin is for, such as berlin.")
		required(cmd, "principal", "capability")
		return func() (client.GrantRequest, error) {
			// An empty variable in a script must not make a grant on more than was meant.
			for name, id := range map[string]string{"namespace": g.NamespaceID, "repo": g.ImageRepoID} {
				if id == "" && cmd.Flags().Changed(name) {
					return *g, fmt.Errorf("--%s is empty: name an ID, or leave it out", name)
				}
			}
			return *g, nil
		}
	}

	create := &cobra.Command{Use: "create", Short: "Give a principal a capability", Args: cobra.NoArgs}
	grant := grantFlags(create)
	create.RunE = calling(func(cmd *cobra.Command, c *client.Client, _ []string) error {
		g, err := grant()
		if err != nil {
			return err
		}
		answer, err := c.CreateGrant(cmd.Context(), g, "")
		return show(cmd, answer, err, printGrant)
	})

	rotate := &cobra.Command{Use: "rotate <grant-id>", Short: "Replace a registry:pin grant by one for another principal, in one step", Args: cobra.ExactArgs(1)}
	next := grantFlags(rotate)
	rotate.RunE = calling(func(cmd *cobra.Command, c *client.Client, args []string) error {
		if args[0] == "" { // it would be a new grant next to the old one
			return fmt.Errorf("%q is no ID of a grant", args[0])
		}
		g, err := next()
		if err != nil {
			return err
		}
		answer, err := c.CreateGrant(cmd.Context(), g, args[0])
		return show(cmd, answer, err, printGrant)
	})

	revoke := &cobra.Command{Use: "revoke <grant-id>", Short: "Take a grant away", Args: cobra.ExactArgs(1),
		RunE: calling(func(cmd *cobra.Command, c *client.Client, args []string) error {
			return deleted(cmd, "grant", args[0], c.DeleteGrant(cmd.Context(), args[0]))
		})}
	return group("grants", "Manage who may do what", list, create, rotate, revoke)
}

func expiryOf(k client.APIKey) string {
	if k.ExpiresAt == nil {
		return "never"
	}
	return formatTime(*k.ExpiresAt)
}

// expiry is a flag for a time. It is nil until it is set.
type expiry struct{ at *time.Time }

func (e *expiry) Set(text string) error {
	at, err := time.Parse(time.RFC3339, text)
	if err != nil {
		return fmt.Errorf("enter a time with its zone, such as 2027-01-31T12:00:00Z")
	}
	e.at = &at
	return nil
}

func (e *expiry) String() string {
	if e.at == nil {
		return ""
	}
	return e.at.Format(time.RFC3339)
}

func (*expiry) Type() string { return "time" }

func keysCommand() *cobra.Command {
	list := &cobra.Command{Use: "list", Short: "List your API keys, or all as an admin of the service", Args: cobra.NoArgs}
	page := pageFlags(list, "only those with this text in what they say")
	list.RunE = calling(func(cmd *cobra.Command, c *client.Client, _ []string) error {
		answer, err := c.APIKeys(cmd.Context(), *page)
		return show(cmd, answer, err, func(w io.Writer, l client.APIKeyList) {
			row(w, "KEY ID", "NAME", "PRINCIPAL", "CREATED", "EXPIRES")
			for _, k := range l.APIKeys {
				row(w, printable(k.KeyID), printable(k.Name), printable(k.Principal), formatTime(k.CreatedAt), expiryOf(k))
			}
			more(cmd, l.NextPageToken)
		})
	})

	create := &cobra.Command{Use: "create <name>", Short: "Make an API key and show it, this once", Args: cobra.ExactArgs(1)}
	personal := create.Flags().Bool("personal", false, "a key that signs in as you; otherwise it is a principal of its own, without any access yet")
	expires := &expiry{}
	create.Flags().Var(expires, "expires", "when it stops working, such as 2027-01-31T12:00:00Z (default: never)")
	create.RunE = calling(func(cmd *cobra.Command, c *client.Client, args []string) error {
		answer, err := c.CreateAPIKey(cmd.Context(), args[0], *personal, expires.at)
		return show(cmd, answer, err, func(w io.Writer, k client.APIKey) {
			row(w, "Key ID", printable(k.KeyID))
			row(w, "Name", printable(k.Name))
			row(w, "Principal", printable(k.Principal))
			row(w, "Expires", expiryOf(k))
			row(w, "Key", printable(k.Key))
			fmt.Fprintln(cmd.ErrOrStderr(), "Keep the key now: it is never shown again.") //nolint:errcheck // only a hint
		})
	})

	revoke := &cobra.Command{Use: "revoke <key-id>", Short: "Delete an API key, which stops working at once", Args: cobra.ExactArgs(1),
		RunE: calling(func(cmd *cobra.Command, c *client.Client, args []string) error {
			return deleted(cmd, "API key", args[0], c.DeleteAPIKey(cmd.Context(), args[0]))
		})}
	return group("api-keys", "Manage API keys", list, create, revoke)
}
