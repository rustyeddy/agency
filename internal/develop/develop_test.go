package develop

import (
	"context"
	"errors"
	"fmt"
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
	// Each pair reads the same when its fields are simply concatenated.
	for name, pair := range map[string][2]Plan{
		"repo and issue": {{Repo: "a/b1", Issue: 2}, {Repo: "a/b", Issue: 12}},
		"issue and base": {{Issue: 1, Base: "2c"}, {Issue: 12, Base: "c"}},
		"base and body":  {{Base: "c", Body: "d"}, {Base: "", Body: "cd"}},
	} {
		if pair[0].Digest() == pair[1].Digest() {
			t.Errorf("the %s boundary is ambiguous", name)
		}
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
		{"blank approver", p, Approval{PlanDigest: p.Digest(), Approver: " \t\n"}, "no approver"},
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

func TestPlanValidateBody(t *testing.T) {
	for _, body := range []string{"", " \t\r\n"} {
		p := planFor(strings.Repeat("a", 40))
		p.Body = body
		if err := p.validate(); err == nil || !strings.Contains(err.Error(), "body is empty") {
			t.Errorf("body %q: error = %v", body, err)
		}
	}
}

// Content filters from the repository's configuration must not run during the
// checkout. Each case first proves that a plain git worktree add does run them.
func TestCreateWorktreeDisablesFilters(t *testing.T) {
	tests := []struct {
		name, filter, command string
		conditional           bool // Defined only for worktrees of new branches.
	}{
		{"smudge", "evil", "smudge", false},
		{"process", "evil", "process", false},
		{"dotted name with equals sign", "a.b=c", "smudge", false},
		{"conditional include", "evil", "smudge", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checkout, _ := newCheckout(t)
			write(t, filepath.Join(checkout, ".gitattributes"), "* filter="+tt.filter+"\n", 0o644)
			gitT(t, checkout, "add", ".gitattributes")
			gitT(t, checkout, "commit", "-q", "-m", "attributes")
			base := gitT(t, checkout, "rev-parse", "HEAD")
			// Taken before the filters exist: a required one breaks git status.
			before := state(t, checkout)
			marker := filepath.Join(t.TempDir(), "filter-ran")
			config := filepath.Join(checkout, ".git", "config")
			if tt.conditional {
				config = filepath.Join(checkout, ".git", "extra")
				gitT(t, checkout, "config", "includeIf.onbranch:topic/**.path", config)
			}
			gitT(t, checkout, "config", "--file", config, "filter."+tt.filter+"."+tt.command, "touch '"+marker+"'; cat")
			gitT(t, checkout, "config", "--file", config, "filter."+tt.filter+".required", "true")

			control := exec.Command("git", "worktree", "add", "-q", "-b", "topic/control", filepath.Join(t.TempDir(), "control"), base)
			control.Dir = checkout
			control.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
			out, _ := control.CombinedOutput() // A broken process filter fails.
			if err := os.Remove(marker); err != nil {
				t.Fatalf("the filter does not run for plain git: %v: %s", err, out)
			}

			refs := branches(t, checkout)
			dir := filepath.Join(t.TempDir(), "wt")
			if _, err := CreateWorktree(context.Background(), checkout, base, "topic/new", dir); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the filter ran: %v", err)
			}
			if got := read(t, filepath.Join(dir, "doc.txt")); got != "first\n" {
				t.Errorf("worktree file = %q, want the committed content", got)
			}
			gitT(t, checkout, "config", "--file", config, "--remove-section", "filter."+tt.filter)
			if got := state(t, checkout); got != before {
				t.Errorf("checkout changed:\n%s\nwas:\n%s", got, before)
			}
			if got, want := branches(t, checkout), refs+"\nrefs/heads/topic/new "+base; got != want {
				t.Errorf("branches:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

func TestStartRefusesBranchBelowExisting(t *testing.T) {
	checkout, base := newCheckout(t)
	gitT(t, checkout, "branch", "agency")
	plan := planFor(base)
	dir := filepath.Join(t.TempDir(), "wt")
	refs, trees := branches(t, checkout), worktrees(t, checkout)

	run, err := Start(context.Background(), checkout, plan, approve(plan), FakeCoder{}, Options{Dir: dir})
	if err == nil || run != (Run{}) || !strings.Contains(err.Error(), `branch "agency" already exists`) {
		t.Fatalf("run = %+v, err = %v", run, err)
	}
	if branches(t, checkout) != refs || worktrees(t, checkout) != trees {
		t.Error("the repository changed")
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("worktree directory exists: %v", err)
	}
}

// listing describes what is at path, so that a test can tell it was not touched.
func listing(t *testing.T, path string) string {
	t.Helper()
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) || (err != nil && strings.Contains(err.Error(), "not a directory")) {
		return "absent"
	} else if err != nil {
		t.Fatal(err)
	}
	s := fi.Mode().String()
	if fi.IsDir() {
		entries, err := os.ReadDir(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			s += " " + e.Name()
		}
	}
	return s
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
		want                        string // Error substring.
	}{
		{"non-existent base", checkout, strings.Repeat("0", 40), "new", dir, "is not a commit"},
		{"option as base", checkout, "--all", "new", dir, "invalid base"},
		{"existing branch", checkout, base, "taken", dir, `branch "taken" already exists`},
		{"branch prefix", checkout, base, "group", dir, "prefix of existing branches"},
		{"below a branch", checkout, base, "taken/below", dir, `branch "taken" already exists`},
		{"far below a branch", checkout, base, "group/one/two/three", dir, `branch "group/one" already exists`},
		{"invalid branch", checkout, base, "a..b", dir, "invalid branch name"},
		{"option as branch", checkout, base, "-f", dir, "invalid branch name"},
		{"relative dir", checkout, base, "new", "wt", "must be an absolute"},
		{"unclean dir", checkout, base, "new", outside + "/x/../wt", "must be an absolute"},
		{"dir inside checkout", checkout, base, "new", filepath.Join(checkout, "wt"), "inside the checkout"},
		{"dir inside via symlink", checkout, base, "new", filepath.Join(link, "wt"), "inside the checkout"},
		{"dir through dangling symlink", checkout, base, "new", filepath.Join(dangling, "wt"), "dangling symlink"},
		{"existing dir", checkout, base, "new", outside, "directory " + outside + " already exists"},
		{"not a checkout", t.TempDir(), base, "new", dir, "not a git checkout"},
		{"missing checkout", filepath.Join(outside, "none"), base, "new", dir, "no such file"},
		{"checkout subdirectory", sub, base, "new", dir, "not the root"},
	}
	refs, trees := branches(t, checkout), worktrees(t, checkout)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// A relative dir would be resolved by git in the checkout.
			target := tt.dir
			if !filepath.IsAbs(target) {
				target = filepath.Join(checkout, target)
			}
			before := listing(t, target)
			wt, err := CreateWorktree(context.Background(), tt.checkout, tt.base, tt.branch, tt.dir)
			if err == nil {
				t.Fatalf("created %+v", wt)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %q, want %q", err, tt.want)
			}
			if branches(t, checkout) != refs || worktrees(t, checkout) != trees {
				t.Fatal("a rejected call changed the repository")
			}
			if got := listing(t, target); got != before {
				t.Fatalf("%s is now %q, was %q", target, got, before)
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
	blank := good
	blank.Body = " \n\t"

	tests := []struct {
		name     string
		plan     Plan
		approval Approval
		want     string // Error substring.
	}{
		{"no approval", good, Approval{}, "no approver"},
		{"changed plan", changed, approve(good), "needs a new approval"},
		{"no approver", good, Approval{PlanDigest: good.Digest()}, "no approver"},
		{"blank approver", good, Approval{PlanDigest: good.Digest(), Approver: "  "}, "no approver"},
		{"blank body", blank, approve(blank), "body is empty"},
		{"abbreviated base", short, approve(short), "not a full 40-hex"},
		{"tag object as base", tag, approve(tag), "is not a commit SHA"},
		{"bad repository name", noRepo, approve(noRepo), "is not OWNER/NAME"},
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
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %q, want %q", err, tt.want)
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
			if coderErr != nil {
				want := "start issue 7: coder failed; this call created worktree " + dir + " on branch " + branch +
					" and Start ran no cleanup; the coder may have changed them: " + coderErr.Error()
				if err.Error() != want {
					t.Errorf("error = %q, want %q", err, want)
				}
			}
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
		{"ssh URL", set("ssh://git@github.com/example/document-review.git"), ""},
		{"ssh URL without user", set("ssh://github.com/example/document-review.git"), ""},
		{"scp-like without user", set("github.com:example/document-review.git"), ""},
		{"file scheme", set("file://github.com/example/document-review.git"), "different repository"},
		{"ftp scheme", set("ftp://github.com/example/document-review.git"), "different repository"},
		{"git scheme", set("git://github.com/example/document-review.git"), "different repository"},
		{"http scheme", set("http://github.com/example/document-review.git"), "different repository"},
		{"unknown scheme", set("foo://github.com/example/document-review.git"), "different repository"},
		{"https port", set("https://github.com:8443/example/document-review.git"), "different repository"},
		{"https default port", set("https://github.com:443/example/document-review.git"), "different repository"},
		{"ssh port", set("ssh://git@github.com:2222/example/document-review.git"), "different repository"},
		{"ssh default port", set("ssh://git@github.com:22/example/document-review.git"), "different repository"},
		{"query", set("https://github.com/example/document-review.git?ref=x"), "different repository"},
		{"empty query", set("https://github.com/example/document-review?"), "different repository"},
		{"fragment", set("https://github.com/example/document-review.git#x"), "different repository"},
		{"empty fragment", set("https://github.com/example/document-review#"), "different repository"},
		{"scp-like query", set("git@github.com:example/document-review.git?x"), "different repository"},
		{"scp-like fragment", set("git@github.com:example/document-review.git#x"), "different repository"},
		{"other case", set("https://GitHub.com/Example/Document-Review.git"), ""},
		{"trailing space", set("https://github.com/example/document-review.git "), "different repository"},
		{"trailing tab", set("https://github.com/example/document-review\t"), "different repository"},
		{"scp-like trailing space", set("git@github.com:example/document-review.git "), "different repository"},
		{"different repo", set("https://github.com/example/other.git"), "different repository"},
		{"different owner", set("git@github.com:other/document-review.git"), "different repository"},
		{"different host", set("https://example.com/example/document-review.git"), "different repository"},
		{"deeper path", set("https://github.com/a/example/document-review.git"), "different repository"},
		{"local path", set("/srv/example/document-review"), "different repository"},
		{"credential, wrong repo", set("https://user:" + secret + "@github.com/example/other.git"), "different repository"},
		{"credential, unparsable", set("https://user:" + secret + "@github.com:bad/example/document-review"), "different repository"},
		{"double slash", set("https://github.com//example/document-review.git"), "different repository"},
		{"trailing double slash", set("https://github.com/example/document-review//"), "different repository"},
		{"encoded slash", set("https://github.com/example%2Fdocument-review.git"), "different repository"},
		{"encoded letter", set("https://github.com/example/%64ocument-review.git"), "different repository"},
		{"scp-like double slash", set("git@github.com://example/document-review.git"), "different repository"},
		{"scp-like leading slash", set("github.com:/example/document-review.git"), "different repository"},
		{"scp-like leading slash with user", set("git@github.com:/example/document-review"), "different repository"},
		{"rewritten to add a space", [][]string{
			{"config", "url.https://github.com/example/document-review.git .insteadOf", "https://github.com/example/document-review.git"},
		}, "rewritten to a different repository"},
		{"rewritten to github", [][]string{
			{"remote", "set-url", "origin", "file:///tmp/example/x.git"},
			{"config", "url.https://github.com/example/document-review.git.insteadOf", "file:///tmp/example/x.git"},
		}, "different repository"},
		{"rewritten by prefix", [][]string{
			{"remote", "set-url", "origin", "file:///tmp/example/document-review.git"},
			{"config", "url.https://github.com/.insteadOf", "file:///tmp/"},
		}, "different repository"},
		{"rewritten away from github", [][]string{
			{"config", "url.file:///tmp/.insteadOf", "https://github.com/"},
		}, "rewritten to a different repository"},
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

// A conditional include can rewrite the origin only on the new branch, so the
// original checkout passes and the new worktree must be checked too.
func TestStartChecksOriginInWorktree(t *testing.T) {
	checkout, base := newCheckout(t)
	gitT(t, checkout, "config", "includeIf.onbranch:agency/**.path", "rewrite")
	gitT(t, checkout, "config", "--file", filepath.Join(checkout, ".git", "rewrite"),
		"url.https://github.com/example/other.git.insteadOf", "https://github.com/example/document-review.git")
	if got := gitT(t, checkout, "remote", "get-url", "origin"); got != "https://github.com/example/document-review.git" {
		t.Fatalf("origin on main = %q", got)
	}
	before := state(t, checkout)
	plan := planFor(base)
	dir := filepath.Join(t.TempDir(), "wt")
	calls := 0
	coder := FakeCoder{Func: func(context.Context, string, Plan) (Result, error) {
		calls++
		return Result{}, nil
	}}

	run, err := Start(context.Background(), checkout, plan, approve(plan), coder, Options{Dir: dir})
	branch := branchFor(plan)
	want := Run{Worktree: Worktree{Path: dir, Branch: branch, Base: base}, PlanDigest: plan.Digest()}
	if err == nil || run != want {
		t.Fatalf("run = %+v, err = %v, want %+v and an error", run, err, want)
	}
	for _, part := range []string{
		"this call created worktree " + dir + " on branch " + branch + " and left them in place",
		"Start did not run the coder", "rewritten to a different repository",
	} {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("error = %q, want %q", err, part)
		}
	}
	if calls != 0 {
		t.Errorf("the coder was called %d times", calls)
	}
	if got := read(t, filepath.Join(dir, "doc.txt")); got != "first\n" {
		t.Errorf("worktree file = %q", got)
	}
	if got := gitT(t, checkout, "rev-parse", "--verify", "refs/heads/"+branch); got != base {
		t.Errorf("branch = %s, want %s", got, base)
	}
	if got := state(t, checkout); got != before {
		t.Errorf("checkout changed:\n%s\nwas:\n%s", got, before)
	}
}

// Cut-off output must never be taken for the whole answer.
func TestGitRejectsTruncatedOutput(t *testing.T) {
	checkout, _ := newCheckout(t)
	gitT(t, checkout, "config", "test.long", strings.Repeat("x", 70<<10))
	if out, err := git(context.Background(), checkout, "config", "--get", "test.long"); err == nil || out != "" {
		t.Fatalf("got %d bytes, err = %v", len(out), err)
	}
}

func TestFakeCoderStaysInWorktree(t *testing.T) {
	coder := FakeCoder{Files: map[string]string{"../escape.txt": "no"}}
	if _, err := coder.Code(context.Background(), t.TempDir(), Plan{}); err == nil {
		t.Fatal("wrote outside the worktree")
	}
}

// wrapGit puts a git in front of the real one that logs each command with the
// configuration it was given, and runs the shell code in before first.
func wrapGit(t *testing.T, before string) (log string) {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	log = filepath.Join(bin, "log")
	write(t, filepath.Join(bin, "git"), "#!/bin/sh\n"+
		"{ echo \"cmd $*\"; env | grep '^GIT_CONFIG_'; } >>'"+log+"'\n"+
		before+"\nexec '"+real+"' \"$@\"\n", 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

// assertLeft fails unless a failure after the add reported and kept the
// worktree and branch, and left the checkout alone.
func assertLeft(t *testing.T, checkout, dir, base, before string, wt Worktree, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("no error")
	}
	if want := (Worktree{Path: dir, Branch: "topic/new", Base: base}); wt != want {
		t.Errorf("worktree = %+v, want %+v", wt, want)
	}
	assertReportsLeft(t, dir, "topic/new", base, err)
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		t.Errorf("the worktree is gone: %v", err)
	}
	if got := gitT(t, checkout, "rev-parse", "--verify", "refs/heads/topic/new"); got != base {
		t.Errorf("branch = %s, want %s", got, base)
	}
	if got := state(t, checkout); got != before {
		t.Errorf("checkout changed:\n%s\nwas:\n%s", got, before)
	}
}

// assertReportsLeft fails unless err names what was left and carries no
// command that would delete it.
func assertReportsLeft(t *testing.T, dir, branch, base string, err error) {
	t.Helper()
	msg := err.Error()
	for _, want := range []string{
		"check out worktree " + dir + " on branch " + branch + " at base " + base, "left in place",
		"CreateWorktree performed no cleanup, and ownership of them has not been established; check before deciding what to do with them",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error = %q, want %q", msg, want)
		}
	}
	for _, banned := range []string{"branch -D", "worktree remove"} {
		if strings.Contains(msg, banned) {
			t.Errorf("error = %q, must not contain %q", msg, banned)
		}
	}
}

// assertNoDelete fails if git was asked to remove anything.
func assertNoDelete(t *testing.T, log string) {
	t.Helper()
	got := read(t, log)
	for _, cmd := range []string{"cmd worktree remove", "cmd worktree prune", "cmd branch", "cmd update-ref"} {
		if strings.Contains(got, cmd) {
			t.Errorf("git ran %q:\n%s", cmd, got)
		}
	}
}

func TestCreateWorktreeFailureAfterAddKeepsEverything(t *testing.T) {
	// $PWD tells the queries made inside the new worktree from earlier ones.
	inWorktree := func(pattern string) string {
		return `[ "$PWD" = "$DIR" ] && case "$*" in *'` + pattern + `'*) echo injected >&2; exit 2;; esac`
	}
	tests := []struct {
		name, script string
		cancel       bool // Cancel ctx once git has added the worktree.
		want         string
	}{
		{"checkout fails", `[ "$1" = read-tree ] && { echo injected >&2; exit 1; }`, false, "injected"},
		{"filter list fails", inWorktree(`^filter`), false, "list content filters"},
		{"hook list fails", inWorktree(`^hook`), false, "list configured hooks"},
		{"cancelled after add", `[ "$1 $2" = "worktree add" ] && { "$REAL" "$@" || exit; : >"$FLAG"; sleep 1; exit 0; }`, true, "context canceled"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checkout, base := newCheckout(t)
			dirty(t, checkout)
			before := state(t, checkout)
			dir := filepath.Join(t.TempDir(), "wt")
			real, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			flag := filepath.Join(t.TempDir(), "added")
			path := os.Getenv("PATH")
			log := wrapGit(t, "REAL='"+real+"'; FLAG='"+flag+"'; DIR='"+dir+"'\n"+tt.script)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.cancel {
				go func() {
					for ctx.Err() == nil {
						if _, err := os.Stat(flag); err == nil {
							cancel()
						}
						time.Sleep(5 * time.Millisecond)
					}
				}()
			}

			wt, err := CreateWorktree(ctx, checkout, base, "topic/new", dir)
			t.Setenv("PATH", path)
			assertLeft(t, checkout, dir, base, before, wt, err)
			assertNoDelete(t, log)
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %q, want %q", err, tt.want)
			}
			if tt.cancel && !errors.Is(err, context.Canceled) {
				t.Errorf("error = %v, want context.Canceled", err)
			}
		})
	}
}

// git adds a worktree into an existing empty directory, so one that another
// process made after validation may become the worktree. It, and what is put in
// it, must survive a later failure.
func TestCreateWorktreeKeepsDirectoryMadeAfterValidation(t *testing.T) {
	checkout, base := newCheckout(t)
	before := state(t, checkout)
	dir := filepath.Join(t.TempDir(), "wt")
	path := os.Getenv("PATH")
	log := wrapGit(t, `[ "$1 $2" = "worktree add" ] && { mkdir '`+dir+`' || exit 3; }
[ "$1" = read-tree ] && { echo theirs >keep.txt; exit 1; }`)

	wt, err := CreateWorktree(context.Background(), checkout, base, "topic/new", dir)
	t.Setenv("PATH", path)
	assertLeft(t, checkout, dir, base, before, wt, err)
	assertNoDelete(t, log)
	if got := read(t, filepath.Join(dir, "keep.txt")); got != "theirs\n" {
		t.Errorf("file = %q", got)
	}
}

func TestStartReportsFailedCheckout(t *testing.T) {
	checkout, base := newCheckout(t)
	plan := planFor(base)
	dir := filepath.Join(t.TempDir(), "wt")
	path := os.Getenv("PATH")
	log := wrapGit(t, `[ "$1" = read-tree ] && exit 1`)
	coder := FakeCoder{Func: func(context.Context, string, Plan) (Result, error) {
		t.Error("coder was called")
		return Result{}, nil
	}}

	run, err := Start(context.Background(), checkout, plan, approve(plan), coder, Options{Dir: dir})
	t.Setenv("PATH", path)
	branch := branchFor(plan)
	want := Run{Worktree: Worktree{Path: dir, Branch: branch, Base: base}, PlanDigest: plan.Digest()}
	if err == nil || run != want {
		t.Fatalf("run = %+v, err = %v, want %+v and an error", run, err, want)
	}
	assertReportsLeft(t, dir, branch, base, err)
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("the worktree is gone: %v", err)
	}
	gitT(t, checkout, "rev-parse", "--verify", "refs/heads/"+branch)
	assertNoDelete(t, log)
}

func TestOneLine(t *testing.T) {
	for out, ok := range map[string]bool{
		"a\n": true, " a \r\n": true, "a": true,
		"": false, "\n": false, "a\n\n": false, "a\nb\n": false, "\na\n": false,
	} {
		got, gotOK := oneLine(out)
		if gotOK != ok || (ok && got != strings.TrimSuffix(out, "\n")) {
			t.Errorf("oneLine(%q) = %q, %v", out, got, gotOK)
		}
	}
}

// A failed "git worktree add" removes nothing: the branch and directory may be
// another caller's.
func TestCreateWorktreeFailedAddRemovesNothing(t *testing.T) {
	checkout, base := newCheckout(t)
	dir := filepath.Join(t.TempDir(), "wt")
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	// Another caller wins the race between validation and the add.
	log := wrapGit(t, `[ "$1 $2" = "worktree add" ] && '`+real+`' "$@"`)
	wt, err := CreateWorktree(context.Background(), checkout, base, "topic/new", dir)
	if err == nil || wt != (Worktree{}) {
		t.Fatalf("worktree = %+v, err = %v", wt, err)
	}
	for _, want := range []string{"add worktree " + dir + " on branch topic/new", "state is unknown", "may or may not", "this package ran no cleanup"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want %q", err, want)
		}
	}
	assertNoDelete(t, log)
	gitT(t, checkout, "rev-parse", "--verify", "refs/heads/topic/new")
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("the other caller's worktree is gone: %v", err)
	}
}

