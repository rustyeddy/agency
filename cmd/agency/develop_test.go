//go:build unix

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/agency/internal/delivery"
	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/llm"
	"github.com/rustyeddy/agency/workflows/sdlc"
)

// devRig is a checkout of acme/tiny, a fake GitHub, a plan and fake models.
type devRig struct {
	t                             *testing.T
	checkout, state, gh, plan, mp string
	coder                         func(context.Context, string) error
	approve                       string // The digest a refusal case approves.
}

func newDevRig(t *testing.T) *devRig {
	t.Helper()
	r := &devRig{t: t, checkout: tinyRepo(t), state: filepath.Join(t.TempDir(), "state"), gh: t.TempDir()}
	bin := t.TempDir()
	r.plan, r.mp = filepath.Join(t.TempDir(), "plan.md"), filepath.Join(t.TempDir(), "repos.json")
	r.git("remote", "set-url", "origin", "https://github.com/acme/tiny.git")
	r.write(r.plan, "Add a summary.\n")
	r.repoMap(`,"trust_host_checks":true`)
	r.issue("")
	r.write(filepath.Join(r.gh, "repo"), `{"default_branch":"main"}`)
	r.write(filepath.Join(r.gh, "matching"), `[]`)
	r.write(filepath.Join(r.gh, "pulls"), `[]`)
	r.commit(".agency.json", `{"version":1,"default_branch":"main","checks":["true"]}`)
	// The files of r.gh are the replies. "bare" names a repository that answers
	// for the branches; "ref.next" replaces "ref" after one read; a POST records
	// its arguments in "post.N" and makes the pull request "made". "pr ready" and
	// the merge PUT record theirs in "ready.N" and "put.N"; the merge makes a
	// merge commit in "bare" and marks "pull" merged. "pr ready" also replaces
	// "checks" by "checks.ready", if that is there.
	script := `#!/bin/sh
cd '` + r.gh + `' || exit 1
record() {
	kind=$1; shift
	n=1
	while [ -f "$kind.$n" ]; do n=$((n+1)); done
	printf '%s\0' "$@" > "$kind.$n"
}
change() { sed "$1" pull > pull.new && mv pull.new pull; }
if [ "$1 $2" = "pr ready" ]; then
	record ready "$@"
	change 's/"draft":true/"draft":false/'
	[ -f checks.ready ] && mv checks.ready checks
	exit 0
fi
case "$4" in
*/check-runs\?*) exec cat checks ;;
*/commits/*/status\?*page=2) exec cat status.2 ;;
*/commits/*/status\?*) exec cat status ;;
*/pulls/*/merge)
	record put "$@"
	[ -f merge-fail-before ] && { echo "boom merge" >&2; exit 1; }
	for a in "$@"; do case "$a" in sha=*) head=${a#sha=} ;; esac; done
	bare=$(cat bare)
	base=$(git --git-dir="$bare" rev-parse refs/heads/main) || exit 1
	merge=$(GIT_AUTHOR_NAME=g GIT_AUTHOR_EMAIL=g@example.com GIT_COMMITTER_NAME=g GIT_COMMITTER_EMAIL=g@example.com \
		git --git-dir="$bare" commit-tree "$head^{tree}" -p "$base" -p "$head" -m merged) || exit 1
	git --git-dir="$bare" update-ref refs/heads/main "$merge" || exit 1
	change 's/"state":"open"/"state":"closed"/;s/"merged":false/"merged":true/'
	[ -f merge-other-head ] && change "s/$head/$(cat merge-other-head)/"
	[ -f merge-fail-after ] && { echo "boom merge" >&2; exit 1; }
	printf '{"merged":true}' ;;
*/git/matching-refs/*)
	[ -f bare ] || exec cat matching
	ref="refs/heads/${4#*/matching-refs/heads/}"
	if sha=$(git --git-dir="$(cat bare)" rev-parse --verify -q "$ref"); then
		printf '[{"ref":"%s","object":{"sha":"%s"}}]' "$ref" "$sha"
	else
		printf '[]'
	fi ;;
*/pulls\?*) exec cat pulls ;;
*/pulls/comments/*) exec cat "review-comment.${4##*/}" ;;
*/pulls/*/reviews/*) exec cat "review.${4##*/}" ;;
*/pulls/*)
	# With "live", the head of "pull" follows the branch that file names.
	[ -f live ] || exec cat pull
	sha=$(git --git-dir="$(cat bare)" rev-parse "refs/heads/$(cat live)") || exit 1
	exec sed "s/@HEAD@/$sha/g" pull ;;
*/issues/comments/*)
	[ -f "comment.${4##*/}" ] && exec cat "comment.${4##*/}"
	exec cat comment ;;
*/issues/*/comments)
	record comment-post "$@"
	[ -f fail-comment ] && { echo "boom comment" >&2; exit 1; }
	exec cat posted ;;
*/pulls)
	n=1
	while [ -f "post.$n" ]; do n=$((n+1)); done
	printf '%s\0' "$@" > "post.$n"
	[ -f fail-before ] && { echo "boom before" >&2; exit 1; }
	cp made pull
	printf '[%s]' "$(cat made)" > pulls
	[ -f fail-after ] && { cat fail-after >&2; exit 1; }
	exec cat made ;;
*/issues/*/comments\?*)
	case "$4" in
	*\&page=1) file=comments ;;
	*\&page=2) file=comments.2 ;;
	*) file= ;;
	esac
	[ -f "$file" ] && exec cat "$file"
	printf '[]' ;;
*/issues/*) exec cat issue ;;
*/git/ref/*)
	cat ref
	if [ -f ref.next ]; then mv ref.next ref; fi ;;
*) exec cat repo ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AGENCY_REPOS", r.mp)
	t.Setenv("XDG_STATE_HOME", r.state)

	r.coder = func(_ context.Context, dir string) error {
		return os.WriteFile(filepath.Join(dir, "summary.txt"), []byte("one\n"), 0o644)
	}
	old := newAgents
	t.Cleanup(func() { newAgents = old })
	newAgents = func(string, string) (develop.Coder, develop.Reviewer) {
		return develop.FakeCoder{Func: func(ctx context.Context, dir string, _ develop.Task) (develop.Result, error) {
				return develop.Result{Summary: "done \u009b2J\u202e", Billing: llm.BillingPlan}, r.coder(ctx, dir)
			}}, develop.FakeReviewer{Func: func(_ context.Context, in develop.ReviewInput) (develop.ReviewResult, error) {
				return develop.ReviewResult{Billing: llm.BillingPlan,
					Answer: `{"verdict":"APPROVE","commit":"` + in.Commit + `","findings":[]}`}, nil
			}}
	}
	return r
}

func (r *devRig) write(path, text string) {
	r.t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func (r *devRig) git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = r.checkout
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("%v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// commit adds a file to main, here and on the fake GitHub.
func (r *devRig) commit(name, text string) string {
	r.t.Helper()
	r.write(filepath.Join(r.checkout, name), text)
	r.git("add", "-A")
	r.git("-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", name)
	r.git("update-ref", "refs/remotes/origin/main", "HEAD")
	sha := r.git("rev-parse", "HEAD")
	r.remote(sha)
	return sha
}

func (r *devRig) remote(sha string) {
	r.write(filepath.Join(r.gh, "ref"), `{"ref":"refs/heads/main","object":{"sha":"`+sha+`"}}`)
}

// issue sets what GitHub says of number 7; extra is more of the record.
func (r *devRig) issue(extra string) {
	path := "issues"
	if strings.Contains(extra, "pull_request") {
		path = "pull"
	}
	r.write(filepath.Join(r.gh, "issue"), `{"number":7,"state":"open","title":"Sum\u202eup","html_url":"https://github.com/acme/tiny/`+path+`/7"`+extra+`}`)
}

func (r *devRig) repoMap(extra string) {
	r.write(r.mp, `{"version":1,"repos":[{"shortcut":"tiny","github":"acme/tiny","checkout":"`+r.checkout+`"`+extra+`}]}`)
}

func (r *devRig) start(args ...string) (string, error) {
	r.t.Helper()
	return runCLI(r.t, append(append([]string{"develop", "start", "tiny", "7", "--plan", r.plan}, args...), "--json")...)
}

// digest previews the plan with host checks and returns what to approve.
func (r *devRig) digest() string {
	r.t.Helper()
	out, err := r.start("--host-checks")
	if err != nil {
		r.t.Fatal(err)
	}
	_, d, ok := strings.Cut(out, "--approve ")
	if !ok {
		r.t.Fatalf("no digest:\n%s", out)
	}
	return strings.TrimSpace(d)
}

func (r *devRig) nothingWritten() {
	r.t.Helper()
	if _, err := os.Lstat(r.state); !errors.Is(err, os.ErrNotExist) {
		r.t.Errorf("the state directory exists: %v", err)
	}
	if got := r.git("for-each-ref", "--format=%(refname)", "refs/heads"); got != "refs/heads/main" {
		r.t.Errorf("branches: %s", got)
	}
}

type devReport struct {
	RunID      string `json:"run_id"`
	Outcome    string
	Plan       develop.Plan
	HostChecks bool `json:"host_checks"`
	Worktree   develop.Worktree
	Sessions   []develop.Session
}

func decodeReport(t *testing.T, out string) devReport {
	t.Helper()
	var r devReport
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return r
}

func TestDevelopPreviewAndStart(t *testing.T) {
	r := newDevRig(t)
	r.write(r.plan, "Add a summary.\n----- end of plan -----\n")
	out, err := r.start("--host-checks")
	if err != nil {
		t.Fatal(err)
	}
	base := r.git("rev-parse", "HEAD")
	for _, want := range []string{"Repository: acme/tiny", `#7 "Sum\u202eup"`, "https://github.com/acme/tiny/issues/7",
		"main at " + base, `"true"`, "NO isolation", "6 model calls, 2h0m0s",
		"| Add a summary.\n| ----- end of plan -----\n----- end of plan -----\n", "--approve "} {
		if !strings.Contains(out, want) {
			t.Errorf("the preview lacks %q:\n%s", want, out)
		}
	}
	r.nothingWritten()

	digest := r.digest()
	var stdout, stderr bytes.Buffer
	err = execute(context.Background(), []string{"develop", "start", "tiny 7", "--plan", r.plan, "--host-checks", "--approve", digest, "--json"}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("%v\n%s", err, stdout.String())
	}
	got := decodeReport(t, stdout.String())
	if got.Outcome != "approved" || !got.HostChecks || got.Plan.Base != base || got.Plan.Issue != 7 {
		t.Fatalf("%s", stdout.String())
	}
	if !strings.Contains(stderr.String(), got.Worktree.Path) || !strings.Contains(stderr.String(), "agency develop list") {
		t.Errorf("stderr: %s", stderr.String())
	}
	rest := stderr.String()
	for _, line := range []string{"worktree ", "round 1: coder running\n", "round 1: committed ", `round 1: check "true" running` + "\n",
		`round 1: check "true" passed (`, "round 1: reviewer running\n", "round 1: reviewer APPROVE, 0 findings\n"} {
		var found bool
		if _, rest, found = strings.Cut(rest, line); !found {
			t.Fatalf("stderr lacks %q, in order:\n%s", line, stderr.String())
		}
	}
	// Nothing a terminal would act on.
	if strings.ContainsAny(stdout.String(), "\u009b\u202e") || !strings.Contains(stdout.String(), `done \u009b2J\u202e`) ||
		!strings.Contains(stdout.String(), `"cost_usd": null`) {
		t.Errorf("%s", stdout.String())
	}
	home := filepath.Join(r.state, "agency")
	if filepath.Dir(got.Worktree.Path) != filepath.Join(home, "worktrees") || !strings.HasPrefix(filepath.Base(got.Worktree.Path), "tiny-7-") {
		t.Errorf("worktree %s", got.Worktree.Path)
	}
	for _, dir := range []string{home, filepath.Join(home, "journal"), filepath.Join(home, "worktrees")} {
		if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v %v", dir, fi, err)
		}
	}

	out, err = runCLI(t, "develop", "show", got.RunID, "--json")
	if err != nil || decodeReport(t, out).Outcome != "approved" {
		t.Fatalf("show: %v\n%s", err, out)
	}
	// A broken record does not hide the others.
	j, err := journal.Open(filepath.Join(home, "journal"))
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Append(journal.Record{ID: "broken", Kind: "delivery", Revision: 1, RevisionID: "broken@1",
		SchemaVersion: journal.SchemaVersion, CreatedAt: time.Now(), Payload: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	out, err = runCLI(t, "develop", "list", "--json")
	var runs []map[string]any
	if err != nil || json.Unmarshal([]byte(out), &runs) != nil || len(runs) != 2 {
		t.Fatalf("list: %v\n%s", err, out)
	}
	if runs[0]["run_id"] != "broken" || runs[0]["error"] == nil || runs[1]["run_id"] != got.RunID ||
		runs[1]["outcome"] != "approved" || runs[1]["repo"] != "acme/tiny" || runs[1]["worktree"] != got.Worktree.Path || runs[1]["worktree_exists"] != true {
		t.Errorf("list: %s", out)
	}
	for _, args := range [][]string{{"show", "nope"}, {"resume", "nope"}, {"abandon", "nope"}} {
		if out, err := runCLI(t, append([]string{"develop"}, args...)...); err == nil || !strings.Contains(err.Error(), "nope") || out != "" {
			t.Errorf("%v: %v %s", args, err, out)
		}
	}
	for _, args := range [][]string{{"resume", got.RunID}, {"abandon", got.RunID}} {
		if out, err := runCLI(t, append([]string{"develop"}, args...)...); err == nil || !strings.Contains(err.Error(), "final") || out != "" {
			t.Errorf("%v: %v %s", args, err, out)
		}
	}
}

func TestDevelopStartRefuses(t *testing.T) {
	for name, c := range map[string]struct {
		setup func(r *devRig)
		args  []string
		want  string
	}{
		"changed plan": {func(r *devRig) {
			d := r.digest()
			r.write(r.plan, "Add something else.\n")
			r.approve = d
		}, []string{"--host-checks"}, "review it again without --approve"},
		"moved base": {func(r *devRig) {
			d := r.digest()
			r.commit("other.txt", "x")
			r.approve = d
		}, []string{"--host-checks"}, "review it again without --approve"},
		"stale origin": {func(r *devRig) { r.remote(strings.Repeat("a", 40)) }, []string{"--host-checks"}, "git fetch origin"},
		"pull request": {func(r *devRig) { r.issue(`,"pull_request":{}`) }, []string{"--host-checks"}, "pull request"},
		"no trust":     {func(r *devRig) { r.repoMap("") }, []string{"--host-checks"}, "trust_host_checks"},
		"trust alone":  {func(*devRig) {}, nil, "--check-image IMAGE"},
		"both places":  {func(*devRig) {}, []string{"--host-checks", "--check-image", "x"}, "exclusive"},
		"negative":     {func(*devRig) {}, []string{"--host-checks", "--max-calls", "-1"}, "negative"},
		"hidden character": {func(r *devRig) { r.write(r.plan, "ok\nsee\u200bthis\n") },
			[]string{"--host-checks"}, "line 2 holds the hidden character U+200B"},
		"control character": {func(r *devRig) { r.write(r.plan, "ok\r\n") }, []string{"--host-checks"}, "U+000D"},
		"blank plan":        {func(r *devRig) { r.write(r.plan, " \n") }, []string{"--host-checks"}, "blank"},
		"large plan":        {func(r *devRig) { r.write(r.plan, strings.Repeat("a", develop.MaxPlanBytes+1)) }, []string{"--host-checks"}, "larger"},
		"not UTF-8":         {func(r *devRig) { r.write(r.plan, "\xff") }, []string{"--host-checks"}, "UTF-8"},
		"plan is a dir":     {func(r *devRig) { r.plan = r.gh }, []string{"--host-checks"}, "regular file"},
		"shell check": {func(r *devRig) {
			r.commit(".agency.json", `{"version":1,"default_branch":"main","checks":["make a && make b"]}`)
		}, []string{"--host-checks"}, "needs a shell"},
		"no checks": {func(r *devRig) {
			r.commit(".agency.json", `{"version":1,"default_branch":"main"}`)
			// The working tree does not count.
			r.write(filepath.Join(r.checkout, "Makefile"), "check:\n")
		}, []string{"--host-checks"}, "names no checks"},
		"journal inside": {func(r *devRig) {
			r.approve = r.digest()
		}, []string{"--host-checks", "--journal", "INSIDE"}, "inside the target repository"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newDevRig(t)
			c.setup(r)
			args := slices.Clone(c.args)
			if i := slices.Index(args, "INSIDE"); i >= 0 {
				args[i] = filepath.Join(r.checkout, "journal")
			}
			if r.approve != "" {
				args = append(args, "--approve", r.approve)
			}
			out, err := r.start(args...)
			if err == nil || !strings.Contains(err.Error(), c.want) || out != "" {
				t.Fatalf("%v\n%s", err, out)
			}
			r.nothingWritten()
			if _, err := os.Lstat(filepath.Join(r.checkout, "journal")); err == nil {
				t.Error("a journal was made in the checkout")
			}
		})
	}
}

