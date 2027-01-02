package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"os/user"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/spf13/cobra"

	"github.com/rustyeddy/agency/internal/delivery"
	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/llm"
	"github.com/rustyeddy/agency/internal/repo"
)

// newAgents builds the coder and the reviewer of a run; nil means the real ones.
// A variable for tests.
var newAgents func(image, tokenEnv string) (develop.Coder, develop.Reviewer)

// newPaidAgents builds the paid fallback of a run; nil means the real one. A
// variable for tests.
var newPaidAgents func(image, keyEnv string) (develop.PaidCoder, develop.PaidReviewer)

const defaultKeyEnv = "OPENROUTER_API_KEY"

// developFlags are the flags of the develop commands; each command has only
// those that apply to it.
type developFlags struct {
	planFile, approve, approver, checkImage       string
	planFrom                                      string // The file that `plan --from` posts.
	coderImage, tokenEnv, worktreeDir, journalDir string
	hostChecks                                    bool
	maxCalls, maxRounds                           int
	timeout                                       time.Duration
	wait                                          bool
	paidFallback                                  bool
	maxUSD                                        float64
	keyEnv                                        string
	// Whether the flags of the same names were given.
	planSet, maxUSDSet, keyEnvSet bool
	hostChecksSet                 bool
	// Print JSON, not the readable summary of summary.go.
	jsonOutput bool
	// Set while a preview is followed by a question: see approveOrAsk.
	shown *string
}

