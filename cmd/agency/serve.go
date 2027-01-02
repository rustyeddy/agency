package main

import (
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/rustyeddy/agency/internal/catalog"
	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/flowrun"
	"github.com/rustyeddy/agency/internal/transport"
)

// newServeCommand is `serve`. dryRun serves the API without --execute.
func newServeCommand(stderr io.Writer, dryRun func(cmd *cobra.Command, address string) error) *cobra.Command {
	var (
		address, journalDir, file string
		execute                   bool
		maxAgents                 int
	)
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Serve the HTTP API in the foreground",
		Long: "Serve the HTTP API in the foreground.\n\n" +
			"Without --execute it serves the configuration of --config, and every run is a dry run.\n\n" +
			"With --execute it serves the workflows of the catalog and registered ones, and starts runs\n" +
			"of them, which call real models: this can cost money. It needs --journal, and the\n" +
			"operator's file must set a daily cap. It listens on loopback only, and every request but\n" +
			"GET /api/health needs a token of the files named in the log: that of clients and workers,\n" +
			"or the operator's, which `agency runs` uses. See docs/architecture.md.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			given := cmd.Flags().Changed
			if !execute {
				for _, name := range []string{"journal", "catalog", "max-agents"} {
					if given(name) {
						return fmt.Errorf("--%s needs --execute", name)
					}
				}
				return dryRun(cmd, address)
			}
			switch {
			case given("config"):
				return errors.New("--config is not used with --execute: the workflows are those of --catalog")
			case journalDir == "":
				return errors.New("--journal is required")
			case maxAgents < 1:
				return errors.New("--max-agents must be at least 1")
			}
			return serveExecute(cmd, stderr, address, maxAgents, journalDir, func() (catalog.Catalog, string, error) {
				return loadCatalog(file, given("catalog"))
			})
		},
	}
	cmd.Flags().StringVar(&address, "listen", "127.0.0.1:8090", "HTTP listen address; with --execute, a loopback address")
	cmd.Flags().BoolVar(&execute, "execute", false, "run workflows, which calls real models and can cost money")
	cmd.Flags().StringVar(&journalDir, "journal", "", "with --execute: journal directory the runs are recorded in (required)")
	cmd.Flags().StringVar(&file, "catalog", "", "with --execute: the operator's catalog file (default ~/.config/agency/catalog/agency.json)")
	cmd.Flags().IntVar(&maxAgents, "max-agents", flowrun.DefaultMaxAgents, "with --execute: agent steps at once, over all runs")
	return cmd
}

// serveExecute serves the host of a journal until a signal. What it refuses
// writes nothing to the journal.
func serveExecute(cmd *cobra.Command, stderr io.Writer, address string, maxAgents int, journalDir string,
	load func() (catalog.Catalog, string, error)) (err error) {
	ctx := cmd.Context()
	c, err := loadForRun(stderr, load)
	if err != nil {
		return err
	}
	if c.Operator.Daily == nil {
		return errors.New(`serve --execute needs a daily cap: set "daily" in the operator's file (see docs/catalog.md)`)
	}
	listener, err := transport.ListenLoopback(address)
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close() }() // Closed already if it was served.
	dir, err := develop.StateDir("serve")
	if err != nil {
		return err
	}
	tokens, tokenFiles, err := transport.LoadTokens(dir)
	if err != nil {
		return err
	}
	host, err := flowrun.OpenHost(ctx, flowrun.HostOptions{Catalog: c, Journal: journalDir, MaxAgents: maxAgents})
	if err != nil {
		return err
	}
	// After the server has stopped.
	defer func() { err = errors.Join(err, host.Close()) }()
	return transport.ServeExecute(ctx, listener, transport.ExecuteHandler(host, tokens), tokenFiles)
}
