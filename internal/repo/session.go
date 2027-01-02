package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/tool"
	"github.com/rustyeddy/agency/internal/workflow"
)

// DiffTool is the ID of the tool that reads a pull request's diff. A review
// that never read it successfully is incomplete.
const DiffTool = "pr-diff"

// IssueTool is the ID of the tool that reads an issue. A plan run that is
// ready is downgraded when the issue was never read, or a read failed or was
// cut off.
const IssueTool = "issue-view"

// Options say what to point the run at.
type Options struct {
	Path  string // --repo.
	PR    int    // --pr: review this pull request. Zero for a plan.
	Issue int    // --issue: plan this issue. Zero for a review.
	Base  string // --base: branch to read settings from, instead of origin/HEAD.
	// Commit, if set, is the full SHA to pin the base to, in place of the
	// branch's tip. The checkout must have it.
	Commit string
	// Resolve asks GitHub (through gh) for the pull request's head and base
	// branch. A dry run leaves it false and contacts nothing.
	Resolve bool
	Note    string // The operator's own objective text, appended last.
}

// Session is one run's target: the repository, the pinned commits, and the
// settings and instructions read from the base commit.
type Session struct {
	Repo       *Repo
	Branch     string // Base branch.
	Base, Head string // Pinned commits; Head is empty unless a pull request was resolved.
	PR, Issue  int
	Settings   Settings
	FromFile   bool // The settings came from SettingsFile, not the defaults.
	Objective  string

	gh   string // Path of gh; empty in a dry run.
	mu   sync.Mutex
	seen map[string]*reads
	// unresolved holds reads (tool and arguments) that failed and have not
	// since succeeded with the same arguments.
	unresolved map[string]bool
}

type reads struct{ ok, failed, truncated int }

// Prepare opens the repository and pins what the run reads. It reads
// settings and instruction files from the base commit with git, so nothing in
// the working tree, and nothing a pull request changes, can alter the rules.
func Prepare(ctx context.Context, o Options) (*Session, error) {
	if o.PR != 0 && o.Issue != 0 {
		return nil, errors.New("--pr and --issue are exclusive")
	}
	if o.PR < 0 || o.Issue < 0 {
		return nil, errors.New("--pr and --issue must be positive")
	}
	r, err := Open(ctx, o.Path)
	if err != nil {
		return nil, err
	}
	s := &Session{Repo: r, PR: o.PR, Issue: o.Issue, seen: map[string]*reads{}}
	s.Branch = o.Base
	if s.Branch == "" {
		s.Branch = r.defaultBranch(ctx)
	}
	if o.Resolve {
		if s.gh, err = exec.LookPath("gh"); err != nil {
			return nil, errNoGH
		}
	}
	if o.PR != 0 && o.Resolve {
		pr, err := s.readPR(ctx)
		if err != nil {
			return nil, err
		}
		s.Branch, s.Head = pr.BaseRefName, pr.HeadRefOid
		if !r.hasCommit(ctx, s.Head) {
			return nil, fmt.Errorf("pull request head %.12s is not in the checkout; run `git fetch origin pull/%d/head` first (this program never fetches)", s.Head, o.PR)
		}
	}
	if o.Commit != "" {
		if !r.hasCommit(ctx, o.Commit) {
			return nil, fmt.Errorf("commit %q is missing from the checkout; fetch it (this program never fetches)", o.Commit)
		}
		s.Base = o.Commit
	} else if s.Base, err = r.branchCommit(ctx, s.Branch); err != nil {
		return nil, err
	}
	if s.Settings, s.FromFile, err = r.settingsAt(ctx, s.Base, s.Branch); err != nil {
		return nil, err
	}
	if o.PR == 0 && s.FromFile && s.Settings.DefaultBranch != s.Branch && o.Base == "" {
		return nil, fmt.Errorf("%s says the default branch is %q, but origin/HEAD says %q; pass --base %s", SettingsFile, s.Settings.DefaultBranch, s.Branch, s.Settings.DefaultBranch)
	}
	files, err := r.instructionsAt(ctx, s.Base, s.Settings.Instructions)
	if err != nil {
		return nil, err
	}
	s.Objective = s.objective(files, o.Note)
	return s, nil
}

