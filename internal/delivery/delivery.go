// Package delivery holds the use cases of `agency develop`, so far cleanup and
// publish. A use case has a read-only Plan that returns data, and an Apply that
// takes the digest of the approved plan and reads everything again. The package
// prints nothing, asks nothing and takes no io.Writer: that is for its caller.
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

// RunCheckout finds and opens the checkout of the run's repository, which must
// have that repository as its only origin. The run's issue is not read.
//
// It is exported only because merge, still in cmd/agency, calls it.
func RunCheckout(ctx context.Context, run develop.Report) (target.Repo, *repo.Repo, error) {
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
