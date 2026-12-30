//go:build unix

package delivery

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/llm"
	"github.com/rustyeddy/agency/workflows/sdlc"
)

// admitRig is a checkout, an approved plan and fake models that approve.
type admitRig struct {
	t                          *testing.T
	checkout, journalDir, path string
	plan                       develop.Plan
	approval                   develop.Approval
	j                          *journal.Files
	calls                      int // Of the coder.
}

func newAdmitRig(t *testing.T) *admitRig {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := &admitRig{t: t, checkout: t.TempDir(), journalDir: t.TempDir(), path: filepath.Join(parent, "wt")}
	r.git("init", "-q", "-b", "main")
	r.git("remote", "add", "origin", "https://github.com/acme/tiny.git")
	if err := os.WriteFile(filepath.Join(r.checkout, "doc.txt"), []byte("first\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r.git("add", "-A")
	r.git("-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "base")
	r.plan = develop.Plan{Repo: "acme/tiny", Issue: 7, Base: r.git("rev-parse", "HEAD"), Body: "Add a summary."}
	r.approval = develop.Approval{PlanDigest: r.plan.Digest(), Approver: "someone", ApprovedAt: time.Unix(0, 0)}
	if r.j, err = journal.Open(r.journalDir); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *admitRig) git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = r.checkout
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("%v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r *admitRig) agents() (develop.Coder, develop.Reviewer) {
	return develop.FakeCoder{Func: func(_ context.Context, dir string, _ develop.Task) (develop.Result, error) {
			r.calls++
			return develop.Result{Summary: "done", Billing: llm.BillingPlan}, os.WriteFile(filepath.Join(dir, "summary.txt"), []byte("one\n"), 0o644)
		}}, develop.FakeReviewer{Func: func(_ context.Context, in develop.ReviewInput) (develop.ReviewResult, error) {
			return develop.ReviewResult{Billing: llm.BillingPlan, Answer: `{"verdict":"APPROVE","commit":"` + in.Commit + `","findings":[]}`}, nil
		}}
}

// crashHost does act and ends before anything of it is recorded.
type crashHost struct{ act func(context.Context) error }

func (h crashHost) Create(ctx context.Context, _ sdlc.AdmissionPins) (sdlc.AdmissionResult, error) {
	if err := h.act(ctx); err != nil {
		return sdlc.AdmissionResult{}, err
	}
	return sdlc.AdmissionResult{}, errors.New("crashed")
}

func (h crashHost) Look(context.Context, sdlc.AdmissionPins) (*sdlc.AdmissionResult, error) {
	return nil, errors.New("not to be looked at")
}

// interrupted starts a run whose admission does act and then crashes.
func (r *admitRig) interrupted(act func(context.Context, develop.Admission) error) develop.Report {
	r.t.Helper()
	coder, reviewer := r.agents()
	report, err := develop.Deliver(context.Background(), r.checkout, r.plan, r.approval, coder, reviewer, develop.DeliverOptions{
		Dir: r.path, Journal: r.j, Checks: []develop.Check{{Argv: []string{"true"}}}, CheckOptions: develop.CheckOptions{Host: true},
		Rounds: roundRunner{r.journalDir},
		Admit: func(ctx context.Context, a develop.Admission) error {
			return requestAdmission(ctx, r.journalDir, admissionPins(a),
				crashHost{func(ctx context.Context) error { return act(ctx, a) }})
		},
	})
	if err == nil || report.Outcome != develop.OutcomeStopped || !strings.Contains(err.Error(), "crashed") || r.calls != 0 {
		r.t.Fatalf("%s, %d calls: %v", report.Outcome, r.calls, err)
	}
	return report
}

func (r *admitRig) recover(runID string) (develop.Report, error) {
	coder, reviewer := r.agents()
	return develop.DeliverAdmitted(context.Background(), r.checkout, runID, coder, reviewer, develop.ResumeOptions{
		Journal: r.j,
		Rounds:  roundRunner{r.journalDir},
		Admit: func(ctx context.Context, a develop.Admission) error {
			return Admit(ctx, r.journalDir, a)
		},
	})
}

// completes recovers first and checks that it is the same run that completes.
func (r *admitRig) completes(first develop.Report) {
	r.t.Helper()
	got, err := r.recover(first.RunID)
	if err != nil || got.Outcome != develop.OutcomeApproved {
		r.t.Fatalf("%s: %v", got.Outcome, err)
	}
	if got.RunID != first.RunID || got.Worktree.Path != r.path || got.Worktree.Branch != r.plan.Branch() || len(got.Sessions) != 1 {
		r.t.Errorf("%+v", got)
	}
	if n := strings.Count(r.git("worktree", "list", "--porcelain"), "worktree "); n != 2 {
		r.t.Errorf("%d worktrees", n)
	}
}

func TestRecoverBeforeCreation(t *testing.T) {
	r := newAdmitRig(t)
	first := r.interrupted(func(context.Context, develop.Admission) error { return nil })
	if _, err := os.Lstat(r.path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	r.completes(first)
}

// A directory inside the checkout recovers a run that is pinned to its root.
func TestRecoverFromSubdirectory(t *testing.T) {
	r := newAdmitRig(t)
	first := r.interrupted(func(context.Context, develop.Admission) error { return nil })
	sub := filepath.Join(r.checkout, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	r.checkout = sub
	r.completes(first)
}

func TestRecoverAfterCreation(t *testing.T) {
	r := newAdmitRig(t)
	first := r.interrupted(func(ctx context.Context, a develop.Admission) error {
		_, err := a.Create(ctx)
		return err
	})
	if first.Worktree.Path != r.path {
		t.Errorf("worktree %+v", first.Worktree)
	}
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	log := filepath.Join(bin, "log")
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\necho \"$*\" >>'"+log+"'\nexec '"+real+"' \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	r.completes(first)
	data, err := os.ReadFile(log)
	if err != nil || len(data) == 0 || strings.Contains(string(data), "worktree add") {
		t.Errorf("%v:\n%s", err, data)
	}
}

func TestRecoverUncertain(t *testing.T) {
	for name, act := range map[string]func(*admitRig, context.Context, develop.Admission) error{
		"unmarked": func(r *admitRig, ctx context.Context, a develop.Admission) error {
			if _, err := a.Create(ctx); err != nil {
				return err
			}
			data, err := os.ReadFile(filepath.Join(a.Path, ".git"))
			if err != nil {
				return err
			}
			return os.Remove(filepath.Join(strings.TrimSpace(strings.TrimPrefix(string(data), "gitdir: ")), "agency-owner"))
		},
		"partial": func(r *admitRig, _ context.Context, a develop.Admission) error {
			r.git("worktree", "add", "--no-checkout", "-b", a.Branch, a.Path, a.Plan.Base)
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newAdmitRig(t)
			first := r.interrupted(func(ctx context.Context, a develop.Admission) error { return act(r, ctx, a) })
			artifacts := func() string {
				entries, err := os.ReadDir(r.path)
				if err != nil {
					t.Fatal(err)
				}
				out := r.git("for-each-ref", "refs/heads") + r.git("worktree", "list", "--porcelain")
				for _, e := range entries {
					out += " " + e.Name()
				}
				return out
			}
			before := artifacts()
			got, err := r.recover(first.RunID)
			if err == nil || got.Outcome != develop.OutcomeStopped || !strings.Contains(err.Error(), r.path) ||
				!strings.Contains(err.Error(), r.plan.Branch()) {
				t.Fatalf("%s: %v", got.Outcome, err)
			}
			if after := artifacts(); after != before || r.calls != 0 {
				t.Errorf("%d calls; artifacts:\n%s\nwere:\n%s", r.calls, after, before)
			}
		})
	}
}
