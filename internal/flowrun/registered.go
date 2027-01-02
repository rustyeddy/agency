package flowrun

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rustyeddy/agency/internal/catalog"
	"github.com/rustyeddy/agency/internal/journal"
)

// A registered version is a journal record of this kind, which has revision 1
// only and a savedBundle as its payload.
const kindWorkflow = "workflow"

// maxRefBytes is the longest ID or version a definition can have.
const maxRefBytes = 63

var (
	// ErrReserved reports a registered workflow with the ID of one of the catalog.
	ErrReserved = errors.New("the ID is that of a workflow of the catalog")
	// ErrRegistered reports a version that is registered with other content.
	ErrRegistered = errors.New("the version is already registered with other content")
	// ErrNoWorkflow reports that the host has no such version of a workflow.
	ErrNoWorkflow = errors.New("no such workflow")
)

// WorkflowRef names a version of a workflow.
type WorkflowRef struct {
	ID      string `json:"id"`
	Version string `json:"version"`
}

// recordID is the ID of the record of a registered version. No workflow ID has
// an @.
func (r WorkflowRef) recordID() string { return r.ID + "@" + r.Version }

// HostedWorkflow is a workflow the host can start.
type HostedWorkflow struct {
	WorkflowRef
	Description  string    `json:"description"`
	Registered   bool      `json:"registered"` // Otherwise it is of the catalog.
	RegisteredAt time.Time `json:"registered_at,omitzero"`
}

// Register keeps a bundle, given as catalog.DecodeBundle reads it, so that runs
// of it can be started. created is false if the version was registered before
// with the same content. Nothing is written for a bundle that is refused.
func (h *Host) Register(ctx context.Context, bundle []byte) (ref WorkflowRef, created bool, err error) {
	var none WorkflowRef
	if err := h.enter(); err != nil {
		return none, false, err
	}
	defer h.calls.Done()
	b, err := catalog.DecodeBundle(bytes.NewReader(bundle))
	if err != nil {
		return none, false, refuse(err)
	}
	ref = WorkflowRef{ID: b.Workflow.ID, Version: b.Workflow.Version}
	if err := h.checkRegistered(b); err != nil {
		return none, false, err
	}
	if b.Agents == nil {
		b.Agents = map[string]catalog.Agent{} // Left out or {} is the same content.
	}
	payload, err := json.Marshal(saveBundle(b))
	if err != nil {
		return none, false, err
	}

	h.registering.Lock()
	defer h.registering.Unlock()
	if err := ctx.Err(); err != nil {
		return none, false, err
	}
	id := ref.recordID()
	old, err := h.steps.Get(kindWorkflow, id, 1)
	if errors.Is(err, journal.ErrNotFound) {
		err = h.steps.Append(journal.Record{ID: id, Kind: kindWorkflow, Revision: 1,
			RevisionID: journal.RevisionID(id, 1), SchemaVersion: journal.SchemaVersion,
			CreatedAt: time.Now(), Payload: payload})
		if err == nil {
			return ref, true, nil
		}
		if errors.Is(err, journal.ErrConflict) {
			// Another process may have kept one meanwhile.
			if kept, readErr := h.steps.Get(kindWorkflow, id, 1); readErr == nil {
				old, err = kept, nil
			}
		}
	}
	if err != nil {
		return none, false, fmt.Errorf("journal: %w", err)
	}
	same, err := sameJSON(old.Payload, payload)
	if err != nil {
		return none, false, fmt.Errorf("journal: workflow %s: %w", id, err)
	}
	if !same {
		return none, false, fmt.Errorf("workflow %q version %q: %w", ref.ID, ref.Version, ErrRegistered)
	}
	return ref, false, nil
}

// sameJSON reports whether two values differ at most in white space.
func sameJSON(a, b []byte) (bool, error) {
	var ca, cb bytes.Buffer
	if err := errors.Join(json.Compact(&ca, a), json.Compact(&cb, b)); err != nil {
		return false, err
	}
	return bytes.Equal(ca.Bytes(), cb.Bytes()), nil
}

// checkRegistered says why a registered bundle may not be used now, if it may
// not.
func (h *Host) checkRegistered(b catalog.Bundle) error {
	if bundleIndex(h.o.Catalog, b.Workflow.ID) >= 0 {
		return refuse(fmt.Errorf("workflow %q: %w", b.Workflow.ID, ErrReserved))
	}
	return refuse(h.o.Catalog.Operator.CheckRegistered(b))
}

