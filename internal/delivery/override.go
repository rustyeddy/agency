package delivery

import (
	"github.com/rustyeddy/agency/internal/develop"
)

// Blocked says what can be done about a blocked run. It only reads.
func (s Service) Blocked(runID string) (develop.BlockedRun, error) {
	_, j, err := s.ExistingJournal()
	if err != nil {
		return develop.BlockedRun{}, err
	}
	return develop.Blocked(j, runID)
}

// PlanOverride returns what an operator's override of the blocked run would
// record. It only reads.
func (s Service) PlanOverride(runID, operator, reason string) (develop.OverridePlan, error) {
	_, j, err := s.ExistingJournal()
	if err != nil {
		return develop.OverridePlan{}, err
	}
	return develop.PlanOverride(j, runID, operator, reason)
}

// ApplyOverride reads the run again and, if digest is that of the plan, records
// the override, which makes the run eligible to be published. It publishes and
// merges nothing.
func (s Service) ApplyOverride(runID, operator, reason, digest string) (develop.Report, error) {
	// Planned first, so that a refusal writes nothing.
	plan, err := s.PlanOverride(runID, operator, reason)
	if err != nil {
		return develop.Report{}, err
	}
	if digest != plan.Digest() {
		return develop.Report{}, ErrNotApproved
	}
	dir, _, err := s.ExistingJournal()
	if err != nil {
		return develop.Report{}, err
	}
	j, _, err := s.openJournal(dir)
	if err != nil {
		return develop.Report{}, err
	}
	return develop.ApplyOverride(j, runID, operator, reason, digest)
}
