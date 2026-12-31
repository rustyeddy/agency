package internal

import (
	"context"

	"github.com/rustyeddy/agency/engine/durable"
)

// drainWithCancellation steps the runner while it makes progress. If a step
// fails because ctx was cancelled, it still handles the queued events until an
// action is unfinished.
func drainWithCancellation[C any](ctx context.Context, runner *durable.Runner[C]) error {
	for {
		progressed, err := runner.Step(ctx)
		if err == nil && progressed {
			continue
		}
		if err == nil || ctx.Err() == nil {
			return err
		}
		// The result of an action that finished is handled all the same, which
		// calls no host.
		for s := runner.Status(); len(s.Actions) == 0 && len(s.Events) > 0; s = runner.Status() {
			if _, serr := runner.Step(context.WithoutCancel(ctx)); serr != nil {
				return serr
			}
		}
		return err
	}
}
