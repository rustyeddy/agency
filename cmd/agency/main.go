package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/model"
	"github.com/rustyeddy/agency/internal/repo"
	"github.com/rustyeddy/agency/internal/service"
	"github.com/rustyeddy/agency/internal/tool"
	"github.com/rustyeddy/agency/internal/transport"
	"github.com/rustyeddy/agency/internal/version"
	"github.com/rustyeddy/agency/internal/workflow"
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

	// load is the composition root: it builds the dry-run engine and the
	// service every command uses. Every command validates configuration first.
	// record is true for commands that execute a workflow (run); only those
	// open the journal.
	// sess, when set, is the --repo target of this run.
	var sess *repo.Session
	var finishJournal journal.Journal
	snapshotCleanup := func() {} // Removes the pinned-commit snapshot a plan provider read.
	load := func(ctx context.Context, runtime string, record bool) (*service.Service, error) {
		c, err := workflow.Load(configPath)
		if err != nil {
			return nil, fmt.Errorf("configuration: %w", err)
		}
		if err := checkRepoFlag(c, repoPath, record); err != nil {
			return nil, err
		}
		if sess, err = openTarget(ctx, repoPath, baseBranch, prNumber, issueNumber, runtime == "model", objective, record); err != nil {
			return nil, err
		}
		var (
			rt   workflow.Runtime = workflow.DryRun{}
			mode                  = "dry-run"
			j    journal.Journal
		)
		dir := journalDir // The flag overrides the config file.
		if dir == "" {
			dir = c.JournalDir
		}
		var (
			m     *model.Runtime
			tools map[string]workflow.ToolFunc
		)
		if runtime == "model" {
			// Paid, model-backed research must leave a durable record.
			if dir == "" {
				return nil, errors.New("model runtime requires a journal: set journal_dir in the config file or pass --journal")
			}
			// Plan providers' CLIs read a clean snapshot of the pinned commit,
			// never the live checkout; without --repo they get an empty temp dir.
			workDir := ""
			if sess != nil && c.UsesPlanProvider() {
				var cleanup func()
				if workDir, cleanup, err = sess.Snapshot(ctx); err != nil {
					return nil, err
				}
				snapshotCleanup = cleanup
			}
			if m, err = model.NewIn(c, os.Getenv, workDir); err != nil {
				return nil, fmt.Errorf("model runtime: %w", err)
			}
			// Command tools are resolved now, before any model call.
			var target *tool.Repo
			if sess != nil {
				target = sess.ToolRepo()
			}
			if tools, err = tool.BuildIn(c, os.LookupEnv, target); err != nil {
				return nil, fmt.Errorf("tools: %w", err)
			}
			if sess != nil {
				for id, fn := range tools {
					tools[id] = sess.Observe(id, fn)
				}
			}
			rt, mode = m, "research"
		}
		if sess != nil {
			if err := sess.CheckJournal(dir); err != nil {
				return nil, err
			}
		}
		if record && dir != "" {
			if j, err = journal.Open(dir); err != nil {
				return nil, err
			}
		}
		if m != nil {
			m.Journal = j
			if sess != nil {
				m.Vars = sess.ToolRepo().Vars
			}
		}
		e, err := workflow.New(c, rt, tools, mode)
		if err != nil {
			return nil, err
		}
		if j != nil {
			e.WithObserver(journal.NewObserver(j))
		}
		finishJournal = j
		return service.New(c, e), nil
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
			if _, err := load(cmd.Context(), "dry-run", false); err != nil {
				return err
			}
			return encode(map[string]bool{"valid": true})
		},
	}

	plan := &cobra.Command{
		Use:   "plan",
		Short: "Print the ordered agents of a workflow",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			app, err := load(cmd.Context(), "dry-run", false)
			if err != nil {
				return err
			}
			agents, err := app.Plan(workflowID)
			if err != nil {
				return err
			}
			if sess != nil {
				return encode(map[string]any{"repository": sess.Repo.Remote, "base_branch": sess.Branch, "base_commit": sess.Base,
					"settings": sess.Settings, "agents": agents})
			}
			return encode(agents)
		},
	}
	plan.Flags().StringVar(&workflowID, "workflow", "review", "workflow ID")

	run := &cobra.Command{
		Use:   "run",
		Short: "Run a workflow (dry-run by default, or with LLMs via --runtime model)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if runtimeName != "dry-run" && runtimeName != "model" {
				return fmt.Errorf("unknown runtime %q (want dry-run or model)", runtimeName)
			}
			app, err := load(cmd.Context(), runtimeName, true)
			defer func() { snapshotCleanup() }()
			if err != nil {
				return err
			}
			result, runErr := app.Run(cmd.Context(), workflowID, taskObjective(sess, objective))
			if result.ID == "" {
				return runErr
			}
			if sess == nil {
				if err := encode(result); err != nil {
					return err
				}
				return runErr
			}
			// A repository run is judged again once it ends: stale head,
			// truncated reads. The report is journaled and printed with the run.
			report, ferr := sess.Finish(cmd.Context(), result, finishJournal)
			if err := encode(map[string]any{"run": result, "repo": report}); err != nil {
				return err
			}
			return errors.Join(runErr, ferr)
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
			app, err := load(cmd.Context(), "dry-run", false)
			if err != nil {
				return err
			}
			return serve(cmd.Context(), address, transport.Handler(app))
		},
	}
	serveCmd.Flags().StringVar(&address, "listen", "127.0.0.1:8090", "HTTP listen address")

	root.AddCommand(validate, plan, run, serveCmd, newMetricsCommand(stdout), newResolveCommand(stdout), newDevelopCommand(stdout, stderr))
	version.Add(root)
	return root
}