// A context cancelled before the add begins creates nothing.
func TestCreateWorktreeCancelledBeforeAdd(t *testing.T) {
	for _, when := range []string{"before the call", "while listing hooks", "after listing hooks"} {
		t.Run(when, func(t *testing.T) {
			during := when == "while listing hooks"
			checkout, base := newCheckout(t)
			refs, trees := branches(t, checkout), worktrees(t, checkout)
			dir := filepath.Join(t.TempDir(), "wt")
			flag := filepath.Join(t.TempDir(), "listing")
			path := os.Getenv("PATH")
			log := wrapGit(t, `case "$*" in *includeif*) : >'`+flag+`'; [ '`+fmt.Sprint(during)+`' = true ] && sleep 1;; esac`)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			listed := false
			if when == "after listing hooks" {
				old := hooksListed
				t.Cleanup(func() { hooksListed = old })
				hooksListed = func() { listed = true; cancel() }
			} else if during {
				go func() {
					for ctx.Err() == nil {
						if _, err := os.Stat(flag); err == nil {
							cancel()
						}
						time.Sleep(5 * time.Millisecond)
					}
				}()
			} else {
				cancel()
			}

			wt, err := CreateWorktree(ctx, checkout, base, "topic/new", dir)
			t.Setenv("PATH", path)
			if !errors.Is(err, context.Canceled) || wt != (Worktree{}) {
				t.Fatalf("worktree = %+v, err = %v, want an empty one and context.Canceled", wt, err)
			}
			if when == "after listing hooks" && !listed {
				t.Error("hook discovery did not succeed")
			}
			// A call cancelled from the start may not get as far as running git.
			if got, err := os.ReadFile(log); err == nil && strings.Contains(string(got), "cmd worktree add") {
				t.Errorf("the add ran:\n%s", got)
			}
			if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("worktree directory exists: %v", err)
			}
			if branches(t, checkout) != refs || worktrees(t, checkout) != trees {
				t.Error("the repository changed")
			}
		})
	}
}

