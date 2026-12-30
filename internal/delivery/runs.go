package delivery

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/target"
)

// Run is a recorded run. Err says why its record cannot be read; then only ID
// is set besides.
type Run struct {
	ID     string
	Report develop.Report
	Err    error
}

// IssueRuns are the runs of one issue.
type IssueRuns struct {
	Repo       string // As the map has it.
	Issue      int
	Journal    string // The journal's directory.
	Runs       []Run  // In the journal's order.
	Unreadable []Run  // Of any issue: they do not say of which.
}

// Runs returns the recorded runs, those that cannot be read included.
func (s Service) Runs() ([]Run, error) {
	_, j, err := s.ExistingJournal()
	// No journal where it is by default just means that nothing has run.
	if s.JournalDir == "" && errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ids, err := develop.Runs(j)
	if err != nil {
		return nil, err
	}
	var out []Run
	for _, id := range ids {
		r, err := develop.Load(j, id)
		if err != nil {
			out = append(out, Run{ID: id, Err: err})
			continue
		}
		out = append(out, Run{ID: id, Report: r})
	}
	return out, nil
}

// RunsOf returns the runs of the issue that text names, as target.Map.Parse
// takes it. That there is none is not an error.
func (s Service) RunsOf(text string) (IssueRuns, error) {
	var none IssueRuns
	m, err := target.LoadMap()
	if err != nil {
		return none, err
	}
	ref, err := m.Parse(text)
	if err != nil {
		return none, err
	}
	if ref.Kind == target.PR {
		return none, fmt.Errorf("%q is a pull request: name a run by its issue or its ID", text)
	}
	dir, j, err := s.ExistingJournal()
	if err != nil {
		return none, err
	}
	all, err := develop.Runs(j)
	if err != nil {
		return none, err
	}
	out := IssueRuns{Repo: ref.Repo.GitHub, Issue: ref.Number, Journal: dir}
	for _, id := range all {
		r, err := develop.Load(j, id)
		if err != nil {
			out.Unreadable = append(out.Unreadable, Run{ID: id, Err: err})
			continue
		}
		if strings.EqualFold(r.Plan.Repo, ref.Repo.GitHub) && r.Plan.Issue == ref.Number {
			out.Runs = append(out.Runs, Run{ID: id, Report: r})
		}
	}
	return out, nil
}

// Show returns what a run did. It only reads.
func (s Service) Show(runID string) (develop.Report, error) {
	_, j, err := s.ExistingJournal()
	if err != nil {
		return develop.Report{}, err
	}
	return develop.Load(j, runID)
}

// Abandon gives up an unfinished run for good, or, of an approved run, its
// unfinished revision; nothing is deleted.
func (s Service) Abandon(ctx context.Context, runID string) (develop.Report, error) {
	dir, ro, err := s.ExistingJournal()
	if err != nil {
		return develop.Report{}, err
	}
	run, loadErr := develop.Load(ro, runID)
	j, _, err := s.openJournal(dir)
	if err != nil {
		return develop.Report{}, err
	}
	if loadErr == nil && run.Outcome == develop.OutcomeApproved {
		report, found, err := abandonRevision(ctx, dir, j, run)
		if found || err != nil {
			return report, err
		}
	}
	return develop.Abandon(j, runID)
}
