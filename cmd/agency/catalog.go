package main

// Commands over the workflow catalog and its runs. All but `run` and `resume`
// (catalog_run.go) only read.
// Bundle text comes from workflow authors, so the readable output escapes every
// value of a bundle or of the operator's file.

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/rustyeddy/agency/internal/catalog"
	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/metrics"
)

// shownRole is a role as `role show` gives it.
type shownRole struct {
	catalog.RoleInfo
	Cost *roleCost `json:"cost"` // Nil when no journal was read.
}

// roleCost is what a journal recorded under a role name, as in metrics.Row.
type roleCost struct {
	Attempts         int                `json:"attempts"`
	PlanAttempts     int                `json:"plan_attempts"`
	EstimatedUSD     *float64           `json:"estimated_cost_usd"`
	EstimateCoverage metrics.Coverage   `json:"estimated_cost_coverage"`
	Reported         []metrics.Reported `json:"reported_cost"`
	ReportedCoverage metrics.Coverage   `json:"reported_cost_coverage"`
}

func newCatalogCommand(stdout, stderr io.Writer) *cobra.Command {
	var (
		file, journalDir string
		asJSON           bool
	)
	cmd := &cobra.Command{
		Use:   "catalog",
		Short: "List, show and run the workflow catalog",
		Long: "List, show and run the workflow catalog.\n\n" +
			"The list, show and runs commands only read. run and resume do not: they call the\n" +
			"configured models, which can cost money.",
	}
	cmd.PersistentFlags().StringVar(&file, "catalog", "", "the operator's catalog file (default ~/.config/agency/catalog/agency.json)")
	cmd.PersistentFlags().BoolVar(&asJSON, "json", false, "print JSON")

	// load also returns the path of the operator's file it read.
	load := func() (catalog.Catalog, string, error) {
		return loadCatalog(file, cmd.PersistentFlags().Changed("catalog"))
	}
	// output writes v as JSON, or else what text builds.
	output := func(v any, text func(*strings.Builder) error) error {
		if asJSON {
			return printJSON(stdout, v)
		}
		var b strings.Builder
		if err := text(&b); err != nil {
			return err
		}
		_, err := io.WriteString(stdout, b.String())
		return err
	}
	// kind adds the list and show commands of one kind of entry, and returns
	// show for the flags it alone takes.
	kind := func(name, arg string, list func(catalog.Catalog) error, show func(catalog.Catalog, string) error) *cobra.Command {
		parent := &cobra.Command{Use: name, Short: "List or show " + name + "s"}
		listCmd := &cobra.Command{
			Use:   "list",
			Short: "List the " + name + "s",
			Args:  cobra.NoArgs,
			RunE: func(*cobra.Command, []string) error {
				c, _, err := load()
				if err != nil {
					return err
				}
				return list(c)
			},
		}
		showCmd := &cobra.Command{
			Use:   "show " + arg,
			Short: "Show one " + name,
			Args:  cobra.ExactArgs(1),
			RunE: func(_ *cobra.Command, args []string) error {
				c, _, err := load()
				if err != nil {
					return err
				}
				return show(c, args[0])
			},
		}
		parent.AddCommand(listCmd, showCmd)
		cmd.AddCommand(parent)
		return showCmd
	}

	kind("workflow", "ID",
		func(c catalog.Catalog) error {
			all := c.Workflows()
			return output(all, func(b *strings.Builder) error {
				rows := [][]string{{"ID", "VERSION", "DESCRIPTION"}}
				for _, w := range all {
					rows = append(rows, []string{escaped(w.ID), escaped(w.Version), escaped(w.Description)})
				}
				return writeRows(b, rows)
			})
		},
		func(c catalog.Catalog, id string) error {
			for _, w := range c.Workflows() {
				if w.ID == id {
					return output(w, func(b *strings.Builder) error { writeWorkflow(b, w); return nil })
				}
			}
			return fmt.Errorf("no workflow %q in the catalog", id)
		})

	kind("agent", "NAME",
		func(c catalog.Catalog) error {
			all := c.Agents()
			return output(all, func(b *strings.Builder) error {
				rows := [][]string{{"NAME", "ROLE", "WORKFLOWS"}}
				for _, a := range all {
					rows = append(rows, []string{escaped(a.Name), escaped(a.Role), joined(a.Workflows)})
				}
				return writeRows(b, rows)
			})
		},
		func(c catalog.Catalog, name string) error {
			found := slices.DeleteFunc(c.Agents(), func(a catalog.AgentInfo) bool { return a.Name != name })
			if len(found) == 0 {
				return fmt.Errorf("no agent %q in the catalog", name)
			}
			return output(found, func(b *strings.Builder) error { writeAgents(b, found); return nil })
		})

	var showRole *cobra.Command
	showRole = kind("role", "NAME",
		func(c catalog.Catalog) error {
			all := c.Roles()
			return output(all, func(b *strings.Builder) error {
				rows := [][]string{{"NAME", "PROVIDER", "MODEL", "FALLBACK", "ROUTE"}}
				for _, r := range all {
					rows = append(rows, []string{escaped(r.Name), escaped(r.Provider), escaped(r.Model), fallbackText(r.Fallback), routeText(r.OwnRoute)})
				}
				if err := writeRows(b, rows); err != nil {
					return err
				}
				var registered []string
				for _, r := range all {
					if r.Registered {
						registered = append(registered, r.Name)
					}
				}
				if len(registered) > 0 {
					fmt.Fprintf(b, "Allowed to registered workflows: %s\n", joined(registered))
				}
				return nil
			})
		},
		func(c catalog.Catalog, name string) error {
			for _, r := range c.Roles() {
				if r.Name != name {
					continue
				}
				shown := shownRole{RoleInfo: r}
				if showRole.Flags().Changed("journal") {
					if journalDir == "" {
						return errors.New("--journal needs a directory")
					}
					cost, err := readRoleCost(journalDir, name)
					if err != nil {
						return err
					}
					shown.Cost = &cost
				}
				return output(shown, func(b *strings.Builder) error { writeRole(b, shown); return nil })
			}
			return fmt.Errorf("no role %q in the catalog", name)
		})
	showRole.Flags().StringVar(&journalDir, "journal", "", "journal directory to read the role's recorded cost from")

	kind("skill", "ID",
		func(c catalog.Catalog) error {
			all := c.Skills()
			return output(all, func(b *strings.Builder) error {
				rows := [][]string{{"ID", "DESCRIPTION", "WORKFLOWS"}}
				for _, s := range all {
					rows = append(rows, []string{escaped(s.ID), escaped(s.Description), joined(s.Workflows)})
				}
				return writeRows(b, rows)
			})
		},
		func(c catalog.Catalog, id string) error {
			found := slices.DeleteFunc(c.Skills(), func(s catalog.SkillInfo) bool { return s.ID != id })
			if len(found) == 0 {
				return fmt.Errorf("no skill %q in the catalog", id)
			}
			return output(found, func(b *strings.Builder) error { writeSkills(b, found); return nil })
		})

	cmd.AddCommand(newCatalogRunCommand(stdout, stderr, load, &asJSON),
		newCatalogResumeCommand(stdout, stderr, load, &asJSON),
		newCatalogRunsCommand(output))
	return cmd
}