// newDevelopCommand groups the commands of internal/develop.
func newDevelopCommand(stdout, stderr io.Writer) *cobra.Command {
	var f developFlags
	group := &cobra.Command{
		Use:   "develop",
		Short: "Take an approved plan for an issue to a reviewed commit on a new branch",
		Long: "Have a model implement an approved plan in a new git worktree, run the repository's\n" +
			"checks and have another model review the commit. `agency plan` writes and posts plans.\n" +
			"`start` and `resume` push and merge nothing. `publish` pushes an approved run's new\n" +
			"branch and opens a draft pull request. `revise` addresses selected review comments of it\n" +
			"locally, for `publish` to send. `merge` merges it, updates the checkout and cleans\n" +
			"up; if the default branch has moved, `recheck` first checks the two together.\n" +
			"`cleanup` removes a merged run's local worktrees and branches. Without --approve,\n" +
			"`start`, `revise`, `publish`, `merge` and `cleanup` first show a preview; they act only after a\n" +
			"yes in a terminal or with --approve. A run is named by its ID or by its issue, as\n" +
			"SHORTCUT NUMBER. `status` tells where a run left off and why; `show` gives its full round\n" +
			"history. `override` records your waiver of the blocking review findings of a blocked run.\n" +
			"`start`, `resume`, `status`, `show`, `list` and `abandon` print a readable summary;\n" +
			"scripts should add --json. See docs/develop.md.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	group.PersistentFlags().StringVar(&f.journalDir, "journal", "", "journal directory (default agency/journal under $XDG_STATE_HOME or ~/.local/state)")

	start := &cobra.Command{
		Use:   "start TARGET [--plan FILE]",
		Short: "Preview a plan for an issue and, once approved, implement it",
		Long: "The plan is that of --plan FILE or, without it, of the newest comment on the issue that\n" +
			"starts with a \"## Plan\" line and is by an owner, member or collaborator of the repository;\n" +
			"see docs/develop.md.\n" +
			"Without --approve, print what would be approved and its digest, and then, in a terminal,\n" +
			"ask. A yes there, or --approve DIGEST, which shows no preview and asks nothing,\n" +
			"implements exactly that. Without a yes or --approve, nothing is written. TARGET is as for\n" +
			"`agency resolve`.\n" +
			"How the run ended is printed as a readable summary; scripts should add --json.",
		Example: "  agency develop start example 72\n  agency develop start example 72 --approve DIGEST\n  agency develop start example 72 --plan plan.md",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			f.given(cmd)
			return f.approveOrAsk(cmd.Context(), cmd.Flags().Changed("approve"), stdout, "Start this run?", func(approved bool) error {
				return f.start(cmd.Context(), strings.Join(args, " "), approved, stdout, stderr)
			})
		},
	}
	start.Flags().StringVar(&f.planFile, "plan", "", "file holding the plan (default: the newest comment on the issue that starts with a \"## Plan\" line)")
	start.Flags().StringVar(&f.approve, "approve", "", "approve the plan with this digest and implement it")
	start.Flags().StringVar(&f.approver, "approver", "", "who approves (default: your user name)")
	start.Flags().StringVar(&f.checkImage, "check-image", "", "local container image for the checks (default: the map's container)")
	start.Flags().BoolVar(&f.hostChecks, "host-checks", false, "run the checks on this host, with no isolation; needs trust_host_checks in the map")

	resume := &cobra.Command{
		Use:   "resume {RUN_ID | SHORTCUT NUMBER}",
		Short: "Go on with a run that was interrupted, hit a limit or stopped",
		Long: "Go on with a run that was interrupted, hit a limit or stopped, or, with --max-rounds, give\n" +
			"a blocked run another round.\n" +
			"How the run ended is printed as a readable summary; scripts should add --json.",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			f.given(cmd)
			id, err := f.runID(cmd.Context(), args, stdout, stderr)
			if err != nil || id == "" {
				return err
			}
			return f.resume(cmd.Context(), id, stdout, stderr)
		},
	}
	for _, c := range []*cobra.Command{start, resume} {
		c.Flags().IntVar(&f.maxCalls, "max-calls", 0, fmt.Sprintf("model calls of the whole run (start: %d if not set; resume: as recorded)", develop.DefaultMaxCalls))
		c.Flags().IntVar(&f.maxRounds, "max-rounds", 0, fmt.Sprintf("rounds of the whole run, the first included, at most %d (start: %d if not set; resume: as recorded)", develop.MaxRoundsLimit, develop.DefaultMaxRounds))
		c.Flags().DurationVar(&f.timeout, "timeout", 0, fmt.Sprintf("running time of the whole run (start: %s if not set; resume: as recorded)", develop.DefaultTimeout))
		c.Flags().StringVar(&f.coderImage, "coder-image", "", "local container image for the coder")
		c.Flags().StringVar(&f.tokenEnv, "claude-token-env", "", "name of the variable holding a 'claude setup-token' token")
		c.Flags().BoolVar(&f.paidFallback, "paid-fallback", false, "when a plan's quota is reached, go on with paid calls on OpenRouter; needs a dollar cap")
		c.Flags().Float64Var(&f.maxUSD, "max-usd", 0, "dollar cap of the whole run's metered calls, with --paid-fallback")
		c.Flags().StringVar(&f.keyEnv, "openrouter-key-env", defaultKeyEnv, "name of the variable holding the OpenRouter key, with --paid-fallback")
		c.Flags().StringVar(&f.worktreeDir, "worktree", "", "where to make the worktree (default: under agency/worktrees in the state directory)")
	}

	abandon := &cobra.Command{
		Use:   "abandon {RUN_ID | SHORTCUT NUMBER}",
		Short: "Give up an unfinished run, or an approved run's unfinished revision, for good; nothing is deleted",
		Long: "Give up an unfinished run, or an approved run's unfinished revision, for good; nothing is\n" +
			"deleted. The confirmation is a readable summary; scripts should add --json.",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := f.runID(cmd.Context(), args, stdout, stderr)
			if err != nil || id == "" {
				return err
			}
			report, err := f.service().Abandon(cmd.Context(), id)
			if err != nil {
				return err
			}
			if f.jsonOutput {
				return printJSON(stdout, report)
			}
			return writeAbandoned(stdout, id, report)
		},
	}

	// reader is a read-only command that prints the report of one run.
	reader := func(name, short, long string, write func(io.Writer, develop.Report) error) *cobra.Command {
		return &cobra.Command{
			Use:   name + " {RUN_ID | SHORTCUT NUMBER}",
			Short: short,
			Long:  long,
			Args:  cobra.MinimumNArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				id, err := f.runID(cmd.Context(), args, stdout, stderr)
				if err != nil || id == "" {
					return err
				}
				report, err := f.service().Show(id)
				if err != nil {
					return err
				}
				if f.jsonOutput {
					return printJSON(stdout, report)
				}
				return write(stdout, report)
			},
		}
	}
	show := reader("show", "Print the full round history of a run (read-only)",
		"Print what a run did, round by round (read-only). For only where it left off, use `status`.\n"+
			"The output is a readable summary; scripts should add --json.", writeShown)
	status := reader("status", "Print where a run left off and why (read-only)",
		"Print the outcome of a run, its recorded reason, and the checks and blocking findings of the\n"+
			"last round that has a commit (read-only). For every round, use `show`.\n"+
			"The output is a readable summary; --json gives the same full report as `show`.", writeStatus)

	list := &cobra.Command{
		Use:   "list",
		Short: "List the recorded runs (read-only)",
		Long: "List the recorded runs (read-only).\n" +
			"The output is a readable summary; scripts should add --json.",
		Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error { return f.list(stdout) },
	}

	for _, c := range []*cobra.Command{start, resume, abandon, show, status, list} {
		c.Flags().BoolVar(&f.jsonOutput, "json", false, "print JSON, for scripts")
	}

	group.AddCommand(start, resume, abandon, show, status, list, f.overrideCommand(stdout, stderr), f.reviseCommand(stdout, stderr), f.publishCommand(stdout, stderr), f.recheckCommand(stdout, stderr), f.mergeCommand(stdout, stderr), f.cleanupCommand(stdout, stderr))
	return group
}

