//go:build unix

package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// interrupt makes "git worktree remove" do the shell commands instead, and then
// stops anything more from being saved of the local work, as if the process had
// ended there. The returned func undoes both.
func (p *publishRig) interrupt(commands string) (resume func()) {
	p.t.Helper()
	if os.Geteuid() == 0 {
		p.t.Skip("root can write to a read-only directory")
	}
	git, err := exec.LookPath("git")
	if err != nil {
		p.t.Fatal(err)
	}
	records := filepath.Join(p.state, "agency", "journal", "sdlc-local", "records")
	bin := p.t.TempDir()
	script := "#!/bin/sh\ngit='" + git + "'\nif [ \"$1 $2\" = 'worktree remove' ]; then\n" +
		commands + "\nchmod -R a-w '" + records + "'\nexit 0\nfi\nexec \"$git\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o700); err != nil {
		p.t.Fatal(err)
	}
	path := os.Getenv("PATH")
	p.t.Setenv("PATH", bin+string(os.PathListSeparator)+path)
	writable := func() {
		_ = filepath.WalkDir(records, func(name string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				return os.Chmod(name, 0o755)
			}
			return err
		})
	}
	p.t.Cleanup(writable)
	return func() {
		writable()
		p.t.Setenv("PATH", path)
	}
}

func TestDevelopCleanupInterrupted(t *testing.T) {
	p := newCleanupRig(t)
	_, digest := p.cleanupDigest()
	resume := p.interrupt(`"$git" "$@" || exit 1`)
	out, err := p.cleanup("--approve", digest)
	if err == nil || out != "" {
		t.Fatalf("%v\n%s", err, out)
	}
	// What became of the worktree is not known; the branch is still to be done.
	text := err.Error()
	if strings.Contains(text, "nothing was removed") ||
		!strings.Contains(text, "not known whether removed, wholly or in part: worktree ") ||
		!strings.Contains(text, "not removed: branch "+p.branch) {
		t.Errorf("%v", err)
	}
	resume()
	if _, err := os.Lstat(p.run.Worktree.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the worktree: %v", err)
	}
	p.git("rev-parse", "--verify", "refs/heads/"+p.branch)

	// A new preview shows only what is left.
	out, other := p.cleanupDigest()
	if other == digest || !strings.Contains(out, "Gone already:") {
		t.Errorf("%s", out)
	}
	out, err = p.cleanup("--approve", digest)
	if err != nil || !strings.Contains(out, "Removed:") || !strings.Contains(out, "branch "+p.branch) {
		t.Fatalf("%v\n%s", err, out)
	}
	p.cleanedUp()
}

func TestDevelopCleanupInterruptedPartly(t *testing.T) {
	p := newCleanupRig(t)
	_, digest := p.cleanupDigest()
	resume := p.interrupt("rm '" + filepath.Join(p.run.Worktree.Path, "summary.txt") + "'")
	if out, err := p.cleanup("--approve", digest); err == nil {
		t.Fatalf("no error\n%s", out)
	}
	resume()
	for range 2 {
		out, err := p.cleanup("--approve", digest)
		if err == nil || out != "" || !strings.Contains(err.Error(), "neither finished nor untouched") {
			t.Fatalf("%v\n%s", err, out)
		}
		p.stillThere()
	}
}

func TestDevelopCleanupInterruptedUntouched(t *testing.T) {
	p := newCleanupRig(t)
	p.write(filepath.Join(p.checkout, ".git", "info", "exclude"), "*.log\n")
	_, digest := p.cleanupDigest()
	resume := p.interrupt(":")
	if out, err := p.cleanup("--approve", digest); err == nil {
		t.Fatalf("no error\n%s", out)
	}
	resume()
	added := filepath.Join(p.run.Worktree.Path, "new.log")
	p.write(added, "x")
	if out, err := p.cleanup("--approve", digest); err == nil || !strings.Contains(err.Error(), "changed since the plan") {
		t.Fatalf("%v\n%s", err, out)
	}
	p.stillThere()
	if err := os.Remove(added); err != nil {
		t.Fatal(err)
	}
	if out, err := p.cleanup("--approve", digest); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	p.cleanedUp()
}

