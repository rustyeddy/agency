package develop

// The paid fallback: what takes over a role whose plan has reached its quota,
// and the arithmetic that keeps its cost under the run's cap. See docs/develop.md.

import (
	"context"
	"errors"
	"fmt"
	"math"
)

// The models of the paid fallback: those of the plans, on OpenRouter.
const (
	PaidCoderModel    = "anthropic/claude-sonnet-5.6"
	PaidReviewerModel = "openai/gpt-6.2-sol"
)

const (
	// capCeiling is how far over MaxUSD what paid calls cost together may go.
	capCeiling = 1.1
	// moneySlack absorbs the noise of floating point sums, in dollars. It is far
	// below any price.
	moneySlack = 1e-9
)

// Quote is what a paid call says of its cost before it starts, in US dollars.
type Quote struct {
	Expected float64 // What the call is expected to cost.
	Least    float64 // The smallest hard maximum it can be given.
}

// Room is what a paid call may cost, in US dollars.
type Room struct {
	Left    float64 // What is left of the cap.
	Ceiling float64 // The hard maximum: 110% of the cap less what was spent.
}

// CheckKey fails if key is empty or cannot be sent as a bearer token, because a
// line break came along when it was copied, say. The error does not quote it.
func CheckKey(key string) error {
	if key == "" {
		return errors.New("the variable named for the OpenRouter key is empty or not set")
	}
	for _, c := range []byte(key) {
		if c <= ' ' || c > '~' {
			return errors.New("the OpenRouter key holds a space, a line break or another character that no key has")
		}
	}
	return nil
}

// PaidCoder is a Coder billed per use. Deliver calls it only when the plan of
// the Coder has reached its quota.
type PaidCoder interface {
	// QuoteCode says what a call would cost. It makes no model call.
	QuoteCode(ctx context.Context, task Task) (Quote, error)
	// CodePaid is as Coder.Code, and must never cost more than room.Ceiling.
	CodePaid(ctx context.Context, dir string, task Task, room Room) (Result, error)
}

// PaidReviewer is a Reviewer billed per use, as PaidCoder is a Coder.
type PaidReviewer interface {
	QuoteReview(ctx context.Context, in ReviewInput) (Quote, error)
	ReviewPaid(ctx context.Context, in ReviewInput, room Room) (ReviewResult, error)
}

// FakePaidCoder is a PaidCoder for tests: Price and QuoteErr are its quote, and
// Func is the call.
type FakePaidCoder struct {
	Price    Quote
	QuoteErr error
	Func     func(ctx context.Context, dir string, task Task, room Room) (Result, error)
}

// QuoteCode implements PaidCoder.
func (f FakePaidCoder) QuoteCode(context.Context, Task) (Quote, error) { return f.Price, f.QuoteErr }

// CodePaid implements PaidCoder.
func (f FakePaidCoder) CodePaid(ctx context.Context, dir string, task Task, room Room) (Result, error) {
	return f.Func(ctx, dir, task, room)
}

// FakePaidReviewer is a PaidReviewer for tests, as FakePaidCoder is.
type FakePaidReviewer struct {
	Price    Quote
	QuoteErr error
	Func     func(ctx context.Context, in ReviewInput, room Room) (ReviewResult, error)
}

// QuoteReview implements PaidReviewer.
func (f FakePaidReviewer) QuoteReview(context.Context, ReviewInput) (Quote, error) {
	return f.Price, f.QuoteErr
}

// ReviewPaid implements PaidReviewer.
func (f FakePaidReviewer) ReviewPaid(ctx context.Context, in ReviewInput, room Room) (ReviewResult, error) {
	return f.Func(ctx, in, room)
}

// afford returns the room a paid call of role quoted as q has, or an error
// wrapping errLimit if it must not be started.
func (d *delivery) afford(role string, q Quote) (Room, error) {
	limit := d.opts.MaxUSD
	used := d.tally.Totals()
	room := Room{Left: limit - used.SpentUSD, Ceiling: capCeiling*limit - used.SpentUSD}
	switch {
	case used.UnknownCost:
		return Room{}, fmt.Errorf("%w: a metered call is of unknown cost, so the dollar cap cannot be kept", errLimit)
	case !(q.Expected > 0 && q.Least > 0) || math.IsInf(q.Expected, 0) || math.IsInf(q.Least, 0):
		return Room{}, fmt.Errorf("%w: the paid %s cannot say what a call costs", errLimit, role)
	// Negated, so that what is not a number is refused.
	case !(q.Expected <= room.Left+moneySlack && q.Least <= room.Ceiling+moneySlack):
		return Room{}, fmt.Errorf("%w: a paid %s call is not started: it is expected to cost $%.4f with $%.4f left of the $%.4f cap, "+
			"and may cost $%.4f with $%.4f left under its 110%% ceiling; raise the cap",
			errLimit, role, q.Expected, max(room.Left, 0), limit, q.Least, max(room.Ceiling, 0))
	}
	return room, nil
}