// service is the service on the journal of the flags.
func (f *developFlags) service() delivery.Service {
	return delivery.Service{JournalDir: f.journalDir, PushURL: pushURL, Agents: newAgents, PaidAgents: newPaidAgents}
}

func (f *developFlags) checkLimits() error {
	if f.maxCalls < 0 || f.maxRounds < 0 || f.timeout < 0 {
		return errors.New("--max-calls, --max-rounds and --timeout must not be negative")
	}
	if f.maxRounds > develop.MaxRoundsLimit {
		return fmt.Errorf("--max-rounds must be at most %d", develop.MaxRoundsLimit)
	}
	return nil
}

// given notes which of the flags whose presence matters were given.
func (f *developFlags) given(cmd *cobra.Command) {
	f.planSet = cmd.Flags().Changed("plan")
	f.hostChecksSet = cmd.Flags().Changed("host-checks")
	f.maxUSDSet, f.keyEnvSet = cmd.Flags().Changed("max-usd"), cmd.Flags().Changed("openrouter-key-env")
}

// paid is the paid fallback that the flags ask for, nil without one. It checks
// what needs only the flags.
func (f *developFlags) paid() (*delivery.Paid, error) {
	if !f.paidFallback {
		if f.maxUSDSet || f.keyEnvSet {
			return nil, errors.New("--max-usd and --openrouter-key-env need --paid-fallback")
		}
		return nil, nil
	}
	p := &delivery.Paid{KeyEnv: f.keyEnv}
	if f.maxUSDSet {
		if !(f.maxUSD > 0) || math.IsInf(f.maxUSD, 0) {
			return nil, errors.New("--max-usd must be a positive number")
		}
		p.MaxUSD = f.maxUSD
	}
	return p, nil
}

// runOptions are those of the flags. What begins and how it goes on is said by
// progress, which is nil where nothing runs.
func (f *developFlags) runOptions(paid *delivery.Paid, progress *progressPrinter) delivery.RunOptions {
	opts := delivery.RunOptions{
		MaxCalls: f.maxCalls, MaxRounds: f.maxRounds, Timeout: f.timeout, CoderImage: f.coderImage, TokenEnv: f.tokenEnv,
		WorktreeDir: f.worktreeDir, Paid: paid,
	}
	if progress != nil {
		opts.Begun, opts.Progress = progress.announce, progress.event
	}
	return opts
}

// withProgress runs a start or a resume with a printer of its progress on
// stderr and, once the printer is done with, says how the run ended.
func (f *developFlags) withProgress(stdout, stderr io.Writer, run func(*progressPrinter) (develop.Report, error)) error {
	// Without this, writing to a closed pipe on stderr would kill the process.
	pipe := make(chan os.Signal, 1)
	signal.Notify(pipe, syscall.SIGPIPE)
	progress := newProgressPrinter(stderr)
	report, err := run(progress)
	// A printer that did not end is stuck writing stderr: nothing more can be
	// said there, neither safely nor in order.
	ended := progress.close()
	bounded := &boundedWriter{w: stderr}
	var after io.Writer = io.Discard
	if ended {
		after = bounded
	}
	err = f.ran(stdout, after, report, err)
	// A write that was left behind would still kill the process if the pipe
	// closed, so then the signal stays caught until the process ends.
	if ended && !bounded.stuck {
		signal.Stop(pipe)
	}
	return err
}

