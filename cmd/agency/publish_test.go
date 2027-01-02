//go:build unix

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rustyeddy/agency/internal/delivery"
	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/llm"
	"github.com/rustyeddy/agency/internal/publish"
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
		"Title:      Reviewed change for issue #7", "| Closes #7\n", "| - `true`: passed (exit 0)\n", "operator's machine",
		"Digest: ", "Nothing was sent. To publish exactly this, run the same command with:\n  --approve "} {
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
		"renamed default branch, not fetched": {func(r *devRig, _ devReport) {
			r.write(filepath.Join(r.gh, "repo"), `{"default_branch":"trunk"}`)
			r.write(filepath.Join(r.gh, "ref"), `{"ref":"refs/heads/trunk","object":{"sha":"`+strings.Repeat("a", 40)+`"}}`)
		}, `but the base is "trunk"`},
		"malformed tip from GitHub": {func(r *devRig, _ devReport) { r.remote(strings.Repeat("g", 40)) }, "GitHub did not confirm the tip of main"},
		"short tip from GitHub":     {func(r *devRig, _ devReport) { r.remote("abc123") }, "GitHub did not confirm the tip of main"},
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

// A draft pull request merges nothing, so a moved default branch does not stop
// its preview, which says that a recheck is needed.
func TestDevelopPublishPreviewOnAMovedBase(t *testing.T) {
	gone := strings.Repeat("a", 40)
	for name, c := range map[string]struct {
		change func(r *devRig, run devReport) (tip string) // Empty: not moved.
	}{
		"moved default branch": {func(r *devRig, _ devReport) string { return r.commit("other.txt", "x") }},
		"moved default branch, not fetched": {func(r *devRig, _ devReport) string {
			r.remote(gone)
			return gone
		}},
		"stale origin, GitHub at the base": {func(r *devRig, run devReport) string {
			r.git("update-ref", "refs/remotes/origin/main", run.Plan.Base+"~1")
			return ""
		}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newDevRig(t)
			run := approvedRun(r)
			tip := c.change(r, run)
			out, err := runCLI(t, "develop", "publish", run.RunID)
			if err != nil || !strings.Contains(out, `Base:       "main" at `+run.Plan.Base) {
				t.Fatalf("%v\n%s", err, out)
			}
			moved := `"main" is now at ` + tip + "; `agency develop recheck " + run.RunID + "` is needed before the merge"
			if got := strings.Contains(out, "is needed before the merge"); got != (tip != "") || tip != "" && !strings.Contains(out, moved) {
				t.Errorf("tip %q:\n%s", tip, out)
			}

			// And the writes, which refused a moved base before.
			p := publishing(r, run)
			_, digest, _ := p.preview()
			out, err = p.publish(digest)
			if err != nil || !strings.Contains(out, "(opened; a draft)") || len(p.posts()) != 1 {
				t.Fatalf("%v, %d posts\n%s", err, len(p.posts()), out)
			}
			if !strings.Contains(p.refs(), "refs/heads/"+p.branch+" "+p.head+"\n") {
				t.Errorf("refs:\n%s", p.refs())
			}
		})
	}
}

// refusedByScan publishes a run that the scan must refuse, before GitHub is
// asked about the branch or a pull request: a reply that cannot be read would
// otherwise be the error.
func refusedByScan(r *devRig, run devReport, want ...string) (message string) {
	r.t.Helper()
	r.write(filepath.Join(r.gh, "matching"), "{")
	r.write(filepath.Join(r.gh, "pulls"), "{")
	out, err := runCLI(r.t, "develop", "publish", run.RunID)
	if err == nil || out != "" {
		r.t.Fatalf("%v\n%s", err, out)
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			r.t.Errorf("the error lacks %q: %v", w, err)
		}
	}
	return err.Error()
}

func TestDevelopPublishRefusesASecretRemovedLater(t *testing.T) {
	r := newDevRig(t)
	r.commit(".agency.json", `{"version":1,"default_branch":"main","checks":["test -f good.txt"]}`)
	// Built here, so that no file of this repository holds it.
	secret := "ghp_" + strings.Repeat("a", 36)
	rounds := 0
	r.coder = func(_ context.Context, dir string) error {
		rounds++
		if rounds == 1 {
			return os.WriteFile(filepath.Join(dir, "token.txt"), []byte(secret+"\n"), 0o644)
		}
		if err := os.Remove(filepath.Join(dir, "token.txt")); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir, "good.txt"), []byte("ok\n"), 0o644)
	}
	run := approvedRun(r)
	first := r.git("rev-parse", "refs/heads/"+run.Worktree.Branch+"~1")
	message := refusedByScan(r, run, "found 1 problem(s)", first[:12]+` "token.txt" line 1: a GitHub token`)
	if rounds != 2 || strings.Contains(message, secret) {
		t.Errorf("%d rounds: %s", rounds, message)
	}
}

