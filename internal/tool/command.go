// Package tool implements the tools an agent may call. Today that is the
// command tool: a declared executable run from an argument list, never a
// shell, with a timeout, bounded output and an explicit environment.
package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/rustyeddy/agency/internal/workflow"
)

// waitDelay bounds how long to wait for output pipes after the process ends
// or is killed, so a descendant that keeps them open cannot hang a run.
const waitDelay = 2 * time.Second

// Build prepares the command tools that agents of c use, for passing to
// workflow.New. It resolves each executable once, now: a bare name on the
// current PATH, a path as declared (already made absolute against the
// configuration file by workflow.Load). It snapshots the values of the
// environment variables each tool lists, using lookup (typically
// os.LookupEnv), and checks the working directory. It fails before any tool
// can run if something is missing.
func Build(c workflow.Config, lookup func(string) (string, bool)) (map[string]workflow.ToolFunc, error) {
	return BuildIn(c, lookup, nil)
}

// Repo is the target checkout for tools that declare in_repo: their working
// directory, the extra environment they run with (set by the operator's
// program, never by the model, and applied last), and the values of the
// placeholders in their fixed args ({base}, {head}, {pr}).
type Repo struct {
	Dir  string
	Env  []string
	Vars map[string]string
}

// BuildIn is Build with a target repository. A tool that declares in_repo
// needs repo and fails the build without it, before any model call. A tool
// that names a placeholder the run has no value for (a review tool in a run
// without a pull request) is built but refuses every call.
func BuildIn(c workflow.Config, lookup func(string) (string, bool), repo *Repo) (map[string]workflow.ToolFunc, error) {
	tools := map[string]workflow.ToolFunc{}
	for _, t := range c.Tools {
		if t.Command == nil || !slices.ContainsFunc(c.Agents, func(a workflow.Agent) bool { return slices.Contains(a.Tools, t.ID) }) {
			continue
		}
		spec, extra := t.Command, []string(nil)
		if spec.InRepo {
			if repo == nil {
				return nil, fmt.Errorf("tool %q runs in the target repository: pass --repo", t.ID)
			}
			s := *spec
			s.WorkDir, extra = repo.Dir, repo.Env
			var missing []string
			if s.Args, missing = substitute(s.Args, repo.Vars); len(missing) > 0 {
				tools[t.ID] = refuse(fmt.Sprintf("this run has no %s", strings.Join(missing, ", ")))
				continue
			}
			spec = &s
		}
		cmd, err := newCommand(spec, lookup, extra)
		if err != nil {
			return nil, fmt.Errorf("tool %q: %w", t.ID, err)
		}
		tools[t.ID] = cmd.run
	}
	return tools, nil
}

// substitute replaces {name} in args, and lists the names that have no value.
func substitute(args []string, vars map[string]string) (out, missing []string) {
	out = make([]string, len(args))
	for i, a := range args {
		out[i] = placeholderRE.ReplaceAllStringFunc(a, func(m string) string {
			v, ok := vars[m[1:len(m)-1]]
			if !ok || v == "" {
				missing = append(missing, m[1:len(m)-1])
			}
			return v
		})
	}
	return out, missing
}

var placeholderRE = regexp.MustCompile(`\{[a-z]+\}`)

func refuse(why string) workflow.ToolFunc {
	return func(context.Context, json.RawMessage) (json.RawMessage, error) {
		return nil, fmt.Errorf("%w: %s", workflow.ErrToolRefused, why)
	}
}

type command struct {
	spec    workflow.CommandSpec
	path    string
	env     []string
	timeout time.Duration
	limit   int
}

func newCommand(spec *workflow.CommandSpec, lookup func(string) (string, bool), extraEnv []string) (*command, error) {
	c := &command{spec: *spec, timeout: workflow.DefaultCommandTimeoutSeconds * time.Second, limit: workflow.DefaultMaxOutputBytes,
		env: []string{"LC_ALL=C"}}
	if spec.TimeoutSeconds > 0 {
		c.timeout = time.Duration(spec.TimeoutSeconds) * time.Second
	}
	if spec.MaxOutputBytes > 0 {
		c.limit = spec.MaxOutputBytes
	}
	var err error
	if c.path, err = exec.LookPath(spec.Executable); err != nil {
		return nil, fmt.Errorf("executable %q: %w", spec.Executable, err)
	}
	if !filepath.IsAbs(c.path) {
		return nil, fmt.Errorf("executable %q resolved to the relative path %q", spec.Executable, c.path)
	}
	if fi, err := os.Stat(spec.WorkDir); err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("workdir %q is not a directory", spec.WorkDir)
	}
	for _, n := range spec.Env {
		if v, ok := lookup(n); ok {
			c.env = append(c.env, n+"="+v)
		}
	}
	c.env = append(c.env, extraEnv...) // Last, so these win over a listed variable.
	return c, nil
}

// capture keeps the first limit bytes written and counts the rest. It never
// fails or blocks a writer, so a chatty process cannot fill memory or stall.
type capture struct {
	limit int
	buf   []byte
	total int64
}

func (w *capture) Write(p []byte) (int, error) {
	w.total += int64(len(p))
	if room := w.limit - len(w.buf); room > 0 {
		w.buf = append(w.buf, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

// run executes the command. It returns the JSON CommandResult for every
// outcome that ran a process, together with an error when the command failed
// (nonzero exit, timeout, stray process); argument errors wrap
// workflow.ErrToolRefused and return no output.
func (c *command) run(ctx context.Context, input json.RawMessage) (json.RawMessage, error) {
	argv, err := c.spec.Argv(input)
	if err != nil {
		return nil, err
	}
	tctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	cmd := exec.CommandContext(tctx, c.path, argv...)
	cmd.Dir, cmd.Env, cmd.WaitDelay = c.spec.WorkDir, slices.Clone(c.env), waitDelay
	// Stdin stays nil: the command reads an empty input.
	stdout, stderr := &capture{limit: c.limit}, &capture{limit: c.limit}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	isolate(cmd)
	runErr := cmd.Run()
	killGroup(cmd) // Nothing the command started outlives the call, however it ended.
	res := workflow.CommandResult{ExitCode: -1, Stdout: string(stdout.buf), Stderr: string(stderr.buf),
		StdoutBytes: stdout.total, StderrBytes: stderr.total,
		StdoutTruncated: stdout.total > int64(len(stdout.buf)), StderrTruncated: stderr.total > int64(len(stderr.buf))}
	if cmd.ProcessState != nil {
		res.ExitCode = cmd.ProcessState.ExitCode()
	}
	var failure error
	switch {
	case ctx.Err() != nil:
		failure = ctx.Err() // Cancellation ends the run; the caller decides.
	case tctx.Err() != nil:
		res.TimedOut = true
		failure = fmt.Errorf("command timed out after %s and was killed", c.timeout)
	case errors.Is(runErr, exec.ErrWaitDelay):
		failure = errors.New("command left a process holding its output open; killed")
	case runErr != nil && cmd.ProcessState == nil:
		return nil, fmt.Errorf("start command: %w", runErr) // Never ran.
	case runErr != nil:
		failure = fmt.Errorf("command exited with status %d", res.ExitCode)
	}
	out, err := json.Marshal(res)
	if err != nil {
		return nil, err
	}
	return out, failure
}
