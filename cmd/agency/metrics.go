package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/metrics"
)

// newMetricsCommand reports time, tokens and cost from a journal. It only
// reads: the journal is opened without creating or locking anything.
func newMetricsCommand(stdout io.Writer) *cobra.Command {
	var (
		dir, runID, since, until, by, format string
		asJSON                               bool
	)
	cmd := &cobra.Command{
		Use:   "metrics",
		Short: "Report time, tokens and cost from a journal (read-only)",
		Long: "Report what a journal recorded. Unknown values are never shown as zero: every figure\n" +
			"shows how many attempts recorded it. Group with --by " + strings.Join(metrics.Dimensions, ", ") + ".",
		Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			if dir == "" {
				return errors.New("--journal is required")
			}
			if asJSON {
				format = "json"
			}
			if format != "table" && format != "json" {
				return fmt.Errorf("unknown format %q (want table or json)", format)
			}
			f := metrics.Filter{Run: runID, By: by}
			var err error
			if f.Since, err = parseDay("--since", since, 0); err != nil {
				return err
			}
			if f.Until, err = parseDay("--until", until, 1); err != nil {
				return err
			}
			j, err := journal.OpenReadOnly(dir)
			if err != nil {
				return err
			}
			rep, err := metrics.Collect(j, f)
			if err != nil {
				return err
			}
			if format == "json" {
				enc := json.NewEncoder(stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(rep)
			}
			return rep.WriteTable(stdout)
		},
	}
	cmd.Flags().StringVar(&dir, "journal", "", "journal directory (required)")
	cmd.Flags().StringVar(&runID, "run", "", "only this run ID")
	cmd.Flags().StringVar(&since, "since", "", "only runs started on or after this UTC date (YYYY-MM-DD)")
	cmd.Flags().StringVar(&until, "until", "", "only runs started on or before this UTC date (YYYY-MM-DD)")
	cmd.Flags().StringVar(&by, "by", metrics.ByRun, "group by "+strings.Join(metrics.Dimensions, ", "))
	cmd.Flags().StringVar(&format, "format", "table", "output format: table or json")
	cmd.Flags().BoolVar(&asJSON, "json", false, "shorthand for --format json")
	return cmd
}

// parseDay parses a UTC date, adding plusDays so an inclusive end becomes an
// exclusive bound. Empty is the zero time.
func parseDay(flag, s string, plusDays int) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return time.Time{}, fmt.Errorf("%s: want a UTC date like 2026-01-31: %w", flag, err)
	}
	return t.AddDate(0, 0, plusDays), nil
}
