//go:build unix

package delivery_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rustyeddy/agency/internal/delivery"
	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/llm"
)

// rig is a checkout of acme/tiny with an issue on a fake GitHub that has no
// branch and no pull request, a plan, and fake models that approve.
type rig struct {
	delivery.Service
	req   delivery.StartRequest
	state string // The state directory; it does not exist yet.
}

func newRig(t *testing.T) rig {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	checkout, bin, dir := t.TempDir(), t.TempDir(), t.TempDir()
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = checkout
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	git("init", "-q", "-b", "main")
	git("remote", "add", "origin", "https://github.com/acme/tiny.git")
	write(filepath.Join(checkout, ".agency.json"), `{"version":1,"default_branch":"main","checks":["true"]}`)
	git("add", "-A")
	git("-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "base")
	git("update-ref", "refs/remotes/origin/main", "HEAD")

	write(filepath.Join(bin, "gh"), `#!/bin/sh
case "$4" in
*/matching-refs/*|*/pulls\?*) echo '[]' ;;
*/issues/*/comments\?*) echo '[]' ;;
*/issues/*) echo '{"number":7,"state":"open","title":"Sum up","html_url":"https://github.com/acme/tiny/issues/7"}' ;;
*/git/ref/*) echo '{"ref":"refs/heads/main","object":{"sha":"`+git("rev-parse", "HEAD")+`"}}' ;;
*) echo '{"default_branch":"main"}' ;;
esac
`)
	write(filepath.Join(dir, "plan.md"), "Add a summary.\n")
	write(filepath.Join(dir, "repos.json"), `{"version":1,"repos":[{"shortcut":"tiny","github":"acme/tiny","checkout":"`+checkout+`","trust_host_checks":true},
		{"shortcut":"other","github":"acme/other","checkout":"`+bin+`"}]}`)
	r := rig{state: filepath.Join(dir, "state")}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AGENCY_REPOS", filepath.Join(dir, "repos.json"))
	t.Setenv("XDG_STATE_HOME", r.state)
	r.req = delivery.StartRequest{Target: "tiny 7", PlanFile: filepath.Join(dir, "plan.md"), HostChecks: true}
	r.PushURL = func(string) string {
		t.Error("something was pushed")
		return filepath.Join(dir, "nowhere")
	}
	r.Agents = func(string, string) (develop.Coder, develop.Reviewer) {
		return develop.FakeCoder{Func: func(_ context.Context, dir string, _ develop.Task) (develop.Result, error) {
				return develop.Result{Summary: "done", Billing: llm.BillingPlan}, os.WriteFile(filepath.Join(dir, "summary.txt"), []byte("one\n"), 0o644)
			}}, develop.FakeReviewer{Func: func(_ context.Context, in develop.ReviewInput) (develop.ReviewResult, error) {
				return develop.ReviewResult{Billing: llm.BillingPlan, Answer: `{"verdict":"APPROVE","commit":"` + in.Commit + `","findings":[]}`}, nil
			}}
	}
	return r
}

func (r rig) nothingWritten(t *testing.T) {
	t.Helper()
	if _, err := os.Lstat(r.state); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the state directory exists: %v", err)
	}
}