func TestDevelopFormat(t *testing.T) {
	r := newDevRig(t)
	const heading = "Format (from .agency.json at the base, before each commit):\n"
	out, err := r.start("--host-checks")
	if err != nil || strings.Contains(out, "Format") {
		t.Fatalf("%v\n%s", err, out)
	}
	r.commit("format.sh", "printf 'ONE\\n' > summary.txt\n")
	r.commit(".agency.json", `{"version":1,"default_branch":"main","checks":["true"],"format":["sh format.sh"]}`)
	out, err = r.start("--host-checks")
	if err != nil || !strings.Contains(out, "  \"true\"\n"+heading+"  \"sh format.sh\"\n") {
		t.Fatalf("%v\n%s", err, out)
	}
	out, err = r.start("--host-checks", "--approve", r.digest())
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	got := decodeReport(t, out)
	if got.Outcome != "approved" {
		t.Fatalf("%s", out)
	}
	if text := r.git("cat-file", "blob", got.Worktree.Branch+":summary.txt"); text != "ONE" {
		t.Errorf("committed %q", text)
	}
}

func TestDevelopMakefileCheck(t *testing.T) {
	r := newDevRig(t)
	r.commit(".agency.json", `{"version":1,"default_branch":"main"}`)
	r.commit("Makefile", "check: test\ntest:\n\ttrue\n")
	out, err := r.start("--check-image", "localhost/checks")
	if err != nil || !strings.Contains(out, "from Makefile") || !strings.Contains(out, `"make check"`) || !strings.Contains(out, `"localhost/checks"`) {
		t.Fatalf("%v\n%s", err, out)
	}
	r.repoMap(`,"container":"localhost/mapped"`)
	if out, err := r.start(); err != nil || !strings.Contains(out, `"localhost/mapped"`) {
		t.Fatalf("%v\n%s", err, out)
	}
	r.nothingWritten()
}

