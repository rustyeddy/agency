//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/agency/internal/journal"
)

// Answers that must do nothing; "" is end of input.
var refusals = []string{"\n", "n\n", "", "yep\n", "y"}

// answers makes the commands see a terminal whose input is in.
func answers(t *testing.T, in io.Reader) {
	t.Helper()
	old := terminal
	t.Cleanup(func() { terminal = old })
	terminal = func(io.Writer) (io.Reader, bool) { return in, true }
}

// hooked runs hook before the first read of the answer. The hook is not on the
// test's goroutine, so it must not call t.Fatal.
type hooked struct {
	hook func()
	io.Reader
}

func (h *hooked) Read(p []byte) (int, error) {
	if h.hook != nil {
		h.hook()
		h.hook = nil
	}
	return h.Reader.Read(p)
}

// asked checks that out is a preview followed by question, and returns what came
// after it.
func asked(t *testing.T, out, question string) string {
	t.Helper()
	before, after, ok := strings.Cut(out, question+" [y/N] ")
	if !ok || !strings.Contains(before, "Digest: ") || strings.Contains(out, "--approve") {
		t.Fatalf("not asked %q:\n%s", question, out)
	}
	return after
}

func TestDevelopStartAsks(t *testing.T) {
	r := newDevRig(t)
	for _, answer := range refusals {
		answers(t, strings.NewReader(answer))
		out, err := r.start("--host-checks")
		if err != nil || !strings.HasSuffix(asked(t, out, "Start this run?"), "Nothing was done.\n") {
			t.Fatalf("%q: %v\n%s", answer, err, out)
		}
		r.nothingWritten()
	}
	answers(t, strings.NewReader(" YeS \n"))
	out, err := r.start("--host-checks")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := decodeReport(t, asked(t, out, "Start this run?")); got.Outcome != "approved" {
		t.Errorf("%s", out)
	}
}

func TestDevelopStartChangedWhileAsking(t *testing.T) {
	r := newDevRig(t)
	answers(t, &hooked{func() {
		if err := os.WriteFile(r.plan, []byte("Add something else.\n"), 0o600); err != nil {
			t.Error(err)
		}
	}, strings.NewReader("y\n")})
	out, err := r.start("--host-checks")
	if err == nil || !strings.Contains(err.Error(), "review it again") {
		t.Fatalf("%v\n%s", err, out)
	}
	r.nothingWritten()
}

func TestDevelopAskCancelled(t *testing.T) {
	r := newDevRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	read, write := io.Pipe()
	defer write.Close() // Ends the read.
	answers(t, &hooked{cancel, read})
	done := make(chan error, 1)
	go func() {
		var stdout, stderr bytes.Buffer
		done <- execute(ctx, []string{"develop", "start", "tiny", "7", "--plan", r.plan, "--host-checks"}, &stdout, &stderr)
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("still waiting")
	}
	r.nothingWritten()
}