// A clean worktree made anew at the approved path, branch and commit is not the
// approved one.
func TestDevelopCleanupInterruptedReplaced(t *testing.T) {
	p := newCleanupRig(t)
	_, digest := p.cleanupDigest()
	resume := p.interrupt(":")
	if out, err := p.cleanup("--approve", digest); err == nil {
		t.Fatalf("no error\n%s", out)
	}
	resume()
	p.git("worktree", "remove", p.run.Worktree.Path)
	time.Sleep(50 * time.Millisecond) // File times are coarse.
	p.git("worktree", "add", "-q", p.run.Worktree.Path, p.branch)
	for range 2 {
		out, err := p.cleanup("--approve", digest)
		if err == nil || out != "" || !strings.Contains(err.Error(), "changed since the plan") {
			t.Fatalf("%v\n%s", err, out)
		}
		p.stillThere()
	}
}

// disown removes the ownership marker of the run's worktree, as one made by an
// older agency has none.
func (p *publishRig) disown() {
	p.t.Helper()
	admin := p.git("-C", p.run.Worktree.Path, "rev-parse", "--absolute-git-dir")
	if err := os.Remove(filepath.Join(admin, "agency-owner")); err != nil {
		p.t.Fatal(err)
	}
}

// An unmarked worktree is not removed, and no mark is made for it. Once it is
// removed by hand, the branch can be.
func TestDevelopCleanupUnowned(t *testing.T) {
	p := newCleanupRig(t)
	_, digest := p.cleanupDigest()
	p.disown()
	for _, args := range [][]string{nil, {"--approve", digest}, nil} {
		out, err := p.cleanup(args...)
		if err == nil || out != "" || !strings.Contains(err.Error(), "no ownership marker") || !strings.Contains(err.Error(), "worktree remove") {
			t.Fatalf("%v\n%s", err, out)
		}
		p.stillThere()
	}
	p.git("worktree", "remove", p.run.Worktree.Path)
	p.removeAll()
}

// A run without the marker can still be merged, which removes nothing, also
// when it is taken up again.
func TestDevelopMergeUnowned(t *testing.T) {
	p := newMergeRig(t)
	p.disown()
	out, digest := p.mergeDigest()
	if !strings.Contains(out, "will remove no worktree or branch") || strings.Contains(out, "To remove:") {
		t.Fatalf("%s", out)
	}
	for range 2 {
		out, err := p.merge("--approve", digest)
		if err != nil || !strings.Contains(out, "nothing was removed") || strings.Contains(out, "Removed:") {
			t.Fatalf("%v\n%s", err, out)
		}
		p.stillThere()
	}
}

// A checkout that is ahead is pulled without moving, which is not an update.
func TestDevelopMergeCheckoutAhead(t *testing.T) {
	p := newMergeRig(t)
	_, digest := p.mergeDigest()
	// The merge commit does not exist yet, so the first try fails on a dirty
	// checkout, and then the branch is put ahead of the merge.
	dirty := filepath.Join(p.checkout, "dirty.txt")
	p.write(dirty, "x")
	if out, err := p.merge("--approve", digest); err == nil {
		t.Fatalf("no error\n%s", out)
	}
	if err := os.Remove(dirty); err != nil {
		t.Fatal(err)
	}
	p.git("fetch", "-q", p.bare, "main")
	ahead := p.git("-c", "user.name=t", "-c", "user.email=t@example.com",
		"commit-tree", p.remoteMain()+"^{tree}", "-p", p.remoteMain(), "-m", "ahead")
	p.git("reset", "-q", "--hard", ahead)
	out, err := p.merge("--approve", digest)
	if err != nil || !strings.Contains(out, "nothing to update") || strings.Contains(out, "Checkout:     updated") {
		t.Fatalf("%v\n%s", err, out)
	}
	if p.git("rev-parse", "HEAD") != ahead {
		t.Error("the checkout moved")
	}
}

// The mark tells a replacement apart even where the filesystem records nothing
// that does, as when it gives the same inode and coarse file times.
func TestDevelopCleanupInterruptedUnmarked(t *testing.T) {
	p := newCleanupRig(t)
	_, digest := p.cleanupDigest()
	resume := p.interrupt(":")
	if out, err := p.cleanup("--approve", digest); err == nil {
		t.Fatalf("no error\n%s", out)
	}
	resume()
	p.disown()
	out, err := p.cleanup("--approve", digest)
	if err == nil || out != "" || !strings.Contains(err.Error(), "changed since the plan") {
		t.Fatalf("%v\n%s", err, out)
	}
	p.stillThere()
}