func TestDevelopResumeAndAbandon(t *testing.T) {
	r := newDevRig(t)
	digest := r.digest()
	interrupted := func() devReport {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		work := r.coder
		defer func() { r.coder = work }()
		r.coder = func(context.Context, string) error { cancel(); return context.Canceled }
		var stdout, stderr bytes.Buffer
		err := execute(ctx, []string{"develop", "start", "tiny", "7", "--plan", r.plan, "--host-checks", "--approve", digest, "--json"}, &stdout, &stderr)
		got := decodeReport(t, stdout.String())
		if !errors.Is(err, context.Canceled) || got.Outcome != "interrupted" {
			t.Fatalf("%v\n%s", err, stdout.String())
		}
		if want := "to go on with this run: agency develop resume " + got.RunID + "\n"; !strings.Contains(stderr.String(), want) {
			t.Errorf("stderr lacks %q: %s", want, stderr.String())
		}
		return got
	}
	first := interrupted()

	r.repoMap("")
	if _, err := runCLI(t, "develop", "resume", first.RunID); err == nil || !strings.Contains(err.Error(), "trust_host_checks") {
		t.Fatalf("resume without trust: %v", err)
	}
	r.repoMap(`,"trust_host_checks":true`)
	out, err := runCLI(t, "develop", "resume", first.RunID, "--json")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := decodeReport(t, out); got.Outcome != "approved" || len(got.Sessions) != 2 || got.Worktree.Path == first.Worktree.Path {
		t.Fatalf("%s", out)
	}

	// The same plan has the same branch, so take another one.
	r.write(r.plan, "Add another summary.\n")
	digest = r.digest()
	second := interrupted()
	out, err = runCLI(t, "develop", "abandon", second.RunID, "--json")
	if err != nil || decodeReport(t, out).Outcome != "abandoned" {
		t.Fatalf("%v\n%s", err, out)
	}
	if _, err := os.Stat(second.Worktree.Path); err != nil {
		t.Errorf("abandon deleted the worktree: %v", err)
	}
}

