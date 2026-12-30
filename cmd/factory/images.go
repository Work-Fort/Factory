// SPDX-License-Identifier: Apache-2.0

package main

import (
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Work-Fort/Factory/internal/client"
)

// tagsOf, platformsOf and pinsOf name what an image has, in one cell.
func tagsOf(i *client.Image) string {
	var out []string
	for _, t := range i.Tags {
		out = append(out, t.Name)
	}
	return printable(strings.Join(out, ", "))
}

func platformsOf(i *client.Image) string {
	var out []string
	for _, p := range i.Platforms {
		name := p.Os + "/" + p.Architecture
		if p.Variant != "" {
			name += "/" + p.Variant
		}
		out = append(out, name)
	}
	return printable(strings.Join(out, ", "))
}

func pinsOf(i *client.Image) string {
	var out []string
	for _, p := range i.Pins {
		out = append(out, p.PinName)
	}
	return printable(strings.Join(out, ", "))
}

func imagesCommand() *cobra.Command {
	list := &cobra.Command{Use: "list", Short: "List the images of a repository", Args: cobra.NoArgs}
	from, page := repoFlag(list), pageFlags(list, "only those with this text in a tag or the digest")
	list.RunE = calling(func(cmd *cobra.Command, c *client.Client, _ []string) error {
		answer, err := c.Images(cmd.Context(), *from, *page)
		return show(cmd, answer, err, func(w io.Writer, l *client.ImageList) {
			row(w, "DIGEST", "TAGS", "SIZE", "PLATFORMS", "PINS", "PUSHED")
			for _, i := range l.Images {
				row(w, printable(i.Digest), tagsOf(i), formatBytes(i.SizeBytes), platformsOf(i), pinsOf(i), formatTime(timeOf(i.PushedAt)))
			}
			more(cmd, l.NextPageToken)
		})
	})

	get := &cobra.Command{Use: "get <digest>", Short: "Show an image", Args: cobra.ExactArgs(1)}
	in := repoFlag(get)
	get.RunE = calling(func(cmd *cobra.Command, c *client.Client, args []string) error {
		answer, err := c.Image(cmd.Context(), *in, args[0])
		return show(cmd, answer, err, func(w io.Writer, i *client.Image) {
			row(w, "Digest", printable(i.Digest))
			row(w, "Repository", printable(i.FullName))
			row(w, "Pull", printable(i.PullRef))
			row(w, "Media type", printable(i.MediaType))
			row(w, "Size", formatBytes(i.SizeBytes))
			row(w, "Tags", tagsOf(i))
			row(w, "Platforms", platformsOf(i))
			row(w, "Pins", pinsOf(i))
			row(w, "Pushed", formatTime(timeOf(i.PushedAt)))
			row(w, "Pushed by", printable(i.PushedBy))
		})
	})
	return group("images", "Look at images", list, get)
}

func printPin(w io.Writer, p *client.Pin) {
	row(w, "Pin", printable(p.PinName))
	row(w, "Kind", client.PinKindName(p.Kind))
	row(w, "Digest", printable(p.Digest))
	row(w, "Note", printable(p.Note))
	row(w, "Revision", strconv.FormatInt(p.Revision, 10))
	row(w, "Updated", formatTime(timeOf(p.UpdatedAt)))
	row(w, "Updated by", printable(p.UpdatedBy))
}

// pinKind is a flag for the kind of a pin.
type pinKind string

func (k *pinKind) Set(text string) error {
	_, err := client.PinKind(text)
	if err == nil {
		*k = pinKind(text)
	}
	return err
}

func (k *pinKind) String() string { return string(*k) }

func (*pinKind) Type() string { return "deployed|rollback|release" }

