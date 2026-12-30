//go:build unix

package develop

import (
	"context"
	"testing"
)

func TestValidationStateMustBeRecorded(t *testing.T) {
	f := newFlow(t)
	opts := f.options(t, f.journal)
	opts.Validate = func(context.Context, Validation) (ValidationState, error) {
		return ValidationApproved, nil
	}
	report, err, _ := f.deliver(t, context.Background(), opts)
	if err == nil || report.Outcome != OutcomeStopped || report.Commit != "" || len(f.reviewed) != 0 {
		t.Fatalf("%s, commit %q, %d reviews: %v", report.Outcome, report.Commit, len(f.reviewed), err)
	}
}

func TestReviewNeedsPassingChecks(t *testing.T) {
	for name, checkFirst := range map[string]bool{"before the checks": false, "after a failed check": true} {
		t.Run(name, func(t *testing.T) {
			f := newFlow(t)
			opts := f.options(t, f.journal)
			opts.Validate = func(ctx context.Context, v Validation) (ValidationState, error) {
				if checkFirst { // The first round's check fails.
					if _, err := v.Check(ctx); err != nil {
						return "", err
					}
				}
				if _, err := v.Review(ctx); err == nil {
					t.Error("reviewed")
				}
				// The refusal is not to be got past.
				return ValidationApproved, nil
			}
			report, err, _ := f.deliver(t, context.Background(), opts)
			if err == nil || report.Outcome != OutcomeStopped || len(f.reviewed) != 0 || len(report.Calls) != 1 {
				t.Fatalf("%s, %d reviews, %d calls: %v", report.Outcome, len(f.reviewed), len(report.Calls), err)
			}
		})
	}
}
