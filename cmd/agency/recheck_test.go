//go:build unix

package main

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// moveMain commits what files were written, and name, to main, here, on the
// fake GitHub and in the repository that stands for GitHub's.
func (p *publishRig) moveMain(name, text string) string {
	p.t.Helper()
	sha := p.commit(name, text)
	p.git("push", "-q", p.bare, "HEAD:refs/heads/main")
	return sha
}

func (p *publishRig) recheck() (string, error) {
	p.t.Helper()
	return runCLI(p.t, "develop", "recheck", p.run.RunID)
}

// rechecks are the files of the recorded rechecks.
func (p *publishRig) rechecks() []string {
	p.t.Helper()
	names, err := filepath.Glob(filepath.Join(p.state, "agency", "journal", "records", "recheck", "*", "*.json"))
	if err != nil {
		p.t.Fatal(err)
	}
	return names
}

// leftovers is what a recheck must not change: the refs, the worktrees git knows
// and the directories where worktrees are made.
func (p *publishRig) leftovers() []string {
	p.t.Helper()
	out := []string{p.git("for-each-ref"), p.git("worktree", "list", "--porcelain")}
	entries, err := os.ReadDir(filepath.Join(p.state, "agency", "worktrees"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		p.t.Fatal(err)
	}
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func wants(t *testing.T, text string, list ...string) {
	t.Helper()
	for _, want := range list {
		if !strings.Contains(text, want) {
			t.Errorf("lacks %q:\n%s", want, text)
		}
	}
}

func TestDevelopRecheckThenMerge(t *testing.T) {
	p := newMergeRig(t)
	// Each run of the check adds a line, outside the worktree.
	ran := filepath.Join(t.TempDir(), "ran")
	p.checks("sh check.sh", map[string]string{"check.sh": "echo x >> '" + ran + "'\n"})
	runs := func() int {
		t.Helper()
		data, err := os.ReadFile(ran)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(data), "\n")
	}
	tip := p.moveMain("other.txt", "x")
	if _, err := p.merge(); err == nil {
		t.Fatal("merged on a moved base")
	} else {
		wants(t, err.Error(), "has moved", "git fetch origin", "agency develop recheck "+p.run.RunID)
	}

	before := p.leftovers()
	var out, errOut bytes.Buffer
	if err := execute(context.Background(), []string{"develop", "recheck", p.run.RunID}, &out, &errOut); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	wants(t, out.String(), "Commit:       "+p.head, `"main" at `+tip, tip+` "other.txt"`, `"sh check.sh": passed`, "NOT reviewed")
	wants(t, errOut.String(), `recheck: check "sh check.sh" running`+"\n", `recheck: check "sh check.sh" passed (`)
	if n := runs(); n != 1 {
		t.Fatalf("the check ran %d times", n)
	}
	if !slices.Equal(before, p.leftovers()) || len(p.rechecks()) != 1 {
		t.Errorf("%d records; left %q", len(p.rechecks()), p.leftovers())
	}

	journal := fileBytes(t, filepath.Join(p.state, "agency", "journal"))
	again, err := p.recheck()
	if err != nil {
		t.Fatalf("%v\n%s", err, again)
	}
	wants(t, again, "Already rechecked", "nothing was run")
	if n := runs(); n != 1 {
		t.Errorf("the second recheck ran the check: %d runs", n)
	}
	if !maps.Equal(journal, fileBytes(t, filepath.Join(p.state, "agency", "journal"))) {
		t.Error("the second recheck wrote something")
	}

	preview, digest := p.mergeDigest()
	wants(t, preview, `Base:         "main" at `+tip, "Rechecked:", "no model reviewed them together")
	if out, err := p.merge("--approve", digest); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if p.git("rev-parse", "HEAD") != p.remoteMain() {
		t.Error("the checkout was not updated")
	}
	p.cleanedUp()
}

func TestDevelopRecheckNeedsAMovedFetchedBranch(t *testing.T) {
	for name, c := range map[string]struct {
		change func(p *publishRig)
		want   string
	}{
		"not moved":   {func(*publishRig) {}, "has not moved"},
		"not fetched": {func(p *publishRig) { p.remote(strings.Repeat("a", 40)) }, "git fetch origin"},
		"rewritten": {func(p *publishRig) {
			sha := p.git("-c", "user.name=t", "-c", "user.email=t@example.com", "commit-tree", "HEAD^{tree}", "-m", "rewritten")
			p.git("update-ref", "refs/remotes/origin/main", sha)
			p.remote(sha)
		}, "does not descend from"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newMergeRig(t)
			c.change(p)
			before := p.leftovers()
			out, err := p.recheck()
			if err == nil || !strings.Contains(err.Error(), c.want) || out != "" {
				t.Fatalf("%v\n%s", err, out)
			}
			if !slices.Equal(before, p.leftovers()) || len(p.rechecks()) != 0 {
				t.Error("something was written")
			}
		})
	}
}

