package develop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// cleanupFixture is a checkout with the worktrees of a run of two sessions, both
// at the merged head.
func cleanupFixture(t *testing.T) (checkout string, r Report, head string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	checkout = filepath.Join(root, "checkout")
	if err := os.Mkdir(checkout, 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, checkout, "init", "-q", "-b", "main")
	write(t, filepath.Join(checkout, "doc.txt"), "one\n", 0o644)
	gitT(t, checkout, "add", "-A")
	gitT(t, checkout, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "base")
	head = gitT(t, checkout, "rev-parse", "HEAD")
	r = Report{RunID: "run", Plan: Plan{Repo: "acme/tiny"}}
	for _, name := range []string{"one", "two"} {
		s := Session{Path: filepath.Join(root, name), Branch: "agency/" + name}
		gitT(t, checkout, "worktree", "add", "-q", "-b", s.Branch, s.Path, head)
		r.Sessions = append(r.Sessions, s)
	}
	return checkout, r, head
}

func TestCleanupStopsAtAChange(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, checkout string, s Session){
		"new file": func(t *testing.T, _ string, s Session) { write(t, filepath.Join(s.Path, "new.txt"), "x", 0o644) },
		"moved branch": func(t *testing.T, _ string, s Session) {
			gitT(t, s.Path, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "more")
		},
	} {
		t.Run(name, func(t *testing.T) {
			checkout, r, head := cleanupFixture(t)
			c, err := PlanCleanup(context.Background(), checkout, r, "main", head)
			if err != nil {
				t.Fatal(err)
			}
			change(t, checkout, r.Sessions[1])
			err = c.Remove(context.Background())
			if err == nil {
				t.Fatal("no error")
			}
			for _, want := range []string{"already removed: worktree", "branch agency/one", "run again"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the error lacks %q: %v", want, err)
				}
			}
			if _, err := os.Stat(r.Sessions[1].Path); err != nil {
				t.Errorf("the second worktree: %v", err)
			}
			if got := gitT(t, checkout, "for-each-ref", "--format=%(refname)", "refs/heads/agency"); got != "refs/heads/agency/two" {
				t.Errorf("branches: %s", got)
			}
		})
	}
}

func TestCleanupBranchGoneAtAnAncestor(t *testing.T) {
	checkout, r, _ := cleanupFixture(t)
	two := r.Sessions[1].Path
	write(t, filepath.Join(two, "doc.txt"), "two\n", 0o644)
	gitT(t, two, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-a", "-m", "more")
	head := gitT(t, two, "rev-parse", "HEAD")
	gitT(t, checkout, "update-ref", "-d", "refs/heads/agency/one")

	c, err := PlanCleanup(context.Background(), checkout, r, "main", head)
	if err != nil {
		t.Fatal(err)
	}
	// The preview makes no branch and leaves the worktree's HEAD alone.
	if got := gitT(t, r.Sessions[0].Path, "symbolic-ref", "HEAD"); got != "refs/heads/agency/one" {
		t.Errorf("HEAD: %s", got)
	}
	if err := c.Remove(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, s := range r.Sessions {
		if _, err := os.Stat(s.Path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: %v", s.Path, err)
		}
	}
	if got := gitT(t, checkout, "for-each-ref", "--format=%(refname)", "refs/heads/agency"); got != "" {
		t.Errorf("branches: %s", got)
	}
}

func TestCleanupCancelled(t *testing.T) {
	checkout, r, head := cleanupFixture(t)
	c, err := PlanCleanup(context.Background(), checkout, r, "main", head)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Remove(ctx); !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "nothing was removed") {
		t.Fatal(err)
	}
	if _, err := os.Stat(r.Sessions[0].Path); err != nil {
		t.Error(err)
	}
}

func TestCleanupRefusesTheCurrentDirectory(t *testing.T) {
	checkout, r, head := cleanupFixture(t)
	t.Chdir(r.Sessions[1].Path)
	if _, err := PlanCleanup(context.Background(), checkout, r, "main", head); err == nil || !strings.Contains(err.Error(), "current directory") {
		t.Fatal(err)
	}
}
