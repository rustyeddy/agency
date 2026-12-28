//go:build unix

package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/rustyeddy/agency/internal/delivery"
	"github.com/rustyeddy/agency/internal/develop"
)

const (
	postedComment = "## Plan\n\nAdd a summary.\n" // Of the rig's plan file.
	postedURL     = issueURL + "#issuecomment-99"
)

// newPlanRig is a dev rig of a public repository whose GitHub takes the comment.
func newPlanRig(t *testing.T) *devRig {
	t.Helper()
	r := newDevRig(t)
	r.write(filepath.Join(r.gh, "repo"), `{"default_branch":"main","private":false}`)
	r.write(filepath.Join(r.gh, "posted"), `{"id":99}`)
	r.readBack("OWNER", postedComment)
	return r
}

// readBack sets what GitHub gives for the new comment.
func (r *devRig) readBack(association, body string) {
	r.t.Helper()
	r.write(filepath.Join(r.gh, "comment"), string(comment(r.t, 99, association, "alice", body)))
}

// post is `plan --from` of the rig's plan file.
func (r *devRig) post(args ...string) (string, error) {
	r.t.Helper()
	return runCLI(r.t, append([]string{"plan", "tiny", "7", "--from", r.plan}, args...)...)
}

// commentPosts are the arguments of each POST of a comment.
func (r *devRig) commentPosts() [][]string {
	r.t.Helper()
	names, err := filepath.Glob(filepath.Join(r.gh, "comment-post.*"))
	if err != nil {
		r.t.Fatal(err)
	}
	var posts [][]string
	for _, name := range names {
		data, err := os.ReadFile(name)
		if err != nil {
			r.t.Fatal(err)
		}
		posts = append(posts, strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00"))
	}
	return posts
}

func (r *devRig) planDigest() string {
	r.t.Helper()
	out, err := r.post()
	if err != nil {
		r.t.Fatalf("%v\n%s", err, out)
	}
	return digestIn(r.t, out)
}

func TestDevelopPlanPreview(t *testing.T) {
	r := newPlanRig(t)
	out, err := r.post()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{
		"Repository: acme/tiny\n",
		"Visibility: PUBLIC: anyone can read the comment\n",
		`Issue:      #7 "Sum\u202eup"` + "\n            " + issueURL + "\n",
		"----- comment -----\n| ## Plan\n| \n| Add a summary.\n----- end of comment -----\n",
		"Digest: ",
		"Nothing was sent. To post exactly this, run the same command with:\n  --approve ",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the preview lacks %q:\n%s", want, out)
		}
	}
	if posts := r.commentPosts(); len(posts) != 0 {
		t.Errorf("posted: %q", posts)
	}
	r.nothingWritten()

	r.write(filepath.Join(r.gh, "repo"), `{"default_branch":"main","private":true}`)
	if out, err := r.post(); err != nil || !strings.Contains(out, "Visibility: private\n") || strings.Contains(out, "PUBLIC") {
		t.Errorf("%v\n%s", err, out)
	}
	for _, reply := range []string{`{"default_branch":"main"}`, `{"private":null}`, `null`} {
		r.write(filepath.Join(r.gh, "repo"), reply)
		if out, err := r.post(); err == nil || !strings.Contains(err.Error(), "private") || out != "" {
			t.Errorf("%s: %v\n%s", reply, err, out)
		}
	}
}

func TestDevelopPlanPost(t *testing.T) {
	r := newPlanRig(t)
	out, err := r.post("--approve", r.planDigest())
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if want := "Comment:  " + postedURL + "\nTo start: agency develop start tiny 7\n"; out != want {
		t.Errorf("got %q, want %q", out, want)
	}
	want := []string{"api", "--hostname", "github.com", "repos/acme/tiny/issues/7/comments",
		"--method", "POST", "-f", "body=" + postedComment}
	if posts := r.commentPosts(); len(posts) != 1 || !slices.Equal(posts[0], want) {
		t.Errorf("posted: %q", posts)
	}
	r.nothingWritten()
}

