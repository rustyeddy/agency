//go:build unix

package main

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// approvedRun takes the rig's plan to an approved run.
func approvedRun(r *devRig) devReport {
	r.t.Helper()
	out, err := r.start("--host-checks", "--approve", r.digest())
	if err != nil {
		r.t.Fatalf("%v\n%s", err, out)
	}
	return decodeReport(r.t, out)
}

// fileBytes is every file under dir with its mode and content.
func fileBytes(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		files[path] = info.Mode().String()
		if info.Mode().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			files[path] += " " + string(data)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestDevelopPublishPreview(t *testing.T) {
	r := newDevRig(t)
	run := approvedRun(r)
	journalDir := filepath.Join(r.state, "agency", "journal")
	branch := run.Worktree.Branch
	head := r.git("rev-parse", "refs/heads/"+branch)
	journalBefore, treeBefore := fileBytes(t, journalDir), fileBytes(t, run.Worktree.Path)
	refsBefore := r.git("for-each-ref")

	out, err := runCLI(t, "develop", "publish", run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`Repository: "acme/tiny"`, `#7 "Sum\u202eup"`, `"https://github.com/acme/tiny/issues/7"`,
		`Base:       "main" at ` + run.Plan.Base, "Branch:     " + branch + " at " + head,
		"  " + head + ` "agency: issue #7, round 1"`, `  A "summary.txt"`, "branch:       none", "pull request: none",
		"Title:      Reviewed change for issue #7", "| Refs #7\n", "| - `true`: passed (exit 0)\n", "operator's machine",
		"Digest: ", "Nothing was sent. This version cannot publish.\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("the preview lacks %q:\n%s", want, out)
		}
	}
	if strings.ContainsAny(out, "\u009b\u202e") || strings.Contains(out, "Add a summary") {
		t.Errorf("%s", out)
	}
	again, err := runCLI(t, "develop", "publish", run.RunID)
	if err != nil || again != out {
		t.Errorf("another preview: %v\n%s", err, again)
	}
	if !maps.Equal(journalBefore, fileBytes(t, journalDir)) {
		t.Error("the journal changed")
	}
	if !maps.Equal(treeBefore, fileBytes(t, run.Worktree.Path)) {
		t.Error("the worktree changed")
	}
	if got := r.git("for-each-ref"); got != refsBefore {
		t.Errorf("the refs changed:\n%s\n%s", refsBefore, got)
	}

	// The worktree need not exist.
	r.git("worktree", "remove", "--force", run.Worktree.Path)
	if again, err := runCLI(t, "develop", "publish", run.RunID); err != nil || again != out {
		t.Errorf("without the worktree: %v\n%s", err, again)
	}
	if out, err := runCLI(t, "develop", "publish", "nope"); err == nil || !strings.Contains(err.Error(), "nope") || out != "" {
		t.Errorf("unknown run: %v\n%s", err, out)
	}
}

