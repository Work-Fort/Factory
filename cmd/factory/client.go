// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/Work-Fort/Factory/internal/client"
)

// addClientFlags declares how all commands but the daemon reach a Factory.
func addClientFlags(root *cobra.Command) {
	flags := root.PersistentFlags()
	flags.String("url", "http://127.0.0.1:17400", "URL of the Factory to manage (FACTORY_URL)")
	flags.String("token-file", "", "file with a bearer token or API key to sign in with (FACTORY_TOKEN_FILE)")
	flags.String("ca-cert", "", "more authorities to trust for the Factory's HTTPS (PEM) (FACTORY_CA_CERT)")
	flags.String("client-cert", "", "client certificate to sign in with (PEM) (FACTORY_CLIENT_CERT)")
	flags.String("client-key", "", "key of --client-cert (PEM) (FACTORY_CLIENT_KEY)")
	flags.Bool("json", false, "print the answer of the API as it is")
}

// setting reads a client flag, or else its environment variable.
func setting(cmd *cobra.Command, name string) string {
	flag := cmd.Flag(name)
	if env := os.Getenv("FACTORY_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))); env != "" && !flag.Changed {
		return env
	}
	return flag.Value.String()
}

// calling makes a command that needs a client.
func calling(run func(cmd *cobra.Command, c *client.Client, args []string) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		c, err := client.New(client.Options{
			URL:        setting(cmd, "url"),
			TokenFile:  setting(cmd, "token-file"),
			CACertFile: setting(cmd, "ca-cert"),
			CertFile:   setting(cmd, "client-cert"),
			KeyFile:    setting(cmd, "client-key"),
		})
		if err != nil {
			return err
		}
		if c.Exposed() {
			fmt.Fprintln(cmd.ErrOrStderr(), "warning: the token is sent over plain HTTP, where others can read it; use an https:// URL if you can") //nolint:errcheck // only a warning
		}
		return run(cmd, c, args)
	}
}

// group makes a command that only holds others, and refuses what isn't one.
func group(use, short string, commands ...*cobra.Command) *cobra.Command {
	cmd := &cobra.Command{Use: use, Short: short, Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() }}
	cmd.AddCommand(commands...)
	return cmd
}

// show prints an answer as it is with --json, and else as print does.
func show[T any](cmd *cobra.Command, answer client.Answer[T], err error, print func(w io.Writer, body T)) error {
	if err != nil {
		return err
	}
	if raw, _ := cmd.Flags().GetBool("json"); raw {
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s\n", answer.Raw)
		return err
	}
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	print(w, answer.Body)
	return w.Flush()
}

// deleted says that something is gone, of which the API says nothing.
func deleted(cmd *cobra.Command, what, id string, err error) error {
	if err != nil {
		return err
	}
	if raw, _ := cmd.Flags().GetBool("json"); raw {
		return nil
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "Deleted %s %s\n", what, printable(id))
	return err
}

// row prints the cells of a table, or a name and its value.
func row(w io.Writer, cells ...string) {
	fmt.Fprintln(w, strings.Join(cells, "\t")) //nolint:errcheck // Flush tells
}

// more says how to go on after a page. It is no part of the table.
func more(cmd *cobra.Command, next string) {
	if next != "" {
		fmt.Fprintf(cmd.ErrOrStderr(), "There is more: use --page-token %s\n", printable(next)) //nolint:errcheck // only a hint
	}
}

// pageFlags are for a list that can be searched.
func pageFlags(cmd *cobra.Command, search string) *client.Page {
	page := pagingFlags(cmd)
	cmd.Flags().StringVar(&page.Query, "q", "", search)
	return page
}

func pagingFlags(cmd *cobra.Command) *client.Page {
	page := &client.Page{}
	cmd.Flags().IntVar(&page.Size, "page-size", 0, "how many to list at most (default: up to the server)")
	cmd.Flags().StringVar(&page.Token, "page-token", "", "where to go on, as the page before said")
	return page
}

// quota is a flag for a size. It is nil until it is set.
type quota struct{ bytes *int64 }

func (q *quota) Set(text string) error {
	n, err := parseBytes(text)
	if err == nil {
		q.bytes = &n
	}
	return err
}

func (q *quota) String() string {
	if q.bytes == nil {
		return ""
	}
	return formatBytes(*q.bytes)
}

func (*quota) Type() string { return "size" }

func quotaFlag(cmd *cobra.Command) *quota {
	q := &quota{}
	cmd.Flags().Var(q, "quota", "most bytes to store, such as 500MiB or 10GiB; 0 uses the default of the service")
	return q
}

func keyFlag(cmd *cobra.Command) *string {
	return cmd.Flags().String("idempotency-key", "", "repeating a request with the same key gets its first answer (default: a new key)")
}

// given returns the value of a flag that may be left out, or nil.
func given[T any](cmd *cobra.Command, name string, value *T) *T {
	if !cmd.Flags().Changed(name) {
		return nil
	}
	return value
}

// confirmFlag is for what can't be undone. confirmed refuses to go on without it.
func confirmFlag(cmd *cobra.Command) *bool {
	return cmd.Flags().Bool("confirm", false, "really do it: this can't be undone")
}

func confirmed(yes bool, what string) error {
	if !yes {
		return fmt.Errorf("%s: add --confirm to go on", what)
	}
	return nil
}

func required(cmd *cobra.Command, names ...string) {
	for _, name := range names {
		if err := cmd.MarkFlagRequired(name); err != nil {
			panic(err) // there is no such flag
		}
	}
}
