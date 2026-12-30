package delivery

import (
	"context"
	"os/exec"
	"strings"
	"testing"

	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/internal/repo"
	"github.com/rustyeddy/agency/workflows/sdlc"
)

// A checkout switched to the default branch after the update was saved is not
// pulled, and the pending update keeps the cleanup back.
func TestUpdateSeesASwitchBeforeItRuns(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "-b", "main")
	git("-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "base")
	base := git("rev-parse", "HEAD")
	git("branch", "done")
	git("switch", "-q", "-c", "elsewhere")

	store, err := durable.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w, err := sdlc.OpenLocal(sdlc.LocalConfig{Store: store, Instance: "local-switch",
		Host: &localHost{local: &repo.Repo{Root: dir}, name: "acme/tiny"}})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	// Saved while on elsewhere; the switch is before the update runs.
	git("switch", "-q", "main")
	s, err := w.Request(context.Background(), sdlc.LocalPins{
		Digest: "digest", RunID: "run", Repo: "acme/tiny", Checkout: []byte(dir), Pull: 1, URL: "url",
		Head: base, Branch: "main", Cleanup: "cleanup", Update: true, Before: base, On: "elsewhere",
		Items: []sdlc.LocalItem{{Path: []byte("path"), Branch: "done", Commit: base}},
	})
	if err == nil || !strings.Contains(err.Error(), "it was not pulled") {
		t.Fatalf("the update: %v", err)
	}
	if !s.Active || len(s.Steps) != 2 || s.Steps[0].Outcome != "" || s.Steps[1].Outcome != "" {
		t.Fatalf("the saved work: %+v", s)
	}
	if got := git("rev-parse", "done"); got != base {
		t.Fatalf("the branch to clean up is at %q", got)
	}
}

// A started update on another branch, with no local default branch, is safe to
// skip only while the checkout stays where it was.
func TestUpdatedSeesASwitchWithoutADefaultBranch(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q", "-b", "elsewhere")
	git("-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "base")

	h := &localHost{local: &repo.Repo{Root: dir}, name: "acme/tiny"}
	p := sdlc.LocalPins{Branch: "main", On: "elsewhere", Checkout: []byte(dir)}
	// Neither case asks anything of GitHub.
	if ok, err := h.updated(context.Background(), p); ok || err != nil {
		t.Fatalf("on the same branch: %t, %v", ok, err)
	}
	for _, args := range [][]string{{"switch", "-q", "-c", "other"}, {"switch", "-q", "--detach"}} {
		git(args...)
		if ok, err := h.updated(context.Background(), p); ok || err == nil || !strings.Contains(err.Error(), "Nothing is overwritten") {
			t.Fatalf("%v: %t, %v", args, ok, err)
		}
	}
}