func TestDevelopPlanNormalized(t *testing.T) {
	r := newPlanRig(t)
	r.write(r.plan, "\n \t\n\nAdd a summary.\n\n  Indented.  \n \n\t\n")
	const sent = "## Plan\n\nAdd a summary.\n\n  Indented.\n"
	r.readBack("OWNER", sent)
	if out, err := r.post("--approve", r.planDigest()); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	posts := r.commentPosts()
	if len(posts) != 1 || posts[0][len(posts[0])-1] != "body="+sent {
		t.Fatalf("posted: %q", posts)
	}
	r.comments("comments", comment(t, 99, "OWNER", "alice", sent))
	out, err := r.fromIssue()
	if err != nil || !strings.Contains(out, "----- plan -----\n| Add a summary.\n| \n|   Indented.\n----- end of plan -----\n") {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestDevelopPlanAsks(t *testing.T) {
	r := newPlanRig(t)
	for _, answer := range refusals {
		answers(t, strings.NewReader(answer))
		out, err := r.post()
		if err != nil || !strings.HasSuffix(asked(t, out, "Post this plan?"), "Nothing was done.\n") {
			t.Fatalf("%q: %v\n%s", answer, err, out)
		}
		if posts := r.commentPosts(); len(posts) != 0 {
			t.Fatalf("%q: posted: %q", answer, posts)
		}
	}
	answers(t, strings.NewReader("y\n"))
	out, err := r.post()
	if err != nil || !strings.Contains(asked(t, out, "Post this plan?"), "Comment:  "+postedURL+"\n") {
		t.Fatalf("%v\n%s", err, out)
	}
	if posts := r.commentPosts(); len(posts) != 1 {
		t.Errorf("posted: %q", posts)
	}
}

func TestDevelopPlanNotApproved(t *testing.T) {
	r := newPlanRig(t)
	digest := r.planDigest()
	refused := func(out string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "not what was approved") {
			t.Errorf("%v\n%s", err, out)
		}
		if posts := r.commentPosts(); len(posts) != 0 {
			t.Errorf("posted: %q", posts)
		}
	}
	refused(r.post("--approve", strings.Repeat("0", 64)))
	refused(r.post("--approve", ""))
	r.write(r.plan, "Add something else.\n")
	refused(r.post("--approve", digest))

	answers(t, &hooked{func() {
		if err := os.WriteFile(r.plan, []byte("Changed while asking.\n"), 0o600); err != nil {
			t.Error(err)
		}
	}, strings.NewReader("y\n")})
	refused(r.post())
}

func TestDevelopPlanRefuses(t *testing.T) {
	for name, c := range map[string]struct {
		setup func(r *devRig)
		args  []string // Nil means --from the rig's plan.
		want  string
	}{
		"with --file":    {func(*devRig) {}, []string{"--from", "plan.md", "--file", "out.md"}, "--file does not apply with --from"},
		"with --journal": {func(*devRig) {}, []string{"--from", "plan.md", "--journal", "j"}, "--journal does not apply with --from"},
		"with --config":  {func(*devRig) {}, []string{"--from", "plan.md", "--config", "c.json"}, "--config does not apply"},
		"approve alone":  {func(*devRig) {}, []string{"--approve", "x"}, "--approve needs --from"},
		"empty --from":   {func(*devRig) {}, []string{"--from", ""}, "--from names no file"},
		"blank":          {func(r *devRig) { r.write(r.plan, " \n\n") }, nil, "blank"},
		"hidden character": {func(r *devRig) { r.write(r.plan, "ok\nsee\u200bthis\n") }, nil,
			"line 2 holds the hidden character U+200B"},
		"large":        {func(r *devRig) { r.write(r.plan, strings.Repeat("a", develop.MaxPlanBytes+1)) }, nil, "larger"},
		"pull request": {func(r *devRig) { r.issue(`,"pull_request":{}`) }, nil, "is a pull request"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newPlanRig(t)
			c.setup(r)
			args := c.args
			if args == nil {
				args = []string{"--from", r.plan}
			}
			out, err := runCLI(t, append([]string{"plan", "tiny", "7"}, args...)...)
			if err == nil || !strings.Contains(err.Error(), c.want) || out != "" {
				t.Fatalf("%v\n%s", err, out)
			}
			if posts := r.commentPosts(); len(posts) != 0 {
				t.Errorf("posted: %q", posts)
			}
			r.nothingWritten()
		})
	}
}

func TestDevelopPlanUnfinished(t *testing.T) {
	for name, c := range map[string]struct {
		setup func(r *devRig)
		want  string
	}{
		"failed POST":      {func(r *devRig) { r.write(filepath.Join(r.gh, "fail-comment"), "") }, "boom comment"},
		"unreadable reply": {func(r *devRig) { r.write(filepath.Join(r.gh, "posted"), `{}`) }, "unexpected reply"},
		"failed read-back": {func(r *devRig) { r.write(filepath.Join(r.gh, "comment"), `{"id":98}`) }, postedURL},
		"different body":   {func(r *devRig) { r.readBack("OWNER", "## Plan\n\nSomething else.\n") }, postedURL},
		"no heading":       {func(r *devRig) { r.readBack("OWNER", "Add a summary.\n") }, postedURL},
	} {
		t.Run(name, func(t *testing.T) {
			r := newPlanRig(t)
			digest := r.planDigest()
			c.setup(r)
			out, err := r.post("--approve", digest)
			var unfinished *delivery.UnfinishedPostError
			if !errors.As(err, &unfinished) || !strings.Contains(err.Error(), c.want) ||
				!strings.Contains(err.Error(), "may now be on the issue: look at "+issueURL+" ") || out != "" {
				t.Fatalf("%v\n%s", err, out)
			}
			if posts := r.commentPosts(); len(posts) != 1 {
				t.Errorf("posted: %q", posts)
			}
		})
	}
}

func TestDevelopPlanIsGone(t *testing.T) {
	r := newPlanRig(t)
	for _, args := range [][]string{{"develop", "plan", "tiny", "7"}, {"develop", "plan", "tiny", "7", "--from", r.plan}} {
		if out, err := runCLI(t, args...); err == nil {
			t.Errorf("%q: %s", args, out)
		}
	}
	if posts := r.commentPosts(); len(posts) != 0 {
		t.Errorf("posted: %q", posts)
	}
}

func TestDevelopPlanUntrustedAuthor(t *testing.T) {
	r := newPlanRig(t)
	r.readBack("NONE", postedComment)
	out, err := r.post("--approve", r.planDigest())
	if err == nil || !strings.Contains(err.Error(), "was posted") || !strings.Contains(err.Error(), "will pass it over") {
		t.Fatalf("%v\n%s", err, out)
	}
	if want := "Comment:  " + postedURL + "\n"; out != want {
		t.Errorf("got %q, want %q", out, want)
	}
}
