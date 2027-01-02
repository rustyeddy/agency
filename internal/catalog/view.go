package catalog

// Read-only views of a loaded catalog. Every list is sorted by ID or name,
// except an agent's skills and tools, which keep their declared order, and an
// empty list is never nil, so that it encodes as [].

import (
	"cmp"
	"encoding/json"
	"maps"
	"slices"

	"github.com/rustyeddy/agency/engine/flow"
)

// WorkflowInfo is one workflow of the catalog.
type WorkflowInfo struct {
	ID          string                `json:"id"`
	Version     string                `json:"version"`
	Description string                `json:"description"`
	Dir         string                `json:"dir"` // The bundle directory.
	Initial     string                `json:"initial"`
	States      map[string]flow.State `json:"states"`
	Agents      []WorkflowAgent       `json:"agents"`
}

// WorkflowAgent is an agent of a bundle.
type WorkflowAgent struct {
	Name string `json:"name"`
	Role string `json:"role"`
}

// AgentInfo is one definition of an agent name and the workflows that use it.
type AgentInfo struct {
	Name         string         `json:"name"`
	Role         string         `json:"role"`
	Description  string         `json:"description"`
	Instructions string         `json:"instructions"`
	Skills       []string       `json:"skills"`
	SkillContent []SkillContent `json:"skill_content"` // The loaded Skills, in their order.
	Tools        []string       `json:"tools"`
	Workflows    []string       `json:"workflows"`
}

// SkillContent is what a skill of an agent holds.
type SkillContent struct {
	ID           string `json:"id"`
	Description  string `json:"description"`
	Instructions string `json:"instructions"`
}

// SkillInfo is one definition of a skill ID and the workflows that use it.
type SkillInfo struct {
	ID           string   `json:"id"`
	Description  string   `json:"description"`
	Instructions string   `json:"instructions"`
	Workflows    []string `json:"workflows"`
}

// RoleInfo is a role of some agent, or one allowed to registered workflows, and
// the route it runs on.
type RoleInfo struct {
	Name     string      `json:"name"`
	OwnRoute bool        `json:"own_route"` // False if it is the default llm.
	Provider string      `json:"provider"`
	Model    string      `json:"model"`
	Fallback *RouteInfo  `json:"fallback"`
	Agents   []RoleAgent `json:"agents"`
	// Registered says that registered workflows may use the role.
	Registered bool `json:"registered,omitempty"`
}

// RouteInfo is a provider and model. It leaves out the rest of a route.
type RouteInfo struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// RoleAgent is an agent that has a role, in one workflow.
type RoleAgent struct {
	Name     string `json:"name"`
	Workflow string `json:"workflow"`
}

// Workflows returns the workflows, sorted by ID.
func (c Catalog) Workflows() []WorkflowInfo {
	out := []WorkflowInfo{}
	for _, b := range c.Bundles { // Sorted by workflow ID.
		agents := []WorkflowAgent{}
		for _, name := range slices.Sorted(maps.Keys(b.Agents)) {
			agents = append(agents, WorkflowAgent{Name: name, Role: b.Agents[name].Role})
		}
		out = append(out, WorkflowInfo{
			ID:          b.Workflow.ID,
			Version:     b.Workflow.Version,
			Description: b.Description,
			Dir:         b.Dir,
			Initial:     b.Workflow.Initial,
			States:      b.Workflow.States,
			Agents:      agents,
		})
	}
	return out
}

// Agents returns the agents, sorted by name. Agent names are local to a bundle,
// so a name has one entry for each different definition of it, which includes
// the content of its skills. Those of one name are in the order of their first
// workflow.
func (c Catalog) Agents() []AgentInfo {
	out := []AgentInfo{}
	index := map[string]int{} // Definition to its entry.
	for _, b := range c.Bundles {
		for _, name := range slices.Sorted(maps.Keys(b.Agents)) {
			a := b.Agents[name]
			info := AgentInfo{
				Name:         name,
				Role:         a.Role,
				Description:  a.Description,
				Instructions: a.Instructions,
				Skills:       append([]string{}, a.Skills...),
				SkillContent: []SkillContent{},
				Tools:        append([]string{}, a.Tools...),
			}
			for _, id := range a.Skills {
				s := b.Skills[id]
				info.SkillContent = append(info.SkillContent, SkillContent{ID: id, Description: s.Description, Instructions: s.Instructions})
			}
			key := definitionKey(info)
			i, ok := index[key]
			if !ok {
				i = len(out)
				index[key] = i
				out = append(out, info)
			}
			out[i].Workflows = append(out[i].Workflows, b.Workflow.ID)
		}
	}
	slices.SortStableFunc(out, func(a, b AgentInfo) int { return cmp.Compare(a.Name, b.Name) })
	return out
}

// Skills returns the skills that some agent names, sorted by ID, with an entry
// for each different content of an ID, as for Agents.
func (c Catalog) Skills() []SkillInfo {
	out := []SkillInfo{}
	index := map[string]int{}
	for _, b := range c.Bundles {
		for _, id := range slices.Sorted(maps.Keys(b.Skills)) {
			s := b.Skills[id]
			info := SkillInfo{ID: id, Description: s.Description, Instructions: s.Instructions}
			key := definitionKey(info)
			i, ok := index[key]
			if !ok {
				i = len(out)
				index[key] = i
				out = append(out, info)
			}
			out[i].Workflows = append(out[i].Workflows, b.Workflow.ID)
		}
	}
	slices.SortStableFunc(out, func(a, b SkillInfo) int { return cmp.Compare(a.ID, b.ID) })
	return out
}

// Roles returns the roles of all agents and those allowed to registered
// workflows, sorted by name.
func (c Catalog) Roles() []RoleInfo {
	agents := map[string][]RoleAgent{}
	for _, b := range c.Bundles {
		for name, a := range b.Agents {
			agents[a.Role] = append(agents[a.Role], RoleAgent{Name: name, Workflow: b.Workflow.ID})
		}
	}
	registered := map[string]bool{}
	if r := c.Operator.Registered; r != nil {
		for _, role := range r.Roles {
			registered[role] = true
			if agents[role] == nil {
				agents[role] = []RoleAgent{}
			}
		}
	}
	out := []RoleInfo{}
	for _, role := range slices.Sorted(maps.Keys(agents)) {
		llm, own, _ := c.Operator.Route(role) // Load checked that there is one.
		info := RoleInfo{Name: role, OwnRoute: own, Provider: llm.Provider, Model: llm.Model, Agents: agents[role],
			Registered: registered[role]}
		if f := llm.Fallback; f != nil {
			info.Fallback = &RouteInfo{Provider: f.Provider, Model: f.Model}
		}
		slices.SortFunc(info.Agents, func(a, b RoleAgent) int {
			return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Workflow, b.Workflow))
		})
		out = append(out, info)
	}
	return out
}

// definitionKey is equal for equal definitions.
func definitionKey(definition any) string {
	data, _ := json.Marshal(definition) // Structs of strings always encode.
	return string(data)
}
