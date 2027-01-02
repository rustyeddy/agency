//go:build unix

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/agency/internal/journal"
)

const (
	pullURL   = "https://github.com/acme/tiny/pull/3"
	pullTitle = "Reviewed change for issue #7"
)

// publishRig is a devRig with an approved run and a repository to push to.
type publishRig struct {
	*devRig
	run          devReport
	branch, head string
	bare         string // Stands for GitHub's repository; it has the base.
}

func newPublishRig(t *testing.T) *publishRig {
	t.Helper()
	r := newDevRig(t)
	return publishing(r, approvedRun(r))
}

func publishing(r *devRig, run devReport) *publishRig {
	r.t.Helper()
	p := &publishRig{devRig: r, run: run, branch: run.Worktree.Branch, bare: filepath.Join(r.t.TempDir(), "bare.git")}
	if p.branch != "" {
		p.head = r.git("rev-parse", "refs/heads/"+p.branch)
	}
	r.git("init", "-q", "--bare", p.bare)
	r.git("push", "-q", p.bare, run.Plan.Base+":refs/heads/main")
	r.write(filepath.Join(r.gh, "bare"), p.bare)
	old := pushURL
	r.t.Cleanup(func() { pushURL = old })
	pushURL = func(name string) string {
		if name != "acme/tiny" {
			r.t.Errorf("push to %q", name)
		}
		return p.bare
	}
	p.makes(p.pull())
	return p
}

// pull is the pull request as GitHub should have it.
func (p *publishRig) pull() string {
	side := func(ref, sha string) string {
		return `{"ref":"` + ref + `","sha":"` + sha + `","repo":{"full_name":"Acme/Tiny"}}`
	}
	return `{"number":3,"state":"open","draft":true,"title":"` + pullTitle + `","body":"Closes #7\n\nMore.","html_url":"` +
		pullURL + `","head":` + side(p.branch, p.head) + `,"base":` + side("main", p.run.Plan.Base) + `}`
}

// makes sets the pull request that a POST makes.
func (p *publishRig) makes(pull string) { p.write(filepath.Join(p.gh, "made"), pull) }

// has sets the pull request that GitHub already has.
func (p *publishRig) has(pull string) {
	p.write(filepath.Join(p.gh, "pull"), pull)
	p.write(filepath.Join(p.gh, "pulls"), "["+pull+"]")
}

func (p *publishRig) refs() string {
	p.t.Helper()
	out, err := exec.Command("git", "--git-dir="+p.bare, "for-each-ref", "--format=%(refname) %(objectname)").Output()
	if err != nil {
		p.t.Fatal(err)
	}
	return string(out)
}

