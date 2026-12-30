package github

import (
	"context"
	"errors"
	"testing"
)

func TestReadback(t *testing.T) {
	tests := []struct {
		name     string
		head     RemoteHead
		old, new string
		want     Readback
	}{
		{"old", RemoteHead{sha, sha}, sha, otherSHA, ReadbackOld},
		{"new", RemoteHead{otherSHA, otherSHA}, sha, otherSHA, ReadbackNew},
		{"split", RemoteHead{otherSHA, sha}, sha, otherSHA, ReadbackUnknown},
		{"zero", RemoteHead{}, "", "", ReadbackUnknown},
		{"empty old", RemoteHead{}, "", otherSHA, ReadbackUnknown},
		{"empty new", RemoteHead{}, sha, "", ReadbackUnknown},
		{"identical", RemoteHead{sha, sha}, sha, sha, ReadbackUnknown},
		{"short old", RemoteHead{"1111111", "1111111"}, "1111111", otherSHA, ReadbackUnknown},
		{"short new", RemoteHead{"2222222", "2222222"}, sha, "2222222", ReadbackUnknown},
	}
	for _, tt := range tests {
		if got := tt.head.Readback(tt.old, tt.new); got != tt.want {
			t.Errorf("%s: got %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestFastForwardRejects(t *testing.T) {
	calls := 0
	observe := func(context.Context) (RemoteHead, error) { calls++; return RemoteHead{}, nil }
	push := func(context.Context, string, string) error { calls++; return nil }
	tests := map[string]FastForward{
		"zero":        {},
		"nil observe": {Old: sha, New: otherSHA, Push: push},
		"nil push":    {Old: sha, New: otherSHA, Observe: observe},
		"empty pins":  {Observe: observe, Push: push},
		"empty old":   {New: otherSHA, Observe: observe, Push: push},
		"empty new":   {Old: sha, Observe: observe, Push: push},
		"identical":   {Old: sha, New: sha, Observe: observe, Push: push},
		"short old":   {Old: "1111111", New: otherSHA, Observe: observe, Push: push},
		"short new":   {Old: sha, New: "2222222", Observe: observe, Push: push},
		"not hex":     {Old: sha, New: "g" + otherSHA[1:], Observe: observe, Push: push},
	}
	for name, u := range tests {
		t.Run(name, func(t *testing.T) {
			calls = 0
			got, err := u.Apply(t.Context())
			if err == nil || got != (FastForwardResult{}) || calls != 0 {
				t.Errorf("%+v, %v, %d calls", got, err, calls)
			}
		})
	}
}

func TestFastForward(t *testing.T) {
	old, next := RemoteHead{sha, sha}, RemoteHead{otherSHA, otherSHA}
	lost := errors.New("lost")
	tests := []struct {
		name            string
		before, after   RemoteHead
		readErr         error // Of the read after the push.
		pushErr         error
		pushes          int
		pushed, failure bool
		unknown         bool
	}{
		{name: "pushed", before: old, after: next, pushes: 1, pushed: true},
		{name: "landed despite an error", before: old, after: next, pushErr: lost, pushes: 1},
		{name: "refused", before: old, after: old, pushErr: lost, pushes: 1, failure: true},
		{name: "pushed but reads old", before: old, after: old, pushes: 1, unknown: true},
		{name: "inconsistent after", before: old, after: RemoteHead{otherSHA, sha}, pushes: 1, unknown: true},
		{name: "unreadable after", before: old, readErr: lost, pushes: 1, unknown: true},
		{name: "already there", before: next},
		{name: "only the branch", before: RemoteHead{otherSHA, sha}, unknown: true},
		{name: "only the pull request", before: RemoteHead{sha, otherSHA}, failure: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reads, pushes := 0, 0
			got, err := FastForward{Old: sha, New: otherSHA,
				Observe: func(context.Context) (RemoteHead, error) {
					if reads++; reads == 1 {
						return tt.before, nil
					}
					return tt.after, tt.readErr
				},
				Push: func(_ context.Context, from, to string) error {
					if pushes++; from != sha || to != otherSHA {
						t.Errorf("pushed from %q to %q", from, to)
					}
					return tt.pushErr
				},
			}.Apply(t.Context())
			if pushes != tt.pushes || got.Pushed != tt.pushed || (got.Failure != nil) != tt.failure || (err != nil) != tt.unknown {
				t.Errorf("%+v, %v, %d pushes", got, err, pushes)
			}
		})
	}
}
