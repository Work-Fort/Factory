// SPDX-License-Identifier: Apache-2.0

// Command factory runs the Factory container registry, and manages a running one.
package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/Work-Fort/Factory/internal/config"
)

// Version is set at link time.
var Version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := rootCommand().ExecuteContext(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "factory:", err)
		stop()
		os.Exit(1) //nolint:gocritic // stop has run
	}
}

func rootCommand() *cobra.Command {
	root := &cobra.Command{
		Use:           "factory",
		Short:         "OCI container registry for WorkFort",
		Version:       Version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	daemon := &cobra.Command{
		Use:   "daemon",
		Short: "Serve the registry",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load(cmd.Flags())
			if err != nil {
				return err
			}
			return runDaemon(cmd.Context(), cfg, net.Listen)
		},
	}
	config.AddFlags(daemon.Flags())
	root.AddCommand(daemon)
	addClientFlags(root)
	root.AddCommand(registryCommands()...)
	root.AddCommand(grantsCommand(), keysCommand(), retentionCommand(), gcCommand(), storageCommand())
	return root
}
