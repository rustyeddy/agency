//go:build unix

package develop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rustyeddy/agency/internal/llm"
)

// A flag in the index must not hide a change from git status.
func TestDeliverIndexFlagsHideNothing(t *testing.T) {
	for _, flag := range []string{"--assume-unchanged", "--skip-worktree"} {
		t.Run("check"+flag, func(t *testing.T) {
			r := newRig(t)
			r.opts.Checks = []Check{check("sh", "-c", "git update-index "+flag+" summary.txt && echo changed > summary.txt")}
			report, err := r.deliver(t, context.Background())
			want(t, report, err, OutcomeFailed, "files differ")
			if len(r.inputs) != 0 {
				t.Error("the reviewer was called")
			}
		})
		t.Run("reviewer"+flag, func(t *testing.T) {
			r := newRig(t)
			r.reviews = []func(ReviewInput) string{func(in ReviewInput) string {
				gitT(t, r.dir, "update-index", flag, "summary.txt")
				writes("summary.txt", "changed\n")(t, r.dir)
				return approval(in.Commit)
			}}
			report, err := r.deliver(t, context.Background())
			want(t, report, err, OutcomeFailed, "files differ")
		})
	}
}

// One check changes a file and the next passes because of it and puts it back.
func TestDeliverChangeBetweenChecks(t *testing.T) {
	r := newRig(t)
	runs := filepath.Join(t.TempDir(), "runs")
	r.opts.Checks = []Check{
		check("sh", "-c", "echo first >> '"+runs+"'; echo two > summary.txt"),
		check("sh", "-c", "echo second >> '"+runs+"'; grep -q two summary.txt && echo one > summary.txt"),
	}
	report, err := r.deliver(t, context.Background())
	want(t, report, err, OutcomeFailed, `echo first`)
	want(t, report, err, OutcomeFailed, "files differ")
	if len(r.inputs) != 0 || len(report.Rounds[0].Checks) != 1 || read(t, runs) != "first\n" {
		t.Errorf("%d reviews, checks %+v, ran %q", len(r.inputs), report.Rounds[0].Checks, read(t, runs))
	}
}

func TestDeliverCommittedBytes(t *testing.T) {
	// The coder's files are converted on the way into the commit.
	r := newRig(t)
	r.steps = []step{writes(".gitattributes", "summary.txt text eol=crlf\n", "summary.txt", "one\r\n")}
	report, err := r.deliver(t, context.Background())
	want(t, report, err, OutcomeFailed, `"summary.txt"`)
	want(t, report, err, OutcomeFailed, "does not hold the bytes")
	if len(r.inputs) != 0 || report.Rounds[0].Checks != nil {
		t.Errorf("round = %+v", report.Rounds[0])
	}

	// What git status is configured not to see, after the commit.
	for name, tt := range map[string]struct {
		coder  step
		script string
		file   string
	}{
		"executable bit": {writes("summary.txt", "one\n"),
			"git config core.filemode false && chmod +x summary.txt", "summary.txt"},
		"symlink": {func(t *testing.T, dir string) {
			if err := os.Symlink("doc.txt", filepath.Join(dir, "a link")); err != nil {
				t.Fatal(err)
			}
		}, "git config core.symlinks false && rm 'a link' && printf doc.txt > 'a link'", "a link"},
		"deleted": {func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, "doc.txt")); err != nil {
				t.Fatal(err)
			}
			writes(".gitignore", "doc.txt\n")(t, dir)
		}, "echo back > doc.txt", "doc.txt"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.steps = []step{tt.coder}
			r.opts.Checks = []Check{check("sh", "-c", tt.script)}
			report, err := r.deliver(t, context.Background())
			want(t, report, err, OutcomeFailed, "does not hold the bytes")
			want(t, report, err, OutcomeFailed, `"`+tt.file+`"`)
		})
	}
}

