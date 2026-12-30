//go:build unix

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// mergedPR is the pull request of the run's branch, merged.
func (p *publishRig) mergedPR() string {
	return strings.Replace(p.pull(), `"state":"open"`, `"state":"closed","merged":true`, 1)
}

func newCleanupRig(t *testing.T) *publishRig {
	t.Helper()
	p := newPublishRig(t)
	p.has(p.mergedPR())
	return p
}

// twoSessions is a merged run that stopped once and was resumed.
func twoSessions(t *testing.T) *publishRig {
	t.Helper()
	r := newDevRig(t)
	work := r.coder
	r.coder = func(context.Context, string) error { return errors.New("boom") }
	out, err := r.start("--host-checks", "--approve", r.digest())
	if err == nil {
		t.Fatalf("approved: %s", out)
	}
	r.coder = work
	out, err = runCLI(t, "develop", "resume", decodeReport(t, out).RunID, "--json")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	p := publishing(r, decodeReport(t, out))
	p.has(p.mergedPR())
	return p
}

// in runs git in the worktree dir.
func (p *publishRig) in(dir string, args ...string) {
	p.t.Helper()
	p.git(append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
}

func (p *publishRig) cleanup(args ...string) (string, error) {
	p.t.Helper()
	return runCLI(p.t, append([]string{"develop", "cleanup", p.run.RunID}, args...)...)
}

func (p *publishRig) cleanupDigest() (out, digest string) {
	p.t.Helper()
	out, err := p.cleanup()
	if err != nil {
		p.t.Fatal(err)
	}
	_, digest, ok := strings.Cut(out, "--approve ")
	if !ok {
		p.t.Fatalf("no digest:\n%s", out)
	}
	return out, strings.TrimSpace(digest)
}

// removeAll previews and approves the cleanup, and checks that nothing of the
// run is left.
func (p *publishRig) removeAll() {
	p.t.Helper()
	_, digest := p.cleanupDigest()
	out, err := p.cleanup("--approve", digest)
	if err != nil || !strings.Contains(out, "Removed:") {
		p.t.Fatalf("%v\n%s", err, out)
	}
	list := p.git("worktree", "list", "--porcelain")
	for _, s := range p.run.Sessions {
		if _, err := os.Lstat(s.Path); !errors.Is(err, os.ErrNotExist) {
			p.t.Errorf("%s is there: %v", s.Path, err)
		}
		if strings.Contains(list, s.Path) || p.git("for-each-ref", "refs/heads/"+s.Branch) != "" {
			p.t.Errorf("%s is left:\n%s", s.Branch, list)
		}
	}
	out, err = p.cleanup("--approve", "anything")
	if err != nil || !strings.Contains(out, "Nothing is left to remove.") {
		p.t.Errorf("again: %v\n%s", err, out)
	}
}

// kept is what a cleanup must leave alone.
func (p *publishRig) kept() map[string]string {
	p.t.Helper()
	files := fileBytes(p.t, p.checkout)
	index := filepath.Join(p.checkout, ".git", "index")
	for name := range files {
		if strings.HasPrefix(name, filepath.Join(p.checkout, ".git")) && name != index {
			delete(files, name)
		}
	}
	// The cleanup's own saved steps are all that it adds to the journal.
	saved := filepath.Join(p.state, "agency", "journal", "sdlc-local")
	for name, content := range fileBytes(p.t, filepath.Join(p.state, "agency", "journal")) {
		if name != saved && !strings.HasPrefix(name, saved+string(filepath.Separator)) {
			files[name] = content
		}
	}
	files["HEAD"] = p.git("symbolic-ref", "HEAD") + " " + p.git("rev-parse", "HEAD")
	files["main"] = p.git("rev-parse", "refs/heads/main")
	files["other"] = p.git("rev-parse", "refs/heads/agency/other")
	return files
}

func TestDevelopCleanup(t *testing.T) {
	p := newCleanupRig(t)
	other := filepath.Join(t.TempDir(), "other")
	p.git("worktree", "add", "-q", "-b", "agency/other", other)
	p.write(filepath.Join(other, "mine.txt"), "mine")
	p.write(filepath.Join(p.checkout, "README.md"), "edited\n")
	p.write(filepath.Join(p.checkout, "staged.txt"), "staged\n")
	p.git("add", "staged.txt")
	before, otherBefore := p.kept(), fileBytes(t, other)

	out, _ := p.cleanupDigest()
	for _, want := range []string{`Repository:   "acme/tiny"`, "Run:          " + p.run.RunID, `#3 "` + pullURL + `", merged, head ` + p.head,
		fmt.Sprintf("  worktree %q\n", p.run.Worktree.Path), "  branch " + p.branch + " at " + p.head, "Nothing was removed."} {
		if !strings.Contains(out, want) {
			t.Errorf("the preview lacks %q:\n%s", want, out)
		}
	}
	if _, err := os.Stat(p.run.Worktree.Path); err != nil {
		t.Fatalf("the preview removed: %v", err)
	}
	p.removeAll()
	if !maps.Equal(before, p.kept()) || !maps.Equal(otherBefore, fileBytes(t, other)) {
		t.Error("something else changed")
	}
}

func TestDevelopCleanupStoppedRunFinishedByHand(t *testing.T) {
	r := newDevRig(t)
	r.coder = func(context.Context, string) error { return errors.New("boom") }
	out, err := r.start("--host-checks", "--approve", r.digest())
	if err == nil {
		t.Fatalf("approved: %s", out)
	}
	run := decodeReport(t, out)
	r.write(filepath.Join(run.Worktree.Path, "hand.txt"), "by hand")
	r.git("-C", run.Worktree.Path, "add", "-A")
	r.git("-C", run.Worktree.Path, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "hand")
	p := publishing(r, run)
	p.has(p.mergedPR())
	p.removeAll()
}

func TestDevelopCleanupTwoSessions(t *testing.T) {
	p := twoSessions(t)
	if len(p.run.Sessions) != 2 {
		t.Fatalf("%d sessions", len(p.run.Sessions))
	}
	p.removeAll()
}

func TestDevelopCleanupWhatIsLeft(t *testing.T) {
	t.Run("only the branch", func(t *testing.T) {
		p := newCleanupRig(t)
		p.git("worktree", "remove", p.run.Worktree.Path)
		p.removeAll()
	})
	t.Run("only the worktree", func(t *testing.T) {
		p := newCleanupRig(t)
		_, digest := p.cleanupDigest()
		p.git("update-ref", "-d", "refs/heads/"+p.branch)
		dir := p.run.Worktree.Path
		state := func() []string {
			return []string{p.git("for-each-ref"), p.git("worktree", "list", "--porcelain"),
				p.git("-C", dir, "symbolic-ref", "HEAD"), p.git("count-objects", "-v")}
		}
		before, files := state(), fileBytes(t, dir)
		for _, args := range [][]string{nil, {"--approve", digest}} {
			out, err := p.cleanup(args...)
			if err == nil || !strings.Contains(err.Error(), "is gone") || !strings.Contains(err.Error(), "by hand") || out != "" {
				t.Fatalf("%v: %v\n%s", args, err, out)
			}
		}
		if !slices.Equal(before, state()) || !maps.Equal(files, fileBytes(t, dir)) {
			t.Error("something changed")
		}
	})
	t.Run("nothing", func(t *testing.T) {
		p := newCleanupRig(t)
		p.git("worktree", "remove", p.run.Worktree.Path)
		p.git("update-ref", "-d", "refs/heads/"+p.branch)
		for _, args := range [][]string{nil, {"--approve", ""}} {
			out, err := p.cleanup(args...)
			if err != nil || !strings.Contains(out, "Nothing is left to remove.") {
				t.Errorf("%v: %v\n%s", args, err, out)
			}
		}
	})
}

func TestDevelopCleanupIgnored(t *testing.T) {
	p := newCleanupRig(t)
	p.write(filepath.Join(p.checkout, ".git", "info", "exclude"), "*.log\n")
	p.write(filepath.Join(p.run.Worktree.Path, "a.log"), "x")
	out, digest := p.cleanupDigest()
	if !strings.Contains(out, `ignored, deleted with it: "a.log"`) {
		t.Errorf("%s", out)
	}
	p.write(filepath.Join(p.run.Worktree.Path, "b.log"), "x")
	if _, err := p.cleanup("--approve", digest); err == nil || !strings.Contains(err.Error(), "not what was approved") {
		t.Fatal(err)
	}
	p.removeAll()
}

func TestDevelopCleanupRefuses(t *testing.T) {
	pull := func(old, new string) func(*publishRig) {
		return func(p *publishRig) {
			pr := p.mergedPR()
			if !strings.Contains(pr, old) {
				p.t.Fatalf("no %q in %s", old, pr)
			}
			p.has(strings.Replace(pr, old, new, 1))
		}
	}
	summary := func(p *publishRig) string { return filepath.Join(p.run.Worktree.Path, "summary.txt") }
	for name, c := range map[string]struct {
		change func(p *publishRig)
		want   string
	}{
		"no pull request":    {func(p *publishRig) { p.write(filepath.Join(p.gh, "pulls"), "[]") }, "no pull request"},
		"open":               {pull(`"state":"closed","merged":true`, `"state":"open","merged":false`), "not merged"},
		"closed unmerged":    {pull(`"merged":true`, `"merged":false`), "not merged"},
		"merged missing":     {pull(`"merged":true,`, ``), "whether it is merged"},
		"merged null":        {pull(`"merged":true`, `"merged":null`), "whether it is merged"},
		"another base":       {pull(`"ref":"main"`, `"ref":"trunk"`), "its base is"},
		"another repository": {pull(`"Acme/Tiny"`, `"other/tiny"`), "is not in acme/tiny"},
		"unreadable":         {func(p *publishRig) { p.write(filepath.Join(p.gh, "pull"), "{") }, "from GitHub"},
		"head not fetched": {func(p *publishRig) {
			p.has(strings.Replace(p.mergedPR(), p.head, strings.Repeat("a", 40), 1))
		}, "git fetch origin"},
		"commit not in the pull request": {func(p *publishRig) {
			p.in(p.run.Worktree.Path, "commit", "-q", "--allow-empty", "-m", "more")
		}, "not in the pull request"},
		"changed": {func(p *publishRig) { p.write(summary(p), "two\n") }, "changes or untracked"},
		"staged": {func(p *publishRig) {
			p.write(summary(p), "two\n")
			p.in(p.run.Worktree.Path, "add", "-A")
		}, "changes or untracked"},
		"untracked": {func(p *publishRig) {
			p.write(filepath.Join(p.run.Worktree.Path, "new.txt"), "x")
		}, "changes or untracked"},
		"assume-unchanged": {func(p *publishRig) {
			p.in(p.run.Worktree.Path, "update-index", "--assume-unchanged", "summary.txt")
			p.write(summary(p), "two\n")
		}, "assume-unchanged"},
		"locked": {func(p *publishRig) { p.git("worktree", "lock", p.run.Worktree.Path) }, "is locked"},
		"symbolic link": {func(p *publishRig) {
			moved := p.run.Worktree.Path + "-moved"
			if err := os.Rename(p.run.Worktree.Path, moved); err != nil {
				p.t.Fatal(err)
			}
			if err := os.Symlink(moved, p.run.Worktree.Path); err != nil {
				p.t.Fatal(err)
			}
		}, "symbolic link"},
		"unknown directory": {func(p *publishRig) {
			p.git("worktree", "remove", p.run.Worktree.Path)
			if err := os.Mkdir(p.run.Worktree.Path, 0o700); err != nil {
				p.t.Fatal(err)
			}
		}, "does not list it"},
		"listed but gone": {func(p *publishRig) {
			if err := os.RemoveAll(p.run.Worktree.Path); err != nil {
				p.t.Fatal(err)
			}
		}, "nothing is there"},
		"another branch": {func(p *publishRig) { p.in(p.run.Worktree.Path, "switch", "-q", "-c", "other") }, "not on branch"},
		"detached":       {func(p *publishRig) { p.in(p.run.Worktree.Path, "checkout", "-q", "--detach") }, "detached"},
		"checked out elsewhere": {func(p *publishRig) {
			p.git("worktree", "add", "-q", "--force", filepath.Join(p.t.TempDir(), "again"), p.branch)
		}, "another worktree"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newCleanupRig(t)
			_, digest := p.cleanupDigest()
			c.change(p)
			refs, list := p.git("for-each-ref"), p.git("worktree", "list", "--porcelain")
			for _, args := range [][]string{nil, {"--approve", digest}} {
				out, err := p.cleanup(args...)
				if err == nil || !strings.Contains(err.Error(), c.want) || out != "" {
					t.Fatalf("%v: lacks %q: %v\n%s", args, c.want, err, out)
				}
			}
			if p.git("for-each-ref") != refs || p.git("worktree", "list", "--porcelain") != list {
				t.Error("something was removed")
			}
		})
	}
}