// posts is the arguments of each POST that was sent.
func (p *publishRig) posts() [][]string {
	p.t.Helper()
	names, err := filepath.Glob(filepath.Join(p.gh, "post.*"))
	if err != nil {
		p.t.Fatal(err)
	}
	var posts [][]string
	for _, name := range names {
		data, err := os.ReadFile(name)
		if err != nil {
			p.t.Fatal(err)
		}
		posts = append(posts, strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00"))
	}
	return posts
}

// preview returns the preview, its digest and its body.
func (p *publishRig) preview() (out, digest, body string) {
	p.t.Helper()
	out, err := runCLI(p.t, "develop", "publish", p.run.RunID)
	if err != nil {
		p.t.Fatal(err)
	}
	_, digest, ok := strings.Cut(out, "--approve ")
	_, rest, found := strings.Cut(out, "----- body -----\n")
	rest, _, ended := strings.Cut(rest, "----- end of body -----\n")
	if !ok || !found || !ended {
		p.t.Fatalf("no digest or body:\n%s", out)
	}
	for _, line := range strings.Split(strings.TrimSuffix(rest, "\n"), "\n") {
		body += strings.TrimPrefix(line, "| ") + "\n"
	}
	return out, strings.TrimSpace(digest), body
}

func (p *publishRig) publish(digest string) (string, error) {
	p.t.Helper()
	return runCLI(p.t, "develop", "publish", p.run.RunID, "--approve", digest)
}

func TestDevelopPublishApproved(t *testing.T) {
	p := newPublishRig(t)
	_, digest, body := p.preview()
	before, checkoutRefs := p.refs(), p.git("for-each-ref")

	out, err := p.publish(digest)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{`Repository:   "acme/tiny"`, "Branch:       " + p.branch + " at " + p.head + " (pushed)",
		`Pull request: #3 "` + pullURL + `" (opened; a draft)`, "Nothing was approved or merged."} {
		if !strings.Contains(out, want) {
			t.Errorf("the output lacks %q:\n%s", want, out)
		}
	}
	// for-each-ref sorts by name, and the branch comes before main.
	after := "refs/heads/" + p.branch + " " + p.head + "\n" + before
	if got := p.refs(); got != after {
		t.Errorf("refs:\n%s\nwant:\n%s", got, after)
	}
	if got := p.git("for-each-ref"); got != checkoutRefs {
		t.Errorf("the checkout's refs changed:\n%s", got)
	}
	want := []string{"api", "--hostname", "github.com", "repos/acme/tiny/pulls", "--method", "POST",
		"-f", "title=" + pullTitle, "-f", "head=" + p.branch, "-f", "base=main", "-f", "body=" + body, "-F", "draft=true"}
	if posts := p.posts(); len(posts) != 1 || !slices.Equal(posts[0], want) {
		t.Errorf("posts: %q, want %q", posts, want)
	}

	// Again: nothing is pushed, which would fail here, or posted.
	pushURL = func(string) string { return filepath.Join(p.bare, "none") }
	p.has(strings.Replace(p.pull(), `"draft":true`, `"draft":false`, 1))
	out, err = p.publish(digest)
	if err != nil || !strings.Contains(out, "(was already there)") || !strings.Contains(out, "(reused; not a draft)") {
		t.Fatalf("again: %v\n%s", err, out)
	}
	if got := p.refs(); got != after || len(p.posts()) != 1 {
		t.Errorf("again: %d posts, refs:\n%s", len(p.posts()), got)
	}
}

func TestDevelopPublishTitleFromThePlan(t *testing.T) {
	const heading = "Add a summary file"
	r := newDevRig(t)
	r.write(r.plan, "# Issue #7: "+heading+"\n\nAdd a summary.\n")
	p := publishing(r, approvedRun(r))
	p.makes(strings.Replace(p.pull(), pullTitle, heading, 1))
	out, digest, _ := p.preview()
	if !strings.Contains(out, "Title:      "+heading+"\n") {
		t.Errorf("preview:\n%s", out)
	}
	if out, err := p.publish(digest); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if posts := p.posts(); len(posts) != 1 || !slices.Contains(posts[0], "title="+heading) {
		t.Errorf("posts: %q", posts)
	}
}

func TestDevelopPublishWithTheBranchThere(t *testing.T) {
	p := newPublishRig(t)
	_, digest, _ := p.preview()
	p.git("push", "-q", p.bare, p.head+":refs/heads/"+p.branch)
	pushURL = func(string) string { return filepath.Join(p.bare, "none") }
	out, err := p.publish(digest)
	if err != nil || !strings.Contains(out, "(was already there)") || !strings.Contains(out, "(opened; a draft)") || len(p.posts()) != 1 {
		t.Fatalf("%v, %d posts\n%s", err, len(p.posts()), out)
	}
}

// GitHub answers with its own capitalization of the repository.
func TestDevelopPublishCanonicalCase(t *testing.T) {
	p := newPublishRig(t)
	_, digest, _ := p.preview()
	canonical := strings.Replace(p.pull(), pullURL, "https://github.com/Acme/Tiny/pull/3", 1)
	p.makes(canonical)
	out, err := p.publish(digest)
	if err != nil || !strings.Contains(out, "(opened; a draft)") {
		t.Fatalf("%v\n%s", err, out)
	}
	p.has(canonical)
	out, err = p.publish(digest)
	if err != nil || !strings.Contains(out, "(reused; a draft)") || len(p.posts()) != 1 {
		t.Fatalf("again: %v, %d posts\n%s", err, len(p.posts()), out)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("stdout is closed") }

func TestDevelopPublishOutputFails(t *testing.T) {
	p := newPublishRig(t)
	_, digest, _ := p.preview()
	var errOut strings.Builder
	err := execute(context.Background(), []string{"develop", "publish", p.run.RunID, "--approve", digest}, failingWriter{}, &errOut)
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{"stdout is closed", "may now have branch " + p.branch, "Nothing was removed", "run again"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error lacks %q: %v", want, err)
		}
	}
}

// The environment of the child of TestDevelopPublishClosedPipe.
const (
	pipeRun    = "AGENCY_TEST_PIPE_RUN"
	pipeDigest = "AGENCY_TEST_PIPE_DIGEST"
	pipeBare   = "AGENCY_TEST_PIPE_BARE"
)

// The test binary runs main in a child whose stdout is a pipe nobody reads: only
// a real one raises SIGPIPE.
func TestDevelopPublishClosedPipe(t *testing.T) {
	if id := os.Getenv(pipeRun); id != "" {
		pushURL = func(string) string { return os.Getenv(pipeBare) }
		os.Args = []string{"agency", "develop", "publish", id, "--approve", os.Getenv(pipeDigest)}
		main()
		os.Exit(0)
	}
	p := newPublishRig(t)
	_, digest, _ := p.preview()
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer write.Close()
	if err := read.Close(); err != nil {
		t.Fatal(err)
	}
	var errOut strings.Builder
	cmd := exec.Command(os.Args[0], "-test.run=^TestDevelopPublishClosedPipe$")
	cmd.Env = append(os.Environ(), pipeRun+"="+p.run.RunID, pipeDigest+"="+digest, pipeBare+"="+p.bare)
	cmd.Stdout, cmd.Stderr = write, &errOut
	err = cmd.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("want exit status 1: %v\n%s", err, errOut.String())
	}
	for _, want := range []string{"broken pipe", "may now have branch " + p.branch} {
		if !strings.Contains(errOut.String(), want) {
			t.Errorf("stderr lacks %q:\n%s", want, errOut.String())
		}
	}
	if len(p.posts()) != 1 {
		t.Errorf("%d posts", len(p.posts()))
	}
}

