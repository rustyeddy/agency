package delivery

// The durable opening of the draft pull request of a run's first publication,
// and the record of it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/publish"
	"github.com/rustyeddy/agency/internal/repo"
	"github.com/rustyeddy/agency/workflows/sdlc"
)

// How the pull request was come by.
const (
	pullOpened = "opened"
	pullReused = "reused"
	// Another invocation may have made it.
	pullFound = "found after the request to open it failed"
)

// pullName is the ID, in topicStore, of the pull request of the run.
func pullName(repoName, runID string) string {
	return "pr-" + hashed(strings.ToLower(repoName), runID)
}

// publishPull opens the draft pull request of the proposal's branch, which
// GitHub must have, unless there is one. It returns the pull request as read
// back, and how it came by it. remote is what GitHub had before the branch was
// published.
func (s Service) publishPull(ctx context.Context, local *repo.Repo, name string, p publish.Proposal, remote repo.OnRemote) (*repo.PullRequest, string, error) {
	// The topic workflow does not read the branch again once it is published.
	there, err := local.ReadBranch(ctx, name, p.Branch, p.Commit)
	if err == nil && !there {
		err = fmt.Errorf("GitHub does not show branch %s at %s", p.Branch, p.Commit)
	}
	if err != nil {
		return nil, "", unverifiedTopic(p.Branch, p.Commit, err)
	}

	dir, err := s.JournalPath()
	if err != nil {
		return nil, "", err
	}
	if _, dir, err = s.openJournal(dir); err != nil {
		return nil, "", err
	}
	store, err := durable.OpenStore(filepath.Join(dir, topicStore))
	if err != nil {
		return nil, "", err
	}
	host := pullHost{service: s, local: local, name: name, proposal: p, remote: remote}
	w, err := sdlc.OpenPull(sdlc.PullConfig{Store: store, Instance: pullName(p.Repo, p.RunID),
		Pins: sdlc.PullPins{Digest: p.Digest(), RunID: p.RunID, Repo: p.Repo,
			BaseBranch: p.BaseBranch, Base: p.Base, Branch: p.Branch, Commit: p.Commit,
			Title: p.Title, Body: p.Body, Issue: p.Issue},
		Host: host})
	if err != nil {
		return nil, "", err
	}
	defer w.Close()
	out, err := w.Publish(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("open the pull request: %w", err)
	}
	if out.State == sdlc.PullApproved {
		return nil, "", errors.New(out.Refused)
	}
	how := pullReused
	switch {
	case out.Opened:
		how = pullOpened
	case out.Found:
		how = pullFound
	}

	seen, err := local.ReadPull(ctx, name, p.Branch)
	if err != nil {
		return nil, "", err
	}
	if seen != nil && seen.Number != out.Number {
		return nil, "", fmt.Errorf("pull request %s cannot be used: the pull request of run %s is #%d", seen.URL, p.RunID, out.Number)
	}
	pr, err := host.read(ctx, out.Number)
	if err != nil {
		return nil, "", err
	}
	if err := usable(pr, p); err != nil {
		return nil, "", err
	}
	if how != pullReused {
		if err := asOpened(pr, p, how); err != nil {
			return nil, "", err
		}
	}
	if err := s.checkRecorded(p, out.Number); err != nil {
		return nil, "", err
	}
	return pr, how, nil
}

// asOpened fails unless pr is still as it was asked to be opened.
func asOpened(pr *repo.PullRequest, p publish.Proposal, how string) error {
	switch {
	case !pr.Draft:
		return fmt.Errorf("pull request %s was %s, but is not a draft", pr.URL, how)
	case pr.Title != p.Title:
		return fmt.Errorf("pull request %s was %s, but its title is %q, not %q", pr.URL, how, pr.Title, p.Title)
	}
	return nil
}

// pullHost does the work of opening the pull request of the proposal in the
// repository name. The pins it is given are those of the proposal.
type pullHost struct {
	service  Service
	local    *repo.Repo
	name     string
	proposal publish.Proposal
	remote   repo.OnRemote
}

var _ sdlc.PullHost = pullHost{}

// read reads pull request number.
func (h pullHost) read(ctx context.Context, number int) (*repo.PullRequest, error) {
	url := fmt.Sprintf("https://github.com/%s/pull/%d", h.name, number)
	var pr *repo.PullRequest
	if err := h.local.ReadGitHub(ctx, fmt.Sprintf("repos/%s/pulls/%d", h.name, number), &pr); err != nil {
		return nil, fmt.Errorf("check pull request %s: %w", url, err)
	}
	if pr == nil || pr.Number != number || !repo.IsPullURL(pr.URL, h.name, number) {
		return nil, fmt.Errorf("check pull request %s: GitHub returned an unexpected reply", url)
	}
	return pr, nil
}

