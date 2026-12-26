package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/publish"
	"github.com/rustyeddy/agency/internal/repo"
)

// mergeTimeout bounds the writes of merge to GitHub and the pull.
const mergeTimeout = 3 * time.Minute

func (f *developFlags) mergeCommand(stdout, stderr io.Writer) *cobra.Command {
	c := &cobra.Command{
		Use:   "merge {RUN_ID | SHORTCUT NUMBER}",
		Short: "Preview and, once approved, merge a published run, update the checkout and clean up",
		Long: "Read the pull request first. Without --approve, check that the run's published pull\n" +
			"request can be merged, print what would be done and a digest, and then, in a terminal,\n" +
			"ask. A yes there, or --approve DIGEST, which shows no preview and asks nothing, does\n" +
			"exactly that: it marks the pull request ready, merges the reviewed commit, runs git pull\n" +
			"--ff-only in the checkout if it is on the default branch, and removes the run's worktrees\n" +
			"and branches. Without a yes or --approve, it only reads. See docs/develop.md.",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := f.runID(cmd.Context(), args, stdout, stderr)
			if err != nil || id == "" {
				return err
			}
			return f.approveOrAsk(cmd.Context(), cmd.Flags().Changed("approve"), stdout, "Merge this and clean up?", func(approved bool) error {
				return f.merge(cmd.Context(), id, approved, stdout)
			})
		},
	}
	c.Flags().StringVar(&f.approve, "approve", "", "merge what the preview with this digest showed")
	return c
}

// merging is what an approval of merge is of.
type merging struct {
	name   string // The repository as the map has it, for requests to GitHub.
	pull   *pullRecord
	commit string
	base   string // The base commit.
	branch string // The default branch.
	method string
	passed int // How many checks passed; zero means none were reported.
	plan   develop.Cleanup
}

