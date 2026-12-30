//go:build unix

package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// mergeable sets up the merge of a revised run's pull request, whose head is
// that of its branch on GitHub.
func (r *reviseRig) mergeable() {
	r.t.Helper()
	r.has(strings.Replace(r.openPR(), r.head, "@HEAD@", 1))
	r.write(filepath.Join(r.gh, "pulls"), `[{"number":3,"state":"open","html_url":"`+pullURL+`"}]`)
	r.allows(true, true)
	r.reply("checks", noChecks)
	r.reply("status", noStatuses)
	config := filepath.Join(r.t.TempDir(), "gitconfig")
	r.write(config, "[url \""+r.bare+"\"]\n\tinsteadOf = https://github.com/acme/tiny.git\n")
	r.t.Setenv("GIT_CONFIG_GLOBAL", config)
}

// revised makes and publishes a revision, and returns its commit.
func (r *reviseRig) revised() string {
	r.t.Helper()
	if out, err := r.apply("--pr-comment", "21"); err != nil {
		r.t.Fatalf("%v\n%s", err, out)
	}
	_, digest := r.publishPreview()
	if out, err := r.publish(digest); err != nil {
		r.t.Fatalf("%v\n%s", err, out)
	}
	return r.local()
}

func TestDevelopMergeRevised(t *testing.T) {
	r := newReviseRig(t)
	next := r.revised()
	r.mergeable()
	out, digest := r.mergeDigest()
	if !strings.Contains(out, "Commit:       "+next) {
		t.Fatalf("not the revision:\n%s", out)
	}
	if out, err := r.merge("--approve", digest); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := r.calls("put"); len(got) != 1 || !slices.Contains(got[0], "sha="+next) {
		t.Errorf("put: %q", got)
	}
	r.cleanedUp()
}

func TestDevelopMergeRevisedRefuses(t *testing.T) {
	for name, c := range map[string]struct {
		change func(r *reviseRig)
		want   string
	}{
		"unpublished revision": {func(r *reviseRig) {
			if out, err := r.apply("--pr-comment", "21"); err != nil {
				r.t.Fatalf("%v\n%s", err, out)
			}
		}, "waiting to be published"},
		"no publication record": {func(r *reviseRig) {
			r.revised()
			if err := os.RemoveAll(filepath.Join(r.state, "agency", "journal", "records", "publication")); err != nil {
				r.t.Fatal(err)
			}
		}, "does not record which pull request"},
		"the branch moved": {func(r *reviseRig) {
			next := r.revised()
			r.has(strings.Replace(r.openPR(), r.head, next, 1))
			r.git("--git-dir="+r.bare, "update-ref", "refs/heads/"+r.branch, r.head)
		}, "has its branch at"},
		"the original head": {func(r *reviseRig) {
			r.revised()
			r.has(r.openPR())
		}, "its head is at"},
		"the recorded one is closed": {func(r *reviseRig) {
			r.revised()
			r.has(strings.Replace(r.openPR(), `"state":"open"`, `"state":"closed"`, 1))
		}, "not open"},
		"a replacement": {func(r *reviseRig) {
			r.revised()
			r.has(strings.NewReplacer(`"number":3`, `"number":4`, "/pull/3", "/pull/4").Replace(r.openPR()))
		}, "unexpected reply"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newReviseRig(t)
			r.allows(true, true)
			r.reply("checks", noChecks)
			r.reply("status", noStatuses)
			c.change(r)
			out, err := r.merge()
			if err == nil || !strings.Contains(err.Error(), c.want) || out != "" {
				t.Fatalf("lacks %q: %v\n%s", c.want, err, out)
			}
			r.nothingMerged()
		})
	}
}

// A new revision makes an earlier approval of a merge stale.
func TestDevelopMergeRevisedAfterApproval(t *testing.T) {
	r := newReviseRig(t)
	r.mergeable()
	_, digest := r.mergeDigest()
	r.pullIs("open", "Acme/Tiny")
	r.revised()
	r.mergeable()
	out, err := r.merge("--approve", digest)
	if err == nil || !strings.Contains(err.Error(), "not what was approved") || out != "" {
		t.Fatalf("%v\n%s", err, out)
	}
	r.nothingMerged()
}