func TestDevelopCleanupSecondSessionUnfit(t *testing.T) {
	p := twoSessions(t)
	_, digest := p.cleanupDigest()
	p.write(filepath.Join(p.run.Sessions[1].Path, "new.txt"), "x")
	if _, err := p.cleanup("--approve", digest); err == nil || !strings.Contains(err.Error(), "changes or untracked") {
		t.Fatal(err)
	}
	for _, s := range p.run.Sessions {
		if _, err := os.Stat(s.Path); err != nil {
			t.Errorf("%s: %v", s.Path, err)
		}
		p.git("rev-parse", "--verify", "refs/heads/"+s.Branch)
	}
}

func TestDevelopCleanupWrongDigest(t *testing.T) {
	p := newCleanupRig(t)
	for _, digest := range []string{"", strings.Repeat("0", 64)} {
		out, err := p.cleanup("--approve", digest)
		if err == nil || !strings.Contains(err.Error(), "not what was approved") || out != "" {
			t.Errorf("%q: %v\n%s", digest, err, out)
		}
	}
	p.git("rev-parse", "--verify", "refs/heads/"+p.branch)
	if _, err := os.Stat(p.run.Worktree.Path); err != nil {
		t.Error(err)
	}
}

func TestDevelopCleanupRunningRun(t *testing.T) {
	r := newDevRig(t)
	work := r.coder
	var got error
	r.coder = func(ctx context.Context, dir string) error {
		out, err := runCLI(t, "develop", "list", "--json")
		var runs []listed
		if err != nil || json.Unmarshal([]byte(out), &runs) != nil || len(runs) != 1 {
			return fmt.Errorf("list: %v %s", err, out)
		}
		_, got = runCLI(t, "develop", "cleanup", runs[0].RunID)
		return work(ctx, dir)
	}
	approvedRun(r)
	if got == nil || !strings.Contains(got.Error(), "agency develop abandon") {
		t.Fatal(got)
	}
}

