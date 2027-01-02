package main

// `catalog run`, `resume` and `runs`: the questions of approvals, and the
// progress and result of a run. Text of models and of workflow authors is escaped
// before it is written.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/rustyeddy/agency/internal/catalog"
	"github.com/rustyeddy/agency/internal/content"
	"github.com/rustyeddy/agency/internal/flowrun"
	"github.com/rustyeddy/agency/internal/model"
	"github.com/rustyeddy/agency/internal/target"
	"github.com/rustyeddy/agency/internal/workflow"
)

const (
	maxInputBytes = content.MaxBytes
	// approvalTries is how many empty or unknown replies leave an approval
	// unanswered.
	approvalTries = 3
)

func newCatalogRunCommand(stdout, stderr io.Writer, load func() (catalog.Catalog, string, error), asJSON *bool) *cobra.Command {
	var journalDir, input, inputFile, shortcut string
	var limits limitFlags
	cmd := &cobra.Command{
		Use:   "run WORKFLOW",
		Short: "Run a workflow of agents and approvals (calls the configured models)",
		Long: "Run a workflow of the catalog from start to end in this process, and journal every step.\n\n" +
			"It calls the configured models, which can cost money. An approval step is asked in the\n" +
			"terminal. Progress and questions go to standard error, the result to standard output.\n" +
			"See docs/catalog.md.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if journalDir == "" {
				return errors.New("--journal is required")
			}
			o := flowrun.Options{Workflow: args[0], Journal: journalDir}
			var err error
			given := cmd.Flags().Changed
			if given("input") && given("input-file") {
				return errors.New("--input and --input-file are exclusive")
			}
			if given("input") || given("input-file") {
				if given("input-file") {
					if input, err = readInput(inputFile); err != nil {
						return err
					}
				}
				if o.Input, err = json.Marshal(input); err != nil {
					return err
				}
			}
			if err := limits.check(cmd); err != nil {
				return err
			}
			if o.Catalog, err = loadForRun(stderr, load); err != nil {
				return err
			}
			limits.apply(cmd, &o.Catalog.Operator.Limits)
			if given("repo") {
				m, err := target.LoadMap()
				if err != nil {
					return err
				}
				r, err := m.Lookup(shortcut)
				if err != nil {
					return err
				}
				o.Checkout, o.GitHub = r.Checkout, r.GitHub
			}
			return carryOutRun(cmd.Context(), stdout, stderr, journalDir, *asJSON, needsTerminal(o.Catalog, o.Workflow), o, flowrun.Run)
		},
	}
	cmd.Flags().StringVar(&journalDir, "journal", "", "journal directory the run is recorded in (required)")
	cmd.Flags().StringVar(&input, "input", "", "the workflow's input")
	cmd.Flags().StringVar(&inputFile, "input-file", "", "read the workflow's input from this file (UTF-8, at most 10 MiB)")
	cmd.Flags().StringVar(&shortcut, "repo", "", "shortcut of a mapped repository the agents work on; read-only")
	limits.register(cmd)
	return cmd
}