// More filters than the enumeration can hold must not let any of them run.
func TestCreateWorktreeTooManyFilters(t *testing.T) {
	checkout, _ := newCheckout(t)
	write(t, filepath.Join(checkout, ".gitattributes"), "* filter=zz-last\n", 0o644)
	gitT(t, checkout, "add", ".gitattributes")
	gitT(t, checkout, "commit", "-q", "-m", "attributes")
	base := gitT(t, checkout, "rev-parse", "HEAD")
	before := state(t, checkout)
	marker := filepath.Join(t.TempDir(), "filter-ran")
	var config strings.Builder
	for i := range 3000 {
		fmt.Fprintf(&config, "[filter \"padding-%032d\"]\n\tsmudge = cat\n", i)
	}
	fmt.Fprintf(&config, "[filter \"zz-last\"]\n\tsmudge = touch '%s'; cat\n", marker)
	path := filepath.Join(checkout, ".git", "config")
	original := read(t, path)
	write(t, path, original+config.String(), 0o644)
	dir := filepath.Join(t.TempDir(), "wt")

	wt, err := CreateWorktree(context.Background(), checkout, base, "topic/new", dir)
	if err == nil || !strings.Contains(err.Error(), "list content filters") || !strings.Contains(err.Error(), "exceeded") {
		t.Fatalf("error = %v, want an incomplete filter list", err)
	}
	if _, err := os.Lstat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the filter ran: %v", err)
	}
	write(t, path, original, 0o644)
	assertLeft(t, checkout, dir, base, before, wt, err)
}

