//go:build unix

package develop

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/rustyeddy/agency/internal/llm"
)

// says is step, with report as the summary of that coder call alone.
func says(r *rig, report string, do step) step {
	return func(t *testing.T, dir string) {
		t.Helper()
		r.coderResult.Summary = report
		do(t, dir)
	}
}

func TestDeleteRequests(t *testing.T) {
	report := "done\n  DELETE FILE:  a b.txt \r\nDELETE FILE: a b.txt\nsee DELETE FILE: no\n- DELETE FILE: no\ndelete file: no\n\tDELETE FILE:c\nDELETE FILE:"
	if got, want := deleteRequests(report), []string{"a b.txt", "c", ""}; !slices.Equal(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
}

func TestDeleteFileOfAnEarlierRound(t *testing.T) {
	r := newRig(t)
	r.steps = []step{
		says(r, "made", writes("summary.txt", "one\n", "extra.txt", "")),
		says(r, "gone\nDELETE FILE: extra.txt", nothing),
	}
	r.reviews = []func(ReviewInput) string{
		func(in ReviewInput) string { return blockedAnswer(in.Commit, "needless file") },
		func(in ReviewInput) string { return approval(in.Commit) },
	}
	report, err := r.deliver(t, context.Background())
	want(t, report, err, OutcomeApproved, "")
	deleted := []Deletion{{Path: "extra.txt"}}
	if len(report.Rounds) != 2 || !slices.Equal(report.Rounds[1].Deletions, deleted) || report.Rounds[0].Deletions != nil {
		t.Fatalf("report = %+v", report)
	}
	if got := gitT(t, r.dir, "diff", "--name-status", report.Rounds[0].Commit, report.Commit); got != "D\textra.txt" {
		t.Errorf("the second commit changes %q", got)
	}
	if !strings.Contains(r.inputs[0].Diff, "extra.txt") || strings.Contains(r.inputs[1].Diff, "extra.txt") {
		t.Errorf("reviewed diffs:\n%s\n%s", r.inputs[0].Diff, r.inputs[1].Diff)
	}
	got, err := Load(r.opts.Journal, report.RunID)
	if err != nil || len(got.Rounds) != 2 || !slices.Equal(got.Rounds[1].Deletions, deleted) {
		t.Errorf("loaded %+v, %v", got, err)
	}
}

func TestDeleteFileAfterResume(t *testing.T) {
	f := newFlow(t)
	f.coder.Func = func(_ context.Context, dir string, task Task) (Result, error) {
		res := Result{Summary: "done", Billing: llm.BillingPlan}
		if task.Feedback == nil {
			writes("summary.txt", "two\n", "extra.txt", "")(t, dir)
		} else {
			res.Summary = "DELETE FILE: extra.txt"
		}
		return res, nil
	}
	f.reviewer.Func = func(_ context.Context, in ReviewInput) (ReviewResult, error) {
		answer := approval(in.Commit)
		if strings.Contains(in.Diff, "extra.txt") {
			answer = blockedAnswer(in.Commit, "needless file")
		}
		return ReviewResult{Answer: answer, Billing: llm.BillingPlan}, nil
	}
	opts := f.options(t, f.journal)
	opts.MaxCalls = 2
	report, err, _ := f.deliver(t, context.Background(), opts)
	want(t, report, err, OutcomeLimit, "")

	report, err = f.resume(t, context.Background(), report.RunID, ResumeOptions{MaxCalls: 6})
	want(t, report, err, OutcomeApproved, "")
	dir := report.Worktree.Path
	if got := gitT(t, dir, "diff", "--name-status", report.Rounds[0].Commit, report.Commit); got != "D\textra.txt" {
		t.Errorf("the second commit changes %q", got)
	}
	if listing(t, filepath.Join(dir, "extra.txt")) != "absent" || listing(t, filepath.Join(opts.Dir, "extra.txt")) == "absent" {
		t.Error("the wrong worktree lost the file")
	}
	got, err := Load(f.journal, report.RunID)
	if err != nil || len(got.Rounds) != 2 || !slices.Equal(got.Rounds[1].Deletions, []Deletion{{Path: "extra.txt"}}) {
		t.Errorf("loaded %+v, %v", got, err)
	}
}

func TestDeleteScratchFileAndTellTheNextRound(t *testing.T) {
	r := newRig(t)
	r.steps = []step{
		says(r, "DELETE FILE: scratch.txt\nDELETE FILE: doc.txt", writes("summary.txt", "one\n", "scratch.txt", "x")),
		says(r, "done", writes("summary.txt", "two\n")),
	}
	r.reviews = []func(ReviewInput) string{
		func(in ReviewInput) string { return blockedAnswer(in.Commit, "no") },
		func(in ReviewInput) string { return approval(in.Commit) },
	}
	report, err := r.deliver(t, context.Background())
	want(t, report, err, OutcomeApproved, "")
	told := []Deletion{{Path: "scratch.txt"}, {Path: "doc.txt", Refused: "the plan's base has it"}}
	if f := r.tasks[1].Feedback; f == nil || !slices.Equal(f.Deletions, told) {
		t.Errorf("feedback = %+v", f)
	}
	if got := gitT(t, r.dir, "log", "--format=", "--name-only", r.base+"..HEAD"); strings.Contains(got, "scratch") {
		t.Errorf("committed: %q", got)
	}
}

func TestDeleteRefusedAloneIsNoChange(t *testing.T) {
	r := newRig(t)
	r.steps = []step{says(r, "DELETE FILE: doc.txt", nothing)}
	report, err := r.deliver(t, context.Background())
	want(t, report, err, OutcomeStopped, "no change")
	want(t, report, err, OutcomeStopped, `not deleted: "doc.txt" (the plan's base has it)`)
}

func TestRefusalsNameLongPathsInFull(t *testing.T) {
	long := strings.Repeat("d/", 150)
	got := refusals([]Deletion{{Path: long + "a", Refused: "no"}, {Path: "gone"}, {Path: long + "b", Refused: "no"}})
	if want := `"` + long + `a" (no), "` + long + `b" (no)`; got != want {
		t.Errorf("%s, want %s", got, want)
	}
}

func TestDeletionsOfADroppedRound(t *testing.T) {
	r := newRig(t)
	c, _ := flaky(t, 1, 2)
	r.opts.Checks = []Check{c}
	r.steps = []step{
		says(r, "done", writes("summary.txt", "one\n")),
		says(r, "DELETE FILE: doc.txt", nothing),
		says(r, "done", writes("summary.txt", "two\n")),
	}
	report, err := r.deliver(t, context.Background())
	want(t, report, err, OutcomeApproved, "")
	kept := []Deletion{{Path: "doc.txt", Refused: "the plan's base has it"}}
	if len(report.Rounds) != 2 || !slices.Equal(report.Rounds[0].Deletions, kept) {
		t.Fatalf("report = %+v", report)
	}
	if f := r.tasks[2].Feedback; f == nil || !slices.Equal(f.Deletions, kept) {
		t.Errorf("feedback = %+v", f)
	}
	got, err := Load(r.opts.Journal, report.RunID)
	if err != nil || !slices.Equal(got.Rounds[0].Deletions, kept) {
		t.Errorf("loaded %+v, %v", got, err)
	}
}

// everything is every file, directory and link below the directories.
func everything(t *testing.T, dirs ...string) string {
	t.Helper()
	var out strings.Builder
	for _, dir := range dirs {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			fi, err := d.Info()
			if err != nil {
				return err
			}
			var content string
			switch {
			case fi.Mode()&fs.ModeSymlink != 0:
				content, err = os.Readlink(path)
				if err != nil {
					return err
				}
			case fi.Mode().IsRegular():
				content = read(t, path)
			}
			fmt.Fprintf(&out, "%s %s %q\n", path, fi.Mode(), content)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return out.String()
}

// deletable is a new worktree of a run that has made no commit, and what was
// listed before its coder ran.
func deletable(t *testing.T) (tr *tree, before, nested map[string]bool) {
	t.Helper()
	ctx := context.Background()
	checkout, _ := newCheckout(t)
	write(t, filepath.Join(checkout, ".gitignore"), "*.log\n", 0o644)
	gitT(t, checkout, "add", ".gitignore")
	gitT(t, checkout, "commit", "-q", "-m", "ignore")
	base := gitT(t, checkout, "rev-parse", "HEAD")
	wt, err := CreateWorktree(ctx, checkout, base, "topic/delete", filepath.Join(t.TempDir(), "wt"))
	if err != nil {
		t.Fatal(err)
	}
	if tr, err = openTree(ctx, wt, base, Identity{}); err != nil {
		t.Fatal(err)
	}
	writes("cache.log", "c", "old.txt", "o")(t, wt.Path)
	if err := os.Mkdir(filepath.Join(wt.Path, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, filepath.Join(wt.Path, "sub"), "init", "-q")
	writes("sub/n.txt", "n")(t, wt.Path)
	if before, err = tr.untracked(ctx); err != nil {
		t.Fatal(err)
	}
	if nested, err = tr.nested(ctx); err != nil {
		t.Fatal(err)
	}
	return tr, before, nested
}

func TestDeleteRefusals(t *testing.T) {
	tr, before, nested := deletable(t)
	dir, outside := tr.wt.Path, t.TempDir()
	writes("made/x.txt", "x")(t, dir)
	write(t, filepath.Join(outside, "f"), "f", 0o644)
	for name, target := range map[string]string{"link": "made/x.txt", "in": "made", "out": outside} {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	const plain = "not a plain relative path"
	listed := everything(t, dir, outside)
	for name, why := range map[string]string{
		"":                               plain,
		".":                              "it is a directory",
		"..":                             plain,
		filepath.Join(dir, "made/x.txt"): plain,
		"made//x.txt":                    plain,
		"./made/x.txt":                   plain,
		"made/x.txt/":                    plain,
		`made\x.txt`:                     plain,
		"made":                           "it is a directory",
		"made/*.txt":                     "there is no such file",
		"nope":                           "there is no such file",
		"doc.txt/x":                      "it is below something that is not a directory",
		"link":                           "it is a symlink",
		"in/x.txt":                       "it is below a symlink",
		"out/f":                          "it is below a symlink",
		".git":                           "it is in .git",
		".GIT/config":                    "it is in .git",
		"sub/n.txt":                      "it is in a nested repository",
		"doc.txt":                        "the plan's base has it",
		"cache.log":                      "it was there untracked before the coder ran",
		"old.txt":                        "it was there untracked before the coder ran",
	} {
		got, err := tr.remove(context.Background(), tr.wt.Base, DeleteMarker+" "+name, before, nested)
		if err != nil || !slices.Equal(got, []Deletion{{Path: name, Refused: why}}) {
			t.Errorf("%q: %+v, %v, want %q", name, got, err, why)
		}
		if now := everything(t, dir, outside); now != listed {
			t.Errorf("%q changed the worktree:\n%s\nwas:\n%s", name, now, listed)
		}
	}
}

func TestDeleteAtMostTwenty(t *testing.T) {
	tr, before, nested := deletable(t)
	var report strings.Builder
	for i := range 23 {
		name := fmt.Sprintf("f%02d.txt", i)
		writes(name, "x")(t, tr.wt.Path)
		fmt.Fprintf(&report, "%s %s\n", DeleteMarker, name)
	}
	got, err := tr.remove(context.Background(), tr.wt.Base, report.String(), before, nested)
	if err != nil || len(got) != 21 || got[19] != (Deletion{Path: "f19.txt"}) || got[20].Path != "f20.txt" ||
		!strings.Contains(got[20].Refused, "2 more") {
		t.Fatalf("%+v, %v", got, err)
	}
	for i := range 23 {
		gone := listing(t, filepath.Join(tr.wt.Path, fmt.Sprintf("f%02d.txt", i))) == "absent"
		if gone != (i < 20) {
			t.Errorf("file %d: gone %v", i, gone)
		}
	}
}

func TestDeletionsAreOmittedWhenEmpty(t *testing.T) {
	for _, v := range []any{Round{}, storedRound{}, Feedback{}} {
		data, err := json.Marshal(v)
		if err != nil || strings.Contains(strings.ToLower(string(data)), "deletions") {
			t.Errorf("%s, %v", data, err)
		}
	}
	req, err := coderRequest(Task{Plan: planFor("base")})
	if err != nil || !strings.Contains(req.Instructions, DeleteMarker) {
		t.Errorf("%q, %v", req.Instructions, err)
	}
}
