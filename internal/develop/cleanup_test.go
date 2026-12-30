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
		s := Session{Path: filepath.Join(root, name), Branch: "agency/" + name, token: "token-" + name}
		gitT(t, checkout, "worktree", "add", "-q", "-b", s.Branch, s.Path, head)
		if err := own(s.Path, s.token); err != nil {
			t.Fatal(err)
		}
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

func TestCleanupPartlyRemoved(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can delete from a read-only directory")
	}
	checkout, r, head := cleanupFixture(t)
	write(t, filepath.Join(checkout, ".git", "info", "exclude"), "cache/\n", 0o644)
	dir := filepath.Join(r.Sessions[0].Path, "cache")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "file"), "x", 0o644)
	c, err := PlanCleanup(context.Background(), checkout, r, "main", head)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	err = c.Remove(context.Background())
	if err == nil || !strings.Contains(err.Error(), "partly removed") || strings.Contains(err.Error(), "nothing was removed") {
		t.Fatal(err)
	}
}

func TestCleanupSeesCaseOnlyUntrackedFile(t *testing.T) {
	checkout, r, head := cleanupFixture(t)
	gitT(t, checkout, "config", "core.ignoreCase", "true")
	write(t, filepath.Join(r.Sessions[0].Path, "Doc.txt"), "x", 0o644)
	if _, err := PlanCleanup(context.Background(), checkout, r, "main", head); err == nil || !strings.Contains(err.Error(), "untracked") {
		t.Fatal(err)
	}
}

func TestCleanupIgnoresGrafts(t *testing.T) {
	checkout, r, head := cleanupFixture(t)
	s := r.Sessions[0]
	gitT(t, s.Path, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "unmerged")
	// The graft makes the unmerged commit a parent of the merged head.
	write(t, filepath.Join(checkout, ".git", "info", "grafts"), head+" "+gitT(t, s.Path, "rev-parse", "HEAD")+"\n", 0o644)
	if _, err := PlanCleanup(context.Background(), checkout, r, "main", head); err == nil || !strings.Contains(err.Error(), "not in the pull request") {
		t.Fatal(err)
	}
}

// A replacement between the plan and the removal is kept, even where nothing
// the filesystem records tells it apart: here the item is given the ID of the
// replacement, so that only the ownership marker differs.
func TestCleanupKeepsAReplacement(t *testing.T) {
	checkout, r, head := cleanupFixture(t)
	c, err := PlanCleanup(context.Background(), checkout, r, "main", head)
	if err != nil {
		t.Fatal(err)
	}
	s := r.Sessions[0]
	gitT(t, checkout, "worktree", "remove", s.Path)
	gitT(t, checkout, "worktree", "add", "-q", s.Path, s.Branch)
	if c.Items[0].ID, _, err = identity(c.Items[0].Worktree); err != nil {
		t.Fatal(err)
	}
	if err := c.Remove(context.Background()); err == nil || !strings.Contains(err.Error(), "changed since the plan") {
		t.Fatal(err)
	}
	var unowned *UnownedError
	if _, err := PlanCleanup(context.Background(), checkout, r, "main", head); !errors.As(err, &unowned) || len(unowned.Worktrees) != 1 {
		t.Fatal(err)
	}
	// Another session's marker is not merely a missing one.
	if err := own(s.Path, "another"); err != nil {
		t.Fatal(err)
	}
	unowned = nil
	if _, err := PlanCleanup(context.Background(), checkout, r, "main", head); err == nil || errors.As(err, &unowned) ||
		!strings.Contains(err.Error(), "another session") {
		t.Fatal(err)
	}
	// Once it is removed by hand, the branch can be.
	gitT(t, checkout, "worktree", "remove", s.Path)
	if c, err = PlanCleanup(context.Background(), checkout, r, "main", head); err != nil {
		t.Fatal(err)
	}
	if err := c.Remove(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestCleanupDigestNamesTheCheckout(t *testing.T) {
	if (Cleanup{checkout: "/a"}).Digest() == (Cleanup{checkout: "/b"}).Digest() {
		t.Error("the same digest for two checkouts")
	}
}
