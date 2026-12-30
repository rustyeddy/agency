package delivery

// The durable validation of a committed candidate: the commit and the check
// commands are saved before the checks and the review are started.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/workflows/sdlc"
)

// validateStore is where validations are kept, below the journal.
const validateStore = "sdlc-validate"

// validateName is the ID, in validateStore, of one validation of the run.
func validateName(repoName, runID, attempt string) string {
	return "val-" + hashed(strings.ToLower(repoName), runID, attempt)
}

// validationPins is v as it is saved. The output of checks is left to the
// delivery journal.
func validationPins(v develop.Validation) (sdlc.ValidationPins, error) {
	rerun := v.Rerun
	if rerun != nil {
		checks := slices.Clone(rerun.Checks)
		for i := range checks {
			checks[i].StdoutTail, checks[i].StderrTail = "", ""
		}
		rerun = &develop.Rerun{Checks: checks, Reason: rerun.Reason}
	}
	extra, err := json.Marshal(struct {
		Previous []develop.Finding `json:"previous"`
		Rerun    *develop.Rerun    `json:"rerun"`
	}{v.Previous, rerun})
	if err != nil {
		return sdlc.ValidationPins{}, err
	}
	p := sdlc.ValidationPins{RunID: v.RunID, Attempt: v.Attempt, Round: v.Round, Repo: v.Plan.Repo,
		PlanDigest: v.Plan.Digest(), Base: v.Plan.Base, Candidate: v.Commit, Branch: v.Branch,
		Path: []byte(v.Path), Token: v.Token, Context: extra}
	for _, c := range v.Checks {
		p.Checks = append(p.Checks, sdlc.ValidationCheck{Argv: slices.Clone(c.Argv), Timeout: c.Timeout})
	}
	return p, nil
}

// Validate saves what v is pinned to, in the journal's directory, and has it
// checked and reviewed. An error of a callback of v is returned as it is.
func Validate(ctx context.Context, journalDir string, v develop.Validation) (develop.ValidationState, error) {
	pins, err := validationPins(v)
	if err != nil {
		return "", err
	}
	store, err := durable.OpenStore(filepath.Join(journalDir, validateStore))
	if err != nil {
		return "", err
	}
	host := &validateHost{validation: v, pins: pins}
	w, err := sdlc.OpenValidation(sdlc.ValidationConfig{Store: store,
		Instance: validateName(v.Plan.Repo, v.RunID, v.Attempt), Host: host})
	if err != nil {
		return "", fmt.Errorf("validate commit %s: %w", v.Commit, err)
	}
	status, err := w.Request(ctx, pins)
	if cerr := w.Close(); err == nil {
		err = cerr
	}
	// Not the runner's, which would not say how the run is to end.
	if host.err != nil {
		return "", host.err
	}
	if err != nil {
		return "", fmt.Errorf("validate commit %s: %w", v.Commit, err)
	}
	switch status.State {
	case sdlc.ValidationChecksFailed, sdlc.ValidationBlocked, sdlc.ValidationApproved:
		return develop.ValidationState(status.State), nil
	}
	return "", fmt.Errorf("validate commit %s: the results do not settle it; it is left %s", v.Commit, status.State)
}

// validateHost does the work of one validation.
type validateHost struct {
	validation develop.Validation
	pins       sdlc.ValidationPins // Of validation.
	err        error               // The first of a callback.
}

var _ sdlc.ValidationHost = (*validateHost)(nil)

func (h *validateHost) match(p sdlc.ValidationPins) error {
	if !p.Equal(h.pins) {
		return errors.New("the saved validation is not this one")
	}
	return nil
}

func (h *validateHost) keep(err error) error {
	if h.err == nil {
		h.err = err
	}
	return err
}

func (h *validateHost) Check(ctx context.Context, p sdlc.ValidationPins) (sdlc.ValidationCheckResult, error) {
	var out sdlc.ValidationCheckResult
	if err := h.match(p); err != nil {
		return out, err
	}
	results, err := h.validation.Check(ctx)
	if err != nil {
		return out, h.keep(err)
	}
	for _, r := range results {
		out.Checks = append(out.Checks, sdlc.ValidationCheckRun{Argv: r.Argv, ExitCode: r.ExitCode, Commit: r.Commit, Error: r.Err})
	}
	return out, nil
}

func (h *validateHost) Review(ctx context.Context, p sdlc.ValidationPins) (sdlc.ValidationReviewResult, error) {
	var none sdlc.ValidationReviewResult
	if err := h.match(p); err != nil {
		return none, err
	}
	v, err := h.validation.Review(ctx)
	if err != nil {
		return none, h.keep(err)
	}
	return sdlc.ValidationReviewResult{Commit: h.validation.Commit, Verdict: v.Verdict, VerdictCommit: v.Commit,
		Findings: v.Findings}, nil
}