// runError says, for the command, what an error of a start or a resume means.
// Errors that need nothing said of a flag are unchanged.
func (f *developFlags) runError(err error) error {
	var (
		hasRun   *delivery.HasRunError
		key      *delivery.KeyError
		trust    *delivery.NoTrustError
		place    *delivery.NoCheckPlaceError
		approval *delivery.ApprovalError
		noPlan   *delivery.NoPlanError
	)
	switch {
	case errors.As(err, &hasRun):
		texts := make([]string, len(hasRun.Runs))
		for i, run := range hasRun.Runs {
			texts[i] = f.hasRunText(run)
		}
		return fmt.Errorf("this plan already has a run on this base, so it is not started again: %s", strings.Join(texts, "; "))
	case errors.As(err, &noPlan):
		return fmt.Errorf("%s has no plan: add a comment whose first line is %q, as an owner, member or collaborator of the repository. To use a file instead, pass --plan FILE", noPlan.URL, develop.PlanHeading)
	case errors.Is(err, delivery.ErrNoCap):
		return errors.New("--paid-fallback needs --max-usd")
	case errors.Is(err, delivery.ErrNoKey):
		return errors.New("--paid-fallback: the variable named by --openrouter-key-env is empty or not set")
	case errors.As(err, &key):
		return fmt.Errorf("--paid-fallback: %w", key.Err)
	case errors.As(err, &trust):
		return fmt.Errorf("--host-checks: the repository map does not say trust_host_checks for %s", trust.Repo)
	case errors.As(err, &place):
		return fmt.Errorf("say where the checks of %s run: --check-image IMAGE, \"container\" in the repository map, or --host-checks (needs trust_host_checks)", place.Repo)
	case errors.As(err, &approval):
		return fmt.Errorf("%w; if the plan or the base changed, review it again without --approve", approval.Err)
	}
	return err
}

// hasRunText says how a run of a plan that is not started again ended, and what
// to do next.
func (f *developFlags) hasRunText(run delivery.Run) string {
	r := run.Report
	ended := fmt.Sprintf("ended as %q", string(r.Outcome))
	if r.Outcome == "" {
		ended = "has not finished"
	}
	switch {
	case r.Outcome == develop.OutcomeApproved:
		how := "approved"
		if r.Override != nil {
			how = "approved by operator override"
		}
		return fmt.Sprintf("run %s is %s: publish it with `%s`, or, if it is published, merge it with `%s`",
			run.ID, how, f.command("publish", run.ID), f.command("merge", run.ID))
	// As hintResume: a cap cannot be kept with a call of unknown cost.
	case !r.Outcome.Resumable() || r.MaxUSD > 0 && r.MeteredUSD == nil:
		return fmt.Sprintf("run %s %s and cannot be resumed: see `%s`; to try again, change the plan",
			run.ID, ended, f.command("show", run.ID))
	case r.Outcome == "":
		return fmt.Sprintf("run %s %s: if it is not still running, go on with `%s`", run.ID, ended, f.command("resume", run.ID))
	}
	return fmt.Sprintf("run %s %s: go on with `%s`", run.ID, ended, f.command("resume", run.ID))
}

// paidNote says what the paid fallback of a run is; limit is zero without one.
func paidNote(limit float64) string {
	if limit == 0 {
		return "off (a plan's quota ends the run)"
	}
	return fmt.Sprintf("ON: when a plan's quota is reached, %s (coder) and %s (reviewer) on OpenRouter; "+
		"cap $%g of metered calls, never over $%g (110%%)", develop.PaidCoderModel, develop.PaidReviewerModel,
		limit, math.Round(limit*110*1e4)/1e6)
}

func (f *developFlags) start(ctx context.Context, text string, approved bool, stdout, stderr io.Writer) error {
	if err := f.checkLimits(); err != nil {
		return err
	}
	// An unset shell variable must not select the comment of the issue.
	if f.planSet && f.planFile == "" {
		return errors.New("--plan names no file")
	}
	if f.hostChecks && f.checkImage != "" {
		return errors.New("--check-image and --host-checks are exclusive")
	}
	paid, err := f.paid()
	if err != nil {
		return err
	}
	req := delivery.StartRequest{Target: text, PlanFile: f.planFile, CheckImage: f.checkImage, HostChecks: f.hostChecks,
		HostChecksSet: f.hostChecksSet, RunOptions: f.runOptions(paid, nil)}

	if !approved {
		start, err := f.service().PlanStart(ctx, req)
		if err != nil {
			return f.runError(err)
		}
		return preview(stdout, start, f.shown)
	}

	approver := f.approver
	if approver == "" {
		u, err := user.Current()
		if err != nil {
			return fmt.Errorf("find your user name, or pass --approver: %w", err)
		}
		approver = u.Username
	}
	return f.withProgress(stdout, stderr, func(progress *progressPrinter) (develop.Report, error) {
		req.RunOptions = f.runOptions(paid, progress)
		return f.service().ApplyStart(ctx, req, f.approve, approver)
	})
}