// A merge whose answer was lost is not sent again; once it is seen, after the
// default branch has advanced, the same digest finishes it.
func TestDevelopMergeRecovers(t *testing.T) {
	p := newMergeRig(t)
	_, digest := p.mergeDigest()
	p.reply("merge-fail-before", "")
	head := p.git("rev-parse", "HEAD")
	for range 3 {
		out, err := p.merge("--approve", digest)
		if err == nil || out != "" || !strings.Contains(err.Error(), "not") {
			t.Fatalf("%v\n%s", err, out)
		}
	}
	if len(p.calls("put")) != 1 || len(p.calls("ready")) != 1 || p.git("rev-parse", "HEAD") != head {
		t.Fatalf("sent again, or pulled: %q", p.calls("put"))
	}
	p.stillThere()

	// It took effect after all, and main has gone on.
	tree := p.git("--git-dir="+p.bare, "rev-parse", p.head+"^{tree}")
	merged := p.git("--git-dir="+p.bare, "-c", "user.name=g", "-c", "user.email=g@example.com",
		"commit-tree", tree, "-p", p.run.Plan.Base, "-p", p.head, "-m", "merged")
	p.git("--git-dir="+p.bare, "update-ref", "refs/heads/main", merged)
	p.remote(merged)
	p.has(strings.Replace(strings.Replace(p.openPR(), `"merged":false`, `"merged":true`, 1), `"draft":true`, `"draft":false`, 1))

	if out, err := p.merge("--approve", strings.Repeat("0", 64)); err == nil || out != "" {
		t.Fatalf("another digest: %v\n%s", err, out)
	}
	out, err := p.merge("--approve", digest)
	if err != nil || !strings.Contains(out, "Checkout:     updated") || !strings.Contains(out, "Removed:") {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(p.calls("put")) != 1 || p.git("rev-parse", "HEAD") != merged {
		t.Errorf("sent again, or not pulled: %q", p.calls("put"))
	}
	p.cleanedUp()

	// Again: it is done, and nothing is left.
	if out, err := p.merge("--approve", digest); err != nil || len(p.calls("put")) != 1 {
		t.Fatalf("%v\n%s", err, out)
	}
}

// A verified merge is reported as such even if nothing local can be looked at.
func TestDevelopMergeRecoversWithoutCheckout(t *testing.T) {
	p := newMergeRig(t)
	_, digest := p.mergeDigest()
	if out, err := p.merge("--approve", digest); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	p.git("remote", "set-url", "origin", "https://github.com/acme/other.git")
	out, err := p.merge("--approve", digest)
	if err == nil || !strings.HasPrefix(err.Error(), "pull request "+pullURL+" is merged") ||
		!strings.Contains(err.Error(), "agency develop cleanup "+p.run.RunID) || !strings.Contains(out, "Merged:       #3") {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(p.calls("put")) != 1 {
		t.Error("sent again")
	}
}

// Local work that changed after the merge was approved is left alone.
func TestDevelopMergeRecoversOtherLocalWork(t *testing.T) {
	p := newMergeRig(t)
	_, digest := p.mergeDigest()
	p.reply("merge-fail-before", "")
	if _, err := p.merge("--approve", digest); err == nil {
		t.Fatal("no error")
	}
	p.has(strings.Replace(p.openPR(), `"merged":false`, `"merged":true`, 1))
	p.write(filepath.Join(p.run.Worktree.Path, "mine.txt"), "keep\n")
	head := p.git("rev-parse", "HEAD")
	out, err := p.merge("--approve", digest)
	if err == nil || !strings.HasPrefix(err.Error(), "pull request "+pullURL+" is merged") || !strings.Contains(out, "Merged:       #3") {
		t.Fatalf("%v\n%s", err, out)
	}
	if p.git("rev-parse", "HEAD") != head || len(p.calls("put")) != 1 {
		t.Error("pulled or sent again")
	}
	p.stillThere()
}
