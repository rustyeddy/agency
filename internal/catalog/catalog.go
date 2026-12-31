// Package catalog loads workflow bundles and checks them against the operator's
// configuration. A bundle declares a state machine, its agents and their
// skills; the operator's file decides routes, limits, authority and tools. It
// runs nothing. See docs/catalog.md.
package catalog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/rustyeddy/agency/engine/flow"
	"github.com/rustyeddy/agency/internal/strictjson"
	"github.com/rustyeddy/agency/internal/workflow"
)

const (
	maxFileBytes = 1 << 20
	bundleFile   = "workflow.json"
	skillsDir    = "skills"
)

// Agent is an agent as its bundle declares it.
type Agent struct {
	Role         string   `json:"role"`
	Description  string   `json:"description,omitempty"`
	Instructions string   `json:"instructions,omitempty"`
	Skills       []string `json:"skills,omitempty"`
	Tools        []string `json:"tools,omitempty"`
}

// Bundle is one workflow with its agents and skills.
type Bundle struct {
	Dir         string // Absolute.
	Description string
	Workflow    flow.Definition
	Agents      map[string]Agent
	Skills      map[string]workflow.Skill // Those the agents name.
}

// Operator is the operator's file.
type Operator struct {
	Version   int                     `json:"version"`
	Authority string                  `json:"authority"`
	LLM       *workflow.LLM           `json:"llm,omitempty"`
	Roles     map[string]workflow.LLM `json:"roles,omitempty"`
	Limits    workflow.Limits         `json:"limits,omitzero"`
	Tools     []workflow.Tool         `json:"tools,omitempty"`
	Workflows []string                `json:"workflows"`
	Grants    map[string][]string     `json:"grants,omitempty"`
}

// Catalog is the operator's file and the bundles it lists.
type Catalog struct {
	Operator Operator
	Bundles  []Bundle // Sorted by workflow ID.
}

// Route returns the LLM a role runs on. own is false if it is the default llm.
// ok is false if the role has neither.
func (o Operator) Route(role string) (llm workflow.LLM, own, ok bool) {
	if l, ok := o.Roles[role]; ok {
		return l, true, true
	}
	if o.LLM != nil {
		return *o.LLM, false, true
	}
	return workflow.LLM{}, false, false
}

// Load reads the operator's file and every bundle it lists, and checks them
// together. Relative paths are resolved against the directory of the file. It
// looks up no executable, reads no environment variable and runs nothing.
func Load(path string) (Catalog, error) {
	c, err := load(path)
	if err != nil {
		return Catalog{}, fmt.Errorf("catalog %s: %w", path, err)
	}
	return c, nil
}

func load(path string) (Catalog, error) {
	base, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return Catalog{}, err
	}
	f, err := os.Open(path)
	if err != nil {
		return Catalog{}, err
	}
	defer f.Close()
	var o Operator
	if err := decode(f, &o); err != nil {
		return Catalog{}, err
	}
	if err := o.validate(); err != nil {
		return Catalog{}, err
	}
	for _, t := range o.Tools {
		t.Resolve(base)
	}

	c := Catalog{Operator: o}
	dirs := map[string]string{} // Workflow ID to bundle directory.
	for _, dir := range o.Workflows {
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(base, dir)
		}
		b, err := LoadBundle(dir)
		if err != nil {
			return Catalog{}, err
		}
		id := b.Workflow.ID
		if first, ok := dirs[id]; ok {
			return Catalog{}, fmt.Errorf("workflow %q: declared by both bundle %s and bundle %s", id, first, b.Dir)
		}
		dirs[id] = b.Dir
		c.Bundles = append(c.Bundles, b)
	}
	slices.SortFunc(c.Bundles, func(a, b Bundle) int { return strings.Compare(a.Workflow.ID, b.Workflow.ID) })
	return c, c.check()
}

