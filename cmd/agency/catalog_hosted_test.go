//go:build unix

package main

import (
	"context"
	"testing"
	"time"

	"github.com/rustyeddy/agency/internal/catalog"
	"github.com/rustyeddy/agency/internal/flowrun"
)

// `catalog resume` refuses a run of the workflow host.
func TestCatalogResumeOfAHostedRun(t *testing.T) {
	r := newRunRig(t, writeThenApprove, plainAnswer)
	c, err := catalog.Load(r.catalog)
	if err != nil {
		t.Fatal(err)
	}
	h, err := flowrun.OpenHost(context.Background(), flowrun.HostOptions{Catalog: c, Journal: r.journal})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = h.Close() }()
	w := h.Watch()
	defer w.Close()
	id, err := h.Start(context.Background(), "w", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for runs := h.Runs(); runs[0].Status != "waiting"; runs = h.Runs() {
		if _, err := w.Next(ctx); err != nil {
			t.Fatalf("%v: %+v", err, runs)
		}
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}

	stdout, _, err := r.resume(id)
	want := "run " + id + " belongs to the workflow host: it cannot be resumed here"
	if err == nil || err.Error() != want || stdout != "" || r.calls() != 1 {
		t.Errorf("%q, %v, %d calls", stdout, err, r.calls())
	}
}
