package workflow

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

var skillIDPattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

func validSkillID(id string) bool { return len(id) <= 63 && skillIDPattern.MatchString(id) }

// Load resolves file-backed skills and the journal directory relative to the
// configuration file. Legacy
// inline instructions remain supported. No filesystem access occurs during runs.
func Load(path string) (Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return Config{}, err
	}
	c, err := decode(f)
	_ = f.Close()
	if err != nil {
		return c, err
	}
	dir := c.SkillsDir
	if dir == "" {
		dir = "skills"
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(filepath.Dir(path), dir)
	}
	var root *os.Root
	defer func() {
		if root != nil {
			_ = root.Close()
		}
	}()
	for i, s := range c.Skills {
		// Validate the ID before it is used to build a filesystem path.
		if !validSkillID(s.ID) {
			return c, fmt.Errorf("invalid skill id %q", s.ID)
		}
		if strings.TrimSpace(s.Instructions) != "" {
			continue
		}
		if root == nil {
			root, err = os.OpenRoot(dir)
			if err != nil {
				return c, fmt.Errorf("skill %q: open skills directory %s: %w", s.ID, dir, err)
			}
		}
		loaded, err := ReadSkill(root, s.ID)
		if err != nil {
			return c, fmt.Errorf("skill %q (%s): %w", s.ID, filepath.Join(dir, s.ID, "SKILL.md"), err)
		}
		c.Skills[i] = loaded
	}
	base, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return c, err
	}
	for _, t := range c.Tools {
		t.Resolve(base)
	}
	if c.JournalDir != "" && !filepath.IsAbs(c.JournalDir) {
		c.JournalDir = filepath.Join(filepath.Dir(path), c.JournalDir)
	}
	return c, c.Validate()
}

// ReadSkill reads and parses <id>/SKILL.md under root, a skills directory.
func ReadSkill(root *os.Root, id string) (Skill, error) {
	// Validate the ID before it is used to build a filesystem path.
	if !validSkillID(id) {
		return Skill{}, fmt.Errorf("invalid skill id %q", id)
	}
	data, err := root.ReadFile(filepath.Join(id, "SKILL.md"))
	if err != nil {
		return Skill{}, err
	}
	return parseSkill(id, string(data))
}

// ParseSkill parses the text of the SKILL.md of a skill.
func ParseSkill(id, text string) (Skill, error) {
	if !validSkillID(id) {
		return Skill{}, fmt.Errorf("invalid skill id %q", id)
	}
	return parseSkill(id, text)
}

func parseSkill(id, text string) (Skill, error) {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	if len(lines) == 0 || lines[0] != "---" {
		return Skill{}, fmt.Errorf("missing YAML frontmatter opening ---")
	}
	end := 1
	for end < len(lines) && lines[end] != "---" {
		end++
	}
	if end == len(lines) {
		return Skill{}, fmt.Errorf("missing YAML frontmatter closing ---")
	}
	var fields map[string]yaml.Node
	if err := yaml.Unmarshal([]byte(strings.Join(lines[1:end], "\n")), &fields); err != nil {
		return Skill{}, fmt.Errorf("invalid YAML frontmatter: %w", err)
	}
	for _, key := range []string{"name", "description"} {
		n := fields[key]
		if n.Kind != yaml.ScalarNode || n.Tag != "!!str" || strings.TrimSpace(n.Value) == "" {
			return Skill{}, fmt.Errorf("frontmatter %s must be a nonempty string", key)
		}
	}
	if fields["name"].Value != id {
		return Skill{}, fmt.Errorf("frontmatter name %q does not match skill id %q", fields["name"].Value, id)
	}
	body := strings.TrimSpace(strings.Join(lines[end+1:], "\n"))
	if body == "" {
		return Skill{}, fmt.Errorf("empty Markdown instructions")
	}
	return Skill{ID: id, Description: strings.TrimSpace(fields["description"].Value), Instructions: body}, nil
}
