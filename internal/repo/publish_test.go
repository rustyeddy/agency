package repo

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// lineRepo is a repository with one commit on main, and a way to add more.
func lineRepo(t *testing.T) (r *Repo, commit func(subject string) string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	commit = func(subject string) string {
		t.Helper()
		git(t, dir, "add", "-A")
		git(t, dir, "commit", "-q", "--allow-empty", "-m", subject)
		return git(t, dir, "rev-parse", "HEAD")
	}
	return &Repo{Root: dir}, commit
}

func TestCommitsAndBranchIs(t *testing.T) {
	ctx := context.Background()
	r, commit := lineRepo(t)
	base := commit("base")
	want := []Commit{{Subject: "one"}, {Subject: "two \"quoted\""}, {Subject: "three"}}
	for i := range want {
		want[i].SHA = commit(want[i].Subject)
	}
	head := want[2].SHA
	got, err := r.Commits(ctx, base, head)
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("%v %+v", err, got)
	}

	if err := r.BranchIs(ctx, "main", head); err != nil {
		t.Error(err)
	}
	if err := r.BranchIs(ctx, "main", base); err == nil || !strings.Contains(err.Error(), "is at") {
		t.Errorf("moved: %v", err)
	}
	git(t, r.Root, "tag", "absent", head)
	if err := r.BranchIs(ctx, "absent", head); err == nil {
		t.Error("a tag passed for a branch")
	}

	if _, err := r.Commits(ctx, head, head); err == nil || !strings.Contains(err.Error(), "no commits") {
		t.Errorf("empty: %v", err)
	}

	git(t, r.Root, "checkout", "-q", "-b", "side", base)
	side := commit("side")
	if _, err := r.Commits(ctx, side, head); err == nil || !strings.Contains(err.Error(), "not one line") {
		t.Errorf("wrong base: %v", err)
	}
	git(t, r.Root, "checkout", "-q", "main")
	git(t, r.Root, "merge", "-q", "--no-ff", "-m", "merge", "side")
	merge := git(t, r.Root, "rev-parse", "HEAD")
	if _, err := r.Commits(ctx, base, merge); err == nil || !strings.Contains(err.Error(), "not one line") {
		t.Errorf("merge: %v", err)
	}
	// A graft that hides the merge's second parent from git log.
	grafts := filepath.Join(r.Root, ".git", "info", "grafts")
	write(t, grafts, merge+" "+head+"\n")
	if _, err := r.Commits(ctx, base, merge); err == nil || !strings.Contains(err.Error(), "not one line") {
		t.Errorf("grafted merge: %v", err)
	}
	if err := os.Remove(grafts); err != nil {
		t.Fatal(err)
	}

	start := commit("start")
	last := start
	for range maxCommits {
		last = commit("more")
	}
	if got, err := r.Commits(ctx, start, last); err != nil || len(got) != maxCommits {
		t.Errorf("ten: %d %v", len(got), err)
	}
	if _, err := r.Commits(ctx, start, commit("eleventh")); err == nil || !strings.Contains(err.Error(), "more than 10") {
		t.Errorf("eleven: %v", err)
	}

	for _, bad := range []string{"", "HEAD", "main", base[:12], strings.ToUpper(strings.Repeat("a", 40)), strings.Repeat("a", 64), "--all"} {
		_, cerr := r.Commits(ctx, bad, head)
		_, herr := r.Commits(ctx, base, bad)
		_, ferr := r.ChangedFiles(ctx, bad, head)
		_, gerr := r.ChangedFiles(ctx, base, bad)
		for _, err := range []error{cerr, herr, ferr, gerr, r.BranchIs(ctx, "main", bad)} {
			if err == nil || !strings.Contains(err.Error(), "full 40-hex") {
				t.Errorf("SHA %q: %v", bad, err)
			}
		}
	}
	for _, bad := range []string{"", "-x", "a..b", "a b", "main^", "main~1"} {
		if err := r.BranchIs(ctx, bad, head); err == nil || !strings.Contains(err.Error(), "invalid branch name") {
			t.Errorf("branch %q: %v", bad, err)
		}
	}
}

func TestHasBranch(t *testing.T) {
	ctx := context.Background()
	r, commit := lineRepo(t)
	head := commit("base")
	git(t, r.Root, "branch", "agency/there", head)
	git(t, r.Root, "tag", "tagged", head)
	for branch, want := range map[string]bool{
		"main": true, "agency/there": true, "agency": false, "absent": false,
		"tagged": false, "a..b": false, "main^": false, "": false,
	} {
		if got := r.HasBranch(ctx, branch); got != want {
			t.Errorf("%q: %v", branch, got)
		}
	}
}

func TestChangedFiles(t *testing.T) {
	ctx := context.Background()
	r, commit := lineRepo(t)
	for _, name := range []string{"changed", "deleted", "old"} {
		write(t, filepath.Join(r.Root, name), name+"\n")
	}
	base := commit("base")
	write(t, filepath.Join(r.Root, "changed"), "more\n")
	write(t, filepath.Join(r.Root, "added\nfile"), "new\n")
	if err := os.Remove(filepath.Join(r.Root, "deleted")); err != nil {
		t.Fatal(err)
	}
	git(t, r.Root, "mv", "old", "renamed")
	head := commit("change")
	got, err := r.ChangedFiles(ctx, base, head)
	want := []ChangedFile{{"A", "added\nfile"}, {"M", "changed"}, {"D", "deleted"}, {"D", "old"}, {"A", "renamed"}}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("%v %q", err, got)
	}
	if _, err := r.ChangedFiles(ctx, head, head); err == nil || !strings.Contains(err.Error(), "no file differs") {
		t.Errorf("no change: %v", err)
	}
}

func TestChecksAtIgnoresReplacements(t *testing.T) {
	r, commit := lineRepo(t)
	settings := filepath.Join(r.Root, SettingsFile)
	write(t, settings, `{"version":1,"default_branch":"main","checks":["make committed"]}`)
	base := commit("base")
	blob := git(t, r.Root, "rev-parse", base+":"+SettingsFile)
	other := filepath.Join(t.TempDir(), "other.json")
	write(t, other, `{"version":1,"default_branch":"main","checks":["make replaced"]}`)
	git(t, r.Root, "replace", blob, git(t, r.Root, "hash-object", "-w", other))

	got, _, err := r.ChecksAt(context.Background(), base, "main")
	if err != nil || len(got) != 1 || !slices.Equal(got[0], []string{"make", "committed"}) {
		t.Fatalf("%v %q", err, got)
	}
}