func (s *Session) objective(files map[string]string, note string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Target repository: %s (origin, credentials removed).\n", s.Repo.Remote)
	fmt.Fprintf(&b, "Base branch: %s, pinned at commit %s.\n", s.Branch, s.Base)
	switch {
	case s.PR != 0 && s.Head != "":
		fmt.Fprintf(&b, "Task: review pull request #%d. Its head is pinned at commit %s: review exactly that commit, and report it. The diff tool reads %.12s...%.12s.\n", s.PR, s.Head, s.Base, s.Head)
	case s.PR != 0:
		fmt.Fprintf(&b, "Task: review pull request #%d (dry run: its head was not resolved).\n", s.PR)
	case s.Issue != 0:
		fmt.Fprintf(&b, "Task: plan issue #%d.\n", s.Issue)
	}
	if s.FromFile {
		fmt.Fprintf(&b, "Settings: %s read from the base commit (default branch %s).\n", SettingsFile, s.Settings.DefaultBranch)
	} else {
		fmt.Fprintf(&b, "Settings: no %s at the base commit, so the defaults apply: no instruction files, no checks.\n", SettingsFile)
	}
	if len(s.Settings.Checks) > 0 {
		b.WriteString("Check commands the repository declares (nothing runs them here; they are context only):\n")
		for _, c := range s.Settings.Checks {
			fmt.Fprintf(&b, "- %s\n", c)
		}
	}
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		fmt.Fprintf(&b, "\nRepository instructions, file %s at the base commit:\n<<<\n%s\n>>>\n", p, strings.TrimRight(files[p], "\n"))
	}
	if strings.TrimSpace(note) != "" {
		fmt.Fprintf(&b, "\nOperator note: %s\n", strings.TrimSpace(note))
	}
	return b.String()
}

// toolEnv is the fixed environment of a tool that runs in this repository:
// everything but LC_ALL and PATH, which the tool declaration decides.
func (r *Repo) toolEnv() []string {
	return append(gitEnv()[2:],
		"GH_REPO="+r.Remote, "GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1", "GH_PAGER=cat", "NO_COLOR=1")
}

// ghEnv is the environment of a gh process this program starts itself.
func (r *Repo) ghEnv() []string {
	env := append(gitEnv()[:2:2], r.toolEnv()...)
	for _, n := range GHEnv {
		if v, ok := os.LookupEnv(n); ok {
			env = append(env, n+"="+v)
		}
	}
	return env
}

// ToolRepo is what tool.BuildIn needs for tools that declare in_repo. The
// variables listed by a tool's own env (PATH, HOME, GH_CONFIG_DIR and so on)
// are added first; the entries here come last and win.
func (s *Session) ToolRepo() *tool.Repo {
	env := s.Repo.toolEnv()
	vars := map[string]string{"base": s.Base, "head": s.Head}
	if s.PR != 0 {
		vars["pr"] = fmt.Sprint(s.PR)
	}
	if s.Issue != 0 {
		vars["issue"] = fmt.Sprint(s.Issue)
	}
	return &tool.Repo{Dir: s.Repo.Root, Env: env, Vars: vars}
}

// CheckJournal refuses a journal directory inside the target checkout: a run
// must leave the checkout unchanged.
func (s *Session) CheckJournal(dir string) error { return s.Repo.CheckJournal(dir) }

// CheckJournal refuses a journal directory inside the checkout. An empty dir
// names no journal.
func (r *Repo) CheckJournal(dir string) error {
	if dir == "" {
		return nil
	}
	in, err := r.insideRepo(dir)
	if err != nil {
		return fmt.Errorf("journal directory: %w", err)
	}
	if in {
		return fmt.Errorf("journal directory %s is inside the target repository; put it elsewhere", dir)
	}
	return nil
}

