package main

import (
	"strings"
	"testing"

	"github.com/rustyeddy/agency/internal/catalog"
)

func TestCatalogRegisteredRoles(t *testing.T) {
	root := t.TempDir()
	writeBundle(t, root, "one", "Write.", "Do it.")
	file := writeCatalog(t, root, testLLM, "one")
	writeFile(t, file, `{"version": 1, "authority": "Read only.", "llm": `+testLLM+`, "workflows": ["one"],
		"registered": {"roles": ["Researcher"]}}`)

	wantAll(t, catalogOutput(t, file, "role", "list"), "Researcher", "Writer", "Allowed to registered workflows: Researcher")
	wantAll(t, catalogOutput(t, file, "role", "show", "Researcher"), "Registered workflows: may use this role", "Agents: none")
	if out := catalogOutput(t, file, "role", "show", "Writer"); strings.Contains(out, "Registered") {
		t.Errorf("role Writer:\n%s", out)
	}

	var roles []catalog.RoleInfo
	out := catalogJSON(t, &roles, file, "role", "list")
	if len(roles) != 2 || !roles[0].Registered || roles[1].Registered || strings.Count(out, `"registered"`) != 1 {
		t.Errorf("roles = %s", out)
	}
	var role shownRole
	out = catalogJSON(t, &role, file, "role", "show", "Researcher")
	if !role.Registered {
		t.Errorf("role = %s", out)
	}
	wantAll(t, out, `"registered": true`, `"agents": []`)
}
