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
	"reflect"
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
	Dir         string // Absolute; empty if the bundle was not read from a directory.
	Description string
	Workflow    flow.Definition
	Agents      map[string]Agent
	Skills      map[string]workflow.Skill // Those the agents name.
}

// name is how messages name the bundle.
func (b Bundle) name() string {
	if b.Dir != "" {
		return b.Dir
	}
	return b.Workflow.ID + "@" + b.Workflow.Version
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
	// Registered is nil unless workflows may be registered.
	Registered *Registered `json:"registered,omitempty"`
	// Daily is nil unless the hosted runs have a daily cap.
	Daily *Daily `json:"daily,omitempty"`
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

// DefaultPath returns where the operator's file is when none is named:
// ~/.config/agency/catalog/agency.json. It does not look at the file.
func DefaultPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "agency", "catalog", "agency.json"), nil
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
	parent, _ := filepath.Split(path) // Unlike Dir, Split does not clean.
	base, err := absDir(parent)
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
	type read struct {
		info os.FileInfo
		id   string
	}
	var done []read // The directories already read.
	twice := func(id, dir string) error {
		return fmt.Errorf("workflow %q: declared by both bundle %s and bundle %s", id, dirs[id], dir)
	}
	for _, dir := range o.Workflows {
		if !filepath.IsAbs(dir) {
			dir = base + string(filepath.Separator) + dir // Join would clean it.
		}
		// A directory listed again is refused without reading it again. If
		// either call fails, LoadBundle reports why.
		var info os.FileInfo
		if abs, err := absDir(dir); err == nil {
			if info, err = os.Stat(abs); err == nil {
				for _, r := range done {
					if os.SameFile(r.info, info) {
						return Catalog{}, twice(r.id, abs)
					}
				}
			}
		}
		b, err := LoadBundle(dir)
		if err != nil {
			return Catalog{}, err
		}
		id := b.Workflow.ID
		if _, ok := dirs[id]; ok {
			return Catalog{}, twice(id, b.Dir)
		}
		dirs[id] = b.Dir
		if info != nil {
			done = append(done, read{info, id})
		}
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
	case len(o.Workflows) == 0 && o.Registered == nil:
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
	if o.Daily != nil {
		if err := o.Daily.validate(); err != nil {
			return err
		}
	}
	if o.Registered != nil {
		return o.Registered.validate(o)
	}
	return nil
}

// check applies the rules that need both the operator's file and the bundles.
func (c Catalog) check() error {
	o := c.Operator
	roles, workflows := map[string]bool{}, map[string]bool{}
	for _, b := range c.Bundles {
		workflows[b.Workflow.ID] = true
		for _, a := range b.Agents {
			roles[a.Role] = true
		}
		if err := o.checkRoutes(b); err != nil {
			return err
		}
	}
	if o.Registered != nil {
		for _, role := range o.Registered.Roles {
			roles[role] = true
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
		if err := o.CheckBundle(b); err != nil {
			return err
		}
	}
	return nil
}

// CheckBundle applies the rules that one bundle must satisfy under the
// operator's file: every role has a route, and every tool is declared, granted
// to the workflow and usable on the route.
func (o Operator) CheckBundle(b Bundle) error {
	id := b.Workflow.ID
	return o.checkBundle(b, func(tool string) error {
		if !slices.Contains(o.Grants[id], tool) {
			return fmt.Errorf("tool %q is not granted to workflow %q", tool, id)
		}
		return nil
	})
}

// checkBundle is what CheckBundle and CheckRegistered share. allowed says why a
// declared tool may not be used, if it may not.
func (o Operator) checkBundle(b Bundle, allowed func(tool string) error) error {
	if err := o.checkRoutes(b); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(b.Agents)) {
		a := b.Agents[name]
		for _, tool := range a.Tools {
			if !slices.ContainsFunc(o.Tools, func(t workflow.Tool) bool { return t.ID == tool }) {
				return fmt.Errorf("bundle %s: agent %q: tool %q is not declared", b.name(), name, tool)
			}
			if err := allowed(tool); err != nil {
				return fmt.Errorf("bundle %s: agent %q: %w", b.name(), name, err)
			}
		}
		// As in workflow.Config: a plan provider's CLI cannot call agency
		// tools, so they need an API fallback.
		if l, _, _ := o.Route(a.Role); l.IsPlan() && len(a.Tools) > 0 && l.Fallback == nil {
			return fmt.Errorf("bundle %s: agent %q declares tools, but its role %q runs on plan provider %q, which cannot call agency tools: add a fallback, which receives them", b.name(), name, a.Role, l.Provider)
		}
	}
	return nil
}