func pinsCommand() *cobra.Command {
	list := &cobra.Command{Use: "list", Short: "List the pins of a repository", Args: cobra.NoArgs}
	from, page := repoFlag(list), pageFlags(list, "only those with this text in their name")
	list.RunE = calling(func(cmd *cobra.Command, c *client.Client, _ []string) error {
		answer, err := c.Pins(cmd.Context(), *from, *page)
		return show(cmd, answer, err, func(w io.Writer, l *client.PinList) {
			row(w, "PIN", "KIND", "DIGEST", "REVISION", "UPDATED", "NOTE")
			for _, p := range l.Pins {
				row(w, printable(p.PinName), client.PinKindName(p.Kind), printable(p.Digest), strconv.FormatInt(p.Revision, 10),
					formatTime(timeOf(p.UpdatedAt)), printable(p.Note))
			}
			more(cmd, l.NextPageToken)
		})
	})

	pinFlags := func(cmd *cobra.Command, note string) func() client.PinChange {
		digest, kind := cmd.Flags().String("digest", "", "digest of the image, as sha256:..."), new(pinKind)
		cmd.Flags().Var(kind, "kind", "what the pin is for")
		text := cmd.Flags().String("note", "", note)
		required(cmd, "digest", "kind")
		return func() client.PinChange { return client.PinChange{Digest: *digest, Kind: string(*kind), Note: *text} }
	}

	create := &cobra.Command{Use: "create <pin-name>", Short: "Pin an image, so that it is kept", Args: cobra.ExactArgs(1)}
	in, pin, key := repoFlag(create), pinFlags(create, "a note for people"), keyFlag(create)
	owner := create.Flags().String("owner-scope", "", "pin prefix of the grants that may change the pin; only admins may choose it")
	create.RunE = calling(func(cmd *cobra.Command, c *client.Client, args []string) error {
		answer, err := c.CreatePin(cmd.Context(), *in, args[0], pin(), given(cmd, "owner-scope", owner), *key)
		return show(cmd, answer, err, printPin)
	})

	update := &cobra.Command{Use: "update <pin-name>", Short: "Move a pin to another image or change what it says", Args: cobra.ExactArgs(1)}
	of, change, revision := repoFlag(update), pinFlags(update, "a note for people; without it the pin has none afterwards"), revisionFlag(update)
	update.RunE = calling(func(cmd *cobra.Command, c *client.Client, args []string) error {
		answer, err := c.UpdatePin(cmd.Context(), *of, args[0], change(), *revision)
		return show(cmd, answer, err, printPin)
	})

	remove := &cobra.Command{Use: "delete <pin-name>", Short: "Delete a pin, so that its image can be deleted", Args: cobra.ExactArgs(1)}
	where, last := repoFlag(remove), revisionFlag(remove)
	remove.RunE = calling(func(cmd *cobra.Command, c *client.Client, args []string) error {
		answer, err := c.DeletePin(cmd.Context(), *where, args[0], *last)
		return show(cmd, answer, err, func(w io.Writer, p *client.DeletedPin) { row(w, "Deleted pin "+printable(p.PinName)) })
	})
	return group("pins", "Manage pins, which keep images", list, create, update, remove)
}

func printTagPolicy(w io.Writer, p *client.TagPolicy) {
	row(w, "Immutable tags", printable(strings.Join(p.ImmutablePatterns, ", ")))
	row(w, "Revision", strconv.FormatInt(p.Revision, 10))
	row(w, "Updated", formatTime(timeOf(p.UpdatedAt)))
}

func tagPolicyCommand() *cobra.Command {
	get := &cobra.Command{Use: "get", Short: "Show which tags of a repository are immutable", Args: cobra.NoArgs}
	of := repoFlag(get)
	get.RunE = calling(func(cmd *cobra.Command, c *client.Client, _ []string) error {
		answer, err := c.TagPolicy(cmd.Context(), *of)
		return show(cmd, answer, err, printTagPolicy)
	})

	set := &cobra.Command{Use: "set", Short: "Replace the patterns of immutable tags", Args: cobra.NoArgs}
	in, revision := repoFlag(set), revisionFlag(set)
	patterns := set.Flags().StringArray("pattern", nil, "tags that can't be moved or deleted, such as v*; repeat it for more, or leave it out for none")
	set.RunE = calling(func(cmd *cobra.Command, c *client.Client, _ []string) error {
		answer, err := c.SetTagPolicy(cmd.Context(), *in, *patterns, *revision)
		return show(cmd, answer, err, printTagPolicy)
	})
	return group("tag-policy", "Manage immutable tags", get, set)
}

func revisionFlag(cmd *cobra.Command) *int64 {
	revision := cmd.Flags().Int64("expected-revision", 0, "revision that the change is based on; it is refused if there is a newer one")
	required(cmd, "expected-revision")
	return revision
}

// timeOf reads a time of the contract; the zero time if it has none.
func timeOf(at interface {
	IsValid() bool
	AsTime() time.Time
}) time.Time {
	if !at.IsValid() {
		return time.Time{}
	}
	return at.AsTime()
}