// loadCatalog loads the catalog of the --catalog flag, which was given or not,
// and returns the path of the operator's file it read.
func loadCatalog(path string, given bool) (catalog.Catalog, string, error) {
	if given {
		if path == "" {
			return catalog.Catalog{}, "", errors.New("--catalog needs a file")
		}
	} else {
		var err error
		if path, err = catalog.DefaultPath(); err != nil {
			return catalog.Catalog{}, "", fmt.Errorf("no default catalog, name one with --catalog: %w", err)
		}
		// Asked of the file itself: Load also gives fs.ErrNotExist for a
		// missing bundle. Load reports every other error.
		if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
			return catalog.Catalog{}, "", fmt.Errorf("no catalog at %s: create it (see docs/catalog.md) or name one with --catalog", path)
		}
	}
	c, err := catalog.Load(path)
	return c, path, err
}

// readRoleCost reads what the journal in dir recorded under a role, over all
// its runs.
func readRoleCost(dir, role string) (roleCost, error) {
	j, err := journal.OpenReadOnly(dir)
	if err != nil {
		return roleCost{}, err
	}
	rep, err := metrics.Collect(j, metrics.Filter{By: metrics.ByRole})
	if err != nil {
		return roleCost{}, err
	}
	for _, row := range rep.Groups {
		if row.Group == role {
			return roleCost{
				Attempts:         row.Attempts,
				PlanAttempts:     row.PlanAttempts,
				EstimatedUSD:     row.EstimatedUSD,
				EstimateCoverage: row.EstimateCoverage,
				Reported:         row.Reported,
				ReportedCoverage: row.ReportedCoverage,
			}, nil
		}
	}
	return roleCost{Reported: []metrics.Reported{}}, nil
}

func writeRows(w io.Writer, rows [][]string) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, row := range rows {
		if _, err := fmt.Fprintln(tw, strings.Join(row, "\t")); err != nil {
			return err
		}
	}
	return tw.Flush()
}

// joined is a list on one line, escaped.
func joined(list []string) string {
	if len(list) == 0 {
		return "none"
	}
	return escaped(strings.Join(list, ", "))
}

func fallbackText(f *catalog.RouteInfo) string {
	if f == nil {
		return "none"
	}
	return escaped(f.Provider) + " / " + escaped(f.Model)
}

func routeText(own bool) string {
	if own {
		return "own"
	}
	return "default"
}

// writeText writes a labelled text, indented below the label if it has more
// than one line.
func writeText(b *strings.Builder, label, text string) {
	lines := escapedLines(strings.TrimRight(text, "\n"))
	switch {
	case len(lines) > 1:
		fmt.Fprintf(b, "%s:\n", label)
		for _, line := range lines {
			fmt.Fprintf(b, "  %s\n", line)
		}
	case lines[0] == "":
		fmt.Fprintf(b, "%s: none\n", label)
	default:
		fmt.Fprintf(b, "%s: %s\n", label, lines[0])
	}
}

