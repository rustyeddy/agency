//go:build unix

package develop

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// newTrial makes a checkout with two commits that merge, and a trial of them.
func newTrial(t *testing.T) Trial {
	t.Helper()
	dir, base := newCheckout(t)
	side := func(name string) string {
		gitT(t, dir, "checkout", "-q", "--detach", base)
		write(t, filepath.Join(dir, name), name, 0o644)
		gitT(t, dir, "add", name)
		gitT(t, dir, "commit", "-q", "-m", name)
		return gitT(t, dir, "rev-parse", "HEAD")
	}
	return Trial{Checkout: dir, Tip: side("tip.txt"), Commit: side("commit.txt"), Dir: filepath.Join(t.TempDir(), "trial")}
}

func TestRunTrialRefusesWhatACheckLeft(t *testing.T) {
	gitlink := "160000," + strings.Repeat("a", 40) + ",sub"
	for name, c := range map[string]struct{ script, want string }{
		"a commit":             {"git -c user.name=t -c user.email=t@example.com -c commit.gpgSign=false commit -q --allow-empty -m x", "HEAD moved"},
		"another clean commit": {"git checkout -q --detach HEAD^", "HEAD moved"},
		"an untracked file":    {"touch left.txt", "left.txt"},
		"a staged gitlink":     {"git update-index --add --cacheinfo " + gitlink + " && mkdir sub", "sub"},
	} {
		t.Run(name, func(t *testing.T) {
			trial := newTrial(t)
			before := worktrees(t, trial.Checkout)
			var ended []bool
			_, results, err := RunTrial(context.Background(), trial, []Check{{Argv: []string{"sh", "-c", c.script}}},
				CheckOptions{Host: true}, func(e Event) {
					if e, ok := e.(StageEnded); ok {
						ended = append(ended, e.Failed)
					}
				})
			if err == nil || !strings.Contains(err.Error(), c.want) || len(results) != 1 || results[0].Err == "" {
				t.Fatalf("%+v: %v", results, err)
			}
			if len(ended) != 1 || !ended[0] {
				t.Errorf("told as failed: %v", ended)
			}
			if got := worktrees(t, trial.Checkout); got != before {
				t.Errorf("worktrees:\n%s", got)
			}
		})
	}
}

// A failed add may leave a registration with or without the directory, and the
// directory may be another's.
func TestRunTrialAfterAFailedAdd(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	const theirs = `"$real" worktree add -q --detach "$dir" "$other" && echo x > "$dir/theirs.txt"`
	for name, c := range map[string]struct {
		add  string // What "git worktree add" does before it fails.
		kept bool
	}{
		"registered, with the directory":    {add: `"$real" "$@"`},
		"registered, without the directory": {add: `"$real" "$@"; rm -rf "$dir"`},
		"another's worktree":                {add: theirs, kept: true},
	} {
		t.Run(name, func(t *testing.T) {
			trial := newTrial(t)
			before := worktrees(t, trial.Checkout)
			bin := t.TempDir()
			write(t, filepath.Join(bin, "git"), "#!/bin/sh\nreal='"+gitPath+"'\ndir='"+trial.Dir+"'\nother='"+trial.Tip+"'\n"+
				`if [ "$1 $2" = "worktree add" ]; then
`+c.add+`
exit 1
fi
exec "$real" "$@"
`, 0o755)
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			_, _, err := RunTrial(context.Background(), trial, []Check{{Argv: []string{"true"}}}, CheckOptions{Host: true}, nil)
			if err == nil || !strings.Contains(err.Error(), "add worktree") {
				t.Fatal(err)
			}
			if c.kept {
				if _, err := os.Stat(filepath.Join(trial.Dir, "theirs.txt")); err != nil {
					t.Errorf("another's file: %v", err)
				}
				return
			}
			if got := worktrees(t, trial.Checkout); got != before {
				t.Errorf("worktrees:\n%s", got)
			}
			if _, err := os.Lstat(trial.Dir); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the directory: %v", err)
			}
		})
	}
}
