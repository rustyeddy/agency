//go:build unix

package develop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newAdmission(t *testing.T) Admission {
	t.Helper()
	checkout, base := newCheckout(t)
	root, err := filepath.EvalSymlinks(checkout)
	if err != nil {
		t.Fatal(err)
	}
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	plan := planFor(base)
	return Admission{RunID: "run", Plan: plan, Approval: approve(plan), Checkout: root, Branch: plan.Branch(),
		Path: filepath.Join(parent, "wt"), Token: "token-1"}
}

// left is everything a look must not change.
func (a Admission) left(t *testing.T) string {
	t.Helper()
	return strings.Join([]string{branches(t, a.Checkout), worktrees(t, a.Checkout), listing(t, a.Path), snapshot(t, a.Path)}, "\n")
}

func created(t *testing.T, a Admission) {
	t.Helper()
	if refused, err := a.Create(context.Background()); refused || err != nil {
		t.Fatal(refused, err)
	}
}

func markerOf(t *testing.T, a Admission) string {
	t.Helper()
	_, admin, err := identity(a.Path)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(admin, markFile)
}

func TestAdmissionCreateAndLook(t *testing.T) {
	a := newAdmission(t)
	if ok, err := a.Look(context.Background()); ok || err != nil {
		t.Fatal(ok, err)
	}
	created(t, a)
	before := a.left(t)
	if ok, err := a.Look(context.Background()); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if after := a.left(t); after != before {
		t.Errorf("Look changed:\n%s\nwas:\n%s", after, before)
	}
}

func TestAdmissionLookUncertain(t *testing.T) {
	for name, setup := range map[string]func(*testing.T, Admission){
		"no marker": func(t *testing.T, a Admission) {
			created(t, a)
			if err := os.Remove(markerOf(t, a)); err != nil {
				t.Fatal(err)
			}
		},
		"another marker": func(t *testing.T, a Admission) {
			created(t, a)
			write(t, markerOf(t, a), "token-2", 0o600)
		},
		"only the branch": func(t *testing.T, a Admission) {
			gitT(t, a.Checkout, "branch", a.Branch, a.Plan.Base)
		},
		"only the directory": func(t *testing.T, a Admission) {
			if err := os.Mkdir(a.Path, 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"incomplete checkout": func(t *testing.T, a Admission) {
			gitT(t, a.Checkout, "worktree", "add", "--no-checkout", "-b", a.Branch, a.Path, a.Plan.Base)
			if err := own(a.Path, a.Token); err != nil {
				t.Fatal(err)
			}
		},
		"modified file": func(t *testing.T, a Admission) {
			created(t, a)
			write(t, filepath.Join(a.Path, "doc.txt"), "changed\n", 0o644)
		},
		"moved branch": func(t *testing.T, a Admission) {
			created(t, a)
			gitT(t, a.Path, "commit", "-q", "--allow-empty", "-m", "more")
		},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAdmission(t)
			setup(t, a)
			before := a.left(t)
			ok, err := a.Look(context.Background())
			if ok || err == nil || !strings.Contains(err.Error(), a.Path) || !strings.Contains(err.Error(), a.Branch) {
				t.Fatal(ok, err)
			}
			if after := a.left(t); after != before {
				t.Errorf("Look changed:\n%s\nwas:\n%s", after, before)
			}
		})
	}
}

func TestAdmissionCreateRefuses(t *testing.T) {
	for name, setup := range map[string]func(*testing.T, *Admission){
		"bad approval": func(_ *testing.T, a *Admission) { a.Approval.PlanDigest = strings.Repeat("0", 64) },
		"another base": func(t *testing.T, a *Admission) {
			gitT(t, a.Checkout, "commit", "-q", "--allow-empty", "-m", "more")
			a.Plan.Base = gitT(t, a.Checkout, "rev-parse", "HEAD")
			a.Branch = a.Plan.Branch()
		},
		"base that is a tag": func(t *testing.T, a *Admission) {
			gitT(t, a.Checkout, "tag", "-a", "-m", "v", "v1")
			a.Plan.Base = gitT(t, a.Checkout, "rev-parse", "v1")
			a.Approval, a.Branch = approve(a.Plan), a.Plan.Branch()
		},
		"another branch": func(_ *testing.T, a *Admission) { a.Branch = "agency/other" },
		"existing branch": func(t *testing.T, a *Admission) {
			gitT(t, a.Checkout, "branch", a.Branch, a.Plan.Base)
		},
		"existing directory": func(t *testing.T, a *Admission) {
			if err := os.Mkdir(a.Path, 0o755); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAdmission(t)
			setup(t, &a)
			before := a.left(t)
			refused, err := a.Create(context.Background())
			if !refused || err == nil {
				t.Fatal(refused, err)
			}
			if after := a.left(t); after != before {
				t.Errorf("Create wrote:\n%s\nwas:\n%s", after, before)
			}
		})
	}
}

func TestDeliverAdmit(t *testing.T) {
	for name, tc := range map[string]struct {
		admit func(context.Context, Admission) error
		want  string
	}{
		"failed":      {func(context.Context, Admission) error { return errors.New("no admission") }, "no admission"},
		"not created": {func(context.Context, Admission) error { return nil }, "is not there"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.opts.Admit = tc.admit
			report, err := r.deliver(t, context.Background())
			want(t, report, err, OutcomeStopped, tc.want)
			if len(r.tasks) != 0 || report.Worktree.Path != "" {
				t.Errorf("%d coder calls, worktree %+v", len(r.tasks), report.Worktree)
			}
		})
	}
	t.Run("created", func(t *testing.T) {
		r := newRig(t)
		dir, err := filepath.EvalSymlinks(filepath.Dir(r.dir))
		if err != nil {
			t.Fatal(err)
		}
		r.dir = filepath.Join(dir, filepath.Base(r.dir))
		r.opts.Dir = r.dir
		r.opts.Admit = func(ctx context.Context, a Admission) error {
			_, err := a.Create(ctx)
			return err
		}
		report, err := r.deliver(t, context.Background())
		want(t, report, err, OutcomeApproved, "")
		if report.Worktree.Path != r.dir {
			t.Errorf("worktree %+v", report.Worktree)
		}
	})
}
