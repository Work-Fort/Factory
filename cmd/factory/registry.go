// SPDX-License-Identifier: Apache-2.0

package main

import (
	"io"

	"github.com/spf13/cobra"

	"github.com/Work-Fort/Factory/internal/client"
)

func registryCommands() []*cobra.Command {
	return []*cobra.Command{instanceCommand(), namespacesCommand(), reposCommand(), imagesCommand(), pinsCommand(), tagPolicyCommand()}
}

func instanceCommand() *cobra.Command {
	return &cobra.Command{Use: "instance", Short: "Show which Factory answers", Args: cobra.NoArgs,
		RunE: calling(func(cmd *cobra.Command, c *client.Client, _ []string) error {
			answer, err := c.Instance(cmd.Context())
			return show(cmd, answer, err, func(w io.Writer, i client.Instance) {
				row(w, "Factory ID", printable(i.FactoryID))
				row(w, "Version", printable(i.Version))
				row(w, "Registry service", printable(i.RegistryService))
			})
		})}
}

func quotaText(n int64) string {
	if n == 0 {
		return "default"
	}
	return formatBytes(n)
}

// useOf returns the texts for the use, quota and time of a namespace.
func useOf(n client.Namespace) (used, quota, created string) {
	used, quota, created = unknown, unknown, unknown
	if n.UsedBytes != nil {
		used = formatBytes(*n.UsedBytes)
	}
	if n.QuotaBytes != nil {
		quota = quotaText(*n.QuotaBytes)
	}
	if n.CreatedAt != nil {
		created = formatTime(*n.CreatedAt)
	}
	return used, quota, created
}

func printNamespace(w io.Writer, n client.Namespace) {
	used, quota, created := useOf(n)
	row(w, "Namespace ID", printable(n.NamespaceID))
	row(w, "Slug", printable(n.Slug))
	row(w, "Project ID", printable(n.ProjectID))
	row(w, "Used", used)
	row(w, "Quota", quota)
	row(w, "Created", created)
}

func namespacesCommand() *cobra.Command {
	list := &cobra.Command{Use: "list", Short: "List namespaces", Args: cobra.NoArgs}
	page := pageFlags(list, "only those with this text in their slug")
	list.RunE = calling(func(cmd *cobra.Command, c *client.Client, _ []string) error {
		answer, err := c.Namespaces(cmd.Context(), *page)
		return show(cmd, answer, err, func(w io.Writer, l client.NamespaceList) {
			row(w, "NAMESPACE ID", "SLUG", "PROJECT ID", "USED", "QUOTA", "CREATED")
			for _, n := range l.Namespaces {
				used, quota, created := useOf(n)
				row(w, printable(n.NamespaceID), printable(n.Slug), printable(n.ProjectID), used, quota, created)
			}
			more(cmd, l.NextPageToken)
		})
	})

	get := &cobra.Command{Use: "get <namespace-id>", Short: "Show a namespace", Args: cobra.ExactArgs(1),
		RunE: calling(func(cmd *cobra.Command, c *client.Client, args []string) error {
			answer, err := c.Namespace(cmd.Context(), args[0])
			return show(cmd, answer, err, printNamespace)
		})}

	create := &cobra.Command{Use: "create <slug>", Short: "Create a namespace", Args: cobra.ExactArgs(1)}
	project := create.Flags().String("project-id", "", "project that the namespace belongs to")
	size, key := quotaFlag(create), keyFlag(create)
	create.RunE = calling(func(cmd *cobra.Command, c *client.Client, args []string) error {
		answer, err := c.CreateNamespace(cmd.Context(), args[0], *project, size.bytes, *key)
		return show(cmd, answer, err, printNamespace)
	})

	update := &cobra.Command{Use: "update <namespace-id>", Short: "Rename a namespace or change its quota", Args: cobra.ExactArgs(1)}
	slug, newSize := update.Flags().String("slug", "", "new slug"), quotaFlag(update)
	update.MarkFlagsOneRequired("slug", "quota")
	update.RunE = calling(func(cmd *cobra.Command, c *client.Client, args []string) error {
		answer, err := c.UpdateNamespace(cmd.Context(), args[0], given(cmd, "slug", slug), newSize.bytes)
		return show(cmd, answer, err, printNamespace)
	})

	remove := &cobra.Command{Use: "delete <namespace-id>", Short: "Delete an empty namespace", Args: cobra.ExactArgs(1),
		RunE: calling(func(cmd *cobra.Command, c *client.Client, args []string) error {
			return deleted(cmd, "namespace", args[0], c.DeleteNamespace(cmd.Context(), args[0]))
		})}
	return group("namespaces", "Manage namespaces", list, get, create, update, remove)
}

