package develop

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// gitT runs git for the test itself, never reading the developer's
// configuration.
func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// newCheckout makes a repository with one commit and returns its root and SHA.
func newCheckout(t *testing.T) (string, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "checkout")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, dir, "init", "-q", "-b", "main")
	gitT(t, dir, "config", "user.name", "Test")
	gitT(t, dir, "config", "user.email", "test@example.com")
	gitT(t, dir, "remote", "add", "origin", "https://github.com/example/document-review.git")
	write(t, filepath.Join(dir, "doc.txt"), "first\n", 0o644)
	gitT(t, dir, "add", "doc.txt")
	gitT(t, dir, "commit", "-q", "-m", "initial")
	return dir, gitT(t, dir, "rev-parse", "HEAD")
}

// dirty leaves a staged edit, an unstaged edit and an untracked file.
func dirty(t *testing.T, dir string) {
	t.Helper()
	write(t, filepath.Join(dir, "doc.txt"), "staged\n", 0o644)
	gitT(t, dir, "add", "doc.txt")
	write(t, filepath.Join(dir, "doc.txt"), "unstaged\n", 0o644)
	write(t, filepath.Join(dir, "untracked.txt"), "new\n", 0o644)
}

// state is everything about a checkout that must survive, apart from branches.
func state(t *testing.T, dir string) string {
	t.Helper()
	return strings.Join([]string{
		gitT(t, dir, "rev-parse", "HEAD"),
		gitT(t, dir, "symbolic-ref", "HEAD"),
		gitT(t, dir, "ls-files", "--stage"),
		gitT(t, dir, "--no-optional-locks", "status", "--porcelain"),
		read(t, filepath.Join(dir, "doc.txt")),
	}, "\n")
}

func branches(t *testing.T, dir string) string {
	t.Helper()
	return gitT(t, dir, "for-each-ref", "--format=%(refname) %(objectname)", "refs/heads")
}

func worktrees(t *testing.T, dir string) string {
	t.Helper()
	return gitT(t, dir, "worktree", "list", "--porcelain")
}

func planFor(base string) Plan {
	return Plan{Repo: "example/document-review", Issue: 7, Base: base, Body: "Add a summary."}
}

func approve(p Plan) Approval {
	return Approval{PlanDigest: p.Digest(), Approver: "reviewer", ApprovedAt: time.Unix(0, 0)}
}

func TestDigest(t *testing.T) {
	p := planFor(strings.Repeat("a", 40))
	d := p.Digest()
	if len(d) != 64 || strings.ToLower(d) != d || p.Digest() != d || planFor(p.Base).Digest() != d {
		t.Fatalf("digest %q is not a stable lowercase SHA-256", d)
	}
	for name, change := range map[string]func(*Plan){
		"repo":  func(p *Plan) { p.Repo = "example/other" },
		"issue": func(p *Plan) { p.Issue++ },
		"base":  func(p *Plan) { p.Base = strings.Repeat("b", 40) },
		"body":  func(p *Plan) { p.Body += " " },
	} {
		q := p
		change(&q)
		if q.Digest() == d {
			t.Errorf("changing %s did not change the digest", name)
		}
	}
	// Moving text across a field boundary must not collide.
	if (Plan{Repo: "a/bc", Base: "d"}).Digest() == (Plan{Repo: "a/b", Base: "cd"}).Digest() {
		t.Error("field boundaries are ambiguous")
	}
}