func TestDevelopPublishRefusesAWorkflow(t *testing.T) {
	r := newDevRig(t)
	r.coder = func(_ context.Context, dir string) error {
		workflows := filepath.Join(dir, ".github", "workflows")
		if err := os.MkdirAll(workflows, 0o755); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(workflows, "ci.yml"), []byte("on: push\n"), 0o644)
	}
	refusedByScan(r, approvedRun(r), `".github/workflows/ci.yml" line 0: a GitHub workflow or action`)
}

func TestDevelopPublishNamesTheModels(t *testing.T) {
	r := newDevRig(t)
	newAgents = func(string, string) (develop.Coder, develop.Reviewer) { // newDevRig restores it.
		return develop.FakeCoder{Func: func(ctx context.Context, dir string, _ develop.Task) (develop.Result, error) {
				return develop.Result{Billing: llm.BillingPlan, Model: "coder-model"}, r.coder(ctx, dir)
			}}, develop.FakeReviewer{Func: func(_ context.Context, in develop.ReviewInput) (develop.ReviewResult, error) {
				return develop.ReviewResult{Billing: llm.BillingPlan, Model: "asked", Served: "review-model-1",
					Answer: `{"verdict":"APPROVE","commit":"` + in.Commit + `","findings":[]}`}, nil
			}}
	}
	run := approvedRun(r)
	out, err := runCLI(t, "develop", "publish", run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"| - Written by: `coder-model` (as requested; the provider did not say)\n",
		"| - Reviewed by: `review-model-1` (reported by the provider)\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("the preview lacks %q:\n%s", want, out)
		}
	}
}

func TestDevelopPublishShowsTheFindings(t *testing.T) {
	const heading, problem = "non-blocking findings, shown here only:\n", "first\nsecond \x1b[2J"
	r := newDevRig(t)
	newAgents = func(string, string) (develop.Coder, develop.Reviewer) { // newDevRig restores it.
		return develop.FakeCoder{Func: func(ctx context.Context, dir string, _ develop.Task) (develop.Result, error) {
				return develop.Result{Billing: llm.BillingPlan}, r.coder(ctx, dir)
			}}, develop.FakeReviewer{Func: func(_ context.Context, in develop.ReviewInput) (develop.ReviewResult, error) {
				quoted, err := json.Marshal(problem)
				return develop.ReviewResult{Billing: llm.BillingPlan,
					Answer: `{"verdict":"APPROVE","commit":"` + in.Commit +
						`","findings":[{"blocking":false,"path":"summary.txt","line":1,"problem":` + string(quoted) + `}]}`}, err
			}}
	}
	p := publishing(r, approvedRun(r))
	out, digest, body := p.preview()
	want := "----- end of body -----\n\nThe last review left these " + heading +
		`  "summary.txt" line 1: "first\nsecond \x1b[2J"` + "\n\nDigest: " + digest + "\n"
	if !strings.Contains(out, want) {
		t.Errorf("the preview lacks %q:\n%s", want, out)
	}
	title, _, _ := strings.Cut(out[strings.Index(out, "Title:"):], "\n")
	if strings.Contains(out, "\x1b") || strings.Contains(title+body, "second") {
		t.Errorf("%q", out)
	}

	// The digest of the run does not depend on the finding's text. Two runs
	// would differ in their branches, so the text of this one is changed.
	_, j, err := delivery.Service{}.ExistingJournal()
	if err != nil {
		t.Fatal(err)
	}
	run, err := develop.Load(j, p.run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	before := publish.New(run, "main", nil, nil)
	run.Rounds[len(run.Rounds)-1].Verdict.Findings[0].Problem = "another"
	if after := publish.New(run, "main", nil, nil); after.Digest() != before.Digest() {
		t.Errorf("the digest changed: %+v, %+v", before, after)
	}

	out, _, _ = newPublishRig(t).preview()
	if strings.Contains(out, heading) || !strings.Contains(out, "----- end of body -----\n\nDigest: ") {
		t.Errorf("without findings:\n%s", out)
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