func printRepository(w io.Writer, r client.Repository) {
	row(w, "Repository ID", printable(r.ImageRepoID))
	row(w, "Name", printable(r.FullName))
	row(w, "Namespace ID", printable(r.NamespaceID))
	row(w, "Used", formatBytes(r.UsedBytes))
	row(w, "Quota", quotaText(r.QuotaBytes))
	row(w, "Created", formatTime(r.CreatedAt))
}

func reposCommand() *cobra.Command {
	namespaceFlag := func(cmd *cobra.Command) *string {
		ns := cmd.Flags().String("namespace", "", "ID of the namespace")
		required(cmd, "namespace")
		return ns
	}

	list := &cobra.Command{Use: "list", Short: "List the repositories of a namespace", Args: cobra.NoArgs}
	from, page := namespaceFlag(list), pageFlags(list, "only those with this text in their name")
	list.RunE = calling(func(cmd *cobra.Command, c *client.Client, _ []string) error {
		answer, err := c.Repositories(cmd.Context(), *from, *page)
		return show(cmd, answer, err, func(w io.Writer, l client.RepositoryList) {
			row(w, "REPOSITORY ID", "NAME", "USED", "QUOTA", "CREATED")
			for _, r := range l.Repositories {
				row(w, printable(r.ImageRepoID), printable(r.FullName), formatBytes(r.UsedBytes), quotaText(r.QuotaBytes), formatTime(r.CreatedAt))
			}
			more(cmd, l.NextPageToken)
		})
	})

	get := &cobra.Command{Use: "get <repo-id>", Short: "Show a repository", Args: cobra.ExactArgs(1),
		RunE: calling(func(cmd *cobra.Command, c *client.Client, args []string) error {
			answer, err := c.Repository(cmd.Context(), args[0])
			return show(cmd, answer, err, printRepository)
		})}

	create := &cobra.Command{Use: "create <name>", Short: "Create a repository", Args: cobra.ExactArgs(1)}
	in, size, key := namespaceFlag(create), quotaFlag(create), keyFlag(create)
	create.RunE = calling(func(cmd *cobra.Command, c *client.Client, args []string) error {
		answer, err := c.CreateRepository(cmd.Context(), *in, args[0], size.bytes, *key)
		return show(cmd, answer, err, printRepository)
	})

	update := &cobra.Command{Use: "update <repo-id>", Short: "Rename a repository or change its quota", Args: cobra.ExactArgs(1)}
	name, newSize := update.Flags().String("name", "", "new name, without the namespace"), quotaFlag(update)
	update.MarkFlagsOneRequired("name", "quota")
	update.RunE = calling(func(cmd *cobra.Command, c *client.Client, args []string) error {
		answer, err := c.UpdateRepository(cmd.Context(), args[0], given(cmd, "name", name), newSize.bytes)
		return show(cmd, answer, err, printRepository)
	})

	remove := &cobra.Command{Use: "delete <repo-id>", Short: "Delete a repository with all its images", Args: cobra.ExactArgs(1),
		RunE: calling(func(cmd *cobra.Command, c *client.Client, args []string) error {
			return deleted(cmd, "repository", args[0], c.DeleteRepository(cmd.Context(), args[0]))
		})}
	return group("repos", "Manage image repositories", list, get, create, update, remove)
}

func repoFlag(cmd *cobra.Command) *string {
	repo := cmd.Flags().String("repo", "", "ID of the repository")
	required(cmd, "repo")
	return repo
}
