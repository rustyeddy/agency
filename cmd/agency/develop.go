package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/llm"
	"github.com/rustyeddy/agency/internal/repo"
	"github.com/rustyeddy/agency/internal/target"
)

// maxPlanBytes bounds a plan file.
const maxPlanBytes = 64 << 10

var fullCommit = regexp.MustCompile(`^[0-9a-f]{40}$`)

// newAgents builds the coder and the reviewer of a run. A variable for tests.
var newAgents = func(image, tokenEnv string) (develop.Coder, develop.Reviewer) {
	return &develop.ClaudeCoder{Image: image, TokenEnv: tokenEnv}, develop.CodexReviewer{}
}

// newPaidAgents builds the paid fallback of a run. A variable for tests.
var newPaidAgents = func(image, keyEnv string) (develop.PaidCoder, develop.PaidReviewer) {
	prices := &develop.Prices{}
	return &develop.OpenRouterCoder{Image: image, KeyEnv: keyEnv, Prices: prices},
		develop.OpenRouterReviewer{KeyEnv: keyEnv, Prices: prices}
}

const defaultKeyEnv = "OPENROUTER_API_KEY"

// developFlags are the flags of the develop commands; each command has only
// those that apply to it.
type developFlags struct {
	planFile, approve, approver, checkImage       string
	coderImage, tokenEnv, worktreeDir, journalDir string
	hostChecks                                    bool
	maxCalls                                      int
	timeout                                       time.Duration
	paidFallback                                  bool
	maxUSD                                        float64
	keyEnv                                        string
	// Whether the flags of the same names were given.
	maxUSDSet, keyEnvSet bool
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
			"checks and have another model review the commit. `start` and `resume` push and merge nothing.\n" +
			"`publish` previews an approved run and, with --approve, pushes its new branch and opens a\n" +
			"draft pull request. `merge` previews merging it and, with --approve, merges it, updates the\n" +
			"checkout and cleans up. `cleanup` removes a merged run's local worktrees and branches.\n" +
			"In a terminal, `start`, `publish`, `merge` and `cleanup` without --approve ask for a yes\n" +
			"after the preview. A run is named by its ID or by its issue, as SHORTCUT NUMBER.\n" +
			"See docs/develop.md.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	group.PersistentFlags().StringVar(&f.journalDir, "journal", "", "journal directory (default agency/journal under $XDG_STATE_HOME or ~/.local/state)")

	start := &cobra.Command{
		Use:   "start TARGET --plan FILE",
		Short: "Preview a plan for an issue and, once approved, implement it",
		Long: "First print what would be approved and its digest; the preview writes nothing.\n" +
			"In a terminal it then asks, and a yes implements exactly what was shown. Without a\n" +
			"terminal it stops there, and --approve DIGEST implements it.\n" +
			"TARGET is as for `agency resolve`.",
		Example: "  agency develop start example 72 --plan plan.md\n  agency develop start example 72 --plan plan.md --approve DIGEST",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			f.given(cmd)
			return f.approveOrAsk(cmd.Context(), cmd.Flags().Changed("approve"), stdout, "Start this run?", func(approved bool) error {
				return f.start(cmd.Context(), strings.Join(args, " "), approved, stdout, stderr)
			})
		},
	}
	start.Flags().StringVar(&f.planFile, "plan", "", "file holding the plan (required)")
	start.Flags().StringVar(&f.approve, "approve", "", "approve the plan with this digest and implement it")
	start.Flags().StringVar(&f.approver, "approver", "", "who approves (default: your user name)")
	start.Flags().StringVar(&f.checkImage, "check-image", "", "local container image for the checks (default: the map's container)")
	start.Flags().BoolVar(&f.hostChecks, "host-checks", false, "run the checks on this host, with no isolation; needs trust_host_checks in the map")
	_ = start.MarkFlagRequired("plan")

	resume := &cobra.Command{
		Use:   "resume {RUN_ID | SHORTCUT NUMBER}",
		Short: "Go on with a run that was interrupted, hit a limit or stopped",
		Args:  cobra.MinimumNArgs(1),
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
		Short: "Give up an unfinished run for good; nothing is deleted",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := f.runID(cmd.Context(), args, stdout, stderr)
			if err != nil || id == "" {
				return err
			}
			dir, _, err := f.existingJournal()
			if err != nil {
				return err
			}
			j, _, err := f.openJournal(dir)
			if err != nil {
				return err
			}
			report, err := develop.Abandon(j, id)
			if err != nil {
				return err
			}
			return printJSON(stdout, report)
		},
	}

	show := &cobra.Command{
		Use:   "show {RUN_ID | SHORTCUT NUMBER}",
		Short: "Print what a run did (read-only)",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := f.runID(cmd.Context(), args, stdout, stderr)
			if err != nil || id == "" {
				return err
			}
			_, j, err := f.existingJournal()
			if err != nil {
				return err
			}
			report, err := develop.Load(j, id)
			if err != nil {
				return err
			}
			return printJSON(stdout, report)
		},
	}

	list := &cobra.Command{
		Use:   "list",
		Short: "List the recorded runs (read-only)",
		Args:  cobra.NoArgs,
		RunE:  func(*cobra.Command, []string) error { return f.list(stdout) },
	}

	group.AddCommand(start, resume, abandon, show, list, f.publishCommand(stdout, stderr), f.mergeCommand(stdout, stderr), f.cleanupCommand(stdout, stderr))
	return group
}