func TestDevelopPublishWrongDigest(t *testing.T) {
	p := newPublishRig(t)
	_, earlier, _ := p.preview()
	p.write(p.plan, "Add another summary.\n")
	p.run = approvedRun(p.devRig)
	journalDir := filepath.Join(p.state, "agency", "journal")
	before, records := p.refs(), fileBytes(t, journalDir)
	p.preview()
	for _, digest := range []string{strings.Repeat("0", 64), "", earlier} {
		out, err := p.publish(digest)
		if err == nil || !strings.Contains(err.Error(), "not what was approved") || out != "" {
			t.Errorf("%q: %v\n%s", digest, err, out)
		}
	}
	if got := p.refs(); got != before || len(p.posts()) != 0 {
		t.Errorf("written: %d posts, refs:\n%s", len(p.posts()), got)
	}
	if !maps.Equal(fileBytes(t, journalDir), records) {
		t.Error("the preview or a wrong digest changed the journal")
	}
	if _, err := os.Lstat(filepath.Join(journalDir, "sdlc-publish")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("there is a publication store: %v", err)
	}
}

// A branch deleted after it was verified is reported, not pushed again.
func TestDevelopPublishVerifiedTopicDeleted(t *testing.T) {
	p := newPublishRig(t)
	_, digest, _ := p.preview()
	p.write(filepath.Join(p.gh, "fail-before"), "")
	if out, err := p.publish(digest); err == nil {
		t.Fatalf("no error:\n%s", out)
	}
	cmd := exec.Command("git", "--git-dir="+p.bare, "update-ref", "-d", "refs/heads/"+p.branch)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	before := p.refs()
	out, err := p.publish(digest)
	if err == nil || out != "" || len(p.posts()) != 1 || p.refs() != before {
		t.Fatalf("%v, %d posts\n%s", err, len(p.posts()), out)
	}
	for _, want := range []string{p.branch, p.head, "no draft pull request was opened", "not verified"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error lacks %q: %v", want, err)
		}
	}
}

// The digest stays when the default branch moves: the base is the run's.
func TestDevelopPublishApprovedOnAMovedBase(t *testing.T) {
	for name, change := range map[string]func(p *publishRig){
		"moved default branch": func(p *publishRig) { p.commit("other.txt", "x") },
		"default branch moves after the reads": func(p *publishRig) {
			p.write(filepath.Join(p.gh, "ref.next"), `{"ref":"refs/heads/main","object":{"sha":"`+strings.Repeat("a", 40)+`"}}`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPublishRig(t)
			_, digest, body := p.preview()
			const line = "The checks and the review were of this commit on the base above, not of what was merged into the default branch since.\n"
			if !strings.Contains(body, line) {
				t.Errorf("the body lacks the line:\n%s", body)
			}
			change(p)
			out, err := p.publish(digest)
			if err != nil || !strings.Contains(out, "(opened; a draft)") || len(p.posts()) != 1 {
				t.Fatalf("%v, %d posts\n%s", err, len(p.posts()), out)
			}
		})
	}
}

