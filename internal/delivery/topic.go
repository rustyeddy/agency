package delivery

// The durable first push of an approved run's branch.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/internal/publish"
	"github.com/rustyeddy/agency/internal/repo"
	"github.com/rustyeddy/agency/workflows/sdlc"
)

// topicStore is where first publications are kept, below the journal. It is not
// revisionStore, which exists only once a revision was recorded.
const topicStore = "sdlc-publish"

// topicName is the ID, in the store, of the first publication of the run.
func topicName(repoName, runID string) string {
	return "pub-" + hashed(strings.ToLower(repoName), runID)
}

// publishTopic has the branch of the approved proposal p on GitHub, and verified
// there, and reports whether this call's push made it. An error once a push may
// have begun is an *UnfinishedPublishError.
func (s Service) publishTopic(ctx context.Context, local *repo.Repo, name string, p publish.Proposal) (bool, error) {
	dir, err := s.JournalPath()
	if err != nil {
		return false, err
	}
	if _, dir, err = s.openJournal(dir); err != nil {
		return false, err
	}
	store, err := durable.OpenStore(filepath.Join(dir, topicStore))
	if err != nil {
		return false, err
	}
	w, err := sdlc.OpenTopic(sdlc.TopicConfig{Store: store, Instance: topicName(p.Repo, p.RunID),
		Request: sdlc.TopicRequest{Digest: p.Digest(), RunID: p.RunID, Repo: p.Repo,
			BaseBranch: p.BaseBranch, Base: p.Base, Branch: p.Branch, Commit: p.Commit},
		Host: topicHost{service: s, local: local, name: name}})
	if err != nil {
		return false, err
	}
	defer w.Close()
	out, err := w.Publish(ctx)
	if err != nil {
		return false, &UnfinishedPublishError{Branch: p.Branch, Err: unverifiedTopic(p.Branch, p.Commit, err)}
	}
	if out.State != sdlc.TopicPublished {
		return false, errors.New(out.Refused)
	}
	return out.Pushed, nil
}

// unverifiedTopic says that the branch was not seen at the commit, so that no
// pull request was opened for it.
func unverifiedTopic(branch, commit string, err error) error {
	return fmt.Errorf("branch %s at %s is not verified on GitHub, and no draft pull request was opened by this invocation: %w",
		branch, commit, err)
}

// topicHost does the work of publishing a topic branch of the repository name.
type topicHost struct {
	service Service
	local   *repo.Repo
	name    string
}

var _ sdlc.TopicHost = topicHost{}

func (h topicHost) Topic(ctx context.Context, r sdlc.TopicRequest) (bool, error) {
	return h.local.ReadBranch(ctx, h.name, r.Branch, r.Commit)
}

func (h topicHost) Preflight(ctx context.Context, r sdlc.TopicRequest) error {
	if err := h.local.BranchIs(ctx, r.Branch, r.Commit); err != nil {
		return err
	}
	now, err := baseStill(ctx, h.local, h.name, r.Base)
	if err != nil {
		return err
	}
	if now != r.BaseBranch {
		return fmt.Errorf("the default branch is now %q, not %q: look at the preview again", now, r.BaseBranch)
	}
	return nil
}

func (h topicHost) Push(ctx context.Context, r sdlc.TopicRequest) error {
	url := "https://github.com/" + h.name + ".git"
	if h.service.PushURL != nil {
		url = h.service.PushURL(h.name)
	}
	return h.local.Push(ctx, url, r.Commit, r.Branch)
}