func (f *developFlags) resume(ctx context.Context, runID string, stdout, stderr io.Writer) error {
	if err := f.checkLimits(); err != nil {
		return err
	}
	paid, err := f.paid()
	if err != nil {
		return err
	}
	return f.withProgress(stdout, stderr, func(progress *progressPrinter) (develop.Report, error) {
		return f.service().Resume(ctx, runID, f.runOptions(paid, progress))
	})
}

// ran says how a start or a resume ended.
func (f *developFlags) ran(stdout, stderr io.Writer, report develop.Report, err error) error {
	err = f.printReport(stdout, report, f.runError(err))
	f.hintResume(stderr, report, err)
	f.hintBlocked(stderr, report)
	return err
}

// hintBlocked says how to go on with a blocked run.
func (f *developFlags) hintBlocked(stderr io.Writer, report develop.Report) {
	if report.RunID == "" || report.Outcome != develop.OutcomeBlocked {
		return
	}
	// A hint only: a record that cannot be read gives none.
	b, err := f.service().Blocked(report.RunID)
	if err != nil {
		return
	}
	// As hintResume: a cap cannot be kept with a call of unknown cost.
	if b.MaxRounds != 0 && (report.MaxUSD == 0 || report.MeteredUSD != nil) {
		command := fmt.Sprintf("%s --max-rounds %d", f.command("resume", report.RunID), b.MaxRounds)
		if b.MaxCalls != 0 {
			command += fmt.Sprintf(" --max-calls %d", b.MaxCalls)
		}
		fmt.Fprintf(stderr, "to give it another round: %s\n", command)
	}
	if b.Overridable {
		fmt.Fprintf(stderr, "to waive the findings instead: %s --reason \"...\"\n", f.command("override", report.RunID))
	}
}

// hintResume says how to go on with a run that can be resumed; err is how it
// ended.
func (f *developFlags) hintResume(stderr io.Writer, report develop.Report, err error) {
	if report.RunID == "" || !report.Outcome.Resumable() {
		return
	}
	if report.MaxUSD > 0 && report.MeteredUSD == nil {
		fmt.Fprintln(stderr, "this run cannot be resumed: a metered call is of unknown cost, so its dollar cap cannot be kept")
		return
	}
	command := "agency develop resume " + report.RunID
	if f.journalDir != "" {
		dir, err := f.service().JournalPath()
		if err != nil {
			dir = f.journalDir
		}
		command += " --journal '" + strings.ReplaceAll(dir, "'", `'\''`) + "'"
	}
	note := ""
	if report.Outcome == develop.OutcomeLimit {
		note = " (raise --max-calls or --timeout if that limit was reached)"
		if errors.Is(err, llm.ErrQuota) {
			note = " (when the plan's quota has reset; or, to pay for what the plan cannot serve, add --paid-fallback --max-usd N)"
		}
	}
	fmt.Fprintf(stderr, "to go on with this run: %s%s\n", command, note)
}

func announce(w io.Writer, worktree, journalDir string, limit float64) {
	fmt.Fprintf(w, "worktree %s, journal %s; `agency develop list` shows runs\n", worktree, journalDir)
	if limit != 0 {
		fmt.Fprintf(w, "paid fallback %s\n", paidNote(limit))
	}
}

// listed is one run of `develop list`.
type listed struct {
	RunID          string          `json:"run_id"`
	Repo           string          `json:"repo"`
	Issue          int             `json:"issue"`
	Outcome        develop.Outcome `json:"outcome"`
	Reason         string          `json:"reason"`
	Worktree       string          `json:"worktree"`
	WorktreeExists bool            `json:"worktree_exists"`
	// OperatorOverride says that "approved" is an operator's, not the review's.
	OperatorOverride bool `json:"operator_override,omitempty"`
}

// unreadable is a run of `develop list` whose record cannot be used.
type unreadable struct {
	RunID string `json:"run_id"`
	Error string `json:"error"`
}