func writeWorkflow(b *strings.Builder, w catalog.WorkflowInfo) {
	fmt.Fprintf(b, "ID: %s\n", escaped(w.ID))
	fmt.Fprintf(b, "Version: %s\n", escaped(w.Version))
	writeText(b, "Description", w.Description)
	fmt.Fprintf(b, "Bundle: %s\n", escaped(w.Dir))
	fmt.Fprintf(b, "Initial state: %s\n", escaped(w.Initial))
	agents := make([]string, len(w.Agents))
	for i, a := range w.Agents {
		agents[i] = fmt.Sprintf("%s (%s)", a.Name, a.Role)
	}
	fmt.Fprintf(b, "Agents: %s\n", joined(agents))
	b.WriteString("States:\n")
	for _, name := range slices.Sorted(maps.Keys(w.States)) {
		s := w.States[name]
		step := "end"
		switch {
		case s.Do == nil:
		case s.Do.Agent != "":
			step = "agent " + s.Do.Agent
		case s.Do.Worker != "":
			step = "worker " + s.Do.Worker
		default:
			step = "approval " + s.Do.Approval
		}
		fmt.Fprintf(b, "  %s: %s\n", escaped(name), escaped(step))
		for _, outcome := range slices.Sorted(maps.Keys(s.On)) {
			fmt.Fprintf(b, "    %s -> %s\n", escaped(outcome), escaped(s.On[outcome]))
		}
		if s.Do != nil && s.Do.Attempts > 0 {
			fmt.Fprintf(b, "    attempts: %d\n", s.Do.Attempts)
		}
		if s.MaxVisits > 0 {
			fmt.Fprintf(b, "    max_visits: %d\n", s.MaxVisits)
		}
		if s.Exhausted != "" {
			fmt.Fprintf(b, "    exhausted: %s\n", escaped(s.Exhausted))
		}
	}
}

func writeAgents(b *strings.Builder, agents []catalog.AgentInfo) {
	for i, a := range agents {
		if i > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(b, "Name: %s\n", escaped(a.Name))
		fmt.Fprintf(b, "Role: %s\n", escaped(a.Role))
		writeText(b, "Description", a.Description)
		writeText(b, "Instructions", a.Instructions)
		fmt.Fprintf(b, "Skills: %s\n", joined(a.Skills))
		fmt.Fprintf(b, "Tools: %s\n", joined(a.Tools))
		fmt.Fprintf(b, "Workflows: %s\n", joined(a.Workflows))
	}
}

func writeSkills(b *strings.Builder, skills []catalog.SkillInfo) {
	for i, s := range skills {
		if i > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(b, "ID: %s\n", escaped(s.ID))
		writeText(b, "Description", s.Description)
		writeText(b, "Instructions", s.Instructions)
		fmt.Fprintf(b, "Workflows: %s\n", joined(s.Workflows))
	}
}

func writeRole(b *strings.Builder, r shownRole) {
	fmt.Fprintf(b, "Name: %s\n", escaped(r.Name))
	fmt.Fprintf(b, "Provider: %s\n", escaped(r.Provider))
	fmt.Fprintf(b, "Model: %s\n", escaped(r.Model))
	fmt.Fprintf(b, "Fallback: %s\n", fallbackText(r.Fallback))
	fmt.Fprintf(b, "Route: %s\n", routeText(r.OwnRoute))
	agents := make([]string, len(r.Agents))
	for i, a := range r.Agents {
		agents[i] = fmt.Sprintf("%s (%s)", a.Name, a.Workflow)
	}
	fmt.Fprintf(b, "Agents: %s\n", joined(agents))
	if r.Registered {
		b.WriteString("Registered workflows: may use this role\n")
	}
	c := r.Cost
	if c == nil {
		b.WriteString("Cost: not read; pass --journal DIR\n")
		return
	}
	b.WriteString("Cost recorded in the journal under this role name:\n")
	fmt.Fprintf(b, "  Attempts: %d\n", c.Attempts)
	fmt.Fprintf(b, "  Plan attempts: %d (no per-token charge)\n", c.PlanAttempts)
	estimate := ""
	if c.EstimatedUSD != nil {
		estimate = fmt.Sprintf("%.6f", *c.EstimatedUSD)
	}
	fmt.Fprintf(b, "  Estimated cost (USD): %s\n", covered(estimate, c.EstimateCoverage))
	parts := make([]string, len(c.Reported))
	for i, x := range c.Reported {
		unit := x.Unit
		if unit == "" {
			unit = "unknown unit"
		}
		parts[i] = fmt.Sprintf("%.6f %s", x.Total, escaped(unit))
	}
	fmt.Fprintf(b, "  Reported cost: %s\n", covered(strings.Join(parts, " + "), c.ReportedCoverage))
}

// covered shows a total with its coverage, as the metrics table does.
func covered(total string, c metrics.Coverage) string {
	switch {
	case c.Of == 0:
		return "-"
	case c.Known == 0:
		return fmt.Sprintf("unknown (0/%d)", c.Of)
	}
	return fmt.Sprintf("%s (%d/%d)", total, c.Known, c.Of)
}
