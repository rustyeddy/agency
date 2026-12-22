package target

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/rustyeddy/agency/internal/repo"
)

// Kinds of target.
const (
	Issue = "issue"
	PR    = "pr"
)

// States of a target. Any other closed target is refused.
const (
	Open   = "open"
	Merged = "merged"
)

// Ref is a target as written: nothing about it is confirmed yet.
type Ref struct {
	Repo   Repo
	Number int
	Kind   string // Issue or PR, or empty when "example 72" did not say.
}

// Target is an open issue, or an open or merged pull request, confirmed by GitHub
// and by the origin of its local checkout.
type Target struct {
	Shortcut string `json:"alias"`
	GitHub   string `json:"repo"`
	Checkout string `json:"checkout"`
	Number   int    `json:"number"`
	Kind     string `json:"kind"`
	Title    string `json:"title"`
	URL      string `json:"url"`
	State    string `json:"state"`
	Phase    string `json:"phase"` // The step of the workflow that comes next.
}

const numberPattern = `[1-9][0-9]{0,9}`

var (
	shortForm = regexp.MustCompile(`^(` + shortcutPattern + `)\s+(?:(issue|pr)\s+)?(` + numberPattern + `)$`)
	urlForm   = regexp.MustCompile(`^https://github\.com/(` + namePattern + `)/(issues|pull)/(` + numberPattern + `)$`)
)

// Parse reads "example 72", "example issue 72", "example pr 72" or the exact
// GitHub URL of an issue or pull request in a mapped repository.
func (m Map) Parse(text string) (Ref, error) {
	text = strings.TrimSpace(text)
	if f := shortForm.FindStringSubmatch(text); f != nil {
		r, err := m.Lookup(f[1])
		if err != nil {
			return Ref{}, err
		}
		return newRef(r, f[3], f[2])
	}
	if f := urlForm.FindStringSubmatch(text); f != nil {
		kind := Issue
		if f[2] == "pull" {
			kind = PR
		}
		for _, r := range m.Repos {
			if r.GitHub == f[1] {
				return newRef(r, f[3], kind)
			}
		}
		return Ref{}, fmt.Errorf("%s is not in the repository map %s", f[1], m.Path)
	}
	return Ref{}, errors.New("name a target as <shortcut> 72, <shortcut> issue 72, <shortcut> pr 72, or the exact GitHub issue or pull request URL of a mapped repository")
}

func newRef(r Repo, number, kind string) (Ref, error) {
	n, err := strconv.Atoi(number)
	if err != nil {
		return Ref{}, fmt.Errorf("target number: %w", err)
	}
	return Ref{Repo: r, Number: n, Kind: kind}, nil
}

// Resolve confirms ref: the mapped checkout is the top of a clone whose only
// origin is the mapped repository, and GitHub knows the number, as the kind that
// was asked for. A target that is neither open nor a merged pull request is an
// error. It reads only.
func Resolve(ctx context.Context, ref Ref) (Target, error) {
	r := ref.Repo
	local, err := repo.Open(ctx, r.Checkout)
	if err != nil {
		return Target{}, fmt.Errorf("checkout of %s: %w", r.Shortcut, err)
	}
	if err := local.OnlyOrigin(ctx, "github.com/"+r.GitHub); err != nil {
		return Target{}, fmt.Errorf("checkout of %s: %w", r.Shortcut, err)
	}
	// The issues endpoint also answers for pull requests, so the kind is read, not guessed.
	out, err := local.GitHub(ctx, "api", "--hostname", "github.com", fmt.Sprintf("repos/%s/issues/%d", r.GitHub, ref.Number))
	if err != nil {
		return Target{}, fmt.Errorf("read %s #%d from GitHub: %w", r.GitHub, ref.Number, err)
	}
	return confirm(ref, []byte(out))
}

// confirm checks GitHub's record of ref field by field.
func confirm(ref Ref, record []byte) (Target, error) {
	var row struct {
		Number      *int    `json:"number"`
		State       string  `json:"state"`
		Title       *string `json:"title"`
		URL         string  `json:"html_url"`
		PullRequest *struct {
			MergedAt *string `json:"merged_at"`
		} `json:"pull_request"`
	}
	if err := json.Unmarshal(record, &row); err != nil {
		return Target{}, errors.New("GitHub returned an unexpected reply")
	}
	if row.Number == nil || *row.Number != ref.Number {
		return Target{}, fmt.Errorf("GitHub did not confirm number %d", ref.Number)
	}
	t := Target{Shortcut: ref.Repo.Shortcut, GitHub: ref.Repo.GitHub, Checkout: ref.Repo.Checkout, Number: ref.Number,
		Kind: Issue, State: Open, Phase: "issue-delivery-preflight"}
	path := "issues"
	if row.PullRequest != nil {
		t.Kind, t.Phase, path = PR, "review-only", "pull"
	}
	if ref.Kind != "" && ref.Kind != t.Kind {
		return Target{}, fmt.Errorf("%s #%d is not the requested type: GitHub says %s", t.GitHub, t.Number, t.Kind)
	}
	t.URL = fmt.Sprintf("%s%s/%s/%d", githubURL, t.GitHub, path, t.Number)
	if row.URL != t.URL || row.Title == nil {
		// Also the answer for a repository that was renamed or an issue that was moved.
		return Target{}, fmt.Errorf("GitHub did not confirm %s", t.URL)
	}
	t.Title = *row.Title
	switch {
	case row.State == "open":
	case row.State == "closed" && row.PullRequest != nil && row.PullRequest.MergedAt != nil && *row.PullRequest.MergedAt != "":
		t.State, t.Phase = Merged, "cleanup-only"
	default:
		return Target{}, fmt.Errorf("target is not open: %s", t.URL)
	}
	return t, nil
}
