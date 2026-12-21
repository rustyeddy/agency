package metrics

import (
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"
)

// WriteTable prints r as a table. Each figure carries its coverage, so an
// unknown is never shown as zero.
func (r Report) WriteTable(w io.Writer) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "%s\tRUNS\tCALLS\tATTEMPTS\tRETRIES\tSWITCHES\tFAILED\tPLAN\tFALLBACK\tINPUT TOKENS\tOUTPUT TOKENS\tINCOMPLETE USAGE\tESTIMATED COST (USD)\tREPORTED COST\tMODEL TIME\tTOOL TIME\tWALL TIME\n", strings.ToUpper(r.By))
	for _, row := range append(append([]Row{}, r.Groups...), r.Totals) {
		fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", row.Group, runs(row),
			row.Calls, row.Attempts, row.Retries, row.FallbackSwitches, row.Failures, row.PlanAttempts, row.FallbackAttempts,
			sum(num(row.InputTokens), row.InputTokenCoverage), sum(num(row.OutputTokens), row.OutputTokenCoverage), incomplete(row),
			sum(usd(row.EstimatedUSD), row.EstimateCoverage), reported(row),
			timed(dur(row.ModelMS), row.ModelCoverage, row.ModelFromTimestamps), toolTime(row), wall(row))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	_, err := fmt.Fprint(w, `
Figures in parentheses are coverage: attempts (runs for wall time) that recorded the value
out of all counted. Totals sum only recorded values; "unknown" means none recorded, not zero.
CALLS are logical model calls; ATTEMPTS = CALLS + RETRIES + SWITCHES. RETRIES are same-route
attempts after a retryable error; SWITCHES are attempts that moved a call from its plan to the
fallback when the plan hit its limit mid-call, and are not retries. Estimated cost uses the
prices configured when each call ran. PLAN counts attempts on a subscription plan (no
per-token charge: tokens and time only, no cost; group with --by billing to keep them apart
from metered API attempts) and FALLBACK counts every attempt served by a fallback in place of
a plan. Reported cost is the provider's own charge, in its unit. INCOMPLETE USAGE counts
failed attempts missing a valid input or output total, with the tokens they still counted
against the run's token limit (known totals, plus cache and reasoning details for a missing
total); its coverage leaves out older records that cannot say whether usage was complete.
Times are measured on a monotonic clock; "N from timestamps" marks older records whose time
is the difference of UTC timestamps, which a clock correction can distort. MODEL TIME and TOOL
TIME are sums over calls and can overlap; WALL TIME is run start to finish.
`)
	return err
}

func runs(r Row) string {
	if r.UnfinishedRuns > 0 {
		return fmt.Sprintf("%d (%d unfinished)", r.Runs, r.UnfinishedRuns)
	}
	return fmt.Sprint(r.Runs)
}

// sum shows a total with its coverage, or "unknown" when nothing was recorded.
func sum(total string, c Coverage) string {
	if c.Of == 0 {
		return "-"
	}
	if c.Known == 0 {
		return fmt.Sprintf("unknown (0/%d)", c.Of)
	}
	return fmt.Sprintf("%s (%d/%d)", total, c.Known, c.Of)
}

func reported(r Row) string {
	c := r.ReportedCoverage
	if c.Of == 0 {
		return "-"
	}
	if c.Known == 0 {
		return fmt.Sprintf("unknown (0/%d)", c.Of)
	}
	parts := make([]string, len(r.Reported))
	for i, x := range r.Reported {
		unit := x.Unit
		if unit == "" {
			unit = "unknown unit"
		}
		parts[i] = fmt.Sprintf("%.6f %s", x.Total, unit)
	}
	return fmt.Sprintf("%s (%d/%d)", strings.Join(parts, " + "), c.Known, c.Of)
}

func incomplete(r Row) string {
	c := r.IncompleteUsageCoverage
	if c.Of == 0 {
		return "-"
	}
	if c.Known == 0 {
		return fmt.Sprintf("unknown (0/%d)", c.Of)
	}
	return fmt.Sprintf("%d, %d tokens (%d/%d)", r.IncompleteUsageAttempts, r.IncompleteUsageTokens, c.Known, c.Of)
}

func toolTime(r Row) string {
	if r.ToolCoverage.Of == 0 {
		return "-" // No tool calls.
	}
	return timed(dur(r.ToolMS), r.ToolCoverage, r.ToolFromTimestamps)
}

func wall(r Row) string {
	if r.WallCoverage.Of == 0 {
		return "-" // Not meaningful for this grouping.
	}
	return timed(dur(r.WallMS), r.WallCoverage, r.WallFromTimestamps)
}

// timed is sum for a duration, noting how many known values were derived from
// timestamps rather than measured.
func timed(total string, c Coverage, fromTimestamps int) string {
	if c.Known == 0 || fromTimestamps == 0 {
		return sum(total, c)
	}
	return fmt.Sprintf("%s (%d/%d, %d from timestamps)", total, c.Known, c.Of, fromTimestamps)
}

func dur(ms *int64) string {
	if ms == nil {
		return ""
	}
	return (time.Duration(*ms) * time.Millisecond).String()
}

func num(n *int64) string {
	if n == nil {
		return ""
	}
	return fmt.Sprint(*n)
}

func usd(f *float64) string {
	if f == nil {
		return ""
	}
	return fmt.Sprintf("%.6f", *f)
}
