// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Work-Fort/Factory/internal/client"
)

func gcCommand() *cobra.Command {
	gc := &cobra.Command{Use: "gc", Short: "Count what no tag or pin leads to, or delete it", Args: cobra.NoArgs,
		Long: "Count what no tag or pin leads to in any repository. With --mode sweep it is\ndeleted. Pushes wait meanwhile.\n\n" +
			"With --repo only the blobs of that repository without a manifest are deleted.\nThey can't be counted first, so this takes --mode sweep."}
	mode := &choice{value: "dry-run", of: []string{"dry-run", "sweep"}}
	gc.Flags().Var(mode, "mode", "only count, or delete")
	repo := gc.Flags().String("repo", "", "ID of the only repository to collect in")
	yes := confirmFlag(gc)
	send := calling(func(cmd *cobra.Command, c *client.Client, _ []string) error {
		if cmd.Flags().Changed("repo") {
			answer, err := c.CollectRepository(cmd.Context(), *repo)
			return show(cmd, answer, err, func(w io.Writer, g client.Collected) {
				row(w, "Deleted blobs", amount(g.DeletedBlobs, g.DeletedBytes))
			})
		}
		sweep := mode.value == "sweep"
		answer, err := c.CollectGarbage(cmd.Context(), sweep)
		return show(cmd, answer, err, func(w io.Writer, g *client.Garbage) {
			row(w, "Mode", mode.value)
			row(w, "Unreferenced images", amount(g.UnreferencedManifests, g.UnreferencedManifestBytes))
			row(w, "Unreferenced blobs", amount(g.UnreferencedBlobs, g.UnreferencedBlobBytes))
			if sweep {
				row(w, "Deleted images", amount(g.DeletedManifests, g.DeletedManifestBytes))
				row(w, "Deleted blobs", amount(g.DeletedBlobs, g.DeletedBlobBytes))
			}
			row(w, "Pinned images", count(g.PinnedDigests))
			row(w, "Immutable tags", count(g.ProtectedTags))
			row(w, "Writes paused", (time.Duration(g.WritesPausedMs) * time.Millisecond).String())
		})
	})
	gc.RunE = func(cmd *cobra.Command, args []string) error {
		if mode.value == "sweep" {
			if err := confirmed(*yes, "this deletes garbage"); err != nil {
				return err
			}
		} else if cmd.Flags().Changed("repo") {
			// That route has no dry run: it would delete.
			return errors.New("one repository can't have a dry run: leave out --repo to count in all, or delete with --mode sweep --confirm")
		}
		return send(cmd, args)
	}
	return gc
}

func seconds(n int64) string { return (time.Duration(n) * time.Second).String() }

func printStorageStatus(w io.Writer, s client.StorageStatus) {
	row(w, "Mode", printable(s.StorageMode))
	row(w, "Encrypt remote blobs", yesNo(s.EncryptRemoteBlobs))
	row(w, "Encryption key set up", yesNo(s.EncryptionConfigured))
	row(w, "Active key ID", printable(s.ActiveKeyID))
	row(w, "Blobs", amount(s.TotalBlobs, s.TotalBytes))
	row(w, "Encrypted remote blobs", amount(s.EncryptedBlobs, s.EncryptedBytes))
	row(w, "Plain remote blobs", amount(s.PlaintextRemoteBlobs, s.PlaintextRemoteBytes))
	row(w, "Without a remote copy", amount(s.UnsyncedBlobs, s.UnsyncedBytes))
	row(w, "Waiting", amount(s.PendingBlobs, s.PendingBytes))
	row(w, "Waiting to be encrypted", count(s.PendingEncryptBlobs))
	row(w, "Waiting to be decrypted", count(s.PendingDecryptBlobs))
	row(w, "Failed copies", count(s.FailedReplications))
	row(w, "Longest wait", seconds(s.OldestAgeSeconds))
	row(w, "Stalled", yesNo(s.Stalled))
	row(w, "Plain copies to remove", count(s.PendingPlaintextRemovals))
	row(w, "Failed removals", count(s.FailedPlaintextRemovals))
	row(w, "Durability incidents", count(s.DurabilityIncidents))
}

func printUsage(w io.Writer, u *client.StorageUsage) {
	row(w, "You can see", bytesOf(u.VisibleLiveBytes))
	if u.FortTotalsWithheld {
		row(w, "In all", "only for who manages the service")
	} else {
		row(w, "In all", bytesOf(u.GetFortTotals().LiveBytes))
		row(w, "Waiting for deletion", bytesOf(u.GetFortTotals().PendingGcBytes))
	}
	if u.Incomplete {
		reason := strings.TrimPrefix(u.IncompleteReason.String(), "STORAGE_INCOMPLETE_REASON_")
		row(w, "Incomplete", strings.ToLower(strings.ReplaceAll(reason, "_", " ")))
	}
	if len(u.Buckets) > 0 {
		row(w)
		row(w, "REPOSITORY ID", "NAME", "USED", "COULD FREE")
	}
	for _, b := range u.Buckets {
		row(w, printable(b.Id), printable(b.Name), bytesOf(b.LiveBytes), bytesOf(b.EstimatedReclaimableBytes))
	}
}

// ownLimit shows a default quota, which can be left to the one above it.
func ownLimit(n int64) string {
	if n == 0 {
		return "no limit of its own"
	}
	return formatBytes(n)
}

