package flowrun

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"

	"github.com/rustyeddy/agency/internal/catalog"
)

// ErrRequestReused reports a request ID that began a run of another request.
var ErrRequestReused = errors.New("the request ID was used for another request")

var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

// StartRequest asks for a run, once however often it is made.
type StartRequest struct {
	ID       string      // 1 to 63 letters, digits, ".", "_" or "-", the first a letter or digit.
	Workflow WorkflowRef // Of the catalog or registered.
	Input    json.RawMessage
}

// requestRecord is what the first record of a run keeps of the request that
// began it.
type requestRecord struct {
	ID     string `json:"id"`
	SHA256 string `json:"sha256"` // Of workflow ID, version and input without white space.
}

// keptRequest is a request that began a run.
type keptRequest struct{ runID, sha256 string }

func requestDigest(ref WorkflowRef, input json.RawMessage) string {
	var compact bytes.Buffer
	if json.Compact(&compact, input) != nil {
		compact.Reset()
		compact.Write(input) // No run began with it: it is refused.
	}
	head, _ := json.Marshal([]string{ref.ID, ref.Version}) // Strings always encode.
	sum := sha256.Sum256(append(head, compact.Bytes()...))
	return hex.EncodeToString(sum[:])
}

// StartOnce begins a run, unless a request with the ID began one: then it
// returns that run, or ErrRequestReused if the request is another one. created
// says that this call began the run, which may have failed at once. A request
// that is refused leaves no trace.
func (h *Host) StartOnce(ctx context.Context, r StartRequest) (run HostedRun, created bool, err error) {
	var none HostedRun
	if err := h.enter(); err != nil {
		return none, false, err
	}
	defer h.calls.Done()

	// One after another, so that of several equal requests one begins the run.
	h.starting.Lock()
	defer h.starting.Unlock()
	if h.ctx.Err() != nil {
		return none, false, ErrHostClosed
	}
	if err := ctx.Err(); err != nil {
		return none, false, err
	}
	digest := requestDigest(r.Workflow, r.Input)
	h.mu.Lock()
	kept, found := h.requests[r.ID]
	if found {
		run = h.runs[kept.runID].info
	}
	h.mu.Unlock()
	switch {
	case found && kept.sha256 != digest:
		return none, false, fmt.Errorf("request %q: %w", r.ID, ErrRequestReused)
	case found:
		return run, false, nil
	case !requestIDPattern.MatchString(r.ID):
		return none, false, refuse(errors.New(`the request ID must be 1 to 63 letters, digits, ".", "_" or "-", ` +
			"and begin with a letter or digit"))
	}

	bundle, registered, err := h.named(r.Workflow)
	if err != nil {
		return none, false, err
	}
	id, err := h.start(ctx, bundle, registered, r.Input, &requestRecord{ID: r.ID, SHA256: digest})
	if id == "" {
		return none, false, err
	}
	// With an ID the run began, and its summary says if it failed.
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.runs[id].info, true, nil
}

// named is the bundle a request names, and whether it is a registered one.
func (h *Host) named(ref WorkflowRef) (catalog.Bundle, bool, error) {
	if i := bundleIndex(h.o.Catalog, ref.ID); i >= 0 {
		b := h.o.Catalog.Bundles[i]
		if b.Workflow.Version != ref.Version {
			return catalog.Bundle{}, false, fmt.Errorf("%w: %q version %q", ErrNoWorkflow, ref.ID, ref.Version)
		}
		return b, false, nil
	}
	b, err := h.registered(ref)
	if err == nil {
		// The operator's file may have changed since it was registered.
		err = h.checkRegistered(b)
	}
	return b, true, err
}