func (f *developFlags) list(stdout io.Writer) error {
	runs, err := f.service().Runs()
	if err != nil {
		return err
	}
	out := []any{}
	for _, run := range runs {
		if run.Err != nil {
			out = append(out, unreadable{run.ID, run.Err.Error()})
			continue
		}
		r := run.Report
		last := r.Sessions[len(r.Sessions)-1]
		out = append(out, listed{run.ID, r.Plan.Repo, r.Plan.Issue, r.Outcome, r.Reason, last.Path, last.Exists, r.Override != nil})
	}
	if f.jsonOutput {
		return printJSON(stdout, out)
	}
	return writeRuns(stdout, out)
}

// preview prints what an approval would be of. The plan is prefixed line by
// line, so that nothing in it can pass for the text around it.
func preview(w io.Writer, start delivery.Start, shown *string) error {
	t, plan := start.Target, start.Plan
	var b strings.Builder
	fmt.Fprintf(&b, "Repository: %s\nIssue:      #%d %q\n            %s\n", plan.Repo, plan.Issue, t.Title, t.URL)
	fmt.Fprintf(&b, "Base:       %s at %s\n", start.BaseBranch, plan.Base)
	if c := start.Comment; c != nil {
		fmt.Fprintf(&b, "Plan:       comment by %q, last changed %s\n            %s\n", c.Author, c.Updated.UTC().Format("2006-01-02 15:04 UTC"), c.URL)
	}
	checksFrom, formatFrom := "from "+start.ChecksFrom+" at the base", "from "+repo.SettingsFile+" at the base"
	if start.Recover != nil {
		checksFrom, formatFrom = "as recorded by the run", "as recorded by the run"
	}
	fmt.Fprintf(&b, "Checks (%s):\n", checksFrom)
	for _, argv := range start.Checks {
		fmt.Fprintf(&b, "  %q\n", strings.Join(argv, " "))
	}
	if len(start.Format) > 0 {
		fmt.Fprintf(&b, "Format (%s, before each commit):\n", formatFrom)
		for _, argv := range start.Format {
			fmt.Fprintf(&b, "  %q\n", strings.Join(argv, " "))
		}
	}
	if start.CheckOptions.Host {
		b.WriteString("Checks run: on this host, with NO isolation\n")
	} else {
		fmt.Fprintf(&b, "Checks run: in Podman, image %q, no network\n", start.CheckOptions.Image)
	}
	rounds := ""
	if start.MaxRounds != develop.DefaultMaxRounds {
		rounds = fmt.Sprintf("%d rounds, ", start.MaxRounds)
	}
	fmt.Fprintf(&b, "Limits:     %d model calls, %s%s\n", start.MaxCalls, rounds, start.Timeout)
	paid := paidNote(start.MaxUSD)
	if r := start.Recover; r != nil && !r.Paid && start.MaxUSD != 0 {
		paid = fmt.Sprintf("%s; the run keeps its cap of $%g of metered calls", paidNote(0), start.MaxUSD)
	}
	fmt.Fprintf(&b, "Paid:       %s\n", paid)
	if r := start.Recover; r != nil {
		fmt.Fprintf(&b, "Continues:  the unfinished run %s on branch %s in worktree %q; no new run is made\n", r.RunID, r.Branch, r.Worktree)
	}
	b.WriteString("\n----- plan -----\n")
	for _, line := range strings.Split(strings.TrimSuffix(plan.Body, "\n"), "\n") {
		fmt.Fprintf(&b, "| %s\n", line)
	}
	fmt.Fprintf(&b, "----- end of plan -----\n\nDigest: %s\n\n", plan.Digest())
	endPreview(&b, shown, "Nothing was written. To approve and start", plan.Digest())
	_, err := io.WriteString(w, b.String())
	return err
}

// printReport prints the report of a run that was named, and returns how it
// ended.
func (f *developFlags) printReport(w io.Writer, report develop.Report, err error) error {
	if report.RunID == "" {
		return err
	}
	if f.jsonOutput {
		return errors.Join(err, printJSON(w, report))
	}
	return errors.Join(err, writeFinal(w, report))
}

// printJSON writes v as JSON. The encoder escapes control characters below
// space but lets DEL, the C1 controls and format characters through, which a
// terminal may act on; those are escaped too. They occur only inside strings.
func printJSON(w io.Writer, v any) error {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return err
	}
	var out strings.Builder
	for _, c := range b.String() {
		switch {
		case c == 0x7f || c >= 0x80 && c <= 0x9f || unicode.Is(unicode.Cf, c):
			for _, unit := range utf16.Encode([]rune{c}) {
				fmt.Fprintf(&out, `\u%04x`, unit)
			}
		default:
			out.WriteRune(c)
		}
	}
	_, err := io.WriteString(w, out.String())
	return err
}
