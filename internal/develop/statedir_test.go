//go:build unix

package develop

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStateDir(t *testing.T) {
	home, xdg := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	for value, base := range map[string]string{
		xdg: xdg, "": filepath.Join(home, ".local", "state"), "relative": filepath.Join(home, ".local", "state"),
	} {
		t.Setenv("XDG_STATE_HOME", value)
		path, err := StatePath("journal")
		if err != nil || path != filepath.Join(base, "agency", "journal") {
			t.Fatalf("%q: %q %v", value, path, err)
		}
		if _, err := os.Lstat(path); err == nil {
			t.Fatalf("%q: naming the path made it", value)
		}
	}
	t.Setenv("XDG_STATE_HOME", xdg)
	if err := os.Symlink(home, filepath.Join(xdg, "agency")); err != nil {
		t.Fatal(err)
	}
	if _, err := StateDir("journal"); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("a symlinked state directory: %v", err)
	}
}

// The reviewer is sent check results with the field names it always was,
// whatever CheckResult's own JSON tags are.
func TestReviewRequestKeepsItsCheckFields(t *testing.T) {
	in := ReviewInput{Checks: []CheckResult{{Argv: []string{"true"}, Commit: "c", StdoutTail: "o", StderrTail: "e", Err: "x"}}}
	req, err := reviewRequest(in)
	want := `"Checks":[{"Argv":["true"],"ExitCode":0,"Commit":"c","StdoutTail":"o","StderrTail":"e","Err":"x"}],"PreviousFindings":null}`
	if err != nil || !strings.Contains(req.Prompt, want) {
		t.Fatalf("%v\n%s", err, req.Prompt)
	}
	if req, err = reviewRequest(ReviewInput{}); err != nil || !strings.Contains(req.Prompt, `"Checks":null`) {
		t.Fatalf("%v\n%s", err, req.Prompt)
	}
}

func TestUnknownCostStaysVisible(t *testing.T) {
	out, err := json.Marshal(Report{Calls: []Call{{Role: "coder"}}})
	for _, want := range []string{`"cost_usd":null`, `"metered_usd":null`} {
		if err != nil || !strings.Contains(string(out), want) {
			t.Fatalf("%v: no %s in %s", err, want, out)
		}
	}
}
