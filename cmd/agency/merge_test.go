//go:build unix

package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	noChecks   = `{"total_count":0,"check_runs":[]}`
	noStatuses = `{"state":"pending","total_count":0,"statuses":[]}`
)

// newMergeRig is a published approved run, with no checks reported.
func newMergeRig(t *testing.T) *publishRig {
	t.Helper()
	p := newPublishRig(t)
	p.published()
	return p
}

// published puts the run's branch and its draft pull request on GitHub, and sets
// up the pull.
func (p *publishRig) published() {
	p.t.Helper()
	p.git("push", "-q", p.bare, p.head+":refs/heads/"+p.branch)
	p.has(p.openPR())
	p.allows(true, true)
	p.reply("checks", noChecks)
	p.reply("status", noStatuses)
	// Only the pull reads this, so that nothing reaches the network.
	config := filepath.Join(p.t.TempDir(), "gitconfig")
	p.write(config, "[url \""+p.bare+"\"]\n\tinsteadOf = https://github.com/acme/tiny.git\n")
	p.t.Setenv("GIT_CONFIG_GLOBAL", config)
}

// openPR is the pull request with what only its own record has.
func (p *publishRig) openPR() string {
	return strings.Replace(p.pull(), `"state":"open"`, `"state":"open","merged":false,"mergeable":true`, 1)
}

func (p *publishRig) reply(name, text string) { p.write(filepath.Join(p.gh, name), text) }

func (p *publishRig) allows(merge, squash bool) {
	p.reply("repo", fmt.Sprintf(`{"default_branch":"main","allow_merge_commit":%t,"allow_squash_merge":%t}`, merge, squash))
}