func TestDevelopResumeHint(t *testing.T) {
	r := newDevRig(t)
	journalDir := filepath.Join(t.TempDir(), "it's here")
	run := func(plan string) (string, string) {
		t.Helper()
		r.write(r.plan, plan)
		var stdout, stderr bytes.Buffer
		err := execute(context.Background(), []string{"develop", "start", "tiny", "7", "--plan", r.plan, "--host-checks",
			"--journal", journalDir, "--approve", r.digest(), "--json"}, &stdout, &stderr)
		if err == nil {
			t.Fatalf("approved: %s", stdout.String())
		}
		return decodeReport(t, stdout.String()).Outcome, stderr.String()
	}
	r.coder = func(context.Context, string) error { return errors.New("boom") }
	outcome, stderr := run("One.\n")
	quoted := "--journal '" + strings.ReplaceAll(journalDir, "'", `'\''`) + "'\n"
	if outcome != "stopped" || !strings.Contains(stderr, "agency develop resume develop-issue-7-") || !strings.Contains(stderr, quoted) {
		t.Errorf("%s: %s", outcome, stderr)
	}
	r.coder = func(_ context.Context, dir string) error {
		return exec.Command("git", "-C", dir, "checkout", "-q", "--detach").Run()
	}
	if outcome, stderr := run("Two.\n"); outcome != "failed" || strings.Contains(stderr, "resume") {
		t.Errorf("%s: %s", outcome, stderr)
	}
}

