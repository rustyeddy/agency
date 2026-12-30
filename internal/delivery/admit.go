package delivery

// The durable admission of a new run: what it is pinned to is saved before its
// worktree is created.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/workflows/sdlc"
)

// admitStore is where admissions are kept, below the journal.
const admitStore = "sdlc-admit"

// admitName is the ID, in admitStore, of the admission of the run.
func admitName(repoName, runID string) string {
	return "adm-" + hashed(strings.ToLower(repoName), runID)
}

// admissionPins is a as it is saved.
func admissionPins(a develop.Admission) sdlc.AdmissionPins {
	return sdlc.AdmissionPins{RunID: a.RunID, Repo: a.Plan.Repo, Issue: a.Plan.Issue, PlanDigest: a.Plan.Digest(),
		Approver: a.Approval.Approver, Base: a.Plan.Base, Checkout: []byte(a.Checkout), Branch: a.Branch,
		Path: []byte(a.Path), Token: a.Token}
}

// Admit saves what the run of a is pinned to, in the journal's directory, and
// creates its worktree, or finishes doing so. It is an error if creating was
// refused or if what became of it is not known.
func Admit(ctx context.Context, journalDir string, a develop.Admission) error {
	pins := admissionPins(a)
	return requestAdmission(ctx, journalDir, pins, admitHost{admission: a, pins: pins})
}

// requestAdmission is Admit with the host that does the work.
func requestAdmission(ctx context.Context, journalDir string, pins sdlc.AdmissionPins, host sdlc.AdmissionHost) error {
	store, err := durable.OpenStore(filepath.Join(journalDir, admitStore))
	if err != nil {
		return err
	}
	w, err := sdlc.OpenAdmission(sdlc.AdmissionConfig{Store: store, Instance: admitName(pins.Repo, pins.RunID), Host: host})
	if err != nil {
		return fmt.Errorf("admit worktree %s on branch %s: %w", pins.Path, pins.Branch, err)
	}
	status, err := w.Request(ctx, pins)
	if cerr := w.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("admit worktree %s on branch %s: %w", pins.Path, pins.Branch, err)
	}
	if status.State == sdlc.AdmissionFailed {
		return fmt.Errorf("creating worktree %s on branch %s was refused: %s", pins.Path, pins.Branch, status.Refused)
	}
	return nil
}

// admitHost does the work of the admission.
type admitHost struct {
	admission develop.Admission
	pins      sdlc.AdmissionPins // Of admission.
}

var _ sdlc.AdmissionHost = admitHost{}

func (h admitHost) check(p sdlc.AdmissionPins) error {
	if !p.Equal(h.pins) {
		return errors.New("the saved admission is not that of this run")
	}
	return nil
}

func (h admitHost) Create(ctx context.Context, p sdlc.AdmissionPins) (sdlc.AdmissionResult, error) {
	if err := h.check(p); err != nil {
		return sdlc.AdmissionResult{}, err
	}
	refused, err := h.admission.Create(ctx)
	if refused {
		return sdlc.AdmissionResult{Refused: err.Error()}, nil
	}
	return sdlc.AdmissionResult{}, err
}

func (h admitHost) Look(ctx context.Context, p sdlc.AdmissionPins) (*sdlc.AdmissionResult, error) {
	if err := h.check(p); err != nil {
		return nil, err
	}
	created, err := h.admission.Look(ctx)
	if err != nil || !created {
		return nil, err
	}
	return &sdlc.AdmissionResult{}, nil
}
