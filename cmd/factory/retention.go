// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Work-Fort/Factory/internal/client"
)

func count(n int64) string { return strconv.FormatInt(n, 10) }

func yesNo(yes bool) string {
	if yes {
		return "yes"
	}
	return "no"
}

// bytesOf and countOf show a number that may be withheld.
func bytesOf(n *int64) string {
	if n == nil {
		return unknown
	}
	return formatBytes(*n)
}

func countOf(n *int64) string {
	if n == nil {
		return unknown
	}
	return count(*n)
}

// amount is a number of things and their size.
func amount(n, bytes int64) string { return count(n) + " (" + formatBytes(bytes) + ")" }

// choice is a flag with a few values to choose from.
type choice struct {
	value string
	of    []string
}

func (c *choice) Set(text string) error {
	for _, v := range c.of {
		if v == text {
			c.value = v
			return nil
		}
	}
	return errors.New("enter " + strings.Join(c.of, " or "))
}

func (c *choice) String() string { return c.value }
func (c *choice) Type() string   { return strings.Join(c.of, "|") }

// ruleFlags declare a rule. It is nil if none of them is set.
func ruleFlags(cmd *cobra.Command) func() *client.RetentionRule {
	r := &client.RetentionRule{}
	cmd.Flags().BoolVar(&r.Enabled, "enabled", false, "delete old tags automatically; not if left out")
	cmd.Flags().Int32Var(&r.KeepLastTags, "keep-last-tags", 0, "keep so many of the newest tags; 0 is no limit")
	cmd.Flags().Int32Var(&r.MaxAgeDays, "max-age-days", 0, "keep tags that changed in so many days; 0 is no limit")
	return func() *client.RetentionRule {
		for _, name := range []string{"enabled", "keep-last-tags", "max-age-days"} {
			if cmd.Flags().Changed(name) {
				return r
			}
		}
		return nil
	}
}

func printRule(w io.Writer, r *client.RetentionRule) {
	limit := func(n int32, unit string) string {
		if n == 0 {
			return "no limit"
		}
		return count(int64(n)) + unit
	}
	row(w, "Automatic", yesNo(r.GetEnabled()))
	row(w, "Keep newest tags", limit(r.GetKeepLastTags(), ""))
	row(w, "Keep tags changed in", limit(r.GetMaxAgeDays(), " days"))
}

func printFortRetention(w io.Writer, p *client.FortRetentionPolicy) {
	printRule(w, p.Rule)
	row(w, "Revision", count(p.Revision))
	row(w, "Updated", formatTime(timeOf(p.UpdatedAt)))
}

func printRetention(w io.Writer, p *client.RetentionPolicy) {
	row(w, "Source", client.RetentionSourceName(p.Source))
	printRule(w, p.EffectiveRule)
	row(w, "Revision", count(p.Revision))
	row(w, "Fort revision", count(p.FortDefaultRevision))
	row(w, "Updated", formatTime(timeOf(p.UpdatedAt)))
}

func retentionCommand() *cobra.Command {
	return group("retention", "Manage which old tags are deleted", fortRetentionCommand(), repoRetentionCommand())
}

func fortRetentionCommand() *cobra.Command {
	get := &cobra.Command{Use: "get", Short: "Show the default rule", Args: cobra.NoArgs,
		RunE: calling(func(cmd *cobra.Command, c *client.Client, _ []string) error {
			answer, err := c.FortRetention(cmd.Context())
			return show(cmd, answer, err, printFortRetention)
		})}

	set := &cobra.Command{Use: "set", Short: "Replace the default rule", Args: cobra.NoArgs}
	rule, revision := ruleFlags(set), revisionFlag(set)
	required(set, "enabled")
	set.RunE = calling(func(cmd *cobra.Command, c *client.Client, _ []string) error {
		answer, err := c.SetFortRetention(cmd.Context(), rule(), *revision)
		return show(cmd, answer, err, printFortRetention)
	})
	return group("fort", "Manage the default rule, of all repositories without one of their own", get, set)
}

func repoRetentionCommand() *cobra.Command {
	get := &cobra.Command{Use: "get", Short: "Show the rule of a repository", Args: cobra.NoArgs}
	of := repoFlag(get)
	get.RunE = calling(func(cmd *cobra.Command, c *client.Client, _ []string) error {
		answer, err := c.Retention(cmd.Context(), *of)
		return show(cmd, answer, err, printRetention)
	})

	set := &cobra.Command{Use: "set", Short: "Replace the rule of a repository, or go back to the default", Args: cobra.NoArgs}
	in, rule, revision := repoFlag(set), ruleFlags(set), revisionFlag(set)
	source := &choice{of: []string{"default", "custom"}}
	set.Flags().Var(source, "source", "use the default rule, or the one that the other flags say")
	fort := set.Flags().Int64("expected-fort-revision", 0, "revision of the default rule that --source default is based on, which needs it")
	required(set, "source")
	set.RunE = calling(func(cmd *cobra.Command, c *client.Client, _ []string) error {
		answer, err := c.SetRetention(cmd.Context(), *in,
			client.RetentionChoice{Source: source.value, Rule: rule(), Revision: *revision, FortRevision: *fort})
		return show(cmd, answer, err, printRetention)
	})
	return group("repo", "Manage the rule of one repository, and delete by it", get, set, repoStorageCommand(), previewCommand(), applyCommand())
}