func TestDevelopWithoutAJournal(t *testing.T) {
	r := newDevRig(t)
	if out, err := runCLI(t, "develop", "list", "--json"); err != nil || out != "[]\n" {
		t.Fatalf("%q %v", out, err)
	}
	missing := filepath.Join(t.TempDir(), "none")
	for _, args := range [][]string{{"list"}, {"show", "x"}, {"resume", "x"}, {"abandon", "x"}} {
		for _, dir := range [][]string{nil, {"--journal", missing}} {
			if dir == nil && args[0] == "list" {
				continue
			}
			if _, err := runCLI(t, append(append([]string{"develop"}, args...), dir...)...); err == nil {
				t.Errorf("%v %v: accepted", args, dir)
			}
		}
	}
	r.nothingWritten()
	if _, err := os.Lstat(missing); err == nil {
		t.Error("a journal was made")
	}
}

// paid replaces the paid fallback with fakes and counts its use.
func (r *devRig) paid(made, calls *int, key *string) {
	old := newPaidAgents
	r.t.Cleanup(func() { newPaidAgents = old })
	newPaidAgents = func(_, keyEnv string) (develop.PaidCoder, develop.PaidReviewer) {
		*made++
		*key = os.Getenv(keyEnv)
		quote := develop.Quote{Expected: 0.1, Least: 0.2}
		return develop.FakePaidCoder{Price: quote, Func: func(ctx context.Context, dir string, _ develop.Task, _ develop.Room) (develop.Result, error) {
			*calls++
			cost := 0.5
			return develop.Result{CostUSD: &cost}, os.WriteFile(filepath.Join(dir, "summary.txt"), []byte("one\n"), 0o644)
		}}, develop.FakePaidReviewer{Price: quote}
	}
}

func TestDevelopPaidFlags(t *testing.T) {
	r := newDevRig(t)
	made, calls, key := 0, 0, ""
	r.paid(&made, &calls, &key)
	t.Setenv("OPENROUTER_API_KEY", "")
	t.Setenv("MY_KEY", "or-secret-value")
	t.Setenv("CUT_KEY", "or-secret\nvalue")
	digest := r.digest()
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--max-usd", "5"}, "need --paid-fallback"},
		{[]string{"--openrouter-key-env", "MY_KEY"}, "need --paid-fallback"},
		{[]string{"--paid-fallback=false", "--max-usd", "5"}, "need --paid-fallback"},
		{[]string{"--paid-fallback"}, "needs --max-usd"},
		{[]string{"--paid-fallback", "--max-usd", "0"}, "positive"},
		{[]string{"--paid-fallback", "--max-usd", "-1"}, "positive"},
		{[]string{"--paid-fallback", "--max-usd", "NaN"}, "positive"},
		{[]string{"--paid-fallback", "--max-usd", "+Inf"}, "positive"},
		{[]string{"--paid-fallback", "--max-usd", "5"}, "empty or not set"},
		{[]string{"--paid-fallback", "--max-usd", "5", "--openrouter-key-env", "or-pasted-key"}, "empty or not set"},
		{[]string{"--paid-fallback", "--max-usd", "5", "--openrouter-key-env", "CUT_KEY"}, "a line break"},
	} {
		out, err := r.start(append([]string{"--host-checks", "--approve", digest}, c.args...)...)
		if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "or-pasted-key") || out != "" {
			t.Errorf("%v: %v\n%s", c.args, err, out)
		}
	}
	r.nothingWritten()

	out, err := r.start("--host-checks")
	if err != nil || !strings.Contains(out, "Paid:       off") {
		t.Fatalf("%v\n%s", err, out)
	}
	out, err = r.start("--host-checks", "--paid-fallback", "--max-usd", "2", "--openrouter-key-env", "MY_KEY")
	for _, want := range []string{"Paid:       ON", "anthropic/claude-sonnet-5.6", "openai/gpt-6.2-sol", "cap $2 ", "over $2.2 (110%)"} {
		if err != nil || !strings.Contains(out, want) || strings.Contains(out, "or-secret-value") {
			t.Errorf("preview lacks %q: %v\n%s", want, err, out)
		}
	}
	if made != 0 {
		t.Errorf("the paid agents were made %d times", made)
	}
	r.nothingWritten()
}