// checkRoutes requires a route for the role of each agent of the bundle.
func (o Operator) checkRoutes(b Bundle) error {
	for _, name := range slices.Sorted(maps.Keys(b.Agents)) {
		role := b.Agents[name].Role
		if _, _, ok := o.Route(role); !ok {
			return fmt.Errorf("bundle %s: agent %q: role %q has no entry in roles and there is no llm", b.name(), name, role)
		}
	}
	return nil
}

// LoadBundle reads one bundle, without the operator's rules. No file outside
// dir is read, whatever links it holds.
func LoadBundle(dir string) (Bundle, error) {
	abs, err := absDir(dir)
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
	b, err := newBundle(file.Description, file.Workflow, file.Agents)
	if err != nil {
		return Bundle{}, fmt.Errorf("%s: %w", bundleFile, err)
	}
	b.Dir = dir

	var skills *os.Root
	defer func() {
		if skills != nil {
			_ = skills.Close()
		}
	}()
	err = b.assemble(func(id string) (workflow.Skill, error) {
		if skills == nil {
			opened, err := root.OpenRoot(skillsDir)
			if err != nil {
				return workflow.Skill{}, fmt.Errorf("open skills directory: %w", err)
			}
			skills = opened
		}
		return workflow.ReadSkill(skills, id)
	})
	if err != nil {
		return Bundle{}, err
	}
	return b, nil
}

// newBundle is a bundle as workflow.json gives it, without its skills.
func newBundle(description string, definition json.RawMessage, agents map[string]Agent) (Bundle, error) {
	def, err := flow.Decode(bytes.NewReader(definition))
	if err != nil {
		return Bundle{}, fmt.Errorf("workflow: %w", err)
	}
	return Bundle{
		Description: description,
		Workflow:    def,
		Agents:      agents,
		Skills:      map[string]workflow.Skill{},
	}, nil
}

