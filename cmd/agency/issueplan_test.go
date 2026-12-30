//go:build unix

package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

const (
	issueURL = "https://github.com/acme/tiny/issues/7"
	noPlan   = issueURL + ` has no plan: add a comment whose first line is "## Plan", ` +
		"as an owner, member or collaborator of the repository. To use a file instead, pass --plan FILE"
)

// comment is one as GitHub has it; an empty login is that of a deleted account.
func comment(t *testing.T, id int, association, login, body string) json.RawMessage {
	t.Helper()
	var user any
	if login != "" {
		user = map[string]string{"login": login}
	}
	data, err := json.Marshal(map[string]any{"id": id, "body": body, "user": user,
		"author_association": association, "updated_at": "2026-01-02T15:04:05Z"})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// comments sets a page of the issue's comments: "comments" or "comments.2".
func (r *devRig) comments(file string, list ...json.RawMessage) {
	r.t.Helper()
	data, err := json.Marshal(append([]json.RawMessage{}, list...))
	if err != nil {
		r.t.Fatal(err)
	}
	r.write(filepath.Join(r.gh, file), string(data))
}

// fromIssue is `develop start` without a plan file, with host checks.
func (r *devRig) fromIssue(args ...string) (string, error) {
	r.t.Helper()
	return runCLI(r.t, append(append([]string{"develop", "start", "tiny", "7", "--host-checks"}, args...), "--json")...)
}

// digestIn is the digest that the preview out says to approve.
func digestIn(t *testing.T, out string) string {
	t.Helper()
	_, d, ok := strings.Cut(out, "--approve ")
	if !ok {
		t.Fatalf("no digest:\n%s", out)
	}
	return strings.TrimSpace(d)
}

func TestDevelopStartFromComment(t *testing.T) {
	r := newDevRig(t)
	r.comments("comments", comment(t, 11, "OWNER", "alice", "## Plan\r\n\r\nAdd a summary.\r\n\r\n  Indented.\r\n \r\n"))
	const plan = "Add a summary.\n\n  Indented.\n"
	out, err := r.fromIssue()
	if err != nil {
		t.Fatal(err)
	}
	base := r.git("rev-parse", "HEAD")
	for _, want := range []string{
		"main at " + base + "\n" +
			"Plan:       comment by \"alice\", last changed 2026-01-02 15:04 UTC\n" +
			"            " + issueURL + "#issuecomment-11\n",
		"----- plan -----\n| Add a summary.\n| \n|   Indented.\n----- end of plan -----\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the preview lacks %q:\n%s", want, out)
		}
	}
	r.nothingWritten()

	out, err = r.fromIssue("--approve", digestIn(t, out))
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := decodeReport(t, out); got.Outcome != "approved" || got.Plan.Body != plan {
		t.Errorf("%s", out)
	}
}

func TestDevelopCommentPlanDigestIsThatOfTheFile(t *testing.T) {
	r := newDevRig(t)
	r.comments("comments", comment(t, 1, "MEMBER", "alice", "## Plan\n\nAdd a summary.\n"))
	out, err := r.fromIssue()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := digestIn(t, out), r.digest(); got != want {
		t.Errorf("digest %s, that of the file is %s", got, want)
	}
}