func TestDevelopQuotaHintThenPaidResume(t *testing.T) {
	r := newDevRig(t)
	made, calls, key := 0, 0, ""
	r.paid(&made, &calls, &key)
	t.Setenv("OPENROUTER_API_KEY", "or-secret-value")
	r.coder = func(context.Context, string) error { return llm.ErrQuota }
	digest := r.digest()
	var stdout, stderr bytes.Buffer
	err := execute(context.Background(), []string{"develop", "start", "tiny", "7", "--plan", r.plan, "--host-checks", "--approve", digest, "--json"}, &stdout, &stderr)
	got := decodeReport(t, stdout.String())
	if err == nil || got.Outcome != "limit" || made != 0 || !strings.Contains(stderr.String(), "--paid-fallback --max-usd N") {
		t.Fatalf("%v, %d made\n%s\n%s", err, made, stdout.String(), stderr.String())
	}
	// Each resume has to ask again.
	if out, err := runCLI(t, "develop", "resume", got.RunID, "--max-usd", "3"); err == nil || !strings.Contains(err.Error(), "--paid-fallback") || out != "" {
		t.Fatalf("%v\n%s", err, out)
	}
	if out, err := runCLI(t, "develop", "resume", got.RunID, "--paid-fallback"); err == nil || !strings.Contains(err.Error(), "needs --max-usd") || out != "" {
		t.Fatalf("%v\n%s", err, out)
	}
	stdout.Reset()
	stderr.Reset()
	err = execute(context.Background(), []string{"develop", "resume", got.RunID, "--paid-fallback", "--max-usd", "3", "--json"}, &stdout, &stderr)
	if err != nil || made != 1 || calls != 1 || key != "or-secret-value" {
		t.Fatalf("%v, %d made, %d calls\n%s\n%s", err, made, calls, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "paid fallback ON") || strings.Contains(stderr.String()+stdout.String(), "or-secret-value") ||
		!strings.Contains(stdout.String(), `"billing": "metered"`) || !strings.Contains(stdout.String(), `"max_usd": 3`) {
		t.Errorf("%s\n%s", stdout.String(), stderr.String())
	}
}

func TestNoResumeHintWithAnUnknownCost(t *testing.T) {
	zero := 0.0
	for _, tt := range []struct {
		report develop.Report
		want   string
	}{
		{develop.Report{RunID: "x", Outcome: develop.OutcomeLimit, MaxUSD: 1}, "cannot be resumed"},
		{develop.Report{RunID: "x", Outcome: develop.OutcomeLimit, MaxUSD: 1, MeteredUSD: &zero}, "agency develop resume x"},
	} {
		var out bytes.Buffer
		(&developFlags{}).hintResume(&out, tt.report, nil)
		if !strings.Contains(out.String(), tt.want) {
			t.Errorf("%+v: %s", tt.report, out.String())
		}
	}
}

const hasRun = "this plan already has a run on this base, so it is not started again: "

// refused runs a start of the plan, which must fail with the whole message of a
// plan that has a run, having printed nothing.
func (r *devRig) refused(text string, args ...string) {
	r.t.Helper()
	var stdout, stderr bytes.Buffer
	err := execute(context.Background(), append([]string{"develop", "start", "tiny", "7", "--plan", r.plan, "--host-checks"}, args...), &stdout, &stderr)
	if err == nil || err.Error() != hasRun+text {
		r.t.Errorf("%v: %v\nwant %s", args, err, hasRun+text)
	}
	if stdout.Len() != 0 || strings.Contains(stderr.String(), "worktree ") {
		r.t.Errorf("%v: stdout %s\nstderr %s", args, stdout.String(), stderr.String())
	}
}

// stoppedRun starts the plan with a coder that fails.
func (r *devRig) stoppedRun(args ...string) devReport {
	r.t.Helper()
	digest := r.digest()
	work := r.coder
	defer func() { r.coder = work }()
	r.coder = func(context.Context, string) error { return errors.New("boom") }
	out, err := r.start(append([]string{"--host-checks", "--approve", digest}, args...)...)
	if err == nil {
		r.t.Fatalf("approved: %s", out)
	}
	got := decodeReport(r.t, out)
	if got.Outcome != "stopped" {
		r.t.Fatalf("%s", out)
	}
	return got
}

func approvedText(id string) string {
	return "run " + id + " is approved: publish it with `agency develop publish " + id +
		"`, or, if it is published, merge it with `agency develop merge " + id + "`"
}

func TestDevelopStartAgain(t *testing.T) {
	r := newDevRig(t)
	digest := r.digest()
	first := approvedRun(r)
	r.refused(approvedText(first.RunID), "--approve", digest)
	r.refused(approvedText(first.RunID))
	out, err := runCLI(t, "develop", "list", "--json")
	var runs []map[string]any
	if err != nil || json.Unmarshal([]byte(out), &runs) != nil || len(runs) != 1 {
		t.Errorf("list: %v\n%s", err, out)
	}

	// Without its branch, the plan can be started again.
	r.git("worktree", "remove", "--force", first.Worktree.Path)
	r.git("branch", "-D", first.Worktree.Branch)
	if second := approvedRun(r); second.Outcome != "approved" || second.RunID == first.RunID {
		t.Errorf("%+v", second)
	}
}

func TestDevelopStartOfAStoppedRun(t *testing.T) {
	for _, named := range []bool{false, true} {
		r := newDevRig(t)
		var args []string
		suffix := ""
		if named {
			dir := filepath.Join(t.TempDir(), "journal")
			args, suffix = []string{"--journal", dir}, " --journal '"+dir+"'"
		}
		got := r.stoppedRun(args...)
		r.refused("run "+got.RunID+" ended as \"stopped\": go on with `agency develop resume "+got.RunID+suffix+"`", args...)
	}
}

func TestDevelopStartWhileRunning(t *testing.T) {
	r := newDevRig(t)
	digest := r.digest()
	work := r.coder
	var during error
	var shown bytes.Buffer
	r.coder = func(ctx context.Context, dir string) error {
		var stderr bytes.Buffer
		during = execute(ctx, []string{"develop", "start", "tiny", "7", "--plan", r.plan, "--host-checks"}, &shown, &stderr)
		return work(ctx, dir)
	}
	out, err := r.start("--host-checks", "--approve", digest)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	id := decodeReport(t, out).RunID
	want := hasRun + "run " + id + " has not finished: if it is not still running, go on with `agency develop resume " + id + "`"
	if during == nil || during.Error() != want || shown.Len() != 0 {
		t.Errorf("%v\n%s\nwant %s", during, shown.String(), want)
	}
}

func TestDevelopStartOfAnAbandonedRun(t *testing.T) {
	r := newDevRig(t)
	got := r.stoppedRun()
	if out, err := runCLI(t, "develop", "abandon", got.RunID); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	r.refused("run " + got.RunID + " ended as \"abandoned\" and cannot be resumed: see `agency develop show " + got.RunID +
		"`; to try again, change the plan")
}

// The branch alone does not tell of a run: without one in the journal, the
// start fails as before.
func TestDevelopStartWithABranchAndNoRun(t *testing.T) {
	r := newDevRig(t)
	digest := r.digest()
	approvedRun(r)
	other := filepath.Join(t.TempDir(), "other")
	if _, err := journal.Open(other); err != nil {
		t.Fatal(err)
	}
	out, err := r.start("--host-checks", "--journal", other)
	if err != nil || !strings.Contains(out, "--approve "+digest) {
		t.Fatalf("%v\n%s", err, out)
	}
	out, err = r.start("--host-checks", "--journal", other, "--approve", digest)
	if err == nil || !strings.Contains(err.Error(), "already exists") || out != "" {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestDevelopStartAgainInATerminal(t *testing.T) {
	r := newDevRig(t)
	first := approvedRun(r)
	// The answer is never read, so nothing was asked, wherever it would be.
	answers(t, &hooked{func() { t.Error("asked for an answer") }, strings.NewReader("y\n")})
	r.refused(approvedText(first.RunID))
}

func TestHasRunTextWithAnUnknownCost(t *testing.T) {
	zero := 0.0
	const no = " and cannot be resumed: see `agency develop show x`; to try again, change the plan"
	for _, tt := range []struct {
		report develop.Report
		want   string
	}{
		{develop.Report{Outcome: develop.OutcomeLimit, MaxUSD: 1}, `run x ended as "limit"` + no},
		{develop.Report{MaxUSD: 1}, "run x has not finished" + no},
		{develop.Report{Outcome: develop.OutcomeLimit, MaxUSD: 1, MeteredUSD: &zero}, "run x ended as \"limit\": go on with `agency develop resume x`"},
		{develop.Report{Outcome: develop.OutcomeApproved, MaxUSD: 1}, approvedText("x")},
	} {
		if got := (&developFlags{}).hasRunText(delivery.Run{ID: "x", Report: tt.report}); got != tt.want {
			t.Errorf("%+v: %s", tt.report, got)
		}
	}
}

// admission is the saved admission of the run, and whether there is one.
func (r *devRig) admission(runID string) (sdlc.AdmissionStatus, bool) {
	r.t.Helper()
	h := sha256.New()
	for _, f := range []string{"acme/tiny", runID} {
		fmt.Fprintf(h, "%d:%s", len(f), f)
	}
	s, found, err := sdlc.PeekAdmission(filepath.Join(r.state, "agency", "journal", "sdlc-admit"),
		"adm-"+hex.EncodeToString(h.Sum(nil))[:32])
	if err != nil {
		r.t.Fatal(err)
	}
	return s, found
}

// cutOff starts the plan with a "git worktree add" that fails, which leaves an
// admitted run with nothing created.
func (r *devRig) cutOff(digest string) devReport {
	r.t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		r.t.Fatal(err)
	}
	bin := r.t.TempDir()
	flag := filepath.Join(bin, "fail")
	r.write(flag, "")
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\n"+
		"if [ \"$1 $2\" = \"worktree add\" ] && [ -f '"+flag+"' ]; then exit 1; fi\n"+
		"exec '"+real+"' \"$@\"\n"), 0o700); err != nil {
		r.t.Fatal(err)
	}
	r.t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := r.start("--host-checks", "--approve", digest)
	if err == nil {
		r.t.Fatalf("approved: %s", out)
	}
	if err := os.Remove(flag); err != nil {
		r.t.Fatal(err)
	}
	got := decodeReport(r.t, out)
	if got.Outcome != "stopped" || len(got.Sessions) != 1 || got.Sessions[0].Exists {
		r.t.Fatalf("%s", out)
	}
	return got
}