// A replacement made between the preview and the approval needs a new preview.
func TestDevelopCleanupReplacedAfterPreview(t *testing.T) {
	p := newCleanupRig(t)
	_, digest := p.cleanupDigest()
	p.git("worktree", "remove", p.run.Worktree.Path)
	time.Sleep(50 * time.Millisecond) // File times are coarse.
	p.git("worktree", "add", "-q", p.run.Worktree.Path, p.branch)
	if out, err := p.cleanup("--approve", digest); err == nil {
		t.Fatalf("no error\n%s", out)
	}
	p.stillThere()
}

// After the worktree is gone, a branch that was taken or that advanced is kept.
func TestDevelopCleanupInterruptedBranchChanged(t *testing.T) {
	p := newCleanupRig(t)
	_, digest := p.cleanupDigest()
	resume := p.interrupt(`"$git" "$@" || exit 1`)
	if out, err := p.cleanup("--approve", digest); err == nil {
		t.Fatalf("no error\n%s", out)
	}
	resume()
	refused := func(want string) {
		t.Helper()
		out, err := p.cleanup("--approve", digest)
		if err == nil || out != "" || !strings.Contains(err.Error(), want) {
			t.Fatalf("lacks %q: %v\n%s", want, err, out)
		}
		p.git("rev-parse", "--verify", "refs/heads/"+p.branch)
	}
	again := filepath.Join(t.TempDir(), "again")
	p.git("worktree", "add", "-q", again, p.branch)
	refused("another worktree")
	p.git("worktree", "remove", again)

	more := p.git("-c", "user.name=t", "-c", "user.email=t@example.com",
		"commit-tree", p.head+"^{tree}", "-p", p.head, "-m", "more")
	p.git("update-ref", "refs/heads/"+p.branch, more)
	refused("not in the pull request")

	p.git("update-ref", "refs/heads/"+p.branch, p.head)
	if out, err := p.cleanup("--approve", digest); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	p.cleanedUp()
}

func TestDevelopCleanupSavesNothingUnapproved(t *testing.T) {
	p := newCleanupRig(t)
	p.cleanupDigest()
	if _, err := p.cleanup("--approve", strings.Repeat("0", 64)); err == nil {
		t.Fatal("no error")
	}
	saved := filepath.Join(p.state, "agency", "journal", "sdlc-local")
	if _, err := os.Lstat(saved); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("something was saved: %v", err)
	}
	p.stillThere()
}

func TestDevelopCleanupNotAsPublished(t *testing.T) {
	r := newReviseRig(t)
	next := r.revised()
	r.has(r.mergedPR())
	if out, err := r.cleanup(); err == nil || out != "" || !strings.Contains(err.Error(), "was published as") {
		t.Fatalf("%v\n%s", err, out)
	}
	r.has(strings.Replace(r.mergedPR(), r.head, next, 1))
	r.removeAll()
}