func TestDevelopRecheckThenTheBranchMovesAgain(t *testing.T) {
	p := newMergeRig(t)
	p.moveMain("other.txt", "x")
	if out, err := p.recheck(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	_, digest := p.mergeDigest()
	p.moveMain("more.txt", "y")
	for _, args := range [][]string{nil, {"--approve", digest}} {
		if out, err := p.merge(args...); err == nil || !strings.Contains(err.Error(), "agency develop recheck") || out != "" {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}
	if out, err := p.recheck(); err != nil || len(p.rechecks()) != 2 {
		t.Fatalf("%v, %d records\n%s", err, len(p.rechecks()), out)
	}
	if out, err := p.merge("--approve", digest); err == nil || !strings.Contains(err.Error(), "not what was approved") || out != "" {
		t.Fatalf("%v\n%s", err, out)
	}
	p.nothingMerged()
}

// checks moves main to a commit whose checks are these, with more files.
func (p *publishRig) checks(check string, files map[string]string) {
	p.t.Helper()
	for name, text := range files {
		p.write(filepath.Join(p.checkout, name), text)
	}
	p.moveMain(".agency.json", `{"version":1,"default_branch":"main","checks":["`+check+`"]}`)
}

// refusedRecheck runs a recheck that must record and leave nothing, after which
// merge still refuses.
func (p *publishRig) refusedRecheck(ctx context.Context, want ...string) (stdout string) {
	p.t.Helper()
	before := p.leftovers()
	var out, errOut bytes.Buffer
	err := execute(ctx, []string{"develop", "recheck", p.run.RunID}, &out, &errOut)
	if err == nil {
		p.t.Fatalf("rechecked:\n%s", out.String())
	}
	wants(p.t, err.Error(), want...)
	if !slices.Equal(before, p.leftovers()) || len(p.rechecks()) != 0 {
		p.t.Errorf("%d records; left %q", len(p.rechecks()), p.leftovers())
	}
	if _, err := p.merge(); err == nil || !strings.Contains(err.Error(), "agency develop recheck") {
		p.t.Errorf("merge: %v", err)
	}
	p.nothingMerged()
	return out.String()
}

func TestDevelopRecheckFails(t *testing.T) {
	t.Run("conflict", func(t *testing.T) {
		p := newMergeRig(t)
		p.moveMain("summary.txt", "two\n")
		p.refusedRecheck(context.Background(), "conflicts with", `["summary.txt"]`, "develop the issue again")
	})
	t.Run("only together", func(t *testing.T) {
		p := newMergeRig(t)
		p.checks("sh check.sh", map[string]string{
			"check.sh":  "if [ -f summary.txt ] && [ -f other.txt ]; then printf 'both \\033there\\n' >&2; exit 1; fi\n",
			"other.txt": "x",
		})
		out := p.refusedRecheck(context.Background(), "checks failed", "develop the issue again")
		wants(t, out, `Failed check: "sh check.sh" (exit 1)`, `| both \u001bthere`)
	})
	t.Run("leaves a file", func(t *testing.T) {
		p := newMergeRig(t)
		p.checks("touch left.txt", nil)
		p.refusedRecheck(context.Background(), "untracked", "left.txt")
	})
	t.Run("canceled", func(t *testing.T) {
		p := newMergeRig(t)
		started := filepath.Join(t.TempDir(), "started")
		p.checks("sh check.sh", map[string]string{"check.sh": "touch '" + started + "'\nexec sleep 30\n"})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			for ctx.Err() == nil {
				if _, err := os.Stat(started); err == nil {
					cancel()
				}
				time.Sleep(10 * time.Millisecond)
			}
		}()
		p.refusedRecheck(ctx, "context canceled")
	})
}

func TestDevelopRecheckRefusesAMergeDriver(t *testing.T) {
	p := newMergeRig(t)
	p.moveMain("other.txt", "x")
	marker := filepath.Join(t.TempDir(), "ran")
	p.git("config", "merge.mine.driver", "touch '"+marker+"'")
	p.write(filepath.Join(p.checkout, ".git", "info", "attributes"), "* merge=mine\n")
	p.refusedRecheck(context.Background(), "merge driver", "merge.mine.driver")
	if _, err := os.Lstat(marker); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the driver ran: %v", err)
	}
}