func TestDevelopStartSavesTheAdmission(t *testing.T) {
	r := newDevRig(t)
	digest := r.digest()
	if out, err := r.start("--host-checks", "--approve", strings.Repeat("0", 64)); err == nil || out != "" {
		t.Fatalf("%v\n%s", err, out)
	}
	r.nothingWritten()

	got := approvedRun(r)
	s, found := r.admission(got.RunID)
	root, err := filepath.EvalSymlinks(r.checkout)
	if err != nil {
		t.Fatal(err)
	}
	p := s.Pins
	if !found || s.State != "created" || p.RunID != got.RunID || p.Repo != "acme/tiny" || p.Issue != 7 || p.PlanDigest != digest ||
		p.Approver == "" || p.Base != got.Plan.Base || string(p.Checkout) != root || p.Branch != got.Worktree.Branch ||
		string(p.Path) != got.Worktree.Path || p.Token == "" {
		t.Errorf("%v %+v", found, s)
	}
}

func TestDevelopStartRecovers(t *testing.T) {
	r := newDevRig(t)
	digest := r.digest()
	first := r.cutOff(digest)
	session := first.Sessions[0]

	before, refs := fileBytes(t, r.state), r.git("for-each-ref", "refs/heads")
	// Without --host-checks: the recorded choice holds.
	out, err := r.start()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	want := "Continues:  the unfinished run " + first.RunID + " on branch " + session.Branch + " in worktree " + strconv.Quote(session.Path)
	if !strings.Contains(out, want) || !strings.Contains(out, "on this host") || !strings.Contains(out, "Checks (as recorded by the run)") || !strings.Contains(out, "--approve "+digest) {
		t.Errorf("preview lacks %q:\n%s", want, out)
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--worktree", filepath.Join(t.TempDir(), "other")}, "--worktree names another directory"},
		{[]string{"--check-image", "localhost/checks"}, "its checks run on the host"},
		{[]string{"--max-calls", "1"}, "lower than the run's"},
		{[]string{"--host-checks=false"}, "as --host-checks=false asks"},
	} {
		if out, err := r.start(append(c.args, "--approve", digest)...); err == nil || !strings.Contains(err.Error(), c.want) || out != "" {
			t.Errorf("%v: %v\n%s", c.args, err, out)
		}
	}
	if !maps.Equal(before, fileBytes(t, r.state)) || r.git("for-each-ref", "refs/heads") != refs {
		t.Error("something was written")
	}

	out, err = r.start("--approve", digest)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	got := decodeReport(t, out)
	if got.Outcome != "approved" || got.RunID != first.RunID || got.Worktree.Path != session.Path ||
		got.Worktree.Branch != session.Branch || len(got.Sessions) != 1 {
		t.Errorf("%s", out)
	}
}

