package main

// The readable output of the develop commands; --json gives the whole report.
// Plan repo names, reasons, paths, check arguments, findings and errors can
// hold untrusted text, so every such value is escaped before it is written.

import (
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"unicode"
	"unicode/utf16"

	"github.com/rustyeddy/agency/internal/develop"
)

// escaped is s on one line, with nothing a terminal would act on: control and
// format characters, newlines included, are written as \uXXXX.
func escaped(s string) string {
	var out strings.Builder
	for _, c := range s {
		if unicode.IsControl(c) || unicode.Is(unicode.Cf, c) || c == '\u2028' || c == '\u2029' {
			for _, unit := range utf16.Encode([]rune{c}) {
				fmt.Fprintf(&out, `\u%04x`, unit)
			}
			continue
		}
		out.WriteRune(c)
	}
	return out.String()
}

// escapedLines are the lines of s, each escaped; tabs become spaces.
func escapedLines(s string) []string {
	lines := strings.Split(strings.ReplaceAll(s, "\t", "    "), "\n")
	for i, line := range lines {
		lines[i] = escaped(line)
	}
	return lines
}

func shortCommit(sha string) string {
	if r := []rune(sha); len(r) > 7 {
		sha = string(r[:7])
	}
	return escaped(sha)
}

func outcomeText(o develop.Outcome) string {
	if o == "" {
		return "UNFINISHED"
	}
	return escaped(strings.ToUpper(string(o)))
}

func issueText(report develop.Report) string {
	return fmt.Sprintf("%s #%d", escaped(report.Plan.Repo), report.Plan.Issue)
}

// approvalText is the outcome of a run, which tells an operator's override from
// a review's approval.
func approvalText(o develop.Outcome, override bool) string {
	if override {
		return outcomeText(o) + " (OPERATOR OVERRIDE)"
	}
	return outcomeText(o)
}

func writeOverrideReason(b *strings.Builder, reason string) {
	b.WriteString("Override reason:\n")
	for _, line := range escapedLines(reason) {
		fmt.Fprintf(b, "  %s\n", line)
	}
}

// writeOverride says who overrode the review of a run, if anyone did.
func writeOverride(b *strings.Builder, o *develop.Override) {
	if o == nil {
		return
	}
	fmt.Fprintf(b, "Approved by operator %s on %s, not by the review: %d blocking finding(s) waived on commit %s\n",
		escaped(o.Operator), o.At.UTC().Format("2006-01-02 15:04 UTC"), len(o.Findings), escaped(o.Commit))
	writeOverrideReason(b, o.Reason)
}

func writeHeadline(b *strings.Builder, report develop.Report) {
	fmt.Fprintf(b, "%s  %s", approvalText(report.Outcome, report.Override != nil), issueText(report))
	// A run that is not approved has its commit only in its rounds.
	commit := report.Commit
	for i := len(report.Rounds) - 1; commit == "" && i >= 0; i-- {
		commit = report.Rounds[i].Commit
	}
	if commit != "" {
		fmt.Fprintf(b, "  (commit %s)", shortCommit(commit))
	}
	b.WriteString("\n")
}

func checksText(results []develop.CheckResult) string {
	if len(results) == 0 {
		return "not run"
	}
	texts := make([]string, len(results))
	for i, c := range results {
		text := escaped(strings.Join(c.Argv, " "))
		switch {
		case c.Err == "":
			text += " passed"
		case c.ExitCode != 0:
			text += fmt.Sprintf(" failed (exit %d)", c.ExitCode)
		default:
			text += " failed"
		}
		texts[i] = text
	}
	return strings.Join(texts, ", ")
}

// writeRound writes the requested deletions, the checks and the review of a
// round, each line after indent. Findings that do not block are left to --json.
func writeRound(b *strings.Builder, indent string, round develop.Round) {
	for _, d := range round.Deletions {
		if d.Refused == "" {
			fmt.Fprintf(b, "%sDeleted: %s\n", indent, escaped(d.Path))
		} else {
			fmt.Fprintf(b, "%sNot deleted: %s (%s)\n", indent, escaped(d.Path), escaped(d.Refused))
		}
	}
	fmt.Fprintf(b, "%sChecks:  %s\n", indent, checksText(round.Checks))
	v := round.Verdict
	if v == nil {
		fmt.Fprintf(b, "%sReview:  not done\n", indent)
		return
	}
	var blocking []develop.Finding
	for _, f := range v.Findings {
		if f.Blocking {
			blocking = append(blocking, f)
		}
	}
	switch len(blocking) {
	case 0:
		fmt.Fprintf(b, "%sReview:  %s\n", indent, escaped(v.Verdict))
		return
	case 1:
		fmt.Fprintf(b, "%sReview:  1 blocking finding\n", indent)
	default:
		fmt.Fprintf(b, "%sReview:  %d blocking findings\n", indent, len(blocking))
	}
	for _, f := range blocking {
		at := escaped(f.Path)
		if at != "" {
			if f.Line != 0 {
				at += fmt.Sprintf(":%d", f.Line)
			}
			at += "  "
		}
		lines := escapedLines(f.Problem)
		fmt.Fprintf(b, "%s  %s%s\n", indent, at, lines[0])
		for _, line := range lines[1:] {
			fmt.Fprintf(b, "%s    %s\n", indent, line)
		}
	}
}