// interruptedPull approves the merge of digest, and cancels it once the checkout
// is fast-forwarded, before that is saved.
func (p *publishRig) interruptedPull(digest string) {
	t := p.t
	t.Helper()
	marker := filepath.Join(t.TempDir(), "pulled")
	hook := filepath.Join(p.checkout, ".git", "hooks", "post-merge")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho x > '"+marker+"'\nsleep 2\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(marker); err == nil {
				cancel()
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	var out, errOut strings.Builder
	err := execute(ctx, []string{"develop", "merge", p.run.RunID, "--approve", digest}, &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "is merged") ||
		!strings.Contains(out.String(), "NOT KNOWN whether updated") {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if p.git("rev-parse", "HEAD") != p.remoteMain() {
		t.Fatal("the checkout was not fast-forwarded")
	}
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
}

// The checkout was fast-forwarded, but the process ended before that was saved.
func TestDevelopMergeInterruptedUpdate(t *testing.T) {
	p := newMergeRig(t)
	_, digest := p.mergeDigest()
	p.interruptedPull(digest)
	p.stillThere()

	done, err := p.merge("--approve", digest)
	if err != nil || !strings.Contains(done, "Checkout:     updated") || !strings.Contains(done, "Removed:") {
		t.Fatalf("%v\n%s", err, done)
	}
	if len(p.calls("put")) != 1 {
		t.Error("sent again")
	}
	p.cleanedUp()
}

// A pull that was cut short before it moved the branch, after which the checkout
// was switched, is not taken for one to skip.
func TestDevelopMergeInterruptedBeforeUpdateSwitched(t *testing.T) {
	p := newMergeRig(t)
	_, digest := p.mergeDigest()
	p.interruptedPull(digest)
	p.git("reset", "-q", "--hard", p.run.Plan.Base) // Where the branch was.
	p.git("switch", "-q", "-c", "elsewhere")
	out, err := p.merge("--approve", digest)
	if err == nil || !strings.Contains(err.Error(), "Nothing is overwritten") {
		t.Fatalf("%v\n%s", err, out)
	}
	p.stillThere()
	p.git("switch", "-q", "main")
	if out, err := p.merge("--approve", digest); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	p.cleanedUp()
}

// After an interrupted pull, a branch that was changed, or a checkout that was
// switched, stops the command: nothing is removed or overwritten.
func TestDevelopMergeInterruptedUpdateChanged(t *testing.T) {
	p := newMergeRig(t)
	_, digest := p.mergeDigest()
	p.interruptedPull(digest)
	tip := p.git("rev-parse", "HEAD")

	refused := func() {
		t.Helper()
		head, main := p.git("symbolic-ref", "HEAD"), p.git("rev-parse", "refs/heads/main")
		out, err := p.merge("--approve", digest)
		if err == nil || !strings.Contains(err.Error(), "Nothing is overwritten") {
			t.Fatalf("%v\n%s", err, out)
		}
		if p.git("symbolic-ref", "HEAD") != head || p.git("rev-parse", "refs/heads/main") != main {
			t.Error("the checkout was changed")
		}
		p.stillThere()
	}
	p.git("switch", "-q", "-c", "elsewhere")
	refused()
	p.git("switch", "-q", "main")

	other := p.git("-c", "user.name=t", "-c", "user.email=t@example.com",
		"commit-tree", p.head+"^{tree}", "-p", p.run.Plan.Base, "-m", "other")
	p.git("update-ref", "refs/heads/main", other)
	refused()

	p.git("update-ref", "refs/heads/main", tip)
	if out, err := p.merge("--approve", digest); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	p.cleanedUp()
}

// A try after the operator changed the branch starts from where it is then, so
// that its interruption is reconciled against that.
func TestDevelopMergeInterruptedRetry(t *testing.T) {
	p := newMergeRig(t)
	_, digest := p.mergeDigest()
	dirty := filepath.Join(p.checkout, "dirty.txt")
	p.write(dirty, "x")
	if out, err := p.merge("--approve", digest); err == nil || !strings.Contains(out, "NOT updated") {
		t.Fatalf("%v\n%s", err, out)
	}
	p.cleanedUp()
	if err := os.Remove(dirty); err != nil {
		t.Fatal(err)
	}
	p.git("reset", "-q", "--hard", p.head)
	p.interruptedPull(digest)
	// Back where this try started, which is past where the first one did: the
	// update is not done, and is tried again.
	p.git("reset", "-q", "--hard", p.head)
	out, err := p.merge("--approve", digest)
	if err != nil || !strings.Contains(out, "Checkout:     updated") || p.git("rev-parse", "HEAD") != p.remoteMain() {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestDevelopMergeDivergentCheckout(t *testing.T) {
	p := newMergeRig(t)
	_, digest := p.mergeDigest()
	p.write(filepath.Join(p.checkout, "local.txt"), "mine\n")
	p.git("add", "local.txt")
	p.git("-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "local")
	head := p.git("rev-parse", "HEAD")
	for range 2 {
		out, err := p.merge("--approve", digest)
		if err == nil || !strings.Contains(out, "NOT updated") || p.git("rev-parse", "HEAD") != head {
			t.Fatalf("%v\n%s", err, out)
		}
	}
	p.cleanedUp()

	// Once the operator has resolved it, the same approval updates the checkout.
	p.git("reset", "-q", "--hard", p.run.Plan.Base)
	out, err := p.merge("--approve", digest)
	if err != nil || !strings.Contains(out, "Checkout:     updated") || strings.Contains(out, "Removed:") {
		t.Fatalf("%v\n%s", err, out)
	}
	if p.git("rev-parse", "HEAD") != p.remoteMain() || len(p.calls("put")) != 1 {
		t.Error("not updated, or sent again")
	}
}