// validate checks what the operator's file says by itself.
func (o Operator) validate() error {
	switch {
	case o.Version != 1:
		return fmt.Errorf("version must be 1, not %d", o.Version)
	case strings.TrimSpace(o.Authority) == "":
		return errors.New("authority is required")
	case len(o.Workflows) == 0:
		return errors.New("at least one workflow is required")
	}
	if o.LLM != nil {
		if err := o.LLM.Validate("llm"); err != nil {
			return err
		}
	}
	for _, role := range slices.Sorted(maps.Keys(o.Roles)) {
		if err := o.Roles[role].Validate(fmt.Sprintf("roles[%q]", role)); err != nil {
			return err
		}
	}
	if err := o.Limits.Validate(); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, t := range o.Tools {
		if strings.TrimSpace(t.ID) == "" || strings.TrimSpace(t.ID) != t.ID {
			return fmt.Errorf("invalid tool id %q", t.ID)
		}
		if seen[t.ID] {
			return fmt.Errorf("duplicate tool %q", t.ID)
		}
		seen[t.ID] = true
		if err := t.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// check applies the rules that need both the operator's file and the bundles.
func (c Catalog) check() error {
	o := c.Operator
	roles, workflows := map[string]bool{}, map[string]bool{}
	for _, b := range c.Bundles {
		workflows[b.Workflow.ID] = true
		for _, name := range slices.Sorted(maps.Keys(b.Agents)) {
			role := b.Agents[name].Role
			roles[role] = true
			if _, _, ok := o.Route(role); !ok {
				return fmt.Errorf("bundle %s: agent %q: role %q has no entry in roles and there is no llm", b.Dir, name, role)
			}
		}
	}
	for _, role := range slices.Sorted(maps.Keys(o.Roles)) {
		if !roles[role] {
			return fmt.Errorf("roles: no agent has role %q", role)
		}
	}

	tools := map[string]workflow.Tool{}
	for _, t := range o.Tools {
		tools[t.ID] = t
	}
	for _, id := range slices.Sorted(maps.Keys(o.Grants)) {
		if !workflows[id] {
			return fmt.Errorf("grants: workflow %q is not loaded", id)
		}
		seen := map[string]bool{}
		for _, tool := range o.Grants[id] {
			t, ok := tools[tool]
			switch {
			case !ok:
				return fmt.Errorf("grants: workflow %q: tool %q is not declared", id, tool)
			case t.Command == nil:
				return fmt.Errorf("grants: workflow %q: tool %q has no command", id, tool)
			case seen[tool]:
				return fmt.Errorf("grants: workflow %q: tool %q is granted twice", id, tool)
			}
			seen[tool] = true
		}
	}

	for _, b := range c.Bundles {
		id := b.Workflow.ID
		for _, name := range slices.Sorted(maps.Keys(b.Agents)) {
			a := b.Agents[name]
			for _, tool := range a.Tools {
				if _, ok := tools[tool]; !ok {
					return fmt.Errorf("bundle %s: agent %q: tool %q is not declared", b.Dir, name, tool)
				}
				if !slices.Contains(o.Grants[id], tool) {
					return fmt.Errorf("bundle %s: agent %q: tool %q is not granted to workflow %q", b.Dir, name, tool, id)
				}
			}
			// As in workflow.Config: a plan provider's CLI cannot call agency
			// tools, so they need an API fallback.
			if l, _, _ := o.Route(a.Role); l.IsPlan() && len(a.Tools) > 0 && l.Fallback == nil {
				return fmt.Errorf("bundle %s: agent %q declares tools, but its role %q runs on plan provider %q, which cannot call agency tools: add a fallback, which receives them", b.Dir, name, a.Role, l.Provider)
			}
		}
	}
	return nil
}

// LoadBundle reads one bundle, without the operator's rules. No file outside
// dir is read, whatever links it holds.
func LoadBundle(dir string) (Bundle, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return Bundle{}, fmt.Errorf("bundle %s: %w", dir, err)
	}
	b, err := loadBundle(abs)
	if err != nil {
		return Bundle{}, fmt.Errorf("bundle %s: %w", abs, err)
	}
	return b, nil
}

func loadBundle(dir string) (Bundle, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return Bundle{}, err
	}
	defer root.Close()

	f, err := root.Open(bundleFile)
	if err != nil {
		return Bundle{}, fmt.Errorf("%s: %w", bundleFile, err)
	}
	defer f.Close()
	var file struct {
		Description string           `json:"description"`
		Workflow    json.RawMessage  `json:"workflow"`
		Agents      map[string]Agent `json:"agents"`
	}
	if err := decode(f, &file); err != nil {
		return Bundle{}, fmt.Errorf("%s: %w", bundleFile, err)
	}
	def, err := flow.Decode(bytes.NewReader(file.Workflow))
	if err != nil {
		return Bundle{}, fmt.Errorf("%s: workflow: %w", bundleFile, err)
	}
	b := Bundle{
		Dir:         dir,
		Description: file.Description,
		Workflow:    def,
		Agents:      file.Agents,
		Skills:      map[string]workflow.Skill{},
	}

	named := def.Agents()
	for _, name := range named {
		if _, ok := b.Agents[name]; !ok {
			return Bundle{}, fmt.Errorf("agent %q: named by workflow %q but not declared", name, def.ID)
		}
	}
	names := slices.Sorted(maps.Keys(b.Agents))
	for _, name := range names {
		if !slices.Contains(named, name) {
			return Bundle{}, fmt.Errorf("agent %q: declared but not named by any step of workflow %q", name, def.ID)
		}
	}

	var skills *os.Root
	defer func() {
		if skills != nil {
			_ = skills.Close()
		}
	}()
	for _, name := range names {
		a := b.Agents[name]
		if err := a.validate(); err != nil {
			return Bundle{}, fmt.Errorf("agent %q: %w", name, err)
		}
		for _, id := range a.Skills {
			if _, ok := b.Skills[id]; ok {
				continue
			}
			if skills == nil {
				if skills, err = root.OpenRoot(skillsDir); err != nil {
					return Bundle{}, fmt.Errorf("agent %q: skill %q: open skills directory: %w", name, id, err)
				}
			}
			s, err := workflow.ReadSkill(skills, id)
			if err != nil {
				return Bundle{}, fmt.Errorf("agent %q: skill %q: %w", name, id, err)
			}
			b.Skills[id] = s
		}
	}
	return b, nil
}

// validate checks what an agent's declaration says by itself.
func (a Agent) validate() error {
	switch {
	case strings.TrimSpace(a.Role) == "":
		return errors.New("no role")
	case strings.TrimSpace(a.Role) != a.Role:
		return fmt.Errorf("role %q has space at an end", a.Role)
	case strings.TrimSpace(a.Instructions) == "" && len(a.Skills) == 0:
		return errors.New("needs instructions or at least one skill")
	}
	for _, list := range []struct {
		kind string
		ids  []string
	}{{"skill", a.Skills}, {"tool", a.Tools}} {
		seen := map[string]bool{}
		for _, id := range list.ids {
			if seen[id] {
				return fmt.Errorf("%s %q is listed twice", list.kind, id)
			}
			seen[id] = true
		}
	}
	return nil
}

// decode reads one JSON object of at most maxFileBytes into v, refusing a key
// given twice and an unknown field.
func decode(r io.Reader, v any) error {
	data, err := io.ReadAll(io.LimitReader(r, maxFileBytes+1))
	if err != nil {
		return err
	}
	if len(data) > maxFileBytes {
		return fmt.Errorf("larger than %d bytes", maxFileBytes)
	}
	if err := strictjson.CheckObject(data); err != nil {
		return err
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	return d.Decode(v)
}