func writeReason(b *strings.Builder, reason string) {
	if reason == "" {
		return
	}
	b.WriteString("Reason:\n")
	for _, line := range escapedLines(reason) {
		fmt.Fprintf(b, "  %s\n", line)
	}
}

// writeFinal is how a start or a resume ended.
func writeFinal(w io.Writer, report develop.Report) error {
	var b strings.Builder
	writeHeadline(&b, report)
	fmt.Fprintf(&b, "Run:     %s\n", escaped(report.RunID))
	var last develop.Round
	for _, round := range report.Rounds {
		if round.Commit != "" {
			last = round
		}
	}
	writeRound(&b, "", last)
	writeOverride(&b, report.Override)
	writeReason(&b, report.Reason)
	_, err := io.WriteString(w, b.String())
	return err
}

// writeShown is what a run did, round by round.
func writeShown(w io.Writer, report develop.Report) error {
	var b strings.Builder
	writeHeadline(&b, report)
	fmt.Fprintf(&b, "Run:     %s\n", escaped(report.RunID))
	if path := report.Worktree.Path; path != "" {
		gone := ""
		if n := len(report.Sessions); n > 0 && !report.Sessions[n-1].Exists {
			gone = " (not there)"
		}
		fmt.Fprintf(&b, "Worktree: %s%s\n", escaped(path), gone)
	}
	writeOverride(&b, report.Override)
	writeReason(&b, report.Reason)
	if len(report.Rounds) == 0 {
		b.WriteString("Rounds:  none recorded\n")
	}
	for i, round := range report.Rounds {
		commit := "no commit"
		if round.Commit != "" {
			commit = shortCommit(round.Commit)
		}
		fmt.Fprintf(&b, "Round %d: %s\n", i+1, commit)
		writeRound(&b, "  ", round)
		if round.Rerun != nil {
			b.WriteString("  The checks were run again after a failure.\n")
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// writeStatus is where a run left off: its recorded reason and the last round
// that has a commit. It says nothing of whether the run is still going.
func writeStatus(w io.Writer, report develop.Report) error {
	var b strings.Builder
	writeHeadline(&b, report)
	writeOverride(&b, report.Override)
	writeReason(&b, report.Reason)
	last := len(report.Rounds) - 1
	committed := last
	for committed >= 0 && report.Rounds[committed].Commit == "" {
		committed--
	}
	switch {
	case last < 0:
		b.WriteString("Rounds:  none recorded\n")
	case committed < 0:
		fmt.Fprintf(&b, "Round %d: no commit\n", last+1)
		writeRound(&b, "  ", report.Rounds[last])
	default:
		round := report.Rounds[committed]
		fmt.Fprintf(&b, "Round %d: %s\n", committed+1, shortCommit(round.Commit))
		writeRound(&b, "  ", round)
		if round.Rerun != nil {
			b.WriteString("  The checks were run again after a failure.\n")
		}
		if committed < last {
			fmt.Fprintf(&b, "Latest:  round %d made no commit\n", last+1)
		}
	}
	fmt.Fprintf(&b, "Run:     %s\n", escaped(report.RunID))
	b.WriteString("Full history: use `show`.\n")
	_, err := io.WriteString(w, b.String())
	return err
}

// writeRuns lists runs, each a listed or an unreadable, one a line.
func writeRuns(w io.Writer, runs []any) error {
	if len(runs) == 0 {
		_, err := io.WriteString(w, "No runs.\n")
		return err
	}
	t := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, run := range runs {
		var err error
		switch r := run.(type) {
		case listed:
			_, err = fmt.Fprintf(t, "%s\t%s\t%s #%d\n", escaped(r.RunID), approvalText(r.Outcome, r.OperatorOverride), escaped(r.Repo), r.Issue)
		case unreadable:
			_, err = fmt.Fprintf(t, "%s\tUNREADABLE\t%s\n", escaped(r.RunID), escaped(r.Error))
		}
		if err != nil {
			return err
		}
	}
	return t.Flush()
}

// writeAbandoned confirms that the run given as id was abandoned. Of an
// approved run it is the unfinished revision, which the report is then of.
func writeAbandoned(w io.Writer, id string, report develop.Report) error {
	what := "run " + escaped(id)
	if report.RunID != id {
		what = "revision " + escaped(report.RunID) + " of " + what
	}
	_, err := fmt.Fprintf(w, "Abandoned %s (%s). No worktree or branch was deleted.\n", what, issueText(report))
	return err
}