func TestDevelopPublishApprovedRefuses(t *testing.T) {
	// changed is a case where GitHub has the branch and a pull request that
	// differs from a usable one.
	changed := func(old, new, want string) func(*publishRig) string {
		return func(p *publishRig) string {
			p.git("push", "-q", p.bare, p.head+":refs/heads/"+p.branch)
			pull := p.pull()
			if !strings.Contains(pull, old) {
				p.t.Fatalf("no %q in %s", old, pull)
			}
			p.has(strings.Replace(pull, old, new, 1))
			return want
		}
	}
	for name, change := range map[string]func(p *publishRig) (want string){
		"branch at another commit": func(p *publishRig) string {
			p.git("push", "-q", p.bare, p.run.Plan.Base+":refs/heads/"+p.branch)
			return "already has branch"
		},
		"pull request without its branch": func(p *publishRig) string {
			p.has(p.pull())
			return "does not have its branch"
		},
		"closed":     changed(`"state":"open"`, `"state":"closed"`, "not open"),
		"other base": changed(`"ref":"main"`, `"ref":"trunk"`, "its base is"),
		"other head": func(p *publishRig) string {
			return changed(`"ref":"`+p.branch+`"`, `"ref":"other"`, "its head is")(p)
		},
		"other commit": func(p *publishRig) string {
			return changed(`"sha":"`+p.head+`"`, `"sha":"`+p.run.Plan.Base+`"`, "its head is at")(p)
		},
		"other repository":     changed(`"Acme/Tiny"`, `"other/tiny"`, "is not in acme/tiny"),
		"null head repository": changed(`"repo":{"full_name":"Acme/Tiny"}`, `"repo":null`, "is not in acme/tiny"),
		"no issue line":        changed(`Closes #7`, `Refs #7`, "first line"),
	} {
		t.Run(name, func(t *testing.T) {
			p := newPublishRig(t)
			_, digest, _ := p.preview()
			want := change(p)
			before := p.refs()
			out, err := p.publish(digest)
			if err == nil || !strings.Contains(err.Error(), want) || out != "" {
				t.Fatalf("lacks %q: %v\n%s", want, err, out)
			}
			if strings.Contains(err.Error(), "cannot be used") && !strings.Contains(err.Error(), pullURL) {
				t.Errorf("no URL: %v", err)
			}
			if strings.Contains(err.Error(), "may now have branch") {
				t.Errorf("nothing was written: %v", err)
			}
			if got := p.refs(); got != before || len(p.posts()) != 0 {
				t.Errorf("written: %d posts, refs:\n%s", len(p.posts()), got)
			}
		})
	}
}

func TestDevelopPublishApprovedRefusesTheRun(t *testing.T) {
	for name, c := range map[string]struct {
		coder func(context.Context, string) error
		want  string
	}{
		"scan problem": {func(_ context.Context, dir string) error {
			workflows := filepath.Join(dir, ".github", "workflows")
			if err := os.MkdirAll(workflows, 0o755); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(workflows, "ci.yml"), []byte("on: push\n"), 0o644)
		}, "the scan of its commits found"},
		"stopped run": {func(context.Context, string) error { return errors.New("boom") }, "not approved"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newDevRig(t)
			r.coder = c.coder
			out, _ := r.start("--host-checks", "--approve", r.digest())
			p := publishing(r, decodeReport(t, out))
			before := p.refs()
			out, err := p.publish(strings.Repeat("0", 64))
			if err == nil || !strings.Contains(err.Error(), c.want) || out != "" {
				t.Fatalf("%v\n%s", err, out)
			}
			if got := p.refs(); got != before || len(p.posts()) != 0 {
				t.Errorf("written: %d posts, refs:\n%s", len(p.posts()), got)
			}
		})
	}
}