// A changed base changes the digest, and the pending run is left alone.
func TestDevelopStartRecoveryWithAMovedBase(t *testing.T) {
	r := newDevRig(t)
	digest := r.digest()
	r.cutOff(digest)
	r.commit("other.txt", "x")
	before := fileBytes(t, r.state)
	out, err := r.start("--host-checks", "--approve", digest)
	if err == nil || !strings.Contains(err.Error(), "review it again without --approve") || out != "" {
		t.Fatalf("%v\n%s", err, out)
	}
	if !maps.Equal(before, fileBytes(t, r.state)) {
		t.Error("something was written")
	}
}

func TestDevelopStartOfARunWithoutAnAdmission(t *testing.T) {
	r := newDevRig(t)
	first := r.cutOff(r.digest())
	if err := os.RemoveAll(filepath.Join(r.state, "agency", "journal", "sdlc-admit")); err != nil {
		t.Fatal(err)
	}
	r.git("branch", first.Sessions[0].Branch)
	r.refused("run " + first.RunID + " ended as \"stopped\": go on with `agency develop resume " + first.RunID + "`")
}

// A stderr that stops taking writes at the resume hint, or that takes none at
// all, does not stall a run that prints one.
func TestDevelopResumeHintWithAStuckStderr(t *testing.T) {
	for name, from := range map[string]string{"all": "", "hint": "to go on with this run"} {
		t.Run(name, func(t *testing.T) {
			r := newDevRig(t)
			digest := r.digest()
			r.coder = func(context.Context, string) error { return errors.New("boom") }
			stderr := stuckFrom{from: from, stuckWriter: stuckWriter{make(chan struct{})}}
			t.Cleanup(func() { close(stderr.release) })
			var stdout bytes.Buffer
			done := make(chan error, 1)
			go func() {
				done <- execute(context.Background(), []string{"develop", "start", "tiny", "7", "--plan", r.plan, "--host-checks", "--approve", digest, "--json"}, &stdout, stderr)
			}()
			select {
			case err := <-done:
				if err == nil {
					t.Fatalf("approved: %s", stdout.String())
				}
			case <-time.After(time.Minute):
				t.Fatal("still running")
			}
			if got := decodeReport(t, stdout.String()); got.Outcome != "stopped" {
				t.Errorf("%s", stdout.String())
			}
		})
	}
}

// stuckFrom blocks the writes that hold from, until released.
type stuckFrom struct {
	stuckWriter
	from string
}

func (w stuckFrom) Write(p []byte) (int, error) {
	if strings.Contains(string(p), w.from) {
		return w.stuckWriter.Write(p)
	}
	return len(p), nil
}

// A stderr that takes nothing does not stall or fail a run.
func TestDevelopStartWithAStuckStderr(t *testing.T) {
	r := newDevRig(t)
	digest := r.digest()
	stderr := stuckWriter{make(chan struct{})}
	t.Cleanup(func() { close(stderr.release) })
	var stdout bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- execute(context.Background(), []string{"develop", "start", "tiny", "7", "--plan", r.plan, "--host-checks", "--approve", digest, "--json"}, &stdout, stderr)
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("%v\n%s", err, stdout.String())
		}
	case <-time.After(time.Minute):
		t.Fatal("still running")
	}
	if got := decodeReport(t, stdout.String()); got.Outcome != "approved" {
		t.Errorf("%s", stdout.String())
	}
}

// The options reach the run, and the worktree is announced before the coder
// starts, of a start and of a resume.
func TestDevelopRunOptions(t *testing.T) {
	r := newDevRig(t)
	var agents [][2]string
	fakes := newAgents // newDevRig restores it.
	newAgents = func(image, tokenEnv string) (develop.Coder, develop.Reviewer) {
		agents = append(agents, [2]string{image, tokenEnv})
		return fakes(image, tokenEnv)
	}
	work := r.coder
	digest := r.digest()
	run := func(dir string, coderErr error, args ...string) (devReport, error) {
		t.Helper()
		var stdout bytes.Buffer
		var stderr lockedBuffer // Read while the run is going.
		announced := false
		r.coder = func(ctx context.Context, wt string) error {
			announced = strings.HasPrefix(stderr.String(), "worktree "+dir+", journal "+filepath.Join(r.state, "agency", "journal")+";")
			if coderErr != nil {
				return coderErr
			}
			return work(ctx, wt)
		}
		err := execute(context.Background(), append(args, "--worktree", dir, "--coder-image", "an-image", "--claude-token-env", "A_TOKEN", "--json"), &stdout, &stderr)
		if !announced {
			t.Errorf("%s was not announced before the coder ran: %s", dir, stderr.String())
		}
		got := decodeReport(t, stdout.String())
		if got.Worktree.Path != dir {
			t.Errorf("the worktree is %s, not %s", got.Worktree.Path, dir)
		}
		return got, err
	}

	first, err := run(filepath.Join(t.TempDir(), "one"), errors.New("boom"),
		"develop", "start", "tiny", "7", "--plan", r.plan, "--host-checks", "--approver", "Some One", "--approve", digest)
	if err == nil || first.Outcome != "stopped" {
		t.Fatalf("%s: %v", first.Outcome, err)
	}
	records := ""
	for _, data := range fileBytes(t, filepath.Join(r.state, "agency", "journal")) {
		records += data
	}
	if !strings.Contains(records, `"Some One"`) {
		t.Error("the approver is not recorded")
	}
	second, err := run(filepath.Join(t.TempDir(), "two"), nil, "develop", "resume", first.RunID)
	if err != nil || second.Outcome != "approved" {
		t.Fatalf("%s: %v", second.Outcome, err)
	}
	want := [2]string{"an-image", "A_TOKEN"}
	if !slices.Equal(agents, [][2]string{want, want}) {
		t.Errorf("the agents were made with %q", agents)
	}
}
