// Package delivery holds the use cases of `agency develop`. A use case that
// needs approval has a read-only Plan that returns data, and an Apply that takes
// the digest of the approved plan and reads everything again. The package prints
// nothing, asks nothing and takes no io.Writer: that is for its caller.
package delivery

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/repo"
	"github.com/rustyeddy/agency/internal/target"
)

// readTimeout bounds the few git and gh reads of one run.
const readTimeout = 30 * time.Second

// ErrNotApproved is that of an Apply whose digest is not the plan's.
var ErrNotApproved = errors.New("what would be done is not what was approved")

// Service runs the use cases on the runs of one journal.
type Service struct {
	JournalDir string // Empty means the default one.
	// PushURL is where the branch of the repository name is pushed. Nil means
	// GitHub; for tests.
	PushURL func(name string) string
	// Agents builds the coder and the reviewer of a run, and PaidAgents its
	// paid fallback. Nil means the real ones.
	Agents     func(image, tokenEnv string) (develop.Coder, develop.Reviewer)       // For tests.
	PaidAgents func(image, keyEnv string) (develop.PaidCoder, develop.PaidReviewer) // For tests.
}

// agents builds the coder and the reviewer of a run.
func (s Service) agents(image, tokenEnv string) (develop.Coder, develop.Reviewer) {
	if s.Agents != nil {
		return s.Agents(image, tokenEnv)
	}
	return &develop.ClaudeCoder{Image: image, TokenEnv: tokenEnv}, develop.CodexReviewer{}
}

// paidAgents builds the paid fallback of a run.
func (s Service) paidAgents(image, keyEnv string) (develop.PaidCoder, develop.PaidReviewer) {
	if s.PaidAgents != nil {
		return s.PaidAgents(image, keyEnv)
	}
	prices := &develop.Prices{}
	return &develop.OpenRouterCoder{Image: image, KeyEnv: keyEnv, Prices: prices},
		develop.OpenRouterReviewer{KeyEnv: keyEnv, Prices: prices}
}

// openJournal opens dir, which JournalPath named, for writing. The default one
// is made, or looked at again, as a private directory; its resolved path is
// returned.
func (s Service) openJournal(dir string) (*journal.Files, string, error) {
	if s.JournalDir == "" {
		var err error
		if dir, err = develop.StateDir("journal"); err != nil {
			return nil, "", err
		}
	}
	j, err := journal.Open(dir)
	return j, dir, err
}

// JournalPath is the journal directory, absolute. It makes nothing.
func (s Service) JournalPath() (string, error) {
	if s.JournalDir != "" {
		return filepath.Abs(s.JournalDir)
	}
	return develop.StatePath("journal")
}

// ExistingJournal opens the journal for reading, making nothing. The error
// wraps fs.ErrNotExist if there is none.
func (s Service) ExistingJournal() (string, *journal.Files, error) {
	dir, err := s.JournalPath()
	if err != nil {
		return "", nil, err
	}
	j, err := journal.OpenReadOnly(dir)
	return dir, j, err
}

// runCheckout finds and opens the checkout of the run's repository, which must
// have that repository as its only origin. The run's issue is not read.
func runCheckout(ctx context.Context, run develop.Report) (target.Repo, *repo.Repo, error) {
	m, err := target.LoadMap()
	if err != nil {
		return target.Repo{}, nil, err
	}
	// Not target.Resolve: it refuses a closed issue, and merging closes it.
	r, err := m.LookupGitHub(run.Plan.Repo)
	if err != nil {
		return r, nil, err
	}
	local, err := repo.Open(ctx, r.Checkout)
	if err == nil {
		err = local.OnlyOrigin(ctx, "github.com/"+r.GitHub)
	}
	if err != nil {
		return r, nil, fmt.Errorf("checkout of %s: %w", r.Shortcut, err)
	}
	return r, local, nil
}