func serve(ctx context.Context, address string, handler http.Handler) error {
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      70 * time.Second,
		IdleTimeout:       60 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	slog.Info("agency listening", "address", listener.Addr(), "mode", "dry-run")
	select {
	case err := <-done:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdown); err != nil {
			_ = server.Close()
			return err
		}
		return nil
	}
}

// checkRepoFlag fails clearly, before any model call, when --repo and the
// configuration disagree: a tool that opts in needs a repository, and a
// repository needs a tool that opts in. Only commands that run workflows check.
func checkRepoFlag(c workflow.Config, path string, run bool) error {
	if !run {
		return nil
	}
	var optIn []string
	for _, t := range c.Tools {
		if t.Command != nil && t.Command.InRepo {
			optIn = append(optIn, t.ID)
		}
	}
	switch {
	case path == "" && len(optIn) > 0:
		return fmt.Errorf("tools %v run in the target repository: pass --repo PATH", optIn)
	case path != "" && len(optIn) == 0:
		return errors.New("--repo given, but no tool in the configuration declares in_repo")
	}
	return nil
}

// openTarget resolves --repo, or returns nil without it. A run (not a plan)
// that calls models needs exactly one of --pr and --issue.
func openTarget(ctx context.Context, path, base string, pr, issue int, models bool, note string, run bool) (*repo.Session, error) {
	if path == "" {
		if pr != 0 || issue != 0 || base != "" {
			return nil, errors.New("--pr, --issue and --base need --repo")
		}
		return nil, nil
	}
	if run && models && (pr == 0) == (issue == 0) {
		return nil, errors.New("--repo needs exactly one of --pr (review) and --issue (plan)")
	}
	return repo.Prepare(ctx, repo.Options{Path: path, PR: pr, Issue: issue, Base: base, Resolve: run && models, Note: note})
}

// taskObjective is what the run is given: the operator's objective, or, for a
// repository run, the pinned task, settings and instructions followed by it.
func taskObjective(s *repo.Session, objective string) string {
	if s == nil {
		return objective
	}
	return s.Objective
}
