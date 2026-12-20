// Package proc runs external programs for agency: from an argument list, never
// a shell, with an explicit environment, bounded output and a process group
// that dies with the call. Command tools and the CLI model providers share it.
package proc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// WaitDelay bounds how long to wait for output pipes after the process ends
// or is killed, so a descendant that keeps them open cannot hang a run.
const WaitDelay = 2 * time.Second

// Capture keeps the first Limit bytes written and counts the rest. It never
// fails or blocks a writer, so a chatty process cannot fill memory or stall.
type Capture struct {
	Limit int
	Buf   []byte
	Total int64
}

func (w *Capture) Write(p []byte) (int, error) {
	w.Total += int64(len(p))
	if room := w.Limit - len(w.Buf); room > 0 {
		w.Buf = append(w.Buf, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

// Truncated reports whether output was dropped.
func (w *Capture) Truncated() bool { return w.Total > int64(len(w.Buf)) }

// LookPath finds name in the directories of the PATH value path, which must
// resolve to an absolute file. A name with a slash is used as given.
func LookPath(name, path string) (string, error) {
	if strings.ContainsRune(name, filepath.Separator) {
		return abs(name)
	}
	for _, dir := range filepath.SplitList(path) {
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		if p, err := abs(filepath.Join(dir, name)); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("executable %q not found in PATH", name)
}

func abs(p string) (string, error) {
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("executable %q is not an absolute path", p)
	}
	fi, err := os.Stat(p)
	if err != nil || fi.IsDir() || fi.Mode()&0o111 == 0 {
		return "", fmt.Errorf("executable %q is not an executable file", p)
	}
	return p, nil
}

// Env builds a minimal environment: only the listed variables that getenv
// reports as set. Everything else, credentials included, is dropped.
func Env(getenv func(string) string, names []string) []string {
	env := []string{} // Never nil: a nil Env would make a child inherit everything.
	for _, n := range names {
		if v := getenv(n); v != "" {
			env = append(env, n+"="+v)
		}
	}
	return env
}

// Spec is one program run.
type Spec struct {
	Path    string
	Args    []string
	Dir     string
	Env     []string
	Stdin   string        // Written then closed; empty means an immediately closed input.
	Limit   int           // Bytes kept of each output stream.
	Timeout time.Duration // Zero means the caller's context alone.
}

// Result is what a run produced.
type Result struct {
	Stdout, Stderr  []byte
	StdoutTruncated bool
	ExitCode        int // -1 if it never exited normally.
	TimedOut        bool
}

// ErrTimeout is wrapped by the error of a run that outlived Spec.Timeout.
var ErrTimeout = errors.New("command timed out")

// Run executes spec and waits. The error is nil only for exit status 0 with
// output inside the limit and nothing left holding the pipes. Whatever ended
// the run, nothing it started outlives the call.
func Run(ctx context.Context, s Spec) (Result, error) {
	rctx := ctx
	if s.Timeout > 0 {
		var cancel context.CancelFunc
		rctx, cancel = context.WithTimeout(ctx, s.Timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(rctx, s.Path, s.Args...)
	cmd.Dir, cmd.Env, cmd.WaitDelay = s.Dir, append([]string{}, s.Env...), WaitDelay // Non-nil even when empty.
	cmd.Stdin = strings.NewReader(s.Stdin)
	if s.Stdin == "" {
		cmd.Stdin = bytes.NewReader(nil)
	}
	stdout, stderr := &Capture{Limit: s.Limit}, &Capture{Limit: s.Limit}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	Isolate(cmd)
	runErr := cmd.Run()
	KillGroup(cmd)
	res := Result{Stdout: stdout.Buf, Stderr: stderr.Buf, StdoutTruncated: stdout.Truncated(), ExitCode: -1}
	if cmd.ProcessState != nil {
		res.ExitCode = cmd.ProcessState.ExitCode()
	}
	switch {
	case ctx.Err() != nil:
		return res, ctx.Err()
	case rctx.Err() != nil:
		res.TimedOut = true
		return res, fmt.Errorf("%w after %s and was killed", ErrTimeout, s.Timeout)
	case errors.Is(runErr, exec.ErrWaitDelay):
		return res, errors.New("command left a process holding its output open; killed")
	case runErr != nil && cmd.ProcessState == nil:
		return res, fmt.Errorf("start command: %w", runErr)
	case runErr != nil:
		return res, fmt.Errorf("command exited with status %d", res.ExitCode)
	case res.StdoutTruncated:
		return res, fmt.Errorf("output exceeded %d bytes", s.Limit)
	}
	return res, nil
}