// Every configured hook, one behind a conditional include too, is overridden
// for both git commands that write. This holds on any git version.
func TestCreateWorktreeOverridesConfigHooks(t *testing.T) {
	checkout, base := newCheckout(t)
	gitT(t, checkout, "config", "hook.evil.command", "false")
	gitT(t, checkout, "config", "includeIf.onbranch:topic/**.path", "extra")
	gitT(t, checkout, "config", "--file", filepath.Join(checkout, ".git", "extra"), "includeIf.gitdir:**/worktrees/**.path", "nested")
	gitT(t, checkout, "config", "--file", filepath.Join(checkout, ".git", "nested"), "hook.a.b=c.command", "false")
	log := wrapGit(t, "")
	if _, err := CreateWorktree(context.Background(), checkout, base, "topic/new", filepath.Join(t.TempDir(), "wt")); err != nil {
		t.Fatal(err)
	}
	commands := strings.Split(read(t, log), "cmd ")
	for _, prefix := range []string{"worktree add", "read-tree"} {
		var env string
		for _, c := range commands {
			if strings.HasPrefix(c, prefix) {
				env = c
			}
		}
		lines := map[string]string{}
		for _, line := range strings.Split(env, "\n") {
			if k, v, ok := strings.Cut(line, "="); ok {
				lines[k] = v
			}
		}
		config := map[string]string{}
		for k, v := range lines {
			if n, ok := strings.CutPrefix(k, "GIT_CONFIG_KEY_"); ok {
				config[v] = lines["GIT_CONFIG_VALUE_"+n]
			}
		}
		for _, name := range []string{"hook.evil", "hook.a.b=c"} {
			if config[name+".command"] != "true" || config[name+".enabled"] != "false" {
				t.Errorf("%s: %s is not overridden: %v", prefix, name, config)
			}
		}
	}
}

// A configured hook must not run. A git without configured hooks cannot show
// that, and the test says so.
func TestCreateWorktreeConfigHookDoesNotRun(t *testing.T) {
	checkout, base := newCheckout(t)
	marker := filepath.Join(t.TempDir(), "hook-ran")
	for _, event := range []string{"reference-transaction", "post-checkout", "post-index-change"} {
		gitT(t, checkout, "config", "--add", "hook.evil.event", event)
	}
	gitT(t, checkout, "config", "hook.evil.command", "touch '"+marker+"'")
	gitT(t, checkout, "branch", "control")
	_, err := os.Lstat(marker)
	supported := err == nil
	if supported {
		if err := os.Remove(marker); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := CreateWorktree(context.Background(), checkout, base, "topic/new", filepath.Join(t.TempDir(), "wt")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the configured hook ran: %v", err)
	}
	if !supported {
		t.Skipf("%s does not run hook.<name>.command, so disabling it is not proven here", gitT(t, checkout, "version"))
	}
}