func TestDevelopNotATerminal(t *testing.T) {
	file, err := os.Create(filepath.Join(t.TempDir(), "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	for _, w := range []io.Writer{&bytes.Buffer{}, file} {
		if _, ok := terminal(w); ok {
			t.Errorf("%T is a terminal", w)
		}
	}
	r := newDevRig(t)
	out, err := r.start("--host-checks")
	if err != nil || strings.Contains(out, "[y/N]") || !strings.Contains(out, "Nothing was written. To approve and start") {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestDevelopPublishAsks(t *testing.T) {
	p := newPublishRig(t)
	before := p.refs()
	publish := func(answer string) string {
		t.Helper()
		answers(t, strings.NewReader(answer))
		out, err := runCLI(t, "develop", "publish", p.run.RunID)
		if err != nil {
			t.Fatalf("%q: %v\n%s", answer, err, out)
		}
		return asked(t, out, "Publish this?")
	}
	for _, answer := range refusals {
		if got := publish(answer); !strings.HasSuffix(got, "Nothing was done.\n") || p.refs() != before || len(p.posts()) != 0 {
			t.Fatalf("%q: %d posts\n%s", answer, len(p.posts()), got)
		}
	}
	if got := publish("y\n"); !strings.Contains(got, "(pushed)") || len(p.posts()) != 1 || p.refs() == before {
		t.Errorf("%d posts\n%s", len(p.posts()), got)
	}
}

func TestDevelopPublishChangedWhileAsking(t *testing.T) {
	p := newPublishRig(t)
	before := p.refs()
	answers(t, &hooked{func() {
		cmd := exec.Command("git", "update-ref", "refs/heads/"+p.branch, p.run.Plan.Base)
		cmd.Dir = p.checkout
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%v: %s", err, out)
		}
	}, strings.NewReader("y\n")})
	out, err := runCLI(t, "develop", "publish", p.run.RunID)
	if err == nil || !strings.Contains(err.Error(), "is at") {
		t.Fatalf("%v\n%s", err, out)
	}
	if p.refs() != before || len(p.posts()) != 0 {
		t.Errorf("written: %d posts, refs:\n%s", len(p.posts()), p.refs())
	}
}

func TestDevelopMergeAsks(t *testing.T) {
	p := newMergeRig(t)
	const question = "Merge this and clean up?"
	for _, answer := range refusals {
		answers(t, strings.NewReader(answer))
		out, err := p.merge()
		if err != nil || !strings.HasSuffix(asked(t, out, question), "Nothing was done.\n") {
			t.Fatalf("%q: %v\n%s", answer, err, out)
		}
		if len(p.calls("ready")) != 0 || len(p.calls("put")) != 0 {
			t.Fatalf("%q: something was written", answer)
		}
		p.stillThere()
	}
	answers(t, strings.NewReader("y\n"))
	out, err := p.merge()
	if err != nil || !strings.Contains(asked(t, out, question), "Merged:       #3") || len(p.calls("put")) != 1 {
		t.Fatalf("%v\n%s", err, out)
	}
	p.cleanedUp()
}

func TestDevelopCleanupAsks(t *testing.T) {
	p := newCleanupRig(t)
	for _, answer := range refusals {
		answers(t, strings.NewReader(answer))
		out, err := p.cleanup()
		if err != nil || !strings.HasSuffix(asked(t, out, "Remove these?"), "Nothing was done.\n") {
			t.Fatalf("%q: %v\n%s", answer, err, out)
		}
		p.stillThere()
	}
	answers(t, strings.NewReader("y\n"))
	out, err := p.cleanup()
	if err != nil || !strings.Contains(asked(t, out, "Remove these?"), "Removed:") {
		t.Fatalf("%v\n%s", err, out)
	}
	p.cleanedUp()
	out, err = p.cleanup()
	if err != nil || !strings.Contains(out, "Nothing is left to remove.") || strings.Contains(out, "[y/N]") {
		t.Errorf("again: %v\n%s", err, out)
	}
}

func TestDevelopNameARun(t *testing.T) {
	r := newDevRig(t)
	// A run is made under the name of origin, and looked up under another case.
	mapAs := func(name string) {
		r.write(r.mp, `{"version":1,"repos":[{"shortcut":"tiny","github":"`+name+`","checkout":"`+r.checkout+`","trust_host_checks":true},`+
			`{"shortcut":"other","github":"acme/other","checkout":"/nonexistent"}]}`)
	}
	show := func(args ...string) (string, string, error) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		err := execute(context.Background(), append([]string{"develop", "show", "--json"}, args...), &stdout, &stderr)
		return stdout.String(), stderr.String(), err
	}
	first := approvedRun(r)
	mapAs("Acme/Tiny")

	for _, args := range [][]string{{"tiny", "7"}, {"tiny 7"}, {"tiny issue 7"}} {
		out, errOut, err := show(args...)
		if err != nil || decodeReport(t, out).RunID != first.RunID || !strings.Contains(errOut, first.RunID) {
			t.Fatalf("%q: %v\n%s\n%s", args, err, out, errOut)
		}
	}
	for want, args := range map[string][]string{
		"no run of acme/other issue #7": {"other", "7"},
		"no run of Acme/Tiny issue #8":  {"tiny", "8"},
		"is a pull request":             {"tiny", "pr", "7"},
		"the run ID is empty":           {""},
	} {
		out, _, err := show(args...)
		if err == nil || !strings.Contains(err.Error(), want) || out != "" {
			t.Errorf("%q: %v\n%s", args, err, out)
		}
	}

	r.write(r.plan, "Add another summary.\n")
	mapAs("acme/tiny")
	second := approvedRun(r)
	mapAs("Acme/Tiny")
	j, err := journal.Open(filepath.Join(r.state, "agency", "journal"))
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Append(journal.Record{ID: "broken", Kind: "delivery", Revision: 1, RevisionID: "broken@1",
		SchemaVersion: journal.SchemaVersion, CreatedAt: time.Now(), Payload: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}

	out, errOut, err := show("tiny", "7")
	if err == nil || !strings.Contains(err.Error(), first.RunID) || !strings.Contains(err.Error(), second.RunID) || out != "" {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(errOut, "broken") {
		t.Errorf("no note of the unreadable record: %s", errOut)
	}

	for _, answer := range []string{"\n", "", "0\n", "3\n", "y\n"} {
		answers(t, strings.NewReader(answer))
		out, _, err := show("tiny", "7")
		if err != nil || !strings.Contains(out, "Which run? [1-2] ") || !strings.HasSuffix(out, "Nothing was done.\n") ||
			strings.Contains(out, `"run_id"`) {
			t.Fatalf("%q: %v\n%s", answer, err, out)
		}
	}
	answers(t, strings.NewReader("2\n"))
	out, _, err = show("tiny", "7")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	list, report, ok := strings.Cut(out, "Which run? [1-2] ")
	_, line, found := strings.Cut(list, "  2) ")
	id, rest, _ := strings.Cut(line, "  ")
	if !ok || !found || !strings.HasPrefix(rest, "approved\n") || decodeReport(t, report).RunID != id {
		t.Errorf("%s", out)
	}
}