// Observe wraps a tool so the session sees whether each read worked and whether
// its output was cut off. A read that failed with a clean negative answer — see
// absentRead — is turned back into a successful read with a clear result, so
// the model is told a fact instead of missing evidence. Every other outcome is
// passed through unchanged.
func (s *Session) Observe(id string, fn workflow.ToolFunc) workflow.ToolFunc {
	return func(ctx context.Context, in json.RawMessage) (json.RawMessage, error) {
		out, err := fn(ctx, in)
		if err != nil && !errors.Is(err, workflow.ErrToolRefused) {
			var res workflow.CommandResult
			if json.Unmarshal(out, &res) == nil {
				if msg, ok := s.absentRead(ctx, id, in, res); ok {
					res.Stdout, res.StdoutBytes = msg+"\n", int64(len(msg)+1)
					if b, e := json.Marshal(res); e == nil {
						out, err = b, nil
					}
				}
			}
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		n := s.seen[id]
		if n == nil {
			n = &reads{}
			s.seen[id] = n
		}
		var res workflow.CommandResult
		_ = json.Unmarshal(out, &res)
		key := id + " " + string(in)
		switch {
		case res.StdoutTruncated || res.StderrTruncated:
			n.truncated++
		case err != nil && errors.Is(err, workflow.ErrToolRefused):
			// Refused before running (invalid arguments): no evidence was asked for.
			n.failed++
		case err != nil:
			n.failed++
			if s.unresolved == nil {
				s.unresolved = map[string]bool{}
			}
			s.unresolved[key] = true
		default:
			n.ok++
			delete(s.unresolved, key)
		}
		return out, err
	}
}

// catFileAbsent and lsTreeAbsent are git's refusals for a path that is not in a
// commit: cat-file says it does not exist, or, when the checkout has that path
// (a file the pull request deletes), that it exists on disk but not in the
// commit; ls-tree says the object name is not valid. The same messages appear
// for a commit that does not exist and for a tree git cannot read, which
// absentRead tells apart by walking the commit's trees.
var (
	catFileAbsent = regexp.MustCompile(`^fatal: path '(.*)' (?:does not exist in|exists on disk, but not in) '([0-9a-f]{40}|[0-9a-f]{64})'$`)
	lsTreeAbsent  = regexp.MustCompile(`^fatal: Not a valid object name ([0-9a-f]{40}|[0-9a-f]{64}):(.*)$`)
	ghNoChecks    = regexp.MustCompile(`^no checks reported on the '.+' branch$`)
)

// absentRead reports whether a failed command was in fact a clean negative
// answer about the target, and the clear text that should say so. A path
// absent at a commit counts only when the commit's trees can be read and show
// it, so git's identical bad-commit and unreadable-tree messages cannot pass
// for it. gh's no-checks reply
// is matched exactly: exit 1, nothing on stdout, those words on stderr. A
// timeout, any other exit code, any output, a truncation or a lookalike
// message stays a failed read.
func (s *Session) absentRead(ctx context.Context, id string, in json.RawMessage, res workflow.CommandResult) (string, bool) {
	if res.TimedOut || res.Stdout != "" || res.StdoutTruncated || res.StderrTruncated {
		return "", false
	}
	stderr := strings.TrimSuffix(res.Stderr, "\n")
	switch id {
	case "repo-file", "repo-tree":
		if res.ExitCode != 128 {
			return "", false
		}
		var args struct {
			Object string `json:"object"`
		}
		if json.Unmarshal(in, &args) != nil {
			return "", false
		}
		sha, path, ok := strings.Cut(args.Object, ":")
		if !ok || !hexSHA.MatchString(sha) {
			return "", false // A bare commit: its root always lists.
		}
		m := catFileAbsent.FindStringSubmatch(stderr)
		if id == "repo-tree" {
			m = lsTreeAbsent.FindStringSubmatch(stderr)
		}
		// The message must be about exactly the object asked for, and the
		// commit's trees must show the path is not there: otherwise it is a bad
		// object name or unreadable evidence, not a missing path.
		if m == nil || (id == "repo-file" && (m[1] != path || m[2] != sha)) ||
			(id == "repo-tree" && (m[1] != sha || m[2] != path)) || !s.Repo.pathAbsent(ctx, sha, path) {
			return "", false
		}
		return fmt.Sprintf("path '%s' does not exist at commit %s", path, sha), true
	case "pr-checks":
		if res.ExitCode != 1 || !ghNoChecks.MatchString(stderr) {
			return "", false
		}
		return stderr, true
	}
	return "", false
}

// Report is the outcome the run is judged by, beyond what the model said.
type Report struct {
	Repository     string   `json:"repository"`
	Branch         string   `json:"base_branch"`
	BaseCommit     string   `json:"base_commit"`
	PR             int      `json:"pull_request,omitempty"`
	HeadCommit     string   `json:"head_commit,omitempty"`  // Pinned at the start.
	CurrentHead    string   `json:"current_head,omitempty"` // Read again at the end.
	Stale          bool     `json:"stale"`                  // The head moved: the verdict is for an older commit.
	Verdict        string   `json:"verdict,omitempty"`      // BLOCKED, INCOMPLETE or NO BLOCKERS (reviews).
	Incomplete     []string `json:"incomplete_because,omitempty"`
	TruncatedReads int      `json:"truncated_reads"`
	Settings       string   `json:"settings"` // "file" or "defaults".
}

// Finish judges a finished run. The model's artifact status maps to the
// verdict (ready = NO BLOCKERS, blocked = BLOCKED, rejected = INCOMPLETE),
// but a "ready" review is downgraded to INCOMPLETE when any read was cut off,
// when a read failed and was not repeated successfully,
// when the diff was never read, or when the head could not be checked again.
// If the head moved, the report is marked stale. The report is recorded in the
// journal (kind repo_check) when there is one.
func (s *Session) Finish(ctx context.Context, run workflow.Run, j journal.Journal) (Report, error) {
	s.mu.Lock()
	trunc := 0
	for _, n := range s.seen {
		trunc += n.truncated
	}
	diff := s.seen[DiffTool]
	failed := len(s.unresolved)
	s.mu.Unlock()
	rep := Report{Repository: s.Repo.Remote, Branch: s.Branch, BaseCommit: s.Base, PR: s.PR, HeadCommit: s.Head,
		TruncatedReads: trunc, Settings: map[bool]string{true: "file", false: "defaults"}[s.FromFile]}
	if s.PR != 0 && s.Head != "" {
		rep.Verdict = verdict(run)
		if rep.Verdict == "NO BLOCKERS" {
			if trunc > 0 {
				rep.Incomplete = append(rep.Incomplete, fmt.Sprintf("%d read(s) were truncated", trunc))
			}
			if failed > 0 {
				rep.Incomplete = append(rep.Incomplete, fmt.Sprintf("%d read(s) failed and were not read again successfully", failed))
			}
			if diff == nil || diff.ok == 0 {
				rep.Incomplete = append(rep.Incomplete, "the diff was never read in full")
			}
		}
		if pr, err := s.readPR(ctx); err != nil {
			rep.Incomplete = append(rep.Incomplete, "the head could not be checked again: "+err.Error())
		} else if rep.CurrentHead = pr.HeadRefOid; rep.CurrentHead != s.Head {
			rep.Stale = true
		}
		if len(rep.Incomplete) > 0 && rep.Verdict == "NO BLOCKERS" {
			rep.Verdict = "INCOMPLETE"
		}
	}
	if s.Issue != 0 && verdict(run) == "NO BLOCKERS" {
		// A plan has no verdict, but a ready plan built on missing evidence is
		// not a complete one.
		if trunc > 0 {
			rep.Incomplete = append(rep.Incomplete, fmt.Sprintf("%d read(s) were truncated", trunc))
		}
		if failed > 0 {
			rep.Incomplete = append(rep.Incomplete, fmt.Sprintf("%d read(s) failed and were not read again successfully", failed))
		}
		if is := s.issueReads(); is == nil || is.ok == 0 {
			rep.Incomplete = append(rep.Incomplete, "the issue was never read")
		}
		if len(rep.Incomplete) > 0 {
			rep.Verdict = "INCOMPLETE"
		}
	}
	if j != nil {
		data, err := json.Marshal(rep)
		if err != nil {
			return rep, err
		}
		id := run.ID + "/repo-check"
		now := time.Now().UTC()
		if err := j.Append(journal.Record{ID: id, Kind: "repo_check", Revision: 1, RevisionID: journal.RevisionID(id, 1),
			SchemaVersion: journal.SchemaVersion, CreatedAt: now, Payload: data}); err != nil {
			return rep, fmt.Errorf("journal: %w", err)
		}
	}
	return rep, nil
}

func (s *Session) issueReads() *reads {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seen[IssueTool]
}

// verdict maps the final artifact's status to a review verdict.
func verdict(run workflow.Run) string {
	if len(run.Results) == 0 {
		return ""
	}
	var a struct{ Status string }
	if json.Unmarshal([]byte(run.Results[len(run.Results)-1].Output), &a) != nil {
		return "INCOMPLETE"
	}
	switch a.Status {
	case "ready":
		return "NO BLOCKERS"
	case "blocked":
		return "BLOCKED"
	}
	return "INCOMPLETE"
}

type prInfo struct {
	BaseRefName string `json:"baseRefName"`
	HeadRefOid  string `json:"headRefOid"`
	State       string `json:"state"`
}

// readPR asks GitHub, through the operator's gh login, for the pull request.
// gh gets the same fixed environment the tools get, plus only what it needs to
// find that login: PATH, HOME, GH_CONFIG_DIR and XDG_CONFIG_HOME.
func (s *Session) readPR(ctx context.Context) (prInfo, error) {
	var p prInfo
	out, err := run(ctx, s.Repo.Root, s.gh, s.Repo.ghEnv(), "pr", "view", fmt.Sprint(s.PR), "--json", "baseRefName,headRefOid,state")
	if err != nil {
		return p, fmt.Errorf("read pull request #%d: %w", s.PR, err)
	}
	if err := json.Unmarshal([]byte(out), &p); err != nil || !hexSHA.MatchString(p.HeadRefOid) || p.BaseRefName == "" {
		return p, fmt.Errorf("read pull request #%d: unexpected reply from gh", s.PR)
	}
	return p, nil
}

// GHEnv are the only variables, besides the fixed ones, that reach gh: enough
// to find the login the operator already has. GITHUB_TOKEN, GH_TOKEN and
// every other variable stay out.
var GHEnv = []string{"PATH", "HOME", "GH_CONFIG_DIR", "XDG_CONFIG_HOME"}