func TestDevelopPublishPostFails(t *testing.T) {
	const found = `Pull request: #3 "` + pullURL + `" (found after the request to open it failed; a draft)`
	for name, message := range map[string]string{
		"after making it": "boom after",
		// GitHub's refusal when another invocation had just made it.
		"another made it": "A pull request already exists for acme:branch. (HTTP 422)",
	} {
		t.Run(name, func(t *testing.T) {
			p := newPublishRig(t)
			_, digest, _ := p.preview()
			p.write(filepath.Join(p.gh, "fail-after"), message)
			out, err := p.publish(digest)
			if err != nil || !strings.Contains(out, found) || strings.Contains(out, "opened") || len(p.posts()) != 1 {
				t.Fatalf("%v, %d posts\n%s", err, len(p.posts()), out)
			}
		})
	}
	// One found this way is checked as one this command opened.
	for name, c := range map[string]struct{ old, new, want string }{
		"found, not a draft":   {`"draft":true`, `"draft":false`, "open it failed, but is not a draft"},
		"found, another title": {pullTitle, "Something else", "open it failed, but its title is"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPublishRig(t)
			_, digest, _ := p.preview()
			p.makes(strings.Replace(p.pull(), c.old, c.new, 1))
			p.write(filepath.Join(p.gh, "fail-after"), "boom after")
			out, err := p.publish(digest)
			if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), pullURL) || out != "" || len(p.posts()) != 1 {
				t.Fatalf("%v, %d posts\n%s", err, len(p.posts()), out)
			}
		})
	}
	t.Run("before making it", func(t *testing.T) {
		p := newPublishRig(t)
		_, digest, _ := p.preview()
		p.write(filepath.Join(p.gh, "fail-before"), "")
		out, err := p.publish(digest)
		if err == nil || out != "" || len(p.posts()) != 1 {
			t.Fatalf("%v, %d posts\n%s", err, len(p.posts()), out)
		}
		for _, want := range []string{"boom before", "may now have branch " + p.branch, "Nothing was removed", "run again"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("the error lacks %q: %v", want, err)
			}
		}
		if !strings.Contains(p.refs(), "refs/heads/"+p.branch+" "+p.head) {
			t.Errorf("refs:\n%s", p.refs())
		}

		// The request is not sent again, though no pull request is there.
		out, err = p.publish(digest)
		if err == nil || !strings.Contains(err.Error(), "will not be sent again") || out != "" || len(p.posts()) != 1 {
			t.Fatalf("again: %v, %d posts\n%s", err, len(p.posts()), out)
		}
		// The operator opens it by hand.
		p.has(p.pull())
		for _, how := range []string{"found after the request to open it failed", "reused"} {
			out, err = p.publish(digest)
			if err != nil || !strings.Contains(out, "("+how+"; a draft)") || len(p.posts()) != 1 {
				t.Fatalf("%s: %v, %d posts\n%s", how, err, len(p.posts()), out)
			}
		}
		p.noRecord()
	})
}

// record reads the publication record of the run.
func (p *publishRig) record() (journal.Record, error) {
	p.t.Helper()
	j, err := journal.OpenReadOnly(filepath.Join(p.state, "agency", "journal"))
	if err != nil {
		p.t.Fatal(err)
	}
	return j.Latest("publication", p.run.RunID)
}

func (p *publishRig) noRecord() {
	p.t.Helper()
	if rec, err := p.record(); !errors.Is(err, journal.ErrNotFound) {
		p.t.Errorf("there is a record: %s, %v", rec.Payload, err)
	}
}

// recorded fails unless the one record of the run is of pull request number, and
// returns it.
func (p *publishRig) recorded(number int) string {
	p.t.Helper()
	rec, err := p.record()
	var got struct{ Pull int }
	if err == nil {
		err = json.Unmarshal(rec.Payload, &got)
	}
	if err != nil || rec.Revision != 1 || got.Pull != number {
		p.t.Fatalf("revision %d, %s, %v", rec.Revision, rec.Payload, err)
	}
	return string(rec.Payload)
}

func TestDevelopPublishReuseIsNotRecorded(t *testing.T) {
	p := newPublishRig(t)
	_, digest, _ := p.preview()
	p.git("push", "-q", p.bare, p.head+":refs/heads/"+p.branch)
	p.has(p.pull())
	for range 2 {
		out, err := p.publish(digest)
		if err != nil || !strings.Contains(out, "(reused; a draft)") || len(p.posts()) != 0 {
			t.Fatalf("%v, %d posts\n%s", err, len(p.posts()), out)
		}
	}
	p.noRecord()
}