func TestVerify(t *testing.T) {
	p := planFor(strings.Repeat("a", 40))
	changed := p
	changed.Body = "Something else."
	tests := []struct {
		name     string
		plan     Plan
		approval Approval
		want     string // Error substring; empty means success.
	}{
		{"matching", p, approve(p), ""},
		{"changed plan", changed, approve(p), "needs a new approval"},
		{"wrong digest", p, Approval{PlanDigest: "0000", Approver: "reviewer"}, "needs a new approval"},
		{"empty digest", p, Approval{Approver: "reviewer"}, "needs a new approval"},
		{"empty approver", p, Approval{PlanDigest: p.Digest()}, "no approver"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Verify(tt.plan, tt.approval)
			if tt.want == "" && err != nil {
				t.Fatal(err)
			}
			if tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
				t.Fatalf("error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestCreateWorktree(t *testing.T) {
	checkout, base := newCheckout(t)
	// A later commit, so that base is not simply HEAD.
	gitT(t, checkout, "commit", "-q", "--allow-empty", "-m", "second")
	marker := filepath.Join(t.TempDir(), "hook-ran")
	write(t, filepath.Join(checkout, ".git", "hooks", "post-checkout"), "#!/bin/sh\ntouch '"+marker+"'\n", 0o755)
	dirty(t, checkout)
	before, refs := state(t, checkout), branches(t, checkout)
	dir := filepath.Join(t.TempDir(), "parent", "wt")

	wt, err := CreateWorktree(context.Background(), checkout, base[:10], "topic/new", dir)
	if err != nil {
		t.Fatal(err)
	}
	if want := (Worktree{Path: dir, Branch: "topic/new", Base: base}); wt != want {
		t.Errorf("worktree = %+v, want %+v", wt, want)
	}
	if got := gitT(t, dir, "rev-parse", "HEAD"); got != base {
		t.Errorf("worktree HEAD = %s, want %s", got, base)
	}
	if got := gitT(t, dir, "symbolic-ref", "HEAD"); got != "refs/heads/topic/new" {
		t.Errorf("worktree branch = %s", got)
	}
	if got := read(t, filepath.Join(dir, "doc.txt")); got != "first\n" {
		t.Errorf("worktree file = %q, want the committed content", got)
	}
	if got := state(t, checkout); got != before {
		t.Errorf("checkout changed:\n%s\nwas:\n%s", got, before)
	}
	if got := read(t, filepath.Join(checkout, "untracked.txt")); got != "new\n" {
		t.Errorf("untracked file = %q", got)
	}
	if got, want := branches(t, checkout), refs+"\nrefs/heads/topic/new "+base; got != want {
		t.Errorf("branches:\n%s\nwant:\n%s", got, want)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the post-checkout hook ran: %v", err)
	}
}

func TestCreateWorktreeRejects(t *testing.T) {
	checkout, base := newCheckout(t)
	gitT(t, checkout, "branch", "taken")
	gitT(t, checkout, "branch", "group/one")
	sub := filepath.Join(checkout, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	link := filepath.Join(outside, "link")
	dangling := filepath.Join(outside, "dangling")
	for old, name := range map[string]string{checkout: link, filepath.Join(checkout, "gone"): dangling} {
		if err := os.Symlink(old, name); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(outside, "wt")

	tests := []struct {
		name                        string
		checkout, base, branch, dir string
	}{
		{"non-existent base", checkout, strings.Repeat("0", 40), "new", dir},
		{"option as base", checkout, "--all", "new", dir},
		{"existing branch", checkout, base, "taken", dir},
		{"branch prefix", checkout, base, "group", dir},
		{"invalid branch", checkout, base, "a..b", dir},
		{"option as branch", checkout, base, "-f", dir},
		{"relative dir", checkout, base, "new", "wt"},
		{"unclean dir", checkout, base, "new", outside + "/x/../wt"},
		{"dir inside checkout", checkout, base, "new", filepath.Join(checkout, "wt")},
		{"dir inside via symlink", checkout, base, "new", filepath.Join(link, "wt")},
		{"dir through dangling symlink", checkout, base, "new", filepath.Join(dangling, "wt")},
		{"existing dir", checkout, base, "new", outside},
		{"not a checkout", t.TempDir(), base, "new", dir},
		{"missing checkout", filepath.Join(outside, "none"), base, "new", dir},
		{"checkout subdirectory", sub, base, "new", dir},
	}
	refs, trees := branches(t, checkout), worktrees(t, checkout)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wt, err := CreateWorktree(context.Background(), tt.checkout, tt.base, tt.branch, tt.dir)
			if err == nil {
				t.Fatalf("created %+v", wt)
			}
			if branches(t, checkout) != refs || worktrees(t, checkout) != trees {
				t.Fatal("a rejected call changed the repository")
			}
			if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("directory was created: %v", err)
			}
		})
	}
}

func TestStartWritesNothingWhenRefused(t *testing.T) {
	checkout, base := newCheckout(t)
	gitT(t, checkout, "tag", "-a", "-m", "tag", "v1")
	tagSHA := gitT(t, checkout, "rev-parse", "v1")
	good := planFor(base)
	changed := good
	changed.Body = "Changed after approval."
	short := planFor(base[:12])
	tag := planFor(tagSHA)
	noRepo := good
	noRepo.Repo = "nope"

	tests := []struct {
		name     string
		plan     Plan
		approval Approval
	}{
		{"no approval", good, Approval{}},
		{"changed plan", changed, approve(good)},
		{"no approver", good, Approval{PlanDigest: good.Digest()}},
		{"abbreviated base", short, approve(short)},
		{"tag object as base", tag, approve(tag)},
		{"bad repository name", noRepo, approve(noRepo)},
	}
	refs, trees, before := branches(t, checkout), worktrees(t, checkout), state(t, checkout)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "wt")
			coder := FakeCoder{Func: func(context.Context, string, Plan) (Result, error) {
				t.Error("coder was called")
				return Result{}, nil
			}}
			run, err := Start(context.Background(), checkout, tt.plan, tt.approval, coder, Options{Dir: dir})
			if err == nil || run != (Run{}) {
				t.Fatalf("run = %+v, err = %v", run, err)
			}
			if branches(t, checkout) != refs || worktrees(t, checkout) != trees || state(t, checkout) != before {
				t.Error("the repository changed")
			}
			if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("worktree directory exists: %v", err)
			}
		})
	}
}