func newCatalogResumeCommand(stdout, stderr io.Writer, load func() (catalog.Catalog, string, error), asJSON *bool) *cobra.Command {
	var journalDir string
	var limits limitFlags
	cmd := &cobra.Command{
		Use:   "resume RUN",
		Short: "Carry on with an interrupted run (calls the configured models)",
		Long: "Carry on with a run that was interrupted, failed or reached a limit. Finished steps\n" +
			"are not repeated, and decisions already made are not asked for again.\n\n" +
			"It calls the configured models, which can cost money. The limits hold for the whole\n" +
			"run. See docs/catalog.md.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if journalDir == "" {
				return errors.New("--journal is required")
			}
			if err := limits.check(cmd); err != nil {
				return err
			}
			o := flowrun.Options{Journal: journalDir}
			var err error
			if o.Catalog, err = loadForRun(stderr, load); err != nil {
				return err
			}
			limits.apply(cmd, &o.Catalog.Operator.Limits)
			saved, err := flowrun.Load(journalDir, args[0])
			if err != nil {
				return err
			}
			// A finished run is refused by Resume, and that is the first thing to say.
			finished := saved.Status == "finished"
			if saved.GitHub != "" && !finished {
				m, err := target.LoadMap()
				if err != nil {
					return err
				}
				r, err := m.LookupGitHub(saved.GitHub)
				if err != nil {
					return err
				}
				o.Checkout, o.GitHub = r.Checkout, r.GitHub
			}
			o.Workflow = saved.Workflow
			resume := func(ctx context.Context, o flowrun.Options) (flowrun.Result, error) {
				return flowrun.Resume(ctx, saved.RunID, o)
			}
			return carryOutRun(cmd.Context(), stdout, stderr, journalDir, *asJSON, saved.NeedsApproval && !finished, o, resume)
		},
	}
	cmd.Flags().StringVar(&journalDir, "journal", "", "journal directory the run is recorded in (required)")
	limits.register(cmd)
	return cmd
}

func newCatalogRunsCommand(output func(any, func(*strings.Builder) error) error) *cobra.Command {
	var journalDir string
	cmd := &cobra.Command{
		Use:   "runs",
		Short: "List the runs of a journal",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			if journalDir == "" {
				return errors.New("--journal is required")
			}
			all, err := flowrun.List(journalDir)
			if err != nil {
				return err
			}
			return output(all, func(b *strings.Builder) error {
				rows := [][]string{{"RUN", "WORKFLOW", "VERSION", "STATUS", "STATE", "STARTED"}}
				for _, r := range all {
					state := r.State
					if state == "" {
						state = "-"
					}
					rows = append(rows, []string{escaped(r.RunID), escaped(r.Workflow), escaped(r.Version),
						escaped(r.Status), escaped(state), r.StartedAt.UTC().Format(time.RFC3339)})
				}
				return writeRows(b, rows)
			})
		},
	}
	cmd.Flags().StringVar(&journalDir, "journal", "", "journal directory to list the runs of (required)")
	return cmd
}

// limitFlags are the flags that replace a limit of the catalog file.
type limitFlags struct {
	maxCalls, maxTokens int
	maxCost             float64
}

func (f *limitFlags) register(cmd *cobra.Command) {
	cmd.Flags().IntVar(&f.maxCalls, "max-calls", 0, "model calls allowed in this run; replaces the catalog file's limit")
	cmd.Flags().IntVar(&f.maxTokens, "max-tokens", 0, "tokens allowed in this run; replaces the catalog file's limit")
	cmd.Flags().Float64Var(&f.maxCost, "max-cost", 0, "US dollars allowed in this run, for metered calls only; replaces the catalog file's limit")
}

func (f *limitFlags) check(cmd *cobra.Command) error {
	given := cmd.Flags().Changed
	switch {
	case given("max-calls") && f.maxCalls <= 0:
		return errors.New("--max-calls must be positive")
	case given("max-tokens") && f.maxTokens <= 0:
		return errors.New("--max-tokens must be positive")
	// NaN is not greater than zero either.
	case given("max-cost") && (!(f.maxCost > 0) || math.IsInf(f.maxCost, 0)):
		return errors.New("--max-cost must be a positive amount")
	}
	return nil
}

// apply replaces the limits given, for this run only: the catalog's file is not
// written.
func (f *limitFlags) apply(cmd *cobra.Command, l *workflow.Limits) {
	given := cmd.Flags().Changed
	if given("max-calls") {
		l.MaxCallsPerRun = f.maxCalls
	}
	if given("max-tokens") {
		l.MaxTokensPerRun = f.maxTokens
	}
	if given("max-cost") {
		l.MaxCostUSDPerRun = f.maxCost
	}
}

// loadForRun loads the catalog and says which, so that a run on the wrong one is
// noticed.
func loadForRun(stderr io.Writer, load func() (catalog.Catalog, string, error)) (catalog.Catalog, error) {
	c, path, err := load()
	if err != nil {
		return c, err
	}
	_, _ = fmt.Fprintf(stderr, "catalog %s\n", escaped(path))
	return c, nil
}

