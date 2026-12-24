package develop

import (
	"context"
	"errors"
	"os"
	"os/exec"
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

// goneAtTwo gives the run a second commit, which it returns as the merged head,
// and deletes the first branch, whose worktree stays at the first commit.
func goneAtTwo(t *testing.T, checkout string, r Report) (head string) {
	t.Helper()
	two := r.Sessions[1].Path
	write(t, filepath.Join(two, "dir", "more.txt"), "more\n", 0o644)
	write(t, filepath.Join(two, "doc.txt"), "two\n", 0o644)
	gitT(t, two, "add", "-A")
	gitT(t, two, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "more")
	gitT(t, checkout, "update-ref", "-d", "refs/heads/agency/one")
	return gitT(t, two, "rev-parse", "HEAD")
}

func TestCleanupPreviewWritesNoObject(t *testing.T) {
	checkout, r, _ := cleanupFixture(t)
	head := goneAtTwo(t, checkout, r)
	one := r.Sessions[0].Path
	write(t, filepath.Join(one, "doc.txt"), "staged\n", 0o644)
	gitT(t, one, "add", "-A")
	before := gitT(t, checkout, "count-objects", "-v")
	if _, err := PlanCleanup(context.Background(), checkout, r, "main", head); err == nil {
		t.Fatal("no error")
	}
	if after := gitT(t, checkout, "count-objects", "-v"); after != before {
		t.Errorf("objects:\n%s\nthen:\n%s", before, after)
	}
}

func TestCleanupHeldCommitChanged(t *testing.T) {
	checkout, r, base := cleanupFixture(t)
	head := goneAtTwo(t, checkout, r)
	c, err := PlanCleanup(context.Background(), checkout, r, "main", head)
	if err != nil {
		t.Fatal(err)
	}
	if c.Items[0].Held != base {
		t.Fatalf("held %s, not %s", c.Items[0].Held, base)
	}
	// The index and files now hold the head, with its subdirectory.
	gitT(t, r.Sessions[0].Path, "read-tree", "--reset", "-u", head)
	now, err := PlanCleanup(context.Background(), checkout, r, "main", head)
	if err != nil {
		t.Fatal(err)
	}
	if now.Items[0].Held != head || now.Digest() == c.Digest() {
		t.Errorf("held %s, digest %s", now.Items[0].Held, now.Digest())
	}
	if err := c.Remove(context.Background()); err == nil || !strings.Contains(err.Error(), "changed since the plan") {
		t.Fatal(err)
	}
}

func TestCleanupIgnoredDirectory(t *testing.T) {
	checkout, r, head := cleanupFixture(t)
	write(t, filepath.Join(checkout, ".git", "info", "exclude"), "cache/\n", 0o644)
	nested := filepath.Join(r.Sessions[0].Path, "cache", "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, nested, "init", "-q")
	c, err := PlanCleanup(context.Background(), checkout, r, "main", head)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(nested, "new.txt"), "x", 0o644)
	if err := c.Remove(context.Background()); err == nil || !strings.Contains(err.Error(), "changed since the plan") {
		t.Fatal(err)
	}
}

func TestCleanupBranchTakenDuringRemoval(t *testing.T) {
	checkout, r, head := cleanupFixture(t)
	c, err := PlanCleanup(context.Background(), checkout, r, "main", head)
	if err != nil {
		t.Fatal(err)
	}
	// A git that checks the branch out elsewhere once its worktree is removed.
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin, again := t.TempDir(), filepath.Join(t.TempDir(), "again")
	write(t, filepath.Join(bin, "git"), "#!/bin/sh\n'"+git+"' \"$@\" || exit $?\n"+
		"if [ \"$1 $2\" = 'worktree remove' ]; then '"+git+"' worktree add -q '"+again+"' agency/one; fi\n", 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := c.Remove(context.Background()); err == nil || !strings.Contains(err.Error(), "checked out in another worktree") {
		t.Fatal(err)
	}
	gitT(t, checkout, "rev-parse", "--verify", "refs/heads/agency/one")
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