func TestDevelopPublishReadBackAgain(t *testing.T) {
	p := newPublishRig(t)
	_, digest, _ := p.preview()
	p.makes(strings.Replace(p.pull(), `"draft":true`, `"draft":false`, 1))
	for range 2 {
		out, err := p.publish(digest)
		if err == nil || !strings.Contains(err.Error(), "not a draft") || out != "" || len(p.posts()) != 1 {
			t.Fatalf("%v, %d posts\n%s", err, len(p.posts()), out)
		}
		p.noRecord()
	}
	p.has(p.pull())
	out, err := p.publish(digest)
	if err != nil || !strings.Contains(out, "(opened; a draft)") || len(p.posts()) != 1 {
		t.Fatalf("%v, %d posts\n%s", err, len(p.posts()), out)
	}
	p.recorded(3)
}

func TestDevelopPublishReplacedPullRequest(t *testing.T) {
	p := newPublishRig(t)
	_, digest, _ := p.preview()
	if out, err := p.publish(digest); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	record := p.recorded(3)
	p.has(strings.NewReplacer(`"number":3`, `"number":4`, "/pull/3", "/pull/4").Replace(p.pull()))
	out, err := p.publish(digest)
	if err == nil || !strings.Contains(err.Error(), "is #3") || out != "" || len(p.posts()) != 1 {
		t.Fatalf("%v, %d posts\n%s", err, len(p.posts()), out)
	}
	if got := p.recorded(3); got != record {
		t.Errorf("the record changed: %s", got)
	}
}

func TestDevelopPublishConflictingRecord(t *testing.T) {
	for name, there := range map[string]bool{"no pull request": false, "another pull request": true} {
		t.Run(name, func(t *testing.T) {
			p := newPublishRig(t)
			_, digest, _ := p.preview()
			j, err := journal.Open(filepath.Join(p.state, "agency", "journal"))
			if err != nil {
				t.Fatal(err)
			}
			err = j.Append(journal.Record{ID: p.run.RunID, Kind: "publication", Revision: 1, RevisionID: p.run.RunID + "@1",
				SchemaVersion: journal.SchemaVersion, CreatedAt: time.Now().UTC(),
				Payload: []byte(`{"repo":"acme/tiny","pull":9,"branch":"` + p.branch + `","commit":"` + p.head + `"}`)})
			if err != nil {
				t.Fatal(err)
			}
			record := p.recorded(9)
			if there {
				p.git("push", "-q", p.bare, p.head+":refs/heads/"+p.branch)
				p.has(p.pull())
			}
			out, err := p.publish(digest)
			if err == nil || !strings.Contains(err.Error(), "pull request #9") || out != "" || len(p.posts()) != 0 {
				t.Fatalf("%v, %d posts\n%s", err, len(p.posts()), out)
			}
			if got := p.recorded(9); got != record {
				t.Errorf("the record changed: %s", got)
			}
		})
	}
}

// A push whose effect cannot be seen opens no pull request and is not made
// again; the branch on GitHub at the commit completes it.
func TestDevelopPublishUnverifiedTopic(t *testing.T) {
	p := newPublishRig(t)
	_, digest, _ := p.preview()
	before := p.refs()
	pushes := 0
	pushURL = func(string) string {
		pushes++
		return filepath.Join(p.bare, "none")
	}
	for range 2 {
		out, err := p.publish(digest)
		if err == nil || out != "" || len(p.posts()) != 0 || p.refs() != before || pushes != 1 {
			t.Fatalf("%v, %d pushes, %d posts\n%s", err, pushes, len(p.posts()), out)
		}
		for _, want := range []string{p.branch, p.head, "no draft pull request was opened", "not verified"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("the error lacks %q: %v", want, err)
			}
		}
	}
	p.git("push", "-q", p.bare, p.head+":refs/heads/"+p.branch)
	out, err := p.publish(digest)
	if err != nil || !strings.Contains(out, "(was already there)") || !strings.Contains(out, "(opened; a draft)") || pushes != 1 {
		t.Fatalf("%v, %d pushes\n%s", err, pushes, out)
	}
}

func TestDevelopPublishReadsBack(t *testing.T) {
	for name, c := range map[string]struct{ old, new, want string }{
		"not a draft":    {`"draft":true`, `"draft":false`, "not a draft"},
		"another title":  {pullTitle, "Something else", "its title is"},
		"another commit": {`"sha":"`, `"sha":"0`, "its head is at"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPublishRig(t)
			_, digest, _ := p.preview()
			p.makes(strings.Replace(p.pull(), c.old, c.new, 1))
			out, err := p.publish(digest)
			if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), pullURL) || out != "" {
				t.Fatalf("%v\n%s", err, out)
			}
		})
	}
}