// carryOutRun runs or resumes: it asks the approvals, shows the progress and
// prints the result. approval says that the workflow has a step to ask.
func carryOutRun(ctx context.Context, stdout, stderr io.Writer, journalDir string, asJSON, approval bool,
	o flowrun.Options, run func(context.Context, flowrun.Options) (flowrun.Result, error)) error {
	if approval {
		in, ok := terminal(stderr)
		if !ok {
			return fmt.Errorf("workflow %q has an approval step: standard input and standard error must be a terminal", o.Workflow)
		}
		o.Approve = func(ctx context.Context, a flowrun.Approval) (flowrun.Decision, error) {
			return askApproval(ctx, in, stderr, a)
		}
	}
	progress := &stepPrinter{w: stderr, interval: progressInterval}
	defer progress.stop()
	o.Progress = progress.event

	res, runErr := run(ctx, o)
	progress.stop()
	if res.RunID == "" {
		return runErr
	}
	var err error
	if asJSON {
		err = printJSON(stdout, res)
	} else {
		_, err = io.WriteString(stdout, resultText(res, journalDir))
	}
	return errors.Join(runErr, err)
}

func readInput(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("--input-file: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxInputBytes+1))
	switch {
	case err != nil:
		return "", fmt.Errorf("--input-file: %w", err)
	case len(data) > maxInputBytes:
		return "", fmt.Errorf("--input-file %s: larger than %d MiB", path, maxInputBytes>>20)
	case !utf8.Valid(data):
		return "", fmt.Errorf("--input-file %s: not valid UTF-8", path)
	}
	return string(data), nil
}

// needsTerminal reports whether the workflow has an approval step to ask. An
// unknown workflow and one with a worker step need none: the run refuses them,
// and says why.
func needsTerminal(c catalog.Catalog, id string) bool {
	approval := false
	for _, b := range c.Bundles {
		if b.Workflow.ID != id {
			continue
		}
		for _, s := range b.Workflow.States {
			if s.Do == nil {
				continue
			}
			if s.Do.Worker != "" {
				return false
			}
			approval = approval || s.Do.Approval != ""
		}
	}
	return approval
}

// askApproval shows what there is to approve and asks for an outcome, which
// must be typed in full, and a reason. There is no default.
func askApproval(ctx context.Context, in io.Reader, out io.Writer, a flowrun.Approval) (flowrun.Decision, error) {
	var none flowrun.Decision
	var b strings.Builder
	fmt.Fprintf(&b, "\nApproval: %s\n", escaped(a.Name))
	writeOutputs(&b, a.Outputs)
	b.WriteString("\n")
	if _, err := io.WriteString(out, b.String()); err != nil {
		return none, err
	}
	question := fmt.Sprintf("Outcome (%s): ", escaped(strings.Join(a.Outcomes, ", ")))
	for range approvalTries {
		reply, err := ask(ctx, in, out, question)
		if err != nil {
			return none, err
		}
		outcome := strings.TrimSpace(reply)
		if !slices.Contains(a.Outcomes, outcome) {
			continue
		}
		reason, err := ask(ctx, in, out, "Reason (optional): ")
		if err != nil {
			return none, err
		}
		return flowrun.Decision{Outcome: outcome, Reason: strings.TrimSpace(reason)}, nil
	}
	return none, flowrun.ErrNotAnswered
}

// writeOutputs writes each step's output with its state, outcome, reason and
// content. An approval's output has no content.
func writeOutputs(b *strings.Builder, outputs map[string]json.RawMessage) {
	for _, state := range slices.Sorted(maps.Keys(outputs)) {
		fmt.Fprintf(b, "\nState: %s\n", escaped(state))
		var a model.Answer
		if err := json.Unmarshal(outputs[state], &a); err != nil {
			writeText(b, "Content", string(outputs[state]))
			continue
		}
		fmt.Fprintf(b, "Outcome: %s\n", escaped(a.Outcome))
		writeText(b, "Reason", a.Reason)
		writeText(b, "Content", a.Output)
	}
}

func resultText(r flowrun.Result, journalDir string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Run: %s\n", escaped(r.RunID))
	fmt.Fprintf(&b, "Workflow: %s (version %s)\n", escaped(r.Workflow), escaped(r.Version))
	fmt.Fprintf(&b, "Status: %s\n", escaped(r.Status))
	fmt.Fprintf(&b, "Final state: %s\n", escaped(r.FinalState))
	fmt.Fprintf(&b, "Steps: %d\n", r.Steps)
	if r.Error != "" {
		writeText(&b, "Error", r.Error)
	}
	writeOutputs(&b, r.Outputs)
	fmt.Fprintf(&b, "\nCost: agency metrics --journal %s --run %s --by step\n", shellWord(escaped(journalDir)), escaped(r.RunID))
	if r.Status != "finished" {
		fmt.Fprintf(&b, "Resume: agency catalog resume %s --journal %s\n", escaped(r.RunID), shellWord(escaped(journalDir)))
	}
	return b.String()
}

// shellWord quotes s if a shell would not take it as one word.
func shellWord(s string) string {
	plain := func(c rune) bool {
		return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("/._-+", c)
	}
	if s != "" && strings.IndexFunc(s, func(c rune) bool { return !plain(c) }) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// stepPrinter writes the progress of a run. While an agent works it says every
// interval that it still runs. Write errors are ignored.
type stepPrinter struct {
	w        io.Writer
	interval time.Duration

	quit, done chan struct{} // Of the ticker; nil while there is none.
	mu         sync.Mutex    // Guards writes to w.
}

func (p *stepPrinter) printf(format string, args ...any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, _ = fmt.Fprintf(p.w, format, args...)
}

// event is called from one goroutine.
func (p *stepPrinter) event(e flowrun.Event) {
	switch e := e.(type) {
	case flowrun.RunStarted:
		cost := "no cost limit"
		if v := e.Limits.MaxCostUSDPerRun; v > 0 {
			cost = "$" + strconv.FormatFloat(v, 'f', -1, 64) + " of metered calls"
		}
		p.printf("run %s\nlimits: %d calls, %d tokens, %d tool calls, %s\n", escaped(e.RunID),
			e.Limits.MaxCallsPerRun, e.Limits.MaxTokensPerRun, e.Limits.MaxToolCallsPerRun, cost)
	case flowrun.StepStarted:
		if e.Role == "" {
			p.printf("step %d: %s: waiting for you\n", e.Step, escaped(e.State))
			return
		}
		p.printf("step %d: %s: agent %s (%s / %s)\n", e.Step, escaped(e.State), escaped(e.Name), escaped(e.Provider), escaped(e.Model))
		p.start(e)
	case flowrun.StepEnded:
		p.stop()
		result := e.Outcome
		if e.Failed {
			result = "failed"
		}
		p.printf("step %d: %s: %s (%s)\n", e.Step, escaped(e.State), escaped(result), elapsed(e.Elapsed))
	}
}

func (p *stepPrinter) start(e flowrun.StepStarted) {
	p.quit, p.done = make(chan struct{}), make(chan struct{})
	go func(quit <-chan struct{}, done chan<- struct{}, began time.Time) {
		defer close(done)
		ticker := time.NewTicker(p.interval)
		defer ticker.Stop()
		for {
			select {
			case <-quit:
				return
			case <-ticker.C:
				p.printf("step %d: %s: still running (%s)\n", e.Step, escaped(e.State), elapsed(time.Since(began)))
			}
		}
	}(p.quit, p.done, time.Now())
}

// stop ends the ticker, if there is one, and waits for it.
func (p *stepPrinter) stop() {
	if p.quit == nil {
		return
	}
	close(p.quit)
	<-p.done
	p.quit, p.done = nil, nil
}