// Only the digest of the plan starts it, and only that of the proposal
// publishes the run.
func TestApplyNeedsTheDigest(t *testing.T) {
	r, ctx := newRig(t), context.Background()
	var begun []delivery.Begun
	r.req.Begun = func(b delivery.Begun) { begun = append(begun, b) }

	plan, err := r.PlanStart(ctx, r.req)
	if err != nil {
		t.Fatal(err)
	}
	for _, digest := range []string{"", strings.Repeat("0", 64)} {
		if report, err := r.ApplyStart(ctx, r.req, digest, "someone"); !errors.Is(err, delivery.ErrNotApproved) || report.RunID != "" {
			t.Errorf("digest %q: run %q, %v", digest, report.RunID, err)
		}
	}
	r.nothingWritten(t)
	if len(begun) != 0 {
		t.Fatalf("begun: %v", begun)
	}

	run, err := r.ApplyStart(ctx, r.req, plan.Plan.Digest(), "someone")
	if err != nil || run.Outcome != develop.OutcomeApproved {
		t.Fatalf("%s: %v", run.Outcome, err)
	}
	if len(begun) != 1 || begun[0].Worktree != run.Worktree.Path || begun[0].Journal != filepath.Join(r.state, "agency", "journal") {
		t.Errorf("begun: %v", begun)
	}
	if got, err := r.Show(run.RunID); err != nil || got.Commit != run.Commit {
		t.Errorf("show: %s, %v", got.Commit, err)
	}
	if got, err := r.RunsOf("tiny 7"); err != nil || len(got.Runs) != 1 || got.Runs[0].ID != run.RunID || got.Repo != "acme/tiny" || got.Issue != 7 {
		t.Errorf("runs of the issue: %+v, %v", got, err)
	}
	if got, err := r.RunsOf("tiny 8"); err != nil || len(got.Runs) != 0 {
		t.Errorf("runs of another issue: %+v, %v", got, err)
	}

	if p, err := r.PlanPublish(ctx, run.RunID); err != nil || p.Proposal.Commit != run.Commit {
		t.Errorf("publish: %+v, %v", p, err)
	}
	// The start's digest does not approve the publish.
	if _, err := r.ApplyPublish(ctx, run.RunID, plan.Plan.Digest()); !errors.Is(err, delivery.ErrNotApproved) {
		t.Errorf("publish with another digest: %v", err)
	}
	var none *delivery.NoPullError
	if _, err := r.PlanMerge(ctx, run.RunID); !errors.As(err, &none) || none.Branch != run.Worktree.Branch {
		t.Errorf("merge without a pull request: %v", err)
	}

	var has *delivery.HasRunError
	_, err = r.PlanStart(ctx, r.req)
	if !errors.As(err, &has) || len(has.Runs) != 1 || has.Runs[0].ID != run.RunID {
		t.Fatalf("start again: %v", err)
	}
	if text := has.Error(); strings.Contains(text, "--") || strings.Contains(text, "agency develop") {
		t.Errorf("the error names a command: %s", text)
	}
}

func TestWithoutAJournal(t *testing.T) {
	r := newRig(t)
	if runs, err := r.Runs(); err != nil || len(runs) != 0 {
		t.Errorf("%v, %v", runs, err)
	}
	if _, err := r.Show("some-run"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("show: %v", err)
	}
	r.nothingWritten(t)
	// One that was named has to be there.
	r.JournalDir = filepath.Join(r.state, "named")
	if _, err := r.Runs(); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a named journal: %v", err)
	}
}

// The caller may have no flags, so the error names none.
func TestStartWithoutAPlan(t *testing.T) {
	r := newRig(t)
	req := r.req
	req.PlanFile = ""
	_, err := r.PlanStart(context.Background(), req)
	var none *delivery.NoPlanError
	if !errors.As(err, &none) || none.URL != "https://github.com/acme/tiny/issues/7" || strings.Contains(err.Error(), "--") {
		t.Errorf("%v", err)
	}
	r.nothingWritten(t)
}

func TestStartRefusals(t *testing.T) {
	r := newRig(t)
	t.Setenv("BAD_KEY", "a key")
	as := func(target any) func(error) bool { return func(err error) bool { return errors.As(err, target) } }
	is := func(target error) func(error) bool { return func(err error) bool { return errors.Is(err, target) } }
	for name, tc := range map[string]struct {
		change func(*delivery.StartRequest)
		want   func(error) bool
	}{
		"no cap":         {func(q *delivery.StartRequest) { q.Paid = &delivery.Paid{KeyEnv: "BAD_KEY"} }, is(delivery.ErrNoCap)},
		"a negative cap": {func(q *delivery.StartRequest) { q.Paid = &delivery.Paid{MaxUSD: -1, KeyEnv: "BAD_KEY"} }, is(delivery.ErrNoCap)},
		"no key":         {func(q *delivery.StartRequest) { q.Paid = &delivery.Paid{MaxUSD: 1, KeyEnv: "sk-secret"} }, is(delivery.ErrNoKey)},
		"a bad key":      {func(q *delivery.StartRequest) { q.Paid = &delivery.Paid{MaxUSD: 1, KeyEnv: "BAD_KEY"} }, as(new(*delivery.KeyError))},
		"no trust":       {func(q *delivery.StartRequest) { q.Target = "other 7" }, as(new(*delivery.NoTrustError))},
		"no place":       {func(q *delivery.StartRequest) { q.HostChecks = false }, as(new(*delivery.NoCheckPlaceError))},
	} {
		req := r.req
		tc.change(&req)
		_, err := r.PlanStart(context.Background(), req)
		if err == nil || !tc.want(err) {
			t.Errorf("%s: %v", name, err)
			continue
		}
		// The caller may have no flags, and the name may be a key.
		if text := err.Error(); strings.Contains(text, "--") || strings.Contains(text, "sk-secret") || strings.Contains(text, "a key") {
			t.Errorf("%s: %s", name, text)
		}
	}
	r.nothingWritten(t)
}
