package service

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/model"
	"github.com/rustyeddy/agency/internal/repo"
	"github.com/rustyeddy/agency/internal/tool"
	"github.com/rustyeddy/agency/internal/workflow"
)

// Options say what Open opens.
type Options struct {
	Config    string // The configuration file.
	Models    bool   // Call the configured models; else a dry run.
	Record    bool   // To run a workflow: checks what a run needs, and opens the journal.
	Journal   string // The journal directory; empty means the configuration's.
	Repo      string // The target checkout; empty means none.
	Base      string // Its base branch; empty means its default.
	PR, Issue int
	Objective string
}

var (
	// ErrNoJournal says that models need a journal, and none is named.
	ErrNoJournal = errors.New("models need a journal, and none is named")
	// ErrNoRepoTool says that a repository is given that no tool runs in.
	ErrNoRepoTool = errors.New("a repository is given, and no tool declares in_repo")
	// ErrRepoOptions says that what belongs to a repository is given without one.
	ErrRepoOptions = errors.New("a pull request, issue or base branch without a repository")
	// ErrOneTask says that models on a repository were given no task, or two.
	ErrOneTask = errors.New("models on a repository need exactly one of a pull request and an issue")
)

// NeedRepoError says which tools run in a target repository, when none is given.
type NeedRepoError struct{ Tools []string }

func (e *NeedRepoError) Error() string {
	return fmt.Sprintf("tools %v run in a target repository", e.Tools)
}

// Open builds the service for a configuration: the engine, dry-run unless
// Models is set, and what a run of it needs. It validates the configuration
// first. Record is set to execute a workflow; only then is the journal opened.
// The caller must Close the service.
func Open(ctx context.Context, o Options) (_ *Service, err error) {
	snapshotCleanup := func() {} // Removes the pinned-commit snapshot a plan provider read.
	defer func() {
		if err != nil {
			snapshotCleanup()
		}
	}()
	c, err := workflow.Load(o.Config)
	if err != nil {
		return nil, fmt.Errorf("configuration: %w", err)
	}
	if err := checkRepoFlag(c, o.Repo, o.Record); err != nil {
		return nil, err
	}
	// sess, when set, is the target repository of this run.
	sess, err := openTarget(ctx, o.Repo, o.Base, o.PR, o.Issue, o.Models, o.Objective, o.Record)
	if err != nil {
		return nil, err
	}
	var (
		rt   workflow.Runtime = workflow.DryRun{}
		mode                  = "dry-run"
		j    journal.Journal
	)
	dir := o.Journal // The option overrides the config file.
	if dir == "" {
		dir = c.JournalDir
	}
	var (
		m     *model.Runtime
		tools map[string]workflow.ToolFunc
	)
	if o.Models {
		// Paid, model-backed research must leave a durable record.
		if dir == "" {
			return nil, ErrNoJournal
		}
		// Plan providers' CLIs read a clean snapshot of the pinned commit,
		// never the live checkout; without a repository they get an empty temp dir.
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
	if o.Record && dir != "" {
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
	s := New(c, e)
	s.session, s.journal, s.objective, s.cleanup = sess, j, o.Objective, snapshotCleanup
	return s, nil
}

// checkRepoFlag fails clearly, before any model call, when the repository and
// the configuration disagree: a tool that opts in needs a repository, and a
// repository needs a tool that opts in. Only runs of workflows are checked.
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
		return &NeedRepoError{Tools: optIn}
	case path != "" && len(optIn) == 0:
		return ErrNoRepoTool
	}
	return nil
}

// openTarget resolves the repository, or returns nil without one. A run (not a
// plan) that calls models needs exactly one of a pull request and an issue.
func openTarget(ctx context.Context, path, base string, pr, issue int, models bool, note string, run bool) (*repo.Session, error) {
	if path == "" {
		if pr != 0 || issue != 0 || base != "" {
			return nil, ErrRepoOptions
		}
		return nil, nil
	}
	if run && models && (pr == 0) == (issue == 0) {
		return nil, ErrOneTask
	}
	return repo.Prepare(ctx, repo.Options{Path: path, PR: pr, Issue: issue, Base: base, Resolve: run && models, Note: note})
}
