package main

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/rustyeddy/agency/internal/target"
)

// resolveTimeout bounds the few git and gh reads of one target.
const resolveTimeout = 30 * time.Second

// newResolveCommand confirms one issue or pull request of a mapped repository.
func newResolveCommand(stdout io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "resolve TARGET",
		Short: "Confirm an issue or pull request of a mapped repository (read-only)",
		Long: "Confirm one target and print it as JSON. TARGET is `example 72`, `example issue 72`,\n" +
			"`example pr 72` or an exact GitHub issue or pull request URL. Shortcuts come from the\n" +
			"repository map, ~/.config/agency/repos.json or the file " + target.MapEnv + " names. It checks the\n" +
			"local checkout's origin and asks GitHub through gh; it changes nothing and calls no model.",
		Example: "  agency resolve example 72\n  agency resolve https://github.com/owner/example/pull/72",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			m, err := target.LoadMap()
			if err != nil {
				return err
			}
			ref, err := m.Parse(strings.Join(args, " "))
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), resolveTimeout)
			defer cancel()
			t, err := target.Resolve(ctx, ref)
			if err != nil {
				return err
			}
			enc := json.NewEncoder(stdout)
			enc.SetEscapeHTML(false)
			enc.SetIndent("", "  ")
			return enc.Encode(t)
		},
	}
}