func TestStart(t *testing.T) {
	failure := errors.New("coder gave up")
	for name, coderErr := range map[string]error{"success": nil, "coder fails": failure} {
		t.Run(name, func(t *testing.T) {
			checkout, base := newCheckout(t)
			dirty(t, checkout)
			before := state(t, checkout)
			plan := planFor(base)
			dir := filepath.Join(t.TempDir(), "wt")
			coder := FakeCoder{
				Files:  map[string]string{"out/summary.txt": "done\n", "doc.txt": "rewritten\n"},
				Result: Result{Summary: "wrote a summary"},
				Err:    coderErr,
			}

			run, err := Start(context.Background(), checkout, plan, approve(plan), coder, Options{Dir: dir})
			if !errors.Is(err, coderErr) {
				t.Fatalf("error = %v, want %v", err, coderErr)
			}
			branch := "agency/issue-7-" + plan.Digest()[:12]
			want := Run{
				Worktree:   Worktree{Path: dir, Branch: branch, Base: base},
				PlanDigest: plan.Digest(),
				Result:     Result{Summary: "wrote a summary"},
			}
			if run != want {
				t.Errorf("run = %+v, want %+v", run, want)
			}
			if got := read(t, filepath.Join(dir, "out", "summary.txt")); got != "done\n" {
				t.Errorf("worktree file = %q", got)
			}
			if _, err := os.Lstat(filepath.Join(checkout, "out")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the coder's file reached the checkout: %v", err)
			}
			if got := state(t, checkout); got != before {
				t.Errorf("checkout changed:\n%s\nwas:\n%s", got, before)
			}
			if got := gitT(t, dir, "symbolic-ref", "--short", "HEAD"); got != branch {
				t.Errorf("worktree branch = %s", got)
			}
		})
	}
}

func TestStartChecksOrigin(t *testing.T) {
	const secret = "s3cr3t-token"
	set := func(url string) [][]string { return [][]string{{"remote", "set-url", "origin", url}} }
	tests := []struct {
		name string
		git  [][]string // Run on a checkout whose origin matches the plan.
		want string     // Error substring; empty means success.
	}{
		{"https", nil, ""},
		{"https without suffix", set("https://github.com/example/document-review/"), ""},
		{"https with credential", set("https://user:" + secret + "@github.com/example/document-review.git"), ""},
		{"scp-like ssh", set("git@github.com:example/document-review.git"), ""},
		{"ssh URL", set("ssh://git@github.com:22/example/document-review.git"), ""},
		{"other case", set("https://GitHub.com/Example/Document-Review.git"), ""},
		{"different repo", set("https://github.com/example/other.git"), "different repository"},
		{"different owner", set("git@github.com:other/document-review.git"), "different repository"},
		{"different host", set("https://example.com/example/document-review.git"), "different repository"},
		{"deeper path", set("https://github.com/a/example/document-review.git"), "different repository"},
		{"local path", set("/srv/example/document-review"), "different repository"},
		{"credential, wrong repo", set("https://user:" + secret + "@github.com/example/other.git"), "different repository"},
		{"credential, unparsable", set("https://user:" + secret + "@github.com:bad/example/document-review"), "different repository"},
		{"no origin", [][]string{{"remote", "remove", "origin"}}, "no readable origin"},
		{"two origins", [][]string{{"remote", "set-url", "--add", "origin", "https://user:" + secret + "@github.com/example/document-review.git"}}, "more than one URL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checkout, base := newCheckout(t)
			for _, args := range tt.git {
				gitT(t, checkout, args...)
			}
			plan := planFor(base)
			dir := filepath.Join(t.TempDir(), "wt")
			refs, trees := branches(t, checkout), worktrees(t, checkout)

			run, err := Start(context.Background(), checkout, plan, approve(plan), FakeCoder{}, Options{Dir: dir})
			if tt.want == "" {
				if err != nil || run.Worktree.Path != dir {
					t.Fatalf("run = %+v, err = %v", run, err)
				}
				return
			}
			if err == nil || run != (Run{}) {
				t.Fatalf("run = %+v, err = %v", run, err)
			}
			msg := err.Error()
			if !strings.Contains(msg, "github.com/"+plan.Repo) || !strings.Contains(msg, tt.want) {
				t.Errorf("error = %q, want the expected repository and %q", msg, tt.want)
			}
			if strings.Contains(msg, secret) || strings.Contains(msg, "://") {
				t.Errorf("error carries the URL: %q", msg)
			}
			if branches(t, checkout) != refs || worktrees(t, checkout) != trees {
				t.Error("the repository changed")
			}
			if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("worktree directory exists: %v", err)
			}
		})
	}
}

func TestFakeCoderStaysInWorktree(t *testing.T) {
	coder := FakeCoder{Files: map[string]string{"../escape.txt": "no"}}
	if _, err := coder.Code(context.Background(), t.TempDir(), Plan{}); err == nil {
		t.Fatal("wrote outside the worktree")
	}
}