func TestDevelopCleanupOutputFails(t *testing.T) {
	p := newCleanupRig(t)
	_, digest := p.cleanupDigest()
	var errOut strings.Builder
	err := execute(context.Background(), []string{"develop", "cleanup", p.run.RunID, "--approve", digest}, failingWriter{}, &errOut)
	if err == nil || !strings.Contains(err.Error(), "the removal was done") {
		t.Fatal(err)
	}
}

func TestDevelopCleanupRunsNothingOfTheCheckout(t *testing.T) {
	p := newCleanupRig(t)
	dir := t.TempDir()
	marker, script := filepath.Join(dir, "ran"), filepath.Join(dir, "script")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho x >> '"+marker+"'\ncat\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	hook := filepath.Join(p.checkout, ".git", "hooks", "reference-transaction")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho x >> '"+marker+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	p.write(filepath.Join(p.checkout, ".git", "info", "attributes"), "* filter=x\n")
	for _, kv := range [][2]string{{"filter.x.clean", script}, {"filter.x.smudge", script}, {"core.fsmonitor", script}} {
		cmd := exec.Command("git", "config", kv[0], kv[1])
		cmd.Dir = p.checkout
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	// A file that looks changed is read again, which is when a filter runs.
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(p.run.Worktree.Path, "summary.txt"), old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	_, digest := p.cleanupDigest()
	if out, err := p.cleanup("--approve", digest); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if _, err := os.Lstat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("something ran: %v", err)
	}
}

func TestDevelopCleanupJournalInWorktree(t *testing.T) {
	p := newCleanupRig(t)
	p.write(filepath.Join(p.checkout, ".git", "info", "exclude"), "journal/\n")
	dir := filepath.Join(p.run.Worktree.Path, "journal")
	if err := os.CopyFS(dir, os.DirFS(filepath.Join(p.state, "agency", "journal"))); err != nil {
		t.Fatal(err)
	}
	if _, err := p.cleanup("--journal", dir); err == nil || !strings.Contains(err.Error(), "is inside worktree") ||
		!strings.Contains(err.Error(), "give --journal") {
		t.Fatal(err)
	}
}
