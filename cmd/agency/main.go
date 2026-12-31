package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/rustyeddy/agency/internal/planner"
	"github.com/rustyeddy/agency/internal/service"
	"github.com/rustyeddy/agency/internal/transport"
	"github.com/rustyeddy/agency/internal/version"
)

// defaultConfig is read when --config is not given.
const defaultConfig = "examples/document-review/workflow.json"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := execute(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		slog.Error("agency", "error", err)
		os.Exit(1)
	}
}

// execute runs the CLI with args. Results and help go to stdout; stderr is
// reserved for diagnostics. Errors are returned, not printed, so main reports
// them once.
func execute(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	cmd := newRootCommand(stdout, stderr)
	cmd.SetArgs(args)
	return cmd.ExecuteContext(ctx)
}

func newRootCommand(stdout, stderr io.Writer) *cobra.Command {
	var configPath, workflowID, objective, address, runtimeName, journalDir string
	var repoPath, baseBranch string
	var prNumber, issueNumber int

	root := &cobra.Command{
		Use:           "agency",
		Short:         "Run agent workflows defined in a JSON configuration",
		Long:          "Run and serve use the dry-run runtime unless run is given --runtime model.\nTools run only under --runtime model, never in a dry run or under serve.",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.CompletionOptions.DisableDefaultCmd = true
	root.SetOut(stdout)
	root.SetErr(stderr)
	root.PersistentFlags().StringVar(&configPath, "config", defaultConfig, "workflow configuration file")

	// open builds the service every command uses, from the flags. Every command
	// validates configuration first. record is true for commands that execute a
	// workflow (run); only those open the journal.
	open := func(ctx context.Context, models, record bool) (*service.Service, error) {
		app, err := service.Open(ctx, service.Options{
			Config:    configPath,
			Models:    models,
			Record:    record,
			Journal:   journalDir,
			Repo:      repoPath,
			Base:      baseBranch,
			PR:        prNumber,
			Issue:     issueNumber,
			Objective: objective,
		})
		if err != nil {
			return nil, flagError(err)
		}
		return app, nil
	}
	encode := func(v any) error {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	}

	validate := &cobra.Command{
		Use:   "validate",
		Short: "Validate the workflow configuration and its skills",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if _, err := open(cmd.Context(), false, false); err != nil {
				return err
			}
			return encode(map[string]bool{"valid": true})
		},
	}

	var planFile string
	var post developFlags
	plan := &cobra.Command{
		Use:   "plan [SHORTCUT NUMBER | ISSUE_URL]",
		Short: "Print a workflow's agents, or write or post the development plan of an issue",
		Long: "Without an argument, print the ordered agents of a workflow.\n\n" +
			"With an open issue of a mapped repository, have " + planner.Model + " write a standalone development\n" +
			"plan for it, on the Claude Code subscription only. The plan is shown and, after a yes in the\n" +
			"terminal, posted as a new \"## Plan\" comment on the issue. Without a yes, the plan is saved\n" +
			"to a new private file in the journal directory, to edit, and its path is printed. With --file\n" +
			"it is written to a new file instead, for `agency develop start --plan`, and nothing is posted.\n\n" +
			"With --from FILE, post the plan of that file instead; no model is called. The file holds the\n" +
			"plan without the \"## Plan\" line. Without --approve, print the comment, its digest and whether\n" +
			"the repository is public, and then, in a terminal, ask. A yes there, or --approve DIGEST,\n" +
			"which shows no preview and asks nothing, posts exactly that, with one attempt. No comment is\n" +
			"edited or deleted. See docs/develop.md.",
		Example: "  agency plan --workflow review\n  agency plan example 72\n  agency plan example 72 --file plan.md\n" +
			"  agency plan example 72 --from plan.md\n  agency plan example 72 --from plan.md --approve DIGEST",
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return issuePlan(cmd, args, &post, planFile, journalDir, stdout, stderr)
			}
			for _, name := range []string{"file", "from", "approve", "journal"} {
				if cmd.Flags().Changed(name) {
					return fmt.Errorf("--%s needs an issue: agency plan SHORTCUT NUMBER", name)
				}
			}
			app, err := open(cmd.Context(), false, false)
			if err != nil {
				return err
			}
			agents, err := app.Plan(workflowID)
			if err != nil {
				return err
			}
			if sess := app.Session(); sess != nil {
				return encode(map[string]any{"repository": sess.Repo.Remote, "base_branch": sess.Branch, "base_commit": sess.Base,
					"settings": sess.Settings, "agents": agents})
			}
			return encode(agents)
		},
	}
	plan.Flags().StringVar(&workflowID, "workflow", "review", "workflow ID")
	plan.Flags().StringVar(&planFile, "file", "", "with an issue: write the plan to this new file instead of posting it")
	plan.Flags().StringVar(&post.planFrom, "from", "", "with an issue: post the plan in this file; no model is called")
	plan.Flags().StringVar(&post.approve, "approve", "", "with --from: post what the preview with this digest showed")
	plan.Flags().StringVar(&journalDir, "journal", "", "with an issue: journal directory (default agency/plan-journal under $XDG_STATE_HOME or ~/.local/state)")

	run := &cobra.Command{
		Use:   "run",
		Short: "Run a workflow (dry-run by default, or with LLMs via --runtime model)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if runtimeName != "dry-run" && runtimeName != "model" {
				return fmt.Errorf("unknown runtime %q (want dry-run or model)", runtimeName)
			}
			app, err := open(cmd.Context(), runtimeName == "model", true)
			if err != nil {
				return err
			}
			defer app.Close()
			result, runErr := app.RunTask(cmd.Context(), workflowID)
			if result.Run.ID == "" {
				return runErr
			}
			var out any = result.Run
			if result.Repo != nil {
				out = map[string]any{"run": result.Run, "repo": result.Repo}
			}
			if err := encode(out); err != nil {
				return err
			}
			return runErr
		},
	}
	run.Flags().StringVar(&workflowID, "workflow", "review", "workflow ID")
	run.Flags().StringVar(&objective, "objective", "", "workflow objective")
	run.Flags().StringVar(&journalDir, "journal", "", "journal directory, overriding journal_dir in the config file; required for --runtime model")
	for _, c := range []*cobra.Command{plan, run} {
		c.Flags().StringVar(&repoPath, "repo", "", "target git checkout for tools that declare in_repo; read-only")
		c.Flags().StringVar(&baseBranch, "base", "", "base branch to read settings and instructions from (default: origin/HEAD, else main)")
	}
	run.Flags().IntVar(&prNumber, "pr", 0, "with --repo: the pull request to review")
	run.Flags().IntVar(&issueNumber, "issue", 0, "with --repo: the issue to plan")
	run.Flags().StringVar(&runtimeName, "runtime", "dry-run", `runtime: "dry-run" or "model" (calls the LLMs configured in the config file)`)

	serveCmd := &cobra.Command{
		Use:   "serve",
		Short: "Serve the HTTP API in the foreground",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			app, err := open(cmd.Context(), false, false)
			if err != nil {
				return err
			}
			return transport.Serve(cmd.Context(), address, transport.Handler(app))
		},
	}
	serveCmd.Flags().StringVar(&address, "listen", "127.0.0.1:8090", "HTTP listen address")

	root.AddCommand(validate, plan, run, serveCmd, newMetricsCommand(stdout), newResolveCommand(stdout), newDevelopCommand(stdout, stderr), newCatalogCommand(stdout, stderr))
	version.Add(root)
	return root
}

// flagError says in terms of the flags what the service found missing or in
// conflict. Any other error is returned unchanged.
func flagError(err error) error {
	var need *service.NeedRepoError
	switch {
	case errors.Is(err, service.ErrNoJournal):
		return errors.New("model runtime requires a journal: set journal_dir in the config file or pass --journal")
	case errors.As(err, &need):
		return fmt.Errorf("tools %v run in the target repository: pass --repo PATH", need.Tools)
	case errors.Is(err, service.ErrNoRepoTool):
		return errors.New("--repo given, but no tool in the configuration declares in_repo")
	case errors.Is(err, service.ErrRepoOptions):
		return errors.New("--pr, --issue and --base need --repo")
	case errors.Is(err, service.ErrOneTask):
		return errors.New("--repo needs exactly one of --pr (review) and --issue (plan)")
	}
	return err
}