func TestDevelopCommentPlanThatCounts(t *testing.T) {
	r := newDevRig(t)
	r.comments("comments",
		comment(t, 2, "COLLABORATOR", "bob", "## Plan \t\nNew.\n"),
		comment(t, 1, "OWNER", "alice", "## Plan\nOld.\n"),
		comment(t, 3, "NONE", "eve", "## Plan\nStranger.\n"),
		comment(t, 4, "CONTRIBUTOR", "carol", "## Plan\nContributor.\n"),
		comment(t, 5, "OWNER", "alice", "## Plan B\nOther.\n"),
		comment(t, 6, "OWNER", "alice", "### Plan\nDeeper.\n"),
		comment(t, 7, "OWNER", "alice", "Here it is:\n## Plan\nLater.\n"),
		comment(t, 8, "OWNER", "", "## Plan\nNobody.\n"),
	)
	out, err := r.fromIssue()
	if err != nil || !strings.Contains(out, "----- plan -----\n| New.\n----- end of plan -----\n") || !strings.Contains(out, "#issuecomment-2\n") {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestDevelopCommentPlanOnTheSecondPage(t *testing.T) {
	r := newDevRig(t)
	var first []json.RawMessage
	for id := range 100 {
		first = append(first, comment(t, id+1, "OWNER", "alice", "A remark."))
	}
	r.comments("comments", first...)
	r.comments("comments.2", comment(t, 101, "OWNER", "alice", "## Plan\nSecond page.\n"))
	out, err := r.fromIssue()
	if err != nil || !strings.Contains(out, "| Second page.\n") {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestDevelopCommentPlanRefused(t *testing.T) {
	old := func(t *testing.T) json.RawMessage { return comment(t, 1, "OWNER", "alice", "## Plan\nFine.\n") }
	for name, c := range map[string]struct {
		comments func(t *testing.T) []json.RawMessage
		want     string
	}{
		"no comment": {func(*testing.T) []json.RawMessage { return nil }, noPlan},
		"only a stranger's": {func(t *testing.T) []json.RawMessage {
			return []json.RawMessage{comment(t, 1, "NONE", "eve", "## Plan\nStranger.\n")}
		}, noPlan},
		"blank": {func(t *testing.T) []json.RawMessage {
			return []json.RawMessage{old(t), comment(t, 2, "OWNER", "alice", "## Plan\n\n \n")}
		}, "plan " + issueURL + "#issuecomment-2 is blank"},
		"hidden character": {func(t *testing.T) []json.RawMessage {
			return []json.RawMessage{old(t), comment(t, 2, "OWNER", "alice", "## Plan\n\nok\nsee\u200bthis\n")}
		}, "plan " + issueURL + "#issuecomment-2 line 2 holds the hidden character U+200B"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newDevRig(t)
			r.comments("comments", c.comments(t)...)
			for _, args := range [][]string{nil, {"--approve", strings.Repeat("0", 64)}} {
				out, err := r.fromIssue(args...)
				if err == nil || !strings.Contains(err.Error(), c.want) || out != "" {
					t.Errorf("%v: %v\n%s", args, err, out)
				}
			}
			r.nothingWritten()
		})
	}
}

func TestDevelopCommentPlanChangedBeforeApproval(t *testing.T) {
	for name, after := range map[string]func(t *testing.T) []json.RawMessage{
		"edited": func(t *testing.T) []json.RawMessage {
			return []json.RawMessage{comment(t, 1, "OWNER", "alice", "## Plan\nSomething else.\n")}
		},
		"a newer one": func(t *testing.T) []json.RawMessage {
			return []json.RawMessage{comment(t, 1, "OWNER", "alice", "## Plan\nAdd a summary.\n"),
				comment(t, 2, "OWNER", "alice", "## Plan\nSomething else.\n")}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newDevRig(t)
			r.comments("comments", comment(t, 1, "OWNER", "alice", "## Plan\nAdd a summary.\n"))
			out, err := r.fromIssue()
			if err != nil {
				t.Fatal(err)
			}
			digest := digestIn(t, out)
			r.comments("comments", after(t)...)
			out, err = r.fromIssue("--approve", digest)
			if err == nil || !strings.Contains(err.Error(), "review it again") || out != "" {
				t.Fatalf("%v\n%s", err, out)
			}
			r.nothingWritten()
		})
	}
}

func TestDevelopPlanFlag(t *testing.T) {
	r := newDevRig(t)
	r.comments("comments", comment(t, 1, "OWNER", "alice", "## Plan\nFrom the issue.\n"))
	out, err := r.start("--host-checks")
	if err != nil || !strings.Contains(out, "| Add a summary.\n") || strings.Contains(out, "From the issue") || strings.Contains(out, "Plan:  ") {
		t.Fatalf("%v\n%s", err, out)
	}
	out, err = r.fromIssue("--plan", "")
	if err == nil || err.Error() != "--plan names no file" || out != "" {
		t.Fatalf("%v\n%s", err, out)
	}
	r.nothingWritten()
}
