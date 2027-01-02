//go:build unix

package repo

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// countingGH puts a fake gh first on PATH that notes each call and then runs
// body, in which $n is the number of the call. It returns the count of calls.
func countingGH(t *testing.T, body string) (*Repo, func() int) {
	t.Helper()
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	write(t, filepath.Join(bin, "gh"), "#!/bin/sh\necho x >> '"+calls+"'\nn=$(($(wc -l < '"+calls+"')))\n"+body+"\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return &Repo{Root: t.TempDir()}, func() int {
		data, err := os.ReadFile(calls)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Error(err)
		}
		return strings.Count(string(data), "\n")
	}
}

func shortReads(t *testing.T, limit time.Duration) {
	t.Helper()
	was := githubReadTimeout
	githubReadTimeout = limit
	t.Cleanup(func() { githubReadTimeout = was })
}

// A hang is a child of the script, which holds the output after gh is killed.
const (
	hangOnce = `if [ "$n" -eq 1 ]; then sleep 20; echo late; exit 1; fi`
	hang     = "sleep 20\necho late"
)

func TestReadGitHubHangsOnce(t *testing.T) {
	shortReads(t, 2*time.Second)
	r, calls := countingGH(t, hangOnce+"\necho '{\"private\":true}'")
	var got struct{ Private bool }
	if err := r.ReadGitHub(context.Background(), "repos/a/b", &got); err != nil || !got.Private || calls() != 2 {
		t.Fatalf("%+v after %d calls: %v", got, calls(), err)
	}
}

func TestPassedChecksFirstReadHangs(t *testing.T) {
	shortReads(t, 2*time.Second)
	r, calls := countingGH(t, hangOnce+`
case "$4" in
*/check-runs\?*) echo '{"total_count":1,"check_runs":[{"name":"a","status":"completed","conclusion":"success"}]}' ;;
*) echo '{"state":"pending","total_count":0,"statuses":[]}' ;;
esac`)
	n, err := r.PassedChecks(context.Background(), "a/b", strings.Repeat("a", 40))
	if err != nil || n != 1 || calls() != 3 {
		t.Fatalf("%d checks after %d calls: %v", n, calls(), err)
	}
}

func TestReadGitHubAlwaysHangs(t *testing.T) {
	shortReads(t, 500*time.Millisecond)
	r, calls := countingGH(t, hang)
	start := time.Now()
	var got any
	err := r.ReadGitHub(context.Background(), "repos/a/b", &got)
	if err == nil || err.Error() != "read repos/a/b from GitHub: no answer within 500ms, tried twice" {
		t.Errorf("%v", err)
	}
	if calls() != 2 || time.Since(start) >= 15*time.Second {
		t.Errorf("%d calls in %s", calls(), time.Since(start))
	}
}

func TestReadGitHubFinalFailures(t *testing.T) {
	for name, c := range map[string]struct{ body, want string }{
		"message":      {`echo "gh: Not Found (HTTP 404)" >&2; exit 1`, "HTTP 404"},
		"invalid JSON": {`echo nonsense`, "invalid character"},
	} {
		t.Run(name, func(t *testing.T) {
			r, calls := countingGH(t, c.body)
			var got any
			err := r.ReadGitHub(context.Background(), "repos/a/b", &got)
			if err == nil || !strings.Contains(err.Error(), c.want) || calls() != 1 {
				t.Fatalf("%d calls: %v", calls(), err)
			}
		})
	}
}

// gh fails by itself, and the limit of the try passes only while its output,
// which a child holds, is still waited for.
func TestReadGitHubFailureOutlivesLimit(t *testing.T) {
	shortReads(t, time.Second)
	r, calls := countingGH(t, `sleep 20 &
echo "gh: Forbidden (HTTP 403)" >&2
exit 1`)
	var got any
	err := r.ReadGitHub(context.Background(), "repos/a/b", &got)
	if err == nil || !strings.Contains(err.Error(), "HTTP 403") || calls() != 1 {
		t.Fatalf("%d calls: %v", calls(), err)
	}
}

func TestReadGitHubCallerEnds(t *testing.T) {
	t.Run("cancel", func(t *testing.T) {
		r, calls := countingGH(t, hang)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan struct{})
		defer close(done)
		go func() { // Once the first try has started.
			for calls() == 0 {
				select {
				case <-done:
					return
				case <-time.After(10 * time.Millisecond):
				}
			}
			cancel()
		}()
		var got any
		err := r.ReadGitHub(ctx, "repos/a/b", &got)
		if !errors.Is(err, context.Canceled) || calls() != 1 {
			t.Fatalf("%d calls: %v", calls(), err)
		}
	})
	t.Run("deadline", func(t *testing.T) {
		r, calls := countingGH(t, hang)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		var got any
		err := r.ReadGitHub(ctx, "repos/a/b", &got)
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "the time limit of the whole operation was reached") || calls() != 1 {
			t.Fatalf("%d calls: %v", calls(), err)
		}
	})
}

// A write is made once, whatever the limit of a read.
func TestWritesAreNotRetried(t *testing.T) {
	shortReads(t, 100*time.Millisecond)
	for name, write := range map[string]func(context.Context, *Repo) error{
		"CreateDraft": func(ctx context.Context, r *Repo) error {
			_, err := r.CreateDraft(ctx, "a/b", "main", "agency/x", "title", "body")
			return err
		},
		"MarkReady": func(ctx context.Context, r *Repo) error { return r.MarkReady(ctx, "a/b", 1) },
		"MergePull": func(ctx context.Context, r *Repo) error {
			return r.MergePull(ctx, "a/b", 1, "merge", strings.Repeat("a", 40))
		},
		"PostComment": func(ctx context.Context, r *Repo) error {
			_, err := r.PostComment(ctx, "a/b", 1, "body")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, calls := countingGH(t, "exec sleep 20") // A write has no WaitDelay.
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := write(ctx, r); err == nil || ctx.Err() == nil || calls() != 1 {
				t.Fatalf("%d calls: %v", calls(), err)
			}
		})
	}
}
