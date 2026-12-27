package delivery

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rustyeddy/agency/internal/repo"
)

// The time in these tests is that of synctest: nothing sleeps.
func TestWaitMerge(t *testing.T) {
	running := &repo.UnfinishedError{Err: errors.New("a is running")}
	queued := &repo.UnfinishedError{Err: errors.New("b is queued")}
	failed := errors.New("a failed")
	type reply struct {
		passed int
		err    error
	}
	for name, tc := range map[string]struct {
		replies []reply // The last one is given again and again.
		err     error   // What the error wraps; nil for none.
		text    string  // What the error says.
		passed  int
		took    time.Duration
		said    []string
	}{
		"passed at once":     {replies: []reply{{passed: 2}}, passed: 2},
		"failed at once":     {replies: []reply{{err: failed}}, err: failed},
		"passes later":       {replies: []reply{{err: running}, {err: running}, {err: queued}, {passed: 2}}, passed: 2, took: 3 * checkEvery, said: []string{"a is running", "b is queued"}},
		"fails later":        {replies: []reply{{err: running}, {err: failed}}, err: failed, took: checkEvery, said: []string{"a is running"}},
		"reported late":      {replies: []reply{{}, {err: running}, {passed: 1}}, passed: 1, took: 2 * checkEvery, said: []string{"no checks are reported yet", "a is running"}},
		"none ever reported": {replies: []reply{{}}, took: noChecksWait, said: []string{"no checks are reported yet"}},
		"never finished":     {replies: []reply{{err: running}}, err: running, text: "gave up after waiting 30m0s", took: CheckWait, said: []string{"a is running"}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start, n := time.Now(), 0
				var said []string
				m, err := waitMerge(t.Context(), func() (Merge, error) {
					r := tc.replies[min(n, len(tc.replies)-1)]
					n++
					return Merge{Passed: r.passed}, r.err
				}, func(why error) { said = append(said, why.Error()) })
				if !errors.Is(err, tc.err) || err != nil && !strings.Contains(err.Error(), tc.text) || m.Passed != tc.passed {
					t.Errorf("%d passed, %v", m.Passed, err)
				}
				if took := time.Since(start); took != tc.took || !slices.Equal(said, tc.said) {
					t.Errorf("took %s, said %q", took, said)
				}
			})
		})
	}
}

func TestWaitMergeStopped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		time.AfterFunc(time.Second, cancel)
		start := time.Now()
		_, err := waitMerge(ctx, func() (Merge, error) {
			return Merge{}, &repo.UnfinishedError{Err: errors.New("a is running")}
		}, func(error) {})
		if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "nothing was changed") || time.Since(start) != time.Second {
			t.Errorf("after %s: %v", time.Since(start), err)
		}
	})
}