// readWorkflow reads a registered version and when it was registered. Its error
// matches journal.ErrNotFound if there is none.
func (h *Host) readWorkflow(id string) (catalog.Bundle, time.Time, error) {
	rec, err := h.journal.Get(kindWorkflow, id, 1)
	if err != nil {
		return catalog.Bundle{}, time.Time{}, err
	}
	var saved savedBundle
	if err := json.Unmarshal(rec.Payload, &saved); err != nil {
		return catalog.Bundle{}, time.Time{}, fmt.Errorf("workflow %s: decode its record: %w", id, err)
	}
	return saved.bundle(""), rec.CreatedAt, nil
}

// registered returns a registered version. Its error matches ErrNoWorkflow if
// there is none.
func (h *Host) registered(ref WorkflowRef) (catalog.Bundle, error) {
	unknown := fmt.Errorf("%w: %q version %q", ErrNoWorkflow, ref.ID, ref.Version)
	if len(ref.ID) > maxRefBytes || len(ref.Version) > maxRefBytes {
		return catalog.Bundle{}, unknown
	}
	b, _, err := h.readWorkflow(ref.recordID())
	if errors.Is(err, journal.ErrNotFound) {
		return catalog.Bundle{}, unknown
	}
	if err != nil {
		return catalog.Bundle{}, err
	}
	// An ID with an @ could give the record ID of another reference.
	if b.Workflow.ID != ref.ID || b.Workflow.Version != ref.Version {
		return catalog.Bundle{}, unknown
	}
	return b, nil
}

// Workflows returns the workflows of the catalog and the registered ones, by ID
// and then by when they were registered. A registered one whose ID the catalog
// has now is left out.
func (h *Host) Workflows() ([]HostedWorkflow, error) {
	if err := h.enter(); err != nil {
		return nil, err
	}
	defer h.calls.Done()
	list := []HostedWorkflow{}
	for _, b := range h.o.Catalog.Bundles {
		list = append(list, HostedWorkflow{WorkflowRef: WorkflowRef{ID: b.Workflow.ID, Version: b.Workflow.Version},
			Description: b.Description})
	}
	ids, err := h.journal.List(kindWorkflow)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		b, at, err := h.readWorkflow(id)
		if errors.Is(err, journal.ErrNotFound) {
			continue // It is being written.
		}
		if err != nil {
			return nil, err
		}
		if bundleIndex(h.o.Catalog, b.Workflow.ID) >= 0 {
			continue
		}
		list = append(list, HostedWorkflow{WorkflowRef: WorkflowRef{ID: b.Workflow.ID, Version: b.Workflow.Version},
			Description: b.Description, Registered: true, RegisteredAt: at})
	}
	slices.SortFunc(list, func(a, b HostedWorkflow) int {
		return cmp.Or(strings.Compare(a.ID, b.ID), a.RegisteredAt.Compare(b.RegisteredAt),
			strings.Compare(a.Version, b.Version))
	})
	return list, nil
}

// Bundle returns a version of a workflow, of the catalog or registered. If both
// have the version, that of the catalog is returned.
func (h *Host) Bundle(ref WorkflowRef) (catalog.Bundle, error) {
	if err := h.enter(); err != nil {
		return catalog.Bundle{}, err
	}
	defer h.calls.Done()
	if i := bundleIndex(h.o.Catalog, ref.ID); i >= 0 {
		if b := h.o.Catalog.Bundles[i]; b.Workflow.Version == ref.Version {
			return b, nil
		}
	}
	return h.registered(ref)
}

// StartRegistered begins a run of a registered version, as Start does of a
// workflow of the catalog.
func (h *Host) StartRegistered(ctx context.Context, ref WorkflowRef, input json.RawMessage) (runID string, err error) {
	if err := h.enter(); err != nil {
		return "", err
	}
	defer h.calls.Done()
	b, err := h.registered(ref)
	if err != nil {
		return "", err
	}
	// The operator's file may have changed since it was registered.
	if err := h.checkRegistered(b); err != nil {
		return "", err
	}
	return h.start(ctx, b, true, input, nil)
}