// journalPath is the journal directory, absolute. It makes nothing.
func (f *developFlags) journalPath() (string, error) {
	if f.journalDir != "" {
		return filepath.Abs(f.journalDir)
	}
	return develop.StatePath("journal")
}

// existingJournal opens the journal for reading, making nothing. The error
// wraps fs.ErrNotExist if there is none.
func (f *developFlags) existingJournal() (string, *journal.Files, error) {
	dir, err := f.journalPath()
	if err != nil {
		return "", nil, err
	}
	j, err := journal.OpenReadOnly(dir)
	return dir, j, err
}

// openJournal opens dir, which journalPath named, for writing. The default one
// is made, or looked at again, as a private directory; its resolved path is
// returned.
func (f *developFlags) openJournal(dir string) (*journal.Files, string, error) {
	if f.journalDir == "" {
		var err error
		if dir, err = develop.StateDir("journal"); err != nil {
			return nil, "", err
		}
	}
	j, err := journal.Open(dir)
	return j, dir, err
}

func (f *developFlags) checkLimits() error {
	if f.maxCalls < 0 || f.timeout < 0 {
		return errors.New("--max-calls and --timeout must not be negative")
	}
	return nil
}

// given notes which of the flags whose presence matters were given.
func (f *developFlags) given(cmd *cobra.Command) {
	f.maxUSDSet, f.keyEnvSet = cmd.Flags().Changed("max-usd"), cmd.Flags().Changed("openrouter-key-env")
}

