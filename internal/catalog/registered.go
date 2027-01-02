package catalog

// Registered workflows are brought by a client and not listed by the operator,
// who says once which roles and tools they may use.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"

	"github.com/rustyeddy/agency/internal/workflow"
)

// Registered is the operator's leave to register workflows.
type Registered struct {
	Roles []string `json:"roles"`
	Tools []string `json:"tools,omitempty"` // Granted to every registered workflow.
}

// validate checks the leave against the routes and tools of the operator's file.
func (r Registered) validate(o Operator) error {
	if len(r.Roles) == 0 {
		return errors.New("registered: at least one role is required")
	}
	seen := map[string]bool{}
	for _, role := range r.Roles {
		if seen[role] {
			return fmt.Errorf("registered: role %q is listed twice", role)
		}
		seen[role] = true
		if _, _, ok := o.Route(role); !ok {
			return fmt.Errorf("registered: role %q has no entry in roles and there is no llm", role)
		}
	}
	clear(seen)
	for _, id := range r.Tools {
		i := slices.IndexFunc(o.Tools, func(t workflow.Tool) bool { return t.ID == id })
		switch {
		case i < 0:
			return fmt.Errorf("registered: tool %q is not declared", id)
		case o.Tools[i].Command == nil:
			return fmt.Errorf("registered: tool %q has no command", id)
		case seen[id]:
			return fmt.Errorf("registered: tool %q is listed twice", id)
		}
		seen[id] = true
	}
	return nil
}

// CheckRegistered applies the rules that a registered bundle must satisfy under
// the operator's file: every role and tool is one that registered workflows may
// use, and the rules of CheckBundle about routes and plan providers hold. The
// grants, which are for workflows of the catalog, play no part.
func (o Operator) CheckRegistered(b Bundle) error {
	leave := o.Registered
	if leave == nil {
		return fmt.Errorf("bundle %s: the operator's file allows no registered workflows", b.name())
	}
	for _, name := range slices.Sorted(maps.Keys(b.Agents)) {
		if role := b.Agents[name].Role; !slices.Contains(leave.Roles, role) {
			return fmt.Errorf("bundle %s: agent %q: role %q is not allowed to registered workflows", b.name(), name, role)
		}
	}
	return o.checkBundle(b, func(tool string) error {
		if !slices.Contains(leave.Tools, tool) {
			return fmt.Errorf("tool %q is not allowed to registered workflows", tool)
		}
		return nil
	})
}

// BundleObject is the JSON object that DecodeBundle reads.
type BundleObject struct {
	Description string            `json:"description"`
	Workflow    json.RawMessage   `json:"workflow"` // A flow.Definition.
	Agents      map[string]Agent  `json:"agents"`
	Skills      map[string]string `json:"skills"`
}

// DecodeBundle reads, from one JSON object of at most 1 MiB, what a bundle
// directory holds: the fields of workflow.json, and under "skills" the text of
// each SKILL.md by its ID. The bundle has no Dir. No file is read, and the
// operator's rules are not applied.
func DecodeBundle(r io.Reader) (Bundle, error) {
	var value BundleObject
	if err := decode(r, &value); err != nil {
		return Bundle{}, fmt.Errorf("bundle: %w", err)
	}
	b, err := newBundle(value.Description, value.Workflow, value.Agents)
	if err != nil {
		return Bundle{}, fmt.Errorf("bundle: %w", err)
	}
	err = b.assemble(func(id string) (workflow.Skill, error) {
		text, ok := value.Skills[id]
		if !ok {
			return workflow.Skill{}, errors.New("not given")
		}
		return workflow.ParseSkill(id, text)
	})
	if err != nil {
		return Bundle{}, fmt.Errorf("bundle %s: %w", b.name(), err)
	}
	for _, id := range slices.Sorted(maps.Keys(value.Skills)) {
		if _, ok := b.Skills[id]; !ok {
			return Bundle{}, fmt.Errorf("bundle %s: skill %q: given but not named by any agent", b.name(), id)
		}
	}
	return b, nil
}
