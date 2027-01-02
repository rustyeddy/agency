//go:build unix

package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"testing/synctest"
)

const (
	checkRunning = `{"total_count":1,"check_runs":[{"name":"test","status":"in_progress","conclusion":null}]}`
	checkPassed  = `{"total_count":1,"check_runs":[{"name":"test","status":"completed","conclusion":"success"}]}`
)

// onWrite calls next, once for each write, before it keeps what is written.
type onWrite struct {
	bytes.Buffer
	next []func()
}

func (w *onWrite) Write(p []byte) (int, error) {
	if len(w.next) > 0 {
		w.next[0]()
		w.next = w.next[1:]
	}
	return w.Buffer.Write(p)
}

// waitMerge runs merge --wait in a synctest bubble, so that it never sleeps. next
// are the changes on GitHub, each made when the command says what it waits for.
func (p *publishRig) waitMerge(next ...func()) (stdout, stderr string, err error) {
	p.t.Helper()
	var out bytes.Buffer
	errOut := &onWrite{next: next}
	synctest.Test(p.t, func(*testing.T) {
		err = execute(context.Background(), []string{"develop", "merge", p.run.RunID, "--wait"}, &out, errOut)
	})
	return out.String(), errOut.String(), err
}

func (p *publishRig) nothingMerged() {
	p.t.Helper()
	if len(p.calls("ready")) != 0 || len(p.calls("put")) != 0 {
		p.t.Error("something was written")
	}
	p.stillThere()
}

func TestDevelopMergeWait(t *testing.T) {
	p := newMergeRig(t)
	pull := p.openPR()
	p.has(strings.Replace(pull, `"mergeable":true`, `"mergeable":null`, 1))
	out, said, err := p.waitMerge(
		func() { p.has(pull) },
		func() { p.reply("checks", checkRunning) },
		func() { p.reply("checks", checkPassed) },
	)
	if err != nil || !strings.Contains(out, "Checks:       1 passed") {
		t.Fatalf("%v\n%s\n%s", err, out, said)
	}
	const lead = "waiting, at most 30m0s in all (Ctrl-C stops it): "
	want := lead + "GitHub is still working out whether pull request " + pullURL + " can be merged: try again shortly\n" +
		lead + "no checks are reported yet\n" +
		lead + `check "test" is not finished (its status is "in_progress")` + "\n"
	if said != want {
		t.Errorf("stderr:\n%s\nwant:\n%s", said, want)
	}
	p.nothingMerged()

	// The digest of that preview merges, but not while a check runs again.
	_, digest, _ := strings.Cut(out, "--approve ")
	digest = strings.TrimSpace(digest)
	p.reply("checks", checkRunning)
	if out, err := p.merge("--approve", digest); err == nil || !strings.Contains(err.Error(), "is not finished") || out != "" {
		t.Fatalf("%v\n%s", err, out)
	}
	p.nothingMerged()
	p.reply("checks", checkPassed)
	if out, err := p.merge("--approve", digest); err != nil || len(p.calls("put")) != 1 {
		t.Fatalf("%v\n%s", err, out)
	}
	p.cleanedUp()
}

func TestDevelopMergeWaitAsks(t *testing.T) {
	p := newMergeRig(t)
	p.reply("checks", checkPassed)
	answers(t, strings.NewReader("y\n"))
	out, err := p.merge("--wait")
	if err != nil || !strings.Contains(asked(t, out, "Merge this and clean up?"), "Merged:       #3") || len(p.calls("put")) != 1 {
		t.Fatalf("%v\n%s", err, out)
	}
	p.cleanedUp()
}

// What changes during the wait so that the merge is refused ends it.
func TestDevelopMergeWaitEnds(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(p *publishRig)
		want   string
	}{
		"a failure beside a running check": {func(p *publishRig) {
			p.reply("checks", `{"total_count":2,"check_runs":[{"name":"test","status":"queued","conclusion":null},`+
				`{"name":"lint","status":"completed","conclusion":"failure"}]}`)
		}, `check "lint" did not pass`},
		"a failed status beside a running check": {func(p *publishRig) {
			p.reply("status", `{"state":"failure","total_count":2,"statuses":[{"context":"ci/slow","state":"pending"},{"context":"ci/old","state":"error"}]}`)
		}, `check "ci/old" did not pass`},
		"another head": {func(p *publishRig) {
			p.has(strings.Replace(p.openPR(), p.head, p.run.Plan.Base, 1))
		}, "its head is at"},
		"moved base": {func(p *publishRig) { p.commit("other.txt", "x") }, "agency develop recheck"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newMergeRig(t)
			p.reply("checks", checkRunning)
			out, said, err := p.waitMerge(func() { tc.change(p) })
			if err == nil || !strings.Contains(err.Error(), tc.want) || out != "" || strings.Count(said, "\n") != 1 {
				t.Fatalf("lacks %q: %v\n%s\n%s", tc.want, err, out, said)
			}
			p.nothingMerged()
		})
	}
}

// A commit status can be waited for too.
func TestDevelopMergeWaitStatus(t *testing.T) {
	p := newMergeRig(t)
	p.reply("status", `{"state":"pending","total_count":1,"statuses":[{"context":"ci/slow","state":"pending"}]}`)
	out, said, err := p.waitMerge(func() {
		p.reply("status", `{"state":"success","total_count":1,"statuses":[{"context":"ci/slow","state":"success"}]}`)
	})
	if err != nil || !strings.Contains(out, "Checks:       1 passed") || !strings.Contains(said, "ci/slow") {
		t.Fatalf("%v\n%s\n%s", err, out, said)
	}
}

func TestDevelopMergeWaitWithApprove(t *testing.T) {
	p := newMergeRig(t)
	out, err := p.merge("--wait", "--approve", strings.Repeat("0", 64))
	if err == nil || !strings.Contains(err.Error(), "--wait and --approve are exclusive") || out != "" {
		t.Fatalf("%v\n%s", err, out)
	}
	p.nothingMerged()
}