func TestDevelopPublishOnGitHub(t *testing.T) {
	r := newDevRig(t)
	run := approvedRun(r)
	branch := run.Worktree.Branch
	head := r.git("rev-parse", "refs/heads/"+branch)
	ref := func(name, sha string) string {
		return `{"ref":"refs/heads/` + name + `","object":{"sha":"` + sha + `"}}`
	}
	pull := `{"number":3,"state":"closed","html_url":"https://github.com/acme/tiny/pull/3"}`
	otherURL := `[{"number":3,"state":"open","html_url":"https://example.com/pull/3"}]`
	other := strings.Repeat("a", 40)
	for name, c := range map[string]struct {
		refs, pulls string
		want        []string
		refused     string
	}{
		"same commit":    {refs: "[" + ref(branch, head) + "]", pulls: "[]", want: []string{"already there, at this commit"}},
		"prefix only":    {refs: "[" + ref(branch+"-r2", other) + "]", pulls: "[]", want: []string{"branch:       none"}},
		"a pull request": {refs: "[]", pulls: "[" + pull + "]", want: []string{`#3 "closed" "https://github.com/acme/tiny/pull/3"`}},
		"another commit": {refs: "[" + ref(branch, other) + "]", pulls: "[]", refused: "already has branch"},
		"two pulls":      {refs: "[]", pulls: "[" + pull + "," + pull + "]", refused: "more than one"},
		"other URL":      {refs: "[]", pulls: otherURL, refused: "has the URL"},
		"bad refs":       {refs: "{", pulls: "[]", refused: "matching-refs"},
		"null refs":      {refs: "null", pulls: "[]", refused: "unexpected reply"},
		"empty ref":      {refs: "[{}]", pulls: "[]", refused: "unexpected reply"},
		"unrelated ref":  {refs: "[" + ref("main", other) + "]", pulls: "[]", refused: "unexpected reply"},
		"bad pulls":      {refs: "[]", pulls: `{"message":"no"}`, refused: "pulls?state=all"},
		"null pulls":     {refs: "[]", pulls: "null", refused: "unexpected reply"},
		"null pull":      {refs: "[]", pulls: "[null]", refused: "unexpected reply"},
	} {
		r.write(filepath.Join(r.gh, "matching"), c.refs)
		r.write(filepath.Join(r.gh, "pulls"), c.pulls)
		out, err := runCLI(t, "develop", "publish", run.RunID)
		if c.refused != "" {
			if err == nil || !strings.Contains(err.Error(), c.refused) || out != "" {
				t.Errorf("%s: %v\n%s", name, err, out)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
		for _, want := range c.want {
			if !strings.Contains(out, want) {
				t.Errorf("%s: lacks %q:\n%s", name, want, out)
			}
		}
	}
}

func TestDevelopPublishRefuses(t *testing.T) {
	for name, c := range map[string]struct {
		change func(r *devRig, run devReport)
		want   string
	}{
		"moved default branch":              {func(r *devRig, _ devReport) { r.commit("other.txt", "x") }, "developed again"},
		"moved default branch, not fetched": {func(r *devRig, _ devReport) { r.remote(strings.Repeat("a", 40)) }, "developed again"},
		"renamed default branch, not fetched": {func(r *devRig, _ devReport) {
			r.write(filepath.Join(r.gh, "repo"), `{"default_branch":"trunk"}`)
			r.write(filepath.Join(r.gh, "ref"), `{"ref":"refs/heads/trunk","object":{"sha":"`+strings.Repeat("a", 40)+`"}}`)
		}, "developed again"},
		"stale origin, GitHub at the base": {func(r *devRig, run devReport) {
			r.git("update-ref", "refs/remotes/origin/main", run.Plan.Base+"~1")
		}, "git fetch origin"},
		"moved local branch": {func(r *devRig, run devReport) {
			r.git("update-ref", "refs/heads/"+run.Worktree.Branch, run.Plan.Base)
		}, "is at"},
		"closed issue": {func(r *devRig, _ devReport) {
			r.write(filepath.Join(r.gh, "issue"), `{"number":7,"state":"closed","title":"t","html_url":"https://github.com/acme/tiny/issues/7"}`)
		}, "not open"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newDevRig(t)
			run := approvedRun(r)
			c.change(r, run)
			out, err := runCLI(t, "develop", "publish", run.RunID)
			if err == nil || !strings.Contains(err.Error(), c.want) || out != "" {
				t.Fatalf("%v\n%s", err, out)
			}
		})
	}
}

func TestDevelopPublishStoppedRun(t *testing.T) {
	r := newDevRig(t)
	r.coder = func(context.Context, string) error { return errors.New("boom") }
	out, err := r.start("--host-checks", "--approve", r.digest())
	if err == nil {
		t.Fatalf("approved: %s", out)
	}
	run := decodeReport(t, out)
	// Refused before anything else is read.
	r.write(r.mp, "not a map")
	out, err = runCLI(t, "develop", "publish", run.RunID)
	if err == nil || !strings.Contains(err.Error(), "not approved") || out != "" {
		t.Fatalf("%v\n%s", err, out)
	}
}