// digest is the lowercase hex SHA-256 of what would be done, made as that of a
// cleanup is.
func (m merging) digest() string {
	fields := []string{"agency/develop/merge/v1", m.plan.Repo, m.plan.RunID, strconv.Itoa(m.pull.Number),
		m.commit, m.branch, m.base, m.method, m.plan.Digest()}
	h := sha256.New()
	for _, f := range fields {
		fmt.Fprintf(h, "%d:", len(f))
		io.WriteString(h, f)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// merge previews the merge of a run or, if approved, does it. Everything up to
// the comparison of the digests is read-only.
func (f *developFlags) merge(ctx context.Context, runID string, approved bool, stdout io.Writer) error {
	dir, j, err := f.existingJournal()
	if err != nil {
		return err
	}
	run, err := develop.Load(j, runID)
	if err != nil {
		return err
	}
	if run.Outcome != develop.OutcomeApproved {
		return fmt.Errorf("run %s is not approved (outcome %q): only an approved run can be merged", runID, run.Outcome)
	}
	rctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	r, local, err := runCheckout(rctx, run)
	if err != nil {
		return err
	}
	m, err := f.readMerge(rctx, local, dir, r.GitHub, run)
	if err != nil {
		return err
	}
	if !approved {
		return printMerge(stdout, m, f.shown)
	}
	// The digest as given, never only the one just made: that is what was reviewed.
	if f.approve != m.digest() {
		return errors.New("what would be merged is not what was approved: the digest given is not that of the preview; look at the preview again, without --approve")
	}

	// Without this, writing to a closed pipe on stdout would kill the process,
	// and what was done would never be said.
	pipe := make(chan os.Signal, 1)
	signal.Notify(pipe, syscall.SIGPIPE)
	defer signal.Stop(pipe)

	// A context of its own, so that the reads' time cannot cut a write short.
	wctx, wcancel := context.WithTimeout(ctx, mergeTimeout)
	defer wcancel()
	if err := f.mergeOnGitHub(wctx, local, m); err != nil {
		return err
	}
	return f.finishMerge(ctx, wctx, local, m, stdout)
}

// readMerge checks that the run can be merged, and returns what that would do.
// It only reads.
func (f *developFlags) readMerge(ctx context.Context, local *repo.Repo, dir, name string, run develop.Report) (merging, error) {
	m := merging{name: name, commit: run.Commit, base: run.Plan.Base}
	branch := run.Worktree.Branch
	// The name and the commit go into requests.
	if !repo.ValidBranch(branch) {
		return m, fmt.Errorf("invalid branch name %q", branch)
	}
	if !fullCommit.MatchString(m.commit) {
		return m, fmt.Errorf("the run's commit %q is not a full SHA", m.commit)
	}

	// Before the base: a merge moves it, and that would be the wrong thing to say.
	found, err := readPull(ctx, local, name, branch)
	if err != nil {
		return m, err
	}
	if found != nil {
		if m.pull, err = readPullRecord(ctx, local, name, found.Number, found.URL); err != nil {
			return m, err
		}
		if m.pull.Merged != nil && *m.pull.Merged {
			return m, fmt.Errorf("pull request %s is merged already: run `git pull --ff-only` in the checkout and `%s`",
				m.pull.URL, f.command("cleanup", run.RunID))
		}
	}
	if m.branch, err = baseStill(ctx, local, name, m.base); err != nil {
		return m, err
	}
	if m.pull == nil {
		return m, fmt.Errorf("GitHub has no pull request for branch %s: publish the run first with `%s`", branch, f.command("publish", run.RunID))
	}
	proposal := publish.Proposal{Repo: name, Issue: run.Plan.Issue, BaseBranch: m.branch, Branch: branch, Commit: m.commit}
	if err := usable(&m.pull.pullRequest, proposal); err != nil {
		return m, err
	}
	switch {
	case m.pull.Mergeable == nil:
		return m, fmt.Errorf("GitHub is still working out whether pull request %s can be merged: try again shortly", m.pull.URL)
	case !*m.pull.Mergeable:
		return m, fmt.Errorf("GitHub says that pull request %s is not mergeable", m.pull.URL)
	}
	if m.passed, err = passedChecks(ctx, local, name, m.commit); err != nil {
		return m, err
	}

	var allowed struct {
		Merge  bool `json:"allow_merge_commit"`
		Squash bool `json:"allow_squash_merge"`
	}
	if err := readGitHub(ctx, local, "repos/"+name, &allowed); err != nil {
		return m, err
	}
	switch {
	case allowed.Merge:
		m.method = "merge"
	case allowed.Squash:
		m.method = "squash"
	default:
		return m, fmt.Errorf("%s allows neither a merge commit nor a squash: merge pull request %s by hand", name, m.pull.URL)
	}

	m.plan, err = planCleanup(ctx, local.Root, dir, run, m.branch, m.commit, m.pull.Number)
	return m, err
}

// passedChecks returns how many checks GitHub reports of the commit sha, and
// fails unless all of them passed.
func passedChecks(ctx context.Context, local *repo.Repo, name, sha string) (int, error) {
	var runs struct {
		Total *int `json:"total_count"`
		Runs  []struct {
			Name       string `json:"name"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
		} `json:"check_runs"`
	}
	commit := "repos/" + name + "/commits/" + sha
	if err := readGitHub(ctx, local, commit+"/check-runs?per_page=100", &runs); err != nil {
		return 0, err
	}
	if runs.Total == nil || runs.Runs == nil {
		return 0, errors.New("GitHub returned an unexpected reply about the check runs")
	}
	for _, c := range runs.Runs {
		switch {
		case c.Status != "completed":
			return 0, fmt.Errorf("check %q is not finished (its status is %q)", c.Name, c.Status)
		case c.Conclusion != "success" && c.Conclusion != "neutral" && c.Conclusion != "skipped":
			return 0, fmt.Errorf("check %q did not pass (its conclusion is %q)", c.Name, c.Conclusion)
		}
	}
	if *runs.Total > len(runs.Runs) {
		return 0, fmt.Errorf("GitHub has %d check runs of the commit, but returned only %d: merge by hand", *runs.Total, len(runs.Runs))
	}

	statuses, err := passedStatuses(ctx, local, commit)
	if err != nil {
		return 0, err
	}
	return len(runs.Runs) + statuses, nil
}

// passedStatuses is passedChecks for the statuses of the commit at the path
// commit. The combined state covers all of them, but they come in pages: the one
// to name may be on a later page.
func passedStatuses(ctx context.Context, local *repo.Repo, commit string) (int, error) {
	seen := 0
	for page := 1; ; page++ {
		var status struct {
			State    string `json:"state"`
			Total    *int   `json:"total_count"`
			Statuses []struct {
				Context string `json:"context"`
				State   string `json:"state"`
			} `json:"statuses"`
		}
		if err := readGitHub(ctx, local, fmt.Sprintf("%s/status?per_page=100&page=%d", commit, page), &status); err != nil {
			return 0, err
		}
		if status.Total == nil || status.Statuses == nil {
			return 0, errors.New("GitHub returned an unexpected reply about the commit status")
		}
		// Without statuses the state is "pending".
		if status.State == "success" || (*status.Total == 0 && len(status.Statuses) == 0 && seen == 0) {
			return *status.Total, nil
		}
		for _, s := range status.Statuses {
			if s.State != "success" {
				return 0, fmt.Errorf("check %q did not pass (its state is %q)", s.Context, s.State)
			}
		}
		seen += len(status.Statuses)
		if len(status.Statuses) == 0 || seen >= *status.Total {
			return 0, fmt.Errorf("the commit's combined status is %q, not success", status.State)
		}
	}
}

// mergeOnGitHub marks the pull request ready, if it is a draft, and merges it.
// It succeeds only if GitHub then says that it is merged, with the reviewed
// commit as its head.
func (f *developFlags) mergeOnGitHub(ctx context.Context, local *repo.Repo, m merging) error {
	url := m.pull.URL
	if m.pull.Draft {
		if err := local.MarkReady(ctx, m.name, m.pull.Number); err != nil {
			return fmt.Errorf("mark pull request %s ready: %w; it is not merged, and may now be marked ready", url, err)
		}
	}
	// One attempt. A failed answer can follow a successful merge: look.
	mergeErr := local.MergePull(ctx, m.name, m.pull.Number, m.method, m.commit)
	// Not cut short with the merge, so that it is still said what happened.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resolveTimeout)
	defer cancel()
	now, err := readPullRecord(rctx, local, m.name, m.pull.Number, url)
	switch {
	case err != nil:
		return fmt.Errorf("it is not known whether pull request %s was merged: %w; look at it on GitHub before anything else",
			url, errors.Join(mergeErr, err))
	case now.Merged == nil || !*now.Merged:
		err = fmt.Errorf("pull request %s is not merged, and may now be marked ready", url)
		if mergeErr != nil {
			err = fmt.Errorf("%w: %w", err, mergeErr)
		}
		return err
	case now.Head.SHA != m.commit:
		// Someone else had a part in it: the cleanup could remove work that was
		// not merged.
		err = fmt.Errorf("pull request %s is merged, but GitHub gives %q as its head, not the reviewed commit %s; "+
			"nothing was pulled or removed; look at the pull request on GitHub first, then finish with "+
			"`git pull --ff-only origin %s` in %q and `%s`",
			url, now.Head.SHA, m.commit, m.branch, local.Root, f.command("cleanup", m.plan.RunID))
		if mergeErr != nil {
			err = fmt.Errorf("%w; the merge request failed: %w", err, mergeErr)
		}
		return err
	}
	return nil
}

// finishMerge updates the checkout, removes what the plan holds and says what was
// done, after the merge. Every error says that the pull request is merged.
func (f *developFlags) finishMerge(ctx, pullCtx context.Context, local *repo.Repo, m merging, stdout io.Writer) error {
	var b strings.Builder
	fmt.Fprintf(&b, "Merged:       #%d %q (%s), commit %s into %q\n", m.pull.Number, m.pull.URL, m.method, m.commit, m.branch)

	var problems []error
	// The remote and branch are named: the branch may have no upstream, or
	// another one. m.branch is a ValidBranch, so it needs no quoting.
	pull := "`git pull --ff-only origin " + m.branch + "` in " + strconv.Quote(local.Root)
	on, err := local.CurrentBranch(pullCtx)
	switch {
	case err == nil && on != m.branch:
		fmt.Fprintf(&b, "Checkout:     not touched, as it is not on %q\n", m.branch)
	default:
		if err == nil {
			err = local.PullFastForward(pullCtx, m.branch)
		}
		if err != nil {
			b.WriteString("Checkout:     NOT updated\n")
			problems = append(problems, fmt.Errorf("the checkout was not updated: %w; finish with %s", err, pull))
		} else {
			b.WriteString("Checkout:     updated with git pull --ff-only\n")
		}
	}

	if err := m.plan.Remove(ctx); err != nil {
		problems = append(problems, fmt.Errorf("the cleanup was not finished: %w; finish with `%s`", err, f.command("cleanup", m.plan.RunID)))
	} else if !m.plan.Empty() {
		writeRemoved(&b, m.plan)
		b.WriteString("\nThe journal's record stays.\n")
	}

	if _, err := io.WriteString(stdout, b.String()); err != nil {
		problems = append(problems, fmt.Errorf("what was done could not be printed: %w; `%s` shows what is left", err, f.command("cleanup", m.plan.RunID)))
	}
	if len(problems) > 0 {
		return fmt.Errorf("pull request %s is merged, but %w", m.pull.URL, errors.Join(problems...))
	}
	return nil
}

// command is the develop command of this name for the run, as to be typed.
func (f *developFlags) command(name, runID string) string {
	command := "agency develop " + name + " " + runID
	if f.journalDir != "" {
		dir, err := f.journalPath()
		if err != nil {
			dir = f.journalDir
		}
		command += " --journal '" + strings.ReplaceAll(dir, "'", `'\''`) + "'"
	}
	return command
}

// printMerge prints what would be merged. What comes from GitHub is quoted.
func printMerge(w io.Writer, m merging, shown *string) error {
	var b strings.Builder
	draft, checks := "no", "none reported"
	if m.pull.Draft {
		draft = "yes, it will be marked ready"
	}
	if m.passed > 0 {
		checks = fmt.Sprintf("%d passed", m.passed)
	}
	fmt.Fprintf(&b, "Repository:   %q\nRun:          %s\nPull request: #%d %q\n              %q\nDraft:        %s\n",
		m.plan.Repo, m.plan.RunID, m.pull.Number, m.pull.Title, m.pull.URL, draft)
	fmt.Fprintf(&b, "Commit:       %s\nBase:         %q at %s\nMethod:       %s\nChecks:       %s\n",
		m.commit, m.branch, m.base, m.method, checks)
	writeCleanupItems(&b, m.plan)
	if m.plan.Empty() {
		b.WriteString("Nothing is left to remove.\n")
	}
	d := m.digest()
	fmt.Fprintf(&b, "\nRead the pull request before you merge it.\n\nDigest: %s\n\n", d)
	endPreview(&b, shown, "Nothing was changed. To merge exactly this", d)
	_, err := io.WriteString(w, b.String())
	return err
}