// assemble checks the agents against the workflow and loads the skills they
// name.
func (b *Bundle) assemble(skill func(id string) (workflow.Skill, error)) error {
	def := b.Workflow
	named := def.Agents()
	for _, name := range named {
		if _, ok := b.Agents[name]; !ok {
			return fmt.Errorf("agent %q: named by workflow %q but not declared", name, def.ID)
		}
	}
	names := slices.Sorted(maps.Keys(b.Agents))
	for _, name := range names {
		if !slices.Contains(named, name) {
			return fmt.Errorf("agent %q: declared but not named by any step of workflow %q", name, def.ID)
		}
	}

	for _, name := range names {
		a := b.Agents[name]
		if err := a.validate(); err != nil {
			return fmt.Errorf("agent %q: %w", name, err)
		}
		for _, id := range a.Skills {
			if _, ok := b.Skills[id]; ok {
				continue
			}
			s, err := skill(id)
			if err != nil {
				return fmt.Errorf("agent %q: skill %q: %w", name, id, err)
			}
			b.Skills[id] = s
		}
	}
	return nil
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

// decode reads one JSON object of at most maxFileBytes into v, a pointer,
// refusing a key given twice and an unknown field.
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
	if err := checkFields(data, reflect.TypeOf(v).Elem(), "", ""); err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

// checkFields refuses, in a JSON value to be decoded into a t, a field that t
// does not have under exactly that name, and a value of the wrong type.
// encoding/json would match names ignoring case, and its errors do not say
// which agent, role or tool is wrong. The value is the field name of the one
// that parent names; both are empty for the whole file.
func checkFields(data []byte, t reflect.Type, parent, name string) error {
	where := within(parent, name)
	fail := func(err error) error {
		if where == "" {
			return err
		}
		return fmt.Errorf("%s: %w", where, err)
	}
	switch {
	case t == reflect.TypeFor[json.RawMessage]():
		return nil
	case t == reflect.TypeFor[*Daily]() && string(bytes.TrimSpace(data)) == "null":
		// It would decode as no field at all, which is no cap.
		return fail(errors.New("must be an object"))
	case t.Kind() == reflect.Pointer:
		return checkFields(data, t.Elem(), parent, name)
	case t.Kind() == reflect.Struct:
		var object map[string]json.RawMessage
		if err := json.Unmarshal(data, &object); err != nil {
			return fail(errors.New("must be an object"))
		}
		fields := map[string]reflect.Type{}
		for i := range t.NumField() {
			key, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
			fields[key] = t.Field(i).Type
		}
		for _, key := range slices.Sorted(maps.Keys(object)) {
			field, ok := fields[key]
			if !ok {
				return fail(fmt.Errorf("unknown field %q", key))
			}
			if err := checkFields(object[key], field, where, key); err != nil {
				return err
			}
		}
	case t.Kind() == reflect.Map:
		var object map[string]json.RawMessage
		if err := json.Unmarshal(data, &object); err != nil {
			return fail(errors.New("must be an object"))
		}
		for _, key := range slices.Sorted(maps.Keys(object)) {
			var entry string
			switch name {
			case "agents":
				entry = fmt.Sprintf("agent %q", key)
			case "grants":
				entry = fmt.Sprintf("grants: workflow %q", key)
			default:
				entry = fmt.Sprintf("%s[%q]", name, key)
			}
			if err := checkFields(object[key], t.Elem(), within(parent, entry), ""); err != nil {
				return err
			}
		}
	case t.Kind() == reflect.Slice:
		var list []json.RawMessage
		if err := json.Unmarshal(data, &list); err != nil {
			return fail(errors.New("must be an array"))
		}
		for i, v := range list {
			if err := checkFields(v, t.Elem(), within(parent, entryName(v, name, i)), ""); err != nil {
				return err
			}
		}
	default:
		if err := json.Unmarshal(data, reflect.New(t).Interface()); err != nil {
			return fail(err)
		}
	}
	return nil
}

// within names a part of what parent names.
func within(parent, part string) string {
	if parent == "" || part == "" {
		return parent + part
	}
	return parent + ": " + part
}

// entryName names entry i of the list in the field name: a tool by its ID and
// a parameter by its name, if it has one.
func entryName(data []byte, name string, i int) string {
	kind, key := "", ""
	switch name {
	case "tools":
		kind, key = "tool", "id"
	case "params":
		kind, key = "param", "name"
	}
	var object map[string]any
	if kind != "" && json.Unmarshal(data, &object) == nil {
		if id, ok := object[key].(string); ok {
			return fmt.Sprintf("%s %q", kind, id)
		}
	}
	return fmt.Sprintf("%s[%d]", name, i)
}

// absDir returns dir as an absolute path to the directory the system opens for
// it. filepath.Abs removes "name/.." from the text, which is another directory
// if name is a link, so such a path is resolved against the file system.
func absDir(dir string) (string, error) {
	if !slices.Contains(strings.Split(filepath.ToSlash(dir), "/"), "..") {
		return filepath.Abs(dir)
	}
	if !filepath.IsAbs(dir) {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		dir = wd + string(filepath.Separator) + dir // Join would clean it.
	}
	return filepath.EvalSymlinks(dir)
}