func repoStorageCommand() *cobra.Command {
	storage := &cobra.Command{Use: "storage", Short: "Show what a repository stores, and why", Args: cobra.NoArgs}
	repo := repoFlag(storage)
	storage.RunE = calling(func(cmd *cobra.Command, c *client.Client, _ []string) error {
		answer, err := c.RepositoryStorage(cmd.Context(), *repo)
		return show(cmd, answer, err, func(w io.Writer, s *client.RepositoryStorage) {
			row(w, "Used", bytesOf(s.LiveBytes))
			row(w, "Kept by pins", bytesOf(s.PinnedBytes))
			row(w, "Kept by immutable tags", bytesOf(s.ImmutableTagBytes))
			row(w, "Other tags", bytesOf(s.UnpinnedBytes))
			row(w, "Without a tag or pin", bytesOf(s.UnreferencedBytes))
			row(w, "The rule could free", bytesOf(s.EstimatedReclaimableBytes))
			row(w, "Pinned images", countOf(s.PinnedDigests))
			row(w, "Immutable tags", countOf(s.ProtectedTags))
		})
	})
	return storage
}

func previewCommand() *cobra.Command {
	preview := &cobra.Command{Use: "preview", Short: "Show what the rule of a repository would delete, or another rule", Args: cobra.NoArgs,
		Long: "Show what the rule of a repository would delete. Nothing is deleted yet.\n\n" +
			"With --keep-last-tags or --max-age-days it shows what that rule would delete\ninstead. Only a preview of the saved rule can be applied."}
	repo, page, candidate := repoFlag(preview), pagingFlags(preview), ruleFlags(preview)
	preview.RunE = calling(func(cmd *cobra.Command, c *client.Client, _ []string) error {
		answer, err := c.PreviewRetention(cmd.Context(), *repo, candidate(), *page)
		return show(cmd, answer, err, func(w io.Writer, p *client.RetentionPreview) {
			row(w, "Tags to delete", count(p.TotalTags))
			row(w, "Images to delete", amount(p.TotalManifests, p.ManifestBytes))
			row(w, "Could free", bytesOf(p.EstimatedReclaimableBytes))
			row(w, "Good until", formatTime(timeOf(p.ExpiresAt)))
			row(w, "Preview token", printable(p.PreviewToken))
			if len(p.Tags) > 0 {
				row(w)
				row(w, "TAG", "DIGEST", "UPDATED")
				for _, t := range p.Tags {
					row(w, printable(t.Tag), printable(t.Digest), formatTime(timeOf(t.UpdatedAt)))
				}
			}
			if len(p.Manifests) > 0 {
				row(w)
				row(w, "IMAGE", "SIZE", "MEDIA TYPE")
				for _, m := range p.Manifests {
					row(w, printable(m.Digest), formatBytes(m.SizeBytes), printable(m.MediaType))
				}
			}
			more(cmd, p.NextPageToken)
		})
	})
	return preview
}

func applyCommand() *cobra.Command {
	apply := &cobra.Command{Use: "apply", Short: "Delete what a preview listed, on all its pages", Args: cobra.NoArgs}
	repo, yes, key := repoFlag(apply), confirmFlag(apply), keyFlag(apply)
	token := apply.Flags().String("preview-token", "", "which preview, as it said")
	required(apply, "preview-token")
	send := calling(func(cmd *cobra.Command, c *client.Client, _ []string) error {
		answer, err := c.ApplyRetention(cmd.Context(), *repo, *token, *key)
		return show(cmd, answer, err, func(w io.Writer, r *client.RetentionResult) {
			row(w, "Deleted tags", count(r.DeletedTags))
			row(w, "Deleted images", amount(r.DeletedManifests, r.DeletedManifestBytes))
			row(w, "Skipped tags", skipped(r.SkippedTagsTotal, r.SkippedTags, r.SkippedTagsTruncated))
			row(w, "Skipped images", skipped(r.SkippedManifestsTotal, r.SkippedManifests, r.SkippedManifestsTruncated))
			row(w, "Layers for the next gc", countOf(r.QueuedGcBlobs)+" ("+bytesOf(r.QueuedGcBlobBytes)+")")
		})
	})
	apply.RunE = func(cmd *cobra.Command, args []string) error {
		if err := confirmed(*yes, "this deletes the tags and images of the preview"); err != nil {
			return err
		}
		return send(cmd, args)
	}
	return apply
}

// skipped names the first of what was left alone.
func skipped(total int64, first []string, truncated bool) string {
	if total == 0 {
		return "0"
	}
	names := strings.Join(first, ", ")
	if truncated {
		names += ", ..."
	}
	return fmt.Sprintf("%d: %s", total, printable(names))
}