// checkPaid checks the paid fallback's flags; recorded is the cap a resumed run
// already has. It returns the run's cap, or zero without the fallback, in which
// case no key is read.
func (f *developFlags) checkPaid(recorded float64) (float64, error) {
	if !f.paidFallback {
		if f.maxUSDSet || f.keyEnvSet {
			return 0, errors.New("--max-usd and --openrouter-key-env need --paid-fallback")
		}
		return 0, nil
	}
	limit := recorded
	if f.maxUSDSet {
		if !(f.maxUSD > 0) || math.IsInf(f.maxUSD, 0) {
			return 0, errors.New("--max-usd must be a positive number")
		}
		limit = f.maxUSD
	}
	if limit <= 0 {
		return 0, errors.New("--paid-fallback needs --max-usd")
	}
	// The name is not echoed: a key given in its place must not be printed.
	if f.keyEnv == "" || os.Getenv(f.keyEnv) == "" {
		return 0, errors.New("--paid-fallback: the variable named by --openrouter-key-env is empty or not set")
	}
	if err := develop.CheckKey(os.Getenv(f.keyEnv)); err != nil {
		return 0, fmt.Errorf("--paid-fallback: %w", err)
	}
	return limit, nil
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

// newWorktreeDir is --worktree, or a new name in the state directory, whose
// parent is made.
func (f *developFlags) newWorktreeDir(shortcut string, issue int) (string, error) {
	if f.worktreeDir != "" {
		return filepath.Abs(f.worktreeDir)
	}
	parent, err := develop.StateDir("worktrees")
	if err != nil {
		return "", err
	}
	b := make([]byte, 4)
	_, _ = rand.Read(b) // It never fails.
	return filepath.Join(parent, fmt.Sprintf("%s-%d-%s", shortcut, issue, hex.EncodeToString(b))), nil
}

func (f *developFlags) start(ctx context.Context, text string, approved bool, stdout, stderr io.Writer) error {
	if err := f.checkLimits(); err != nil {
		return err
	}
	if f.hostChecks && f.checkImage != "" {
		return errors.New("--check-image and --host-checks are exclusive")
	}
	limit, err := f.checkPaid(0)
	if err != nil {
		return err
	}
	m, err := target.LoadMap()
	if err != nil {
		return err
	}
	ref, err := m.Parse(text)
	if err != nil {
		return err
	}
	options, err := checkOptions(ref.Repo, f.checkImage, f.hostChecks)
	if err != nil {
		return err
	}
	body, err := readPlan(f.planFile)
	if err != nil {
		return err
	}

	rctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	t, err := target.Resolve(rctx, ref)
	if err != nil {
		return err
	}
	if t.Kind != target.Issue {
		return fmt.Errorf("%s is a pull request: develop takes an open issue", t.URL)
	}
	local, err := repo.Open(rctx, t.Checkout)
	if err != nil {
		return err
	}
	branch, base, err := defaultTip(rctx, local, t.GitHub)
	if err != nil {
		return err
	}
	commands, source, err := local.ChecksAt(rctx, base, branch)
	if err != nil {
		return err
	}
	formats, err := local.FormatAt(rctx, base, branch)
	if err != nil {
		return err
	}
	plan := develop.Plan{Repo: t.GitHub, Issue: t.Number, Base: base, Body: body}
	calls, timeout := f.maxCalls, f.timeout
	if calls == 0 {
		calls = develop.DefaultMaxCalls
	}
	if timeout == 0 {
		timeout = develop.DefaultTimeout
	}

	if !approved {
		return preview(stdout, t, plan, branch, commands, source, formats, options, calls, timeout, limit, f.shown)
	}

	approver := f.approver
	if approver == "" {
		u, err := user.Current()
		if err != nil {
			return fmt.Errorf("find your user name, or pass --approver: %w", err)
		}
		approver = u.Username
	}
	// The digest as given, never the plan's own: that is what was reviewed.
	approval := develop.Approval{PlanDigest: f.approve, Approver: approver, ApprovedAt: time.Now().UTC()}
	if err := develop.Verify(plan, approval); err != nil {
		return fmt.Errorf("%w; if the plan or the base changed, review it again without --approve", err)
	}
	dir, err := f.journalPath()
	if err != nil {
		return err
	}
	if err := local.CheckJournal(dir); err != nil {
		return err
	}
	worktree, err := f.newWorktreeDir(t.Shortcut, t.Number)
	if err != nil {
		return err
	}
	j, dir, err := f.openJournal(dir)
	if err != nil {
		return err
	}
	coder, reviewer := newAgents(f.coderImage, f.tokenEnv)
	opts := develop.DeliverOptions{
		Dir: worktree, Checks: asChecks(commands), Format: asChecks(formats), CheckOptions: options, Journal: j,
		MaxCalls: f.maxCalls, Timeout: f.timeout, MaxUSD: limit,
	}
	if f.paidFallback {
		opts.PaidCoder, opts.PaidReviewer = newPaidAgents(f.coderImage, f.keyEnv)
	}
	announce(stderr, worktree, dir, limit)
	report, err := develop.Deliver(ctx, t.Checkout, plan, approval, coder, reviewer, opts)
	err = printReport(stdout, report, err)
	f.hintResume(stderr, report, err)
	return err
}

func (f *developFlags) resume(ctx context.Context, runID string, stdout, stderr io.Writer) error {
	if err := f.checkLimits(); err != nil {
		return err
	}
	dir, ro, err := f.existingJournal()
	if err != nil {
		return err
	}
	run, err := develop.Load(ro, runID)
	if err != nil {
		return err
	}
	limit, err := f.checkPaid(run.MaxUSD)
	if err != nil {
		return err
	}
	m, err := target.LoadMap()
	if err != nil {
		return err
	}
	r, err := m.LookupGitHub(run.Plan.Repo)
	if err != nil {
		return err
	}
	rctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	t, err := target.Resolve(rctx, target.Ref{Repo: r, Number: run.Plan.Issue, Kind: target.Issue})
	if err != nil {
		return err
	}
	if run.HostChecks && !r.TrustHostChecks {
		return fmt.Errorf("run %s runs its checks on the host, and the map no longer says trust_host_checks for %s", runID, r.GitHub)
	}
	local, err := repo.Open(rctx, t.Checkout)
	if err != nil {
		return err
	}
	if err := local.CheckJournal(dir); err != nil {
		return err
	}
	worktree, err := f.newWorktreeDir(r.Shortcut, t.Number)
	if err != nil {
		return err
	}
	j, dir, err := f.openJournal(dir)
	if err != nil {
		return err
	}
	coder, reviewer := newAgents(f.coderImage, f.tokenEnv)
	opts := develop.ResumeOptions{Dir: worktree, Journal: j, MaxCalls: f.maxCalls, Timeout: f.timeout}
	if f.paidFallback {
		opts.MaxUSD = f.maxUSD // Zero, if not given, keeps the recorded cap.
		opts.PaidCoder, opts.PaidReviewer = newPaidAgents(f.coderImage, f.keyEnv)
	}
	announce(stderr, worktree, dir, limit)
	report, err := develop.Resume(ctx, t.Checkout, runID, coder, reviewer, opts)
	err = printReport(stdout, report, err)
	f.hintResume(stderr, report, err)
	return err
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
		dir, err := f.journalPath()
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

func announce(stderr io.Writer, worktree, journalDir string, limit float64) {
	fmt.Fprintf(stderr, "worktree %s, journal %s; `agency develop list` shows runs\n", worktree, journalDir)
	if limit != 0 {
		fmt.Fprintf(stderr, "paid fallback %s\n", paidNote(limit))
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
}

// unreadable is a run of `develop list` whose record cannot be used.
type unreadable struct {
	RunID string `json:"run_id"`
	Error string `json:"error"`
}

func (f *developFlags) list(stdout io.Writer) error {
	_, j, err := f.existingJournal()
	// No journal where it is by default just means that nothing has run.
	if f.journalDir == "" && errors.Is(err, fs.ErrNotExist) {
		return printJSON(stdout, []any{})
	}
	if err != nil {
		return err
	}
	ids, err := develop.Runs(j)
	if err != nil {
		return err
	}
	out := []any{}
	for _, id := range ids {
		r, err := develop.Load(j, id)
		if err != nil {
			out = append(out, unreadable{id, err.Error()})
			continue
		}
		last := r.Sessions[len(r.Sessions)-1]
		out = append(out, listed{id, r.Plan.Repo, r.Plan.Issue, r.Outcome, r.Reason, last.Path, last.Exists})
	}
	return printJSON(stdout, out)
}

// defaultTip is the default branch of the repository and its commit, as GitHub
// has them now. The checkout's origin/<branch> must be that commit; if it is not
// and GitHub's tip is known, the error is an *originError.
func defaultTip(ctx context.Context, local *repo.Repo, name string) (branch, commit string, err error) {
	read := func(path string, v any) error {
		out, err := local.GitHub(ctx, "api", "--hostname", "github.com", path)
		if err == nil {
			err = json.Unmarshal([]byte(out), v)
		}
		if err != nil {
			return fmt.Errorf("read %s from GitHub: %w", path, err)
		}
		return nil
	}
	var meta struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := read("repos/"+name, &meta); err != nil {
		return "", "", err
	}
	branch = meta.DefaultBranch
	tip, tipErr := local.BranchTip(ctx, branch)
	var noOrigin error
	if tipErr != nil {
		noOrigin = fmt.Errorf("the checkout has no usable origin/ branch for GitHub's default branch %q; run `git fetch origin` (this program never fetches)", branch)
		// The name goes into the next request.
		if !repo.ValidBranch(branch) {
			return "", "", noOrigin
		}
	}
	var ref struct {
		Ref    string `json:"ref"`
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	err = read("repos/"+name+"/git/ref/heads/"+branch, &ref)
	if err == nil && (ref.Ref != "refs/heads/"+branch || !fullCommit.MatchString(ref.Object.SHA)) {
		err = fmt.Errorf("GitHub did not confirm the tip of %s", branch)
	}
	switch {
	case err != nil && noOrigin != nil:
		return "", "", noOrigin
	case err != nil:
		return "", "", err
	case noOrigin != nil:
		return "", "", &originError{branch, ref.Object.SHA, noOrigin}
	case ref.Object.SHA != tip:
		return "", "", &originError{branch, ref.Object.SHA,
			fmt.Errorf("origin/%s in the checkout is %.12s, but GitHub has %.12q: run `git fetch origin` (this program never fetches)", branch, tip, ref.Object.SHA)}
	}
	return branch, tip, nil
}

// originError says that the checkout's origin/<branch> is not GitHub's default
// branch as it is now.
type originError struct {
	branch, githubTip string
	error
}

// checkOptions says where the checks of r run. Trust alone never selects the
// host.
func checkOptions(r target.Repo, image string, host bool) (develop.CheckOptions, error) {
	if host {
		if !r.TrustHostChecks {
			return develop.CheckOptions{}, fmt.Errorf("--host-checks: the repository map does not say trust_host_checks for %s", r.GitHub)
		}
		return develop.CheckOptions{Host: true}, nil
	}
	if image == "" {
		image = r.Container
	}
	if image == "" {
		return develop.CheckOptions{}, fmt.Errorf("say where the checks of %s run: --check-image IMAGE, \"container\" in the repository map, or --host-checks (needs trust_host_checks)", r.GitHub)
	}
	return develop.CheckOptions{Image: image}, nil
}

// readPlan returns the exact bytes of the plan file. A plan must be all visible
// to the person who approves it, so control and format characters are refused.
func readPlan(path string) (string, error) {
	// Looked at before opening: opening a pipe would wait for a writer.
	fi, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("plan: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("plan %s is not a regular file", path)
	}
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("plan: %w", err)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxPlanBytes+1))
	switch {
	case err != nil:
		return "", fmt.Errorf("plan: %w", err)
	case len(data) > maxPlanBytes:
		return "", fmt.Errorf("plan %s is larger than %d bytes", path, maxPlanBytes)
	case !utf8.Valid(data):
		return "", fmt.Errorf("plan %s is not UTF-8", path)
	case len(bytes.TrimSpace(data)) == 0:
		return "", fmt.Errorf("plan %s is blank", path)
	}
	line := 1
	for _, c := range string(data) {
		switch {
		case c == '\n':
			line++
		case c != '\t' && (unicode.IsControl(c) || unicode.Is(unicode.Cf, c)):
			return "", fmt.Errorf("plan %s line %d holds the hidden character %U: remove it", path, line, c)
		}
	}
	return string(data), nil
}

// asChecks is the commands as develop runs them; nil if there are none.
func asChecks(commands [][]string) []develop.Check {
	var out []develop.Check
	for _, argv := range commands {
		out = append(out, develop.Check{Argv: argv})
	}
	return out
}

// preview prints what an approval would be of. The plan is prefixed line by
// line, so that nothing in it can pass for the text around it.
func preview(w io.Writer, t target.Target, plan develop.Plan, branch string, checks [][]string, source string,
	formats [][]string, options develop.CheckOptions, calls int, timeout time.Duration, limit float64, shown *string) error {
	var b strings.Builder
	fmt.Fprintf(&b, "Repository: %s\nIssue:      #%d %q\n            %s\n", plan.Repo, plan.Issue, t.Title, t.URL)
	fmt.Fprintf(&b, "Base:       %s at %s\n", branch, plan.Base)
	fmt.Fprintf(&b, "Checks (from %s at the base):\n", source)
	for _, argv := range checks {
		fmt.Fprintf(&b, "  %q\n", strings.Join(argv, " "))
	}
	if len(formats) > 0 {
		fmt.Fprintf(&b, "Format (from %s at the base, before each commit):\n", repo.SettingsFile)
		for _, argv := range formats {
			fmt.Fprintf(&b, "  %q\n", strings.Join(argv, " "))
		}
	}
	if options.Host {
		b.WriteString("Checks run: on this host, with NO isolation\n")
	} else {
		fmt.Fprintf(&b, "Checks run: in Podman, image %q, no network\n", options.Image)
	}
	fmt.Fprintf(&b, "Limits:     %d model calls, %s\n", calls, timeout)
	fmt.Fprintf(&b, "Paid:       %s\n\n----- plan -----\n", paidNote(limit))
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
func printReport(w io.Writer, report develop.Report, err error) error {
	if report.RunID == "" {
		return err
	}
	return errors.Join(err, printJSON(w, report))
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