func (h pullHost) Preflight(ctx context.Context, pins sdlc.PullPins) error {
	there, err := h.local.ReadBranch(ctx, h.name, pins.Branch, pins.Commit)
	if err == nil && !there {
		err = fmt.Errorf("GitHub does not show branch %s at %s", pins.Branch, pins.Commit)
	}
	if err != nil {
		return err
	}
	now, err := baseStill(ctx, h.local, h.name, pins.Base)
	if err != nil {
		return err
	}
	if now != pins.BaseBranch {
		return fmt.Errorf("the default branch is now %q, not %q: look at the preview again", now, pins.BaseBranch)
	}
	return nil
}

func (h pullHost) Find(ctx context.Context, pins sdlc.PullPins) (int, error) {
	seen, err := h.local.ReadPull(ctx, h.name, pins.Branch)
	if err != nil {
		return 0, err
	}
	if seen == nil {
		seen = h.remote.Pull
	}
	number := 0
	if seen != nil {
		// Without a number it cannot be read back, and is no leave to open one.
		if number = seen.Number; number <= 0 {
			return 0, fmt.Errorf("GitHub's pull request for branch %s has no usable number", pins.Branch)
		}
	}
	if err := h.service.checkRecorded(h.proposal, number); err != nil {
		return 0, err
	}
	if number == 0 {
		return 0, nil
	}
	pr, err := h.read(ctx, number)
	if err != nil {
		return 0, err
	}
	if err := usable(pr, h.proposal); err != nil {
		return 0, err
	}
	return number, nil
}

func (h pullHost) Create(ctx context.Context, pins sdlc.PullPins) (int, error) {
	out, err := h.local.CreateDraft(ctx, h.name, pins.BaseBranch, pins.Branch, pins.Title, pins.Body)
	if err != nil {
		return 0, err
	}
	var made repo.PullRequest
	if err := json.Unmarshal([]byte(out), &made); err != nil {
		return 0, fmt.Errorf("GitHub returned an unexpected reply: %w", err)
	}
	if made.Number <= 0 || !repo.IsPullURL(made.URL, h.name, made.Number) {
		return 0, errors.New("GitHub returned an unexpected reply")
	}
	return made.Number, nil
}

// Register records only the number that GitHub gave for the pull request it
// opened. One found instead may copy all of its text, so it never gets here.
func (h pullHost) Register(ctx context.Context, _ sdlc.PullPins, number int) error {
	pr, err := h.read(ctx, number)
	if err != nil {
		return err
	}
	if err := usable(pr, h.proposal); err != nil {
		return err
	}
	if err := asOpened(pr, h.proposal, pullOpened); err != nil {
		return err
	}
	if err := h.service.recordPublication(h.proposal, number); err != nil {
		return fmt.Errorf("record the publication as pull request %d: %w", number, err)
	}
	return nil
}

// recordPublication keeps which pull request the run was published as. The same
// record again is success; another one of the run is an error, and stands.
func (s Service) recordPublication(p publish.Proposal, number int) error {
	dir, err := s.JournalPath()
	if err != nil {
		return err
	}
	j, _, err := s.openJournal(dir)
	if err != nil {
		return err
	}
	recorded, err := matchPublication(j, p, number)
	if err != nil || recorded {
		return err
	}
	return appendOnce(j, publicationKind, p.RunID, publicationRecord{Repo: p.Repo, Pull: number, Branch: p.Branch, Commit: p.Commit})
}

// checkRecorded fails if the journal records another publication of the run than
// pull request number, which is 0 if there is none. No record is no failure. It
// writes nothing.
func (s Service) checkRecorded(p publish.Proposal, number int) error {
	_, j, err := s.ExistingJournal()
	if err != nil {
		return err
	}
	_, err = matchPublication(j, p, number)
	return err
}

// matchPublication reports whether the publication of the run is recorded, and
// fails if the record is not of p as pull request number.
func matchPublication(j journal.Journal, p publish.Proposal, number int) (bool, error) {
	rec, err := j.Latest(publicationKind, p.RunID)
	if errors.Is(err, journal.ErrNotFound) {
		return false, nil
	}
	var r publicationRecord
	if err == nil {
		err = json.Unmarshal(rec.Payload, &r)
	}
	if err != nil {
		return false, fmt.Errorf("read the publication of run %s: %w", p.RunID, err)
	}
	if !strings.EqualFold(r.Repo, p.Repo) || r.Branch != p.Branch || r.Commit != p.Commit || number <= 0 || r.Pull != number {
		found := "GitHub shows none"
		if number != 0 {
			found = fmt.Sprintf("the one here is #%d", number)
		}
		return true, fmt.Errorf("the journal records run %s as published as pull request #%d of %s, branch %s at %s, and %s",
			p.RunID, r.Pull, r.Repo, r.Branch, r.Commit, found)
	}
	return true, nil
}