// Changes of every kind that are held as committed are accepted.
func TestDeliverCommittedBytesAccepted(t *testing.T) {
	r := newRig(t)
	r.steps = []step{func(t *testing.T, dir string) {
		if err := os.Remove(filepath.Join(dir, "doc.txt")); err != nil {
			t.Fatal(err)
		}
		writes("doc.txt/inside", "a directory now\n", "a name\nwith newline", "x\r\n", "run me.sh", "#!/bin/sh\n", "empty", "")(t, dir)
		if err := os.Chmod(filepath.Join(dir, "run me.sh"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("no such target", filepath.Join(dir, "dangling")); err != nil {
			t.Fatal(err)
		}
	}}
	report, err := r.deliver(t, context.Background())
	want(t, report, err, OutcomeApproved, "")
}

func TestDeliverRefusesPartialClone(t *testing.T) {
	r := newRig(t)
	gitT(t, r.checkout, "config", "remote.origin.promisor", "true")
	refs := branches(t, r.checkout)
	report, err := r.deliver(t, context.Background())
	want(t, report, err, OutcomeFailed, "partial clone")
	if _, err := os.Lstat(r.dir); !errors.Is(err, os.ErrNotExist) || report.Worktree.Path != "" || len(r.tasks) != 0 {
		t.Errorf("worktree %+v, %d coder calls, %v", report.Worktree, len(r.tasks), err)
	}
	if got := branches(t, r.checkout); got != refs {
		t.Errorf("branches = %s", got)
	}
}

func TestNestedStopsWithContext(t *testing.T) {
	tr := &tree{wt: Worktree{Path: t.TempDir()}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := tr.nested(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
}

// A check leaves HEAD so that reading it never returns.
func TestRunChecksBoundsReadingHead(t *testing.T) {
	r := newRig(t)
	wt, err := CreateWorktree(context.Background(), r.checkout, r.base, "topic/x", r.dir)
	if err != nil {
		t.Fatal(err)
	}
	head := filepath.Join(gitT(t, wt.Path, "rev-parse", "--absolute-git-dir"), "HEAD")
	old := headTimeout
	headTimeout = 500 * time.Millisecond
	t.Cleanup(func() { headTimeout = old })
	done := make(chan error, 1)
	go func() {
		_, err := RunChecks(context.Background(), wt.Path,
			[]Check{check("sh", "-c", "rm '"+head+"' && mkfifo '"+head+"'")}, CheckOptions{Host: true})
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("the check passed")
		}
	case <-time.After(20 * time.Second):
		// Let the blocked git finish.
		if f, err := os.OpenFile(head, os.O_WRONLY, 0); err == nil {
			f.Close()
		}
		t.Fatal("reading HEAD has no time limit")
	}
}

// The context ends after the last step of an approved run.
func TestDeliverContextEndsBeforeApproval(t *testing.T) {
	old := beforeApproval
	t.Cleanup(func() { beforeApproval = old })
	for _, outcome := range []Outcome{OutcomeInterrupted, OutcomeLimit} {
		t.Run(string(outcome), func(t *testing.T) {
			r := newRig(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			beforeApproval = cancel
			if outcome == OutcomeLimit {
				r.opts.Timeout = 3 * time.Second
				beforeApproval = func() { time.Sleep(r.opts.Timeout) }
			}
			report, err := r.deliver(t, ctx)
			want(t, report, err, outcome, "")
			if report.Commit != "" || len(r.inputs) != 1 {
				t.Errorf("commit %q, %d reviews", report.Commit, len(r.inputs))
			}
		})
	}
}

// A plan limit that Codex reports as an error item.
func TestDeliverCodexErrorItemQuota(t *testing.T) {
	bin := script(t, `case "$1" in
login) echo "Logged in using ChatGPT";;
exec) cat >/dev/null; echo '{"type":"item.completed","item":{"type":"error","message":"usage limit reached"}}'
echo '{"type":"item.completed","item":{"type":"agent_message","text":"ANSWER"}}'
echo '{"type":"turn.completed"}';;
esac`)
	r := newRig(t)
	r.reviewer = CodexReviewer{Path: bin, Getenv: func(k string) string { return map[string]string{"PATH": "/usr/bin:/bin"}[k] }}
	report, err := r.deliver(t, context.Background())
	want(t, report, err, OutcomeLimit, "usage limit")
	if !errors.Is(err, llm.ErrQuota) {
		t.Errorf("err = %v", err)
	}
}