// calls is the arguments of each recorded call of a kind, "ready" or "put".
func (p *publishRig) calls(kind string) [][]string {
	p.t.Helper()
	names, err := filepath.Glob(filepath.Join(p.gh, kind+".*"))
	if err != nil {
		p.t.Fatal(err)
	}
	var calls [][]string
	for _, name := range names {
		data, err := os.ReadFile(name)
		if err != nil {
			p.t.Fatal(err)
		}
		calls = append(calls, strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00"))
	}
	return calls
}

func (p *publishRig) merge(args ...string) (string, error) {
	p.t.Helper()
	return runCLI(p.t, append([]string{"develop", "merge", p.run.RunID}, args...)...)
}

func (p *publishRig) mergeDigest() (out, digest string) {
	p.t.Helper()
	out, err := p.merge()
	if err != nil {
		p.t.Fatal(err)
	}
	_, digest, ok := strings.Cut(out, "--approve ")
	if !ok {
		p.t.Fatalf("no digest:\n%s", out)
	}
	return out, strings.TrimSpace(digest)
}

// remoteMain is the commit of main in the repository that stands for GitHub's.
func (p *publishRig) remoteMain() string {
	p.t.Helper()
	out, err := exec.Command("git", "--git-dir="+p.bare, "rev-parse", "refs/heads/main").Output()
	if err != nil {
		p.t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

// cleanedUp checks that the run's worktree and branch are gone.
func (p *publishRig) cleanedUp() {
	p.t.Helper()
	if _, err := os.Lstat(p.run.Worktree.Path); !errors.Is(err, os.ErrNotExist) {
		p.t.Errorf("the worktree is there: %v", err)
	}
	if got := p.git("for-each-ref", "refs/heads/"+p.branch); got != "" {
		p.t.Errorf("the branch is left: %s", got)
	}
}

// stillThere checks that the run's worktree and branch are there.
func (p *publishRig) stillThere() {
	p.t.Helper()
	if _, err := os.Stat(p.run.Worktree.Path); err != nil {
		p.t.Errorf("the worktree: %v", err)
	}
	p.git("rev-parse", "--verify", "refs/heads/"+p.branch)
}

func TestDevelopMerge(t *testing.T) {
	p := newMergeRig(t)
	p.reply("checks", `{"total_count":2,"check_runs":[{"name":"a","status":"completed","conclusion":"success"},`+
		`{"name":"b","status":"completed","conclusion":"skipped"}]}`)
	p.reply("status", `{"state":"success","total_count":1,"statuses":[{"context":"c","state":"success"}]}`)
	state := func() []any {
		return []any{p.git("for-each-ref"), p.git("worktree", "list", "--porcelain"), p.refs(), p.git("rev-parse", "HEAD")}
	}
	before, ghFiles := state(), fileBytes(t, p.gh)

	out, digest := p.mergeDigest()
	for _, want := range []string{`Repository:   "acme/tiny"`, "Run:          " + p.run.RunID, `#3 "` + pullTitle + `"`, `"` + pullURL + `"`,
		"Draft:        yes", "Commit:       " + p.head, `Base:         "main" at ` + p.run.Plan.Base, "Method:       merge",
		"Checks:       3 passed", fmt.Sprintf("  worktree %q\n", p.run.Worktree.Path), "  branch " + p.branch + " at " + p.head,
		"Read the pull request", "Nothing was changed."} {
		if !strings.Contains(out, want) {
			t.Errorf("the preview lacks %q:\n%s", want, out)
		}
	}
	if !slices.Equal(before, state()) || !maps.Equal(ghFiles, fileBytes(t, p.gh)) {
		t.Fatal("the preview wrote something")
	}

	out, err := p.merge("--approve", digest)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{"Merged:       #3", "Checkout:     updated", "Removed:"} {
		if !strings.Contains(out, want) {
			t.Errorf("the output lacks %q:\n%s", want, out)
		}
	}
	ready := []string{"pr", "ready", "3", "--repo", "github.com/acme/tiny"}
	if got := p.calls("ready"); len(got) != 1 || !slices.Equal(got[0], ready) {
		t.Errorf("ready: %q", got)
	}
	put := []string{"api", "--hostname", "github.com", "repos/acme/tiny/pulls/3/merge", "--method", "PUT",
		"-f", "merge_method=merge", "-f", "sha=" + p.head}
	if got := p.calls("put"); len(got) != 1 || !slices.Equal(got[0], put) {
		t.Errorf("put: %q", got)
	}
	if got, want := p.git("rev-parse", "HEAD"), p.remoteMain(); got != want || got == p.run.Plan.Base {
		t.Errorf("the checkout is at %s, GitHub at %s", got, want)
	}
	p.cleanedUp()

	if _, err := p.merge(); err == nil || !strings.Contains(err.Error(), "merged already") {
		t.Errorf("again: %v", err)
	}
}

func TestDevelopMergeSquashNotADraft(t *testing.T) {
	p := newMergeRig(t)
	p.has(strings.Replace(p.openPR(), `"draft":true`, `"draft":false`, 1))
	p.allows(false, true)
	out, digest := p.mergeDigest()
	for _, want := range []string{"Draft:        no", "Method:       squash", "Checks:       none reported"} {
		if !strings.Contains(out, want) {
			t.Errorf("the preview lacks %q:\n%s", want, out)
		}
	}
	if out, err := p.merge("--approve", digest); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := p.calls("put"); len(p.calls("ready")) != 0 || len(got) != 1 || !slices.Contains(got[0], "merge_method=squash") {
		t.Errorf("ready: %q, put: %q", p.calls("ready"), got)
	}
}

func TestDevelopMergeRefuses(t *testing.T) {
	pull := func(old, new string) func(*publishRig) {
		return func(p *publishRig) {
			pr := p.openPR()
			if !strings.Contains(pr, old) {
				p.t.Fatalf("no %q in %s", old, pr)
			}
			p.has(strings.Replace(pr, old, new, 1))
		}
	}
	// A run that was not approved has no preview, and so no digest of its own.
	notApproved := func(t *testing.T) *publishRig {
		r := newDevRig(t)
		r.coder = func(context.Context, string) error { return errors.New("boom") }
		out, _ := r.start("--host-checks", "--approve", r.digest())
		return publishing(r, decodeReport(t, out))
	}
	for name, c := range map[string]struct {
		change func(p *publishRig)
		want   string
		digest string // Instead of the preview's, which is then not tried alone.
		rig    func(t *testing.T) *publishRig
	}{
		"wrong digest":     {change: func(*publishRig) {}, want: "not what was approved", digest: strings.Repeat("0", 64)},
		"run not approved": {want: "not approved", rig: notApproved},
		"no pull request":  {change: func(p *publishRig) { p.reply("pulls", "[]") }, want: "agency develop publish"},
		"already merged":   {change: pull(`"state":"open","merged":false`, `"state":"closed","merged":true`), want: "git pull --ff-only"},
		"another head": {change: func(p *publishRig) {
			p.has(strings.Replace(p.openPR(), p.head, p.run.Plan.Base, 1))
		}, want: "its head is at"},
		"moved base":      {change: func(p *publishRig) { p.commit("other.txt", "x") }, want: "agency develop recheck"},
		"mergeable false": {change: pull(`"mergeable":true`, `"mergeable":false`), want: "not mergeable"},
		"mergeable null":  {change: pull(`"mergeable":true`, `"mergeable":null`), want: "try again shortly"},
		"check failed": {change: func(p *publishRig) {
			p.reply("checks", `{"total_count":1,"check_runs":[{"name":"lint","status":"completed","conclusion":"failure"}]}`)
		}, want: `check "lint" did not pass`},
		"check running": {change: func(p *publishRig) {
			p.reply("checks", `{"total_count":1,"check_runs":[{"name":"test","status":"in_progress","conclusion":null}]}`)
		}, want: `check "test" is not finished`},
		"more check runs": {change: func(p *publishRig) { p.reply("checks", `{"total_count":101,"check_runs":[]}`) }, want: "returned only"},
		"failed status": {change: func(p *publishRig) {
			p.reply("status", `{"state":"failure","total_count":1,"statuses":[{"context":"ci/old","state":"failure"}]}`)
		}, want: `check "ci/old" did not pass`},
		"status on the second page": {change: func(p *publishRig) {
			p.reply("status", `{"state":"pending","total_count":2,"statuses":[{"context":"ci/ok","state":"success"}]}`)
			p.reply("status.2", `{"state":"pending","total_count":2,"statuses":[{"context":"ci/slow","state":"pending"}]}`)
		}, want: `check "ci/slow" did not pass`},
		"no method": {change: func(p *publishRig) { p.allows(false, false) }, want: "by hand"},
		"changed file": {change: func(p *publishRig) {
			p.write(filepath.Join(p.run.Worktree.Path, "summary.txt"), "two\n")
		}, want: "changes or untracked"},
	} {
		t.Run(name, func(t *testing.T) {
			var p *publishRig
			var calls [][]string
			switch {
			case c.rig != nil:
				p = c.rig(t)
				calls = [][]string{nil, {"--approve", strings.Repeat("0", 64)}}
			case c.digest != "":
				p = newMergeRig(t)
				calls = [][]string{{"--approve", c.digest}}
			default:
				p = newMergeRig(t)
				_, digest := p.mergeDigest()
				calls = [][]string{nil, {"--approve", digest}}
			}
			if c.change != nil {
				c.change(p)
			}
			state := func() []any {
				return []any{p.git("for-each-ref"), p.git("worktree", "list", "--porcelain"), p.refs(),
					p.git("rev-parse", "HEAD"), p.git("symbolic-ref", "HEAD"), p.git("status", "--porcelain")}
			}
			before := state()
			for _, args := range calls {
				out, err := p.merge(args...)
				if err == nil || !strings.Contains(err.Error(), c.want) || out != "" {
					t.Fatalf("%v: lacks %q: %v\n%s", args, c.want, err, out)
				}
			}
			if len(p.calls("ready")) != 0 || len(p.calls("put")) != 0 || !slices.Equal(before, state()) {
				t.Error("something was written")
			}
			p.stillThere()
		})
	}
}

// A refusal after the pull request was marked ready sent no merge request, so
// the same digest merges once what refused it has passed.
func TestDevelopMergeRefusedAfterReady(t *testing.T) {
	p := newMergeRig(t)
	_, digest := p.mergeDigest()
	p.reply("checks.ready", `{"total_count":1,"check_runs":[{"name":"lint","status":"completed","conclusion":"failure"}]}`)
	out, err := p.merge("--approve", digest)
	if err == nil || out != "" {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{"pull request " + pullURL + " is not merged, though it may now be marked ready: ", `check "lint" did not pass`,
		". No merge request was sent: you can run the same command again"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error lacks %q: %v", want, err)
		}
	}
	if len(p.calls("ready")) != 1 || len(p.calls("put")) != 0 {
		t.Fatalf("ready: %q, put: %q", p.calls("ready"), p.calls("put"))
	}
	p.stillThere()

	p.reply("checks", noChecks)
	if out, err := p.merge("--approve", digest); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(p.calls("ready")) != 1 || len(p.calls("put")) != 1 {
		t.Errorf("ready: %q, put: %q", p.calls("ready"), p.calls("put"))
	}
	p.cleanedUp()
}

func TestDevelopMergeJournalInWorktree(t *testing.T) {
	p := newMergeRig(t)
	p.write(filepath.Join(p.checkout, ".git", "info", "exclude"), "journal/\n")
	dir := filepath.Join(p.run.Worktree.Path, "journal")
	if err := os.CopyFS(dir, os.DirFS(filepath.Join(p.state, "agency", "journal"))); err != nil {
		t.Fatal(err)
	}
	if _, err := p.merge("--journal", dir); err == nil || !strings.Contains(err.Error(), "is inside worktree") ||
		!strings.Contains(err.Error(), "give --journal") {
		t.Fatal(err)
	}
}

func TestDevelopMergePutFails(t *testing.T) {
	t.Run("not merged", func(t *testing.T) {
		p := newMergeRig(t)
		_, digest := p.mergeDigest()
		p.reply("merge-fail-before", "")
		head, main := p.git("rev-parse", "HEAD"), p.remoteMain()
		out, err := p.merge("--approve", digest)
		if err == nil || out != "" || !strings.Contains(err.Error(), "is not merged") || !strings.Contains(err.Error(), "boom merge") {
			t.Fatalf("%v\n%s", err, out)
		}
		if len(p.calls("put")) != 1 || p.git("rev-parse", "HEAD") != head || p.remoteMain() != main {
			t.Error("retried, pulled or merged")
		}
		p.stillThere()
	})
	t.Run("merged", func(t *testing.T) {
		p := newMergeRig(t)
		_, digest := p.mergeDigest()
		p.reply("merge-fail-after", "")
		out, err := p.merge("--approve", digest)
		if err != nil || len(p.calls("put")) != 1 || p.git("rev-parse", "HEAD") != p.remoteMain() {
			t.Fatalf("%v\n%s", err, out)
		}
		p.cleanedUp()
	})
	for name, fails := range map[string]bool{"merged with another head": false, "merged with another head, PUT fails": true} {
		t.Run(name, func(t *testing.T) {
			p := newMergeRig(t)
			_, digest := p.mergeDigest()
			other := strings.Repeat("1", 40)
			p.reply("merge-other-head", other)
			if fails {
				p.reply("merge-fail-after", "")
			}
			head := p.git("rev-parse", "HEAD")
			out, err := p.merge("--approve", digest)
			if err == nil || out != "" || !strings.HasPrefix(err.Error(), "pull request "+pullURL+" is merged") {
				t.Fatalf("%v\n%s", err, out)
			}
			want := []string{other, p.head, "`git pull --ff-only origin main`", "agency develop cleanup " + p.run.RunID}
			if fails {
				want = append(want, "boom merge")
			}
			for _, w := range want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("the error lacks %q: %v", w, err)
				}
			}
			if len(p.calls("put")) != 1 || p.git("rev-parse", "HEAD") != head {
				t.Error("retried or pulled")
			}
			p.stillThere()
		})
	}
}

func TestDevelopMergeOtherBranch(t *testing.T) {
	p := newMergeRig(t)
	p.git("switch", "-q", "-c", "mine")
	_, digest := p.mergeDigest()
	main := p.git("rev-parse", "refs/heads/main")
	out, err := p.merge("--approve", digest)
	if err != nil || !strings.Contains(out, "not touched") {
		t.Fatalf("%v\n%s", err, out)
	}
	if p.git("symbolic-ref", "HEAD") != "refs/heads/mine" || p.git("rev-parse", "HEAD") != main ||
		p.git("rev-parse", "refs/heads/main") != main || p.remoteMain() == main {
		t.Error("the checkout was touched, or nothing was merged")
	}
	p.cleanedUp()
}

func TestDevelopMergePullFails(t *testing.T) {
	r := newDevRig(t)
	r.coder = func(_ context.Context, dir string) error {
		return os.WriteFile(filepath.Join(dir, "README.md"), []byte("new\n"), 0o644)
	}
	p := publishing(r, approvedRun(r))
	p.published()
	readme := filepath.Join(p.checkout, "README.md")
	p.write(readme, "mine\n")
	_, digest := p.mergeDigest()
	head := p.git("rev-parse", "HEAD")
	out, err := p.merge("--approve", digest)
	if err == nil || !strings.HasPrefix(err.Error(), "pull request "+pullURL+" is merged") ||
		!strings.Contains(err.Error(), "`git pull --ff-only origin main` in ") || !strings.Contains(out, "NOT updated") {
		t.Fatalf("%v\n%s", err, out)
	}
	data, err := os.ReadFile(readme)
	if err != nil || string(data) != "mine\n" || p.git("rev-parse", "HEAD") != head || p.remoteMain() == head {
		t.Errorf("the edit %q: %v", data, err)
	}
	p.cleanedUp()
}

// The merge is done when the cleanup fails, and the error says both.
func TestDevelopMergeCleanupFails(t *testing.T) {
	p := newMergeRig(t)
	_, digest := p.mergeDigest()
	// The pull runs the operator's hooks, after the plan was made.
	hook := filepath.Join(p.checkout, ".git", "hooks", "post-merge")
	script := "#!/bin/sh\necho x > '" + filepath.Join(p.run.Worktree.Path, "new.txt") + "'\n"
	if err := os.WriteFile(hook, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	out, err := p.merge("--approve", digest)
	if err == nil {
		t.Fatalf("no error\n%s", out)
	}
	for _, want := range []string{"pull request " + pullURL + " is merged, but the cleanup was not finished", "changes or untracked",
		"finish with `agency develop cleanup " + p.run.RunID + "`"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error lacks %q: %v", want, err)
		}
	}
	if !strings.Contains(out, "Merged:       #3") || !strings.Contains(out, "Checkout:     updated") || strings.Contains(out, "Removed:") {
		t.Errorf("%s", out)
	}
	if p.git("rev-parse", "HEAD") != p.remoteMain() {
		t.Error("the checkout was not updated")
	}
	p.stillThere()
}

func TestDevelopMergeOutputFails(t *testing.T) {
	p := newMergeRig(t)
	_, digest := p.mergeDigest()
	var errOut strings.Builder
	err := execute(context.Background(), []string{"develop", "merge", p.run.RunID, "--approve", digest}, failingWriter{}, &errOut)
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{"pull request " + pullURL + " is merged, but what was done could not be printed", "stdout is closed",
		"`agency develop cleanup " + p.run.RunID + "` shows what is left"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error lacks %q: %v", want, err)
		}
	}
	p.cleanedUp()
}