func printSettings(w io.Writer, s client.Settings) {
	row(w, "Storage mode", printable(s.StorageMode))
	row(w, "Encrypt remote blobs", yesNo(s.EncryptRemoteBlobs))
	row(w, "Replication concurrency", count(int64(s.ReplicationConcurrency)))
	row(w, "Hydration concurrency", count(int64(s.HydrationConcurrency)))
	row(w, "Replication stall age", seconds(s.ReplicationStallAgeSeconds))
	row(w, "Largest manifest", formatBytes(s.MaxManifestBytes))
	row(w, "Largest blob", formatBytes(s.MaxBlobBytes))
	row(w, "Repository quota", ownLimit(s.RepositoryQuotaBytes))
	row(w, "Namespace quota", ownLimit(s.NamespaceQuotaBytes))
	row(w, "Quota of the service", formatBytes(s.GlobalQuotaBytes))
	row(w, "Concurrent transfers", count(int64(s.MaxConcurrentTransfers)))
	row(w, "Tokens last", seconds(s.TokenTTLSeconds))
	row(w, "Signed URLs last", seconds(s.SignedURLTTLSeconds))
	row(w, "Uploads last", seconds(s.UploadTTLSeconds))
	row(w, "Kept from gc after a push", seconds(s.GCGraceSeconds))
}

func storageCommand() *cobra.Command {
	status := &cobra.Command{Use: "status", Short: "Show where the blobs are, and what is under way", Args: cobra.NoArgs,
		RunE: calling(func(cmd *cobra.Command, c *client.Client, _ []string) error {
			answer, err := c.StorageStatus(cmd.Context())
			return show(cmd, answer, err, printStorageStatus)
		})}

	usage := &cobra.Command{Use: "usage", Short: "Show what the repositories store, the largest first", Args: cobra.NoArgs}
	page := pagingFlags(usage)
	usage.RunE = calling(func(cmd *cobra.Command, c *client.Client, _ []string) error {
		answer, err := c.StorageUsage(cmd.Context(), *page)
		return show(cmd, answer, err, func(w io.Writer, u *client.StorageUsage) {
			printUsage(w, u)
			more(cmd, u.NextPageToken)
		})
	})

	settings := &cobra.Command{Use: "settings", Short: "Show the settings of the service", Args: cobra.NoArgs,
		RunE: calling(func(cmd *cobra.Command, c *client.Client, _ []string) error {
			answer, err := c.Settings(cmd.Context())
			return show(cmd, answer, err, printSettings)
		})}

	return group("storage", "Manage where blobs are stored", status, usage, settings, setSettingsCommand(), decryptCommand(),
		&cobra.Command{Use: "hydrate", Short: "Fetch blobs that are missing on the disk from object storage", Args: cobra.NoArgs,
			RunE: calling(func(cmd *cobra.Command, c *client.Client, _ []string) error {
				answer, err := c.HydrateStorage(cmd.Context())
				return show(cmd, answer, err, func(w io.Writer, q client.Queued) {
					row(w, "Blobs to fetch", amount(q.QueuedBlobs, q.QueuedBytes))
				})
			})})
}

func setSettingsCommand() *cobra.Command {
	set := &cobra.Command{Use: "set-settings", Short: "Change how blobs are stored; what is left out stays as it is", Args: cobra.NoArgs}
	mode := &choice{of: []string{"local", "dual", "s3", "db"}}
	set.Flags().Var(mode, "mode", "keep blobs on the disk, on both, in object storage, or in the database")
	encrypt := set.Flags().Bool("encrypt-remote-blobs", false, "encrypt what goes to object storage")
	replication := set.Flags().Int("replication-concurrency", 0, "how many blobs to copy to object storage at once")
	hydration := set.Flags().Int("hydration-concurrency", 0, "how many blobs to fetch from object storage at once")
	stall := set.Flags().Int64("replication-stall-age", 0, "after how many seconds a waiting copy counts as stalled")
	set.MarkFlagsOneRequired("mode", "encrypt-remote-blobs", "replication-concurrency", "hydration-concurrency", "replication-stall-age")
	set.RunE = calling(func(cmd *cobra.Command, c *client.Client, _ []string) error {
		answer, err := c.ChangeSettings(cmd.Context(), client.StorageSettings{
			StorageMode:                given(cmd, "mode", &mode.value),
			EncryptRemoteBlobs:         given(cmd, "encrypt-remote-blobs", encrypt),
			ReplicationConcurrency:     given(cmd, "replication-concurrency", replication),
			HydrationConcurrency:       given(cmd, "hydration-concurrency", hydration),
			ReplicationStallAgeSeconds: given(cmd, "replication-stall-age", stall),
		})
		return show(cmd, answer, err, printSettings)
	})
	return set
}

func decryptCommand() *cobra.Command {
	decrypt := &cobra.Command{Use: "decrypt", Short: "Replace the encrypted copies in object storage by plain ones", Args: cobra.NoArgs}
	yes := decrypt.Flags().Bool("confirm", false, "really do it: who can read the object storage can then read the images")
	send := calling(func(cmd *cobra.Command, c *client.Client, _ []string) error {
		answer, err := c.DecryptStorage(cmd.Context())
		return show(cmd, answer, err, func(w io.Writer, q client.Queued) {
			row(w, "Blobs to decrypt", amount(q.QueuedBlobs, q.QueuedBytes))
		})
	})
	decrypt.RunE = func(cmd *cobra.Command, args []string) error {
		if err := confirmed(*yes, "this stores the backup unencrypted"); err != nil {
			return err
		}
		return send(cmd, args)
	}
	return decrypt
}