func TestDevelopMergeRefusesARecheckOfOtherChecks(t *testing.T) {
	p := newMergeRig(t)
	p.moveMain("other.txt", "x")
	if out, err := p.recheck(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	record := p.rechecks()[0]
	data, err := os.ReadFile(record)
	if err != nil || !strings.Contains(string(data), `"true"`) {
		t.Fatalf("%v\n%s", err, data)
	}
	if err := os.Chmod(record, 0o600); err != nil {
		t.Fatal(err)
	}
	p.write(record, strings.Replace(string(data), `"true"`, `"false"`, 1))
	out, err := p.merge()
	if err == nil || out != "" {
		t.Fatalf("%v\n%s", err, out)
	}
	wants(t, err.Error(), "the tip names", "develop the issue again")
	// Nor does recheck call it a success.
	out, err = p.recheck()
	if err == nil || out != "" {
		t.Fatalf("%v\n%s", err, out)
	}
	wants(t, err.Error(), "the tip names", "nothing was run", "develop the issue again")
}

func TestDevelopMergeWithAStaleOriginAfterARecheck(t *testing.T) {
	p := newMergeRig(t)
	tip := p.moveMain("other.txt", "x")
	if out, err := p.recheck(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	p.git("update-ref", "refs/remotes/origin/main", p.run.Plan.Base)
	out, err := p.merge()
	if err == nil || out != "" || strings.Contains(err.Error(), "no recorded recheck") {
		t.Fatalf("%v\n%s", err, out)
	}
	wants(t, err.Error(), "has moved", tip, "git fetch origin")
}

func TestDevelopRecheckPublishedRevision(t *testing.T) {
	r := newReviseRig(t)
	next := r.revised()
	r.mergeable()
	r.moveMain("other.txt", "x")
	out, err := r.recheck()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	wants(t, out, "Commit:       "+next)
	preview, digest := r.mergeDigest()
	wants(t, preview, "Commit:       "+next, "Rechecked:")
	if out, err := r.merge("--approve", digest); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	r.cleanedUp()
}

func TestDevelopRecheckRefusesAnUnfinishedRevision(t *testing.T) {
	r := newReviseRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.coder = func(context.Context, string) error { cancel(); return ctx.Err() }
	digest := r.approval("--pr-comment", "21")
	var out, errOut bytes.Buffer
	if err := execute(ctx, []string{"develop", "revise", r.run.RunID, "--pr-comment", "21", "--approve", digest}, &out, &errOut); err == nil {
		t.Fatalf("finished: %s", out.String())
	}
	r.moveMain("other.txt", "x")
	if out, err := r.recheck(); err == nil || !strings.Contains(err.Error(), "did not finish") || out != "" || len(r.rechecks()) != 0 {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestDevelopRecheckRefusesTheRun(t *testing.T) {
	t.Run("not approved", func(t *testing.T) {
		r := newDevRig(t)
		r.coder = func(context.Context, string) error { return errors.New("boom") }
		out, _ := r.start("--host-checks", "--approve", r.digest())
		run := decodeReport(t, out)
		out, err := runCLI(t, "develop", "recheck", run.RunID)
		if err == nil || !strings.Contains(err.Error(), "not approved") || out != "" {
			t.Fatalf("%v\n%s", err, out)
		}
	})
	t.Run("host checks no longer trusted", func(t *testing.T) {
		p := newMergeRig(t)
		p.moveMain("other.txt", "x")
		p.repoMap("")
		out, err := p.recheck()
		if err == nil || !strings.Contains(err.Error(), "trust_host_checks") || out != "" || len(p.rechecks()) != 0 {
			t.Fatalf("%v\n%s", err, out)
		}
	})
}
