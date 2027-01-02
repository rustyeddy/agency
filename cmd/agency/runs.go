package main

// `runs`: the operator's commands for a server of `serve --execute` on this
// computer. What comes from the server is escaped before it is written.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/flowrun"
	"github.com/rustyeddy/agency/internal/transport"
)

// fromServer is an error with what the server said escaped.
func fromServer(err error) error {
	if err == nil {
		return nil
	}
	return errors.New(escaped(err.Error()))
}

func newRunsCommand(stdout, stderr io.Writer) *cobra.Command {
	var server string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "runs",
		Short: "See and decide the runs of a server of serve --execute",
		Long: "See and decide the runs of `agency serve --execute` on this computer, with the operator's\n" +
			"token. See docs/architecture.md.",
	}
	cmd.PersistentFlags().StringVar(&server, "server", "127.0.0.1:8090", "address of the server, on this computer")
	client := func() (*transport.Client, error) {
		// StatePath makes nothing.
		dir, err := develop.StatePath("serve")
		if err != nil {
			return nil, err
		}
		return transport.NewClient(server, dir)
	}
	// view is a client and the run of an ID.
	view := func(ctx context.Context, id string) (*transport.Client, transport.RunView, error) {
		var none transport.RunView
		if id == "" {
			return nil, none, errors.New("the run ID is empty")
		}
		c, err := client()
		if err != nil {
			return nil, none, err
		}
		run, err := c.Run(ctx, id)
		return c, run, fromServer(err)
	}
	done := func(format string, args ...any) error {
		_, err := fmt.Fprintf(stdout, format, args...)
		return err
	}

	list := &cobra.Command{
		Use:   "list",
		Short: "List the runs",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := client()
			if err != nil {
				return err
			}
			runs, err := c.Runs(cmd.Context())
			if err != nil {
				return fromServer(err)
			}
			if asJSON {
				return printJSON(stdout, runs)
			}
			return writeRows(stdout, runRows(runs))
		},
	}
	show := &cobra.Command{
		Use:   "show RUN",
		Short: "Show a run with its content",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			_, run, err := view(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(stdout, run)
			}
			_, err = io.WriteString(stdout, runText(run))
			return err
		},
	}
	for _, c := range []*cobra.Command{list, show} {
		c.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	}

	var step uint64
	var outcome, reason, outputFile string

	decide := &cobra.Command{
		Use:   "decide RUN",
		Short: "Decide the approval a run waits for",
		Long: "Decide the approval a run waits for. In a terminal it shows the outputs and asks,\n" +
			"and --outcome is refused. Otherwise --step and --outcome are both required, so that\n" +
			"nothing is decided that was not looked at. What follows can call real models, which\n" +
			"can cost money.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			given := cmd.Flags().Changed
			in, ok := terminal(stderr)
			direct := !ok
			switch {
			case ok && given("outcome"):
				return errors.New("--outcome is not accepted in a terminal: the outputs are shown and you are asked")
			case direct && !(given("step") && given("outcome")):
				return errors.New("--step and --outcome are both required outside a terminal")
			}
			id := args[0]
			d := flowrun.Decision{Outcome: outcome, Reason: reason}
			var c *transport.Client
			var err error
			at := step
			if direct {
				if c, err = client(); err != nil {
					return err
				}
			} else {
				var run transport.RunView
				if c, run, err = view(cmd.Context(), id); err != nil {
					return err
				}
				a := run.Approval
				if a == nil {
					return fmt.Errorf("run %s waits for no approval", escaped(id))
				}
				if given("step") && step != a.Step {
					return fmt.Errorf("run %s waits for the approval of step %d, not %d", escaped(id), a.Step, step)
				}
				at = a.Step
				d, err = askApproval(cmd.Context(), in, stderr, flowrun.Approval{Name: a.Name, State: a.State,
					Step: a.Step, Outcomes: a.Outcomes, Outputs: run.Outputs})
				if err != nil {
					return err
				}
				if d.Reason == "" {
					d.Reason = reason
				}
			}
			if err := c.Decide(cmd.Context(), id, at, d); err != nil {
				return fromServer(err)
			}
			return done("Decided run %s, step %d: %s\n", escaped(id), at, escaped(d.Outcome))
		},
	}
	decide.Flags().Var(stepFlag{&step}, "step", "number of the step of the approval")
	decide.Flags().StringVar(&outcome, "outcome", "", "the decision")
	decide.Flags().StringVar(&reason, "reason", "", "why")

	// lost is the run of an ID with the number of its lost step, and the user.
	lost := func(cmd *cobra.Command, id string) (c *transport.Client, at uint64, by string, err error) {
		if strings.TrimSpace(reason) == "" {
			return nil, 0, "", errors.New("--reason is required")
		}
		c, run, err := view(cmd.Context(), id)
		if err != nil {
			return nil, 0, "", err
		}
		w := run.Work
		if w == nil || !w.Lost {
			return nil, 0, "", fmt.Errorf("run %s has no lost step", escaped(id))
		}
		if cmd.Flags().Changed("step") && step != w.Step {
			return nil, 0, "", fmt.Errorf("the lost step of run %s is %d, not %d", escaped(id), w.Step, step)
		}
		u, err := user.Current()
		if err != nil {
			return nil, 0, "", fmt.Errorf("find your user name: %w", err)
		}
		return c, w.Step, u.Username, nil
	}

	settle := &cobra.Command{
		Use:   "settle RUN",
		Short: "Finish a lost worker step with a result you give",
		Long: "Finish a lost worker step with a result you give. What follows can call real models,\n" +
			"which can cost money.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if outcome == "" {
				return errors.New("--outcome is required")
			}
			result := flowrun.WorkerResult{Outcome: outcome}
			if cmd.Flags().Changed("output-file") {
				data, err := readOutput(outputFile)
				if err != nil {
					return err
				}
				result.Output = data
			}
			c, at, by, err := lost(cmd, args[0])
			if err != nil {
				return err
			}
			if err := c.Settle(cmd.Context(), args[0], at, by, reason, result); err != nil {
				return fromServer(err)
			}
			return done("Settled run %s, step %d: %s\n", escaped(args[0]), at, escaped(outcome))
		},
	}
	settle.Flags().StringVar(&outcome, "outcome", "", "the outcome of the step (required)")
	settle.Flags().StringVar(&outputFile, "output-file", "", "read the output of the step from this file (one JSON value, at most 10 MiB)")

	offer := &cobra.Command{
		Use:   "offer RUN",
		Short: "Offer a lost worker step to workers again",
		Long: "Offer a lost worker step to workers again. The worker that lost it may have done some\n" +
			"or all of its work: offering it again may repeat what that worker did.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, at, by, err := lost(cmd, args[0])
			if err != nil {
				return err
			}
			if err := c.OfferAgain(cmd.Context(), args[0], at, by, reason); err != nil {
				return fromServer(err)
			}
			return done("Offered step %d of run %s again\n", at, escaped(args[0]))
		},
	}
	for _, c := range []*cobra.Command{settle, offer} {
		c.Flags().Var(stepFlag{&step}, "step", "number of the lost step; refused if it is another one")
		c.Flags().StringVar(&reason, "reason", "", "why (required)")
	}

	resume := &cobra.Command{
		Use:   "resume RUN",
		Short: "Take up a failed run again (calls the configured models)",
		Long:  "Take up a failed run again. It calls real models and can cost money.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if args[0] == "" {
				return errors.New("the run ID is empty")
			}
			c, err := client()
			if err != nil {
				return err
			}
			if err := c.Resume(cmd.Context(), args[0]); err != nil {
				return fromServer(err)
			}
			return done("Resumed run %s\n", escaped(args[0]))
		},
	}

	cmd.AddCommand(list, show, decide, settle, offer, resume)
	return cmd
}

// stepFlag is the number of a step in its plain decimal form. The flags of
// numbers of pflag take a leading 0 for octal, which would name another step.
type stepFlag struct{ n *uint64 }

func (f stepFlag) String() string { return strconv.FormatUint(*f.n, 10) }

func (stepFlag) Type() string { return "uint" }

func (f stepFlag) Set(text string) error {
	n, err := strconv.ParseUint(text, 10, 64)
	if err != nil || strconv.FormatUint(n, 10) != text {
		return errors.New("a step is a plain decimal number, such as 2")
	}
	*f.n = n
	return nil
}

// readOutput reads the output of a step, one JSON value.
func readOutput(path string) (json.RawMessage, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("--output-file: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxInputBytes+1))
	switch {
	case err != nil:
		return nil, fmt.Errorf("--output-file: %w", err)
	case len(data) > maxInputBytes:
		return nil, fmt.Errorf("--output-file %s: larger than %d MiB", path, maxInputBytes>>20)
	case !utf8.Valid(data) || !json.Valid(data):
		return nil, fmt.Errorf("--output-file %s: not one JSON value in UTF-8", path)
	}
	return data, nil
}

// orDash is s escaped, or "-" if it is empty.
func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return escaped(s)
}

func runRows(runs []flowrun.HostedRun) [][]string {
	rows := [][]string{{"RUN", "WORKFLOW", "VERSION", "STATUS", "WAITING FOR", "STATE", "STEP", "STARTED"}}
	for _, r := range runs {
		rows = append(rows, []string{escaped(r.RunID), escaped(r.Workflow), escaped(r.Version), escaped(r.Status),
			orDash(r.WaitingFor), orDash(r.State), strconv.FormatUint(r.Step, 10), r.StartedAt.UTC().Format(time.RFC3339)})
	}
	return rows
}

func runText(r transport.RunView) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Run: %s\n", escaped(r.RunID))
	fmt.Fprintf(&b, "Workflow: %s (version %s)\n", escaped(r.Workflow), escaped(r.Version))
	fmt.Fprintf(&b, "Status: %s\n", escaped(r.Status))
	if r.WaitingFor != "" {
		fmt.Fprintf(&b, "Waiting for: %s\n", escaped(r.WaitingFor))
	}
	fmt.Fprintf(&b, "State: %s\nStep: %d\n", orDash(r.State), r.Step)
	if r.Error != "" {
		writeText(&b, "Error", r.Error)
	}
	if a := r.Approval; a != nil {
		fmt.Fprintf(&b, "Approval: %s (step %d): %s\n", escaped(a.Name), a.Step, joined(a.Outcomes))
	}
	if w := r.Work; w != nil {
		fmt.Fprintf(&b, "Work: %s (step %d): %s\nAttempts: %d\n", escaped(w.Name), w.Step, joined(w.Outcomes), w.Attempts)
		if w.Lost {
			b.WriteString("Lost: yes\n")
		}
		if w.Worker != "" {
			fmt.Fprintf(&b, "Claimed by: %s until %s\n", escaped(w.Worker), w.Expires.UTC().Format(time.RFC3339))
		}
	}
	// A text as it is, and any other value as JSON.
	var input string
	if json.Unmarshal(r.Input, &input) != nil {
		input = string(r.Input)
	}
	writeText(&b, "Input", input)
	writeOutputs(&b, r.Outputs)
	return b.String()
}
