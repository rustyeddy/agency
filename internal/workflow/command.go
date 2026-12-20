package workflow

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ErrToolRefused marks a tool call that was not executed: not permitted,
// not connected, or with arguments that do not match the declaration.
var ErrToolRefused = errors.New("tool call refused")

// Limits and defaults for command tools.
const (
	DefaultCommandTimeoutSeconds = 30
	MaxCommandTimeoutSeconds     = 600
	DefaultMaxOutputBytes        = 64 << 10 // Per stream.
	MaxMaxOutputBytes            = 1 << 20
	DefaultMaxLength             = 256
	MaxMaxLength                 = 4096
)

// CommandSpec declares a tool that runs one executable. The model never
// supplies the executable or a shell string; it supplies only the declared
// Params, which are mapped onto the argument list after Args.
//
// The engine cannot prove that a command is read-only. ReadOnly is the
// operator's statement that it is, and is required: the operator who declares
// the command is responsible for that claim.
type CommandSpec struct {
	ReadOnly bool `json:"read_only"`
	// Executable is an absolute path, a path relative to the configuration
	// file, or a bare name looked up once, at startup, on PATH.
	Executable string   `json:"executable"`
	Args       []string `json:"args,omitempty"` // Fixed leading arguments.
	Params     []Param  `json:"params,omitempty"`
	// TimeoutSeconds defaults to 30 (at most 600). MaxOutputBytes bounds each
	// of stdout and stderr and defaults to 64 KiB (at most 1 MiB).
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
	MaxOutputBytes int `json:"max_output_bytes,omitempty"`
	// Env lists the environment variable names passed through to the command,
	// in addition to LC_ALL=C. Nothing else is inherited.
	Env []string `json:"env,omitempty"`
	// WorkDir is the working directory: relative paths are resolved against
	// the configuration file, and the default is the configuration file's
	// directory.
	WorkDir string `json:"workdir,omitempty"`
	// InRepo makes the command run in the target repository named with
	// `agency run --repo`, instead of WorkDir (the two are exclusive). Fixed
	// Args may use the placeholders in RepoPlaceholders. A configuration with
	// such a tool cannot run without --repo.
	InRepo bool `json:"in_repo,omitempty"`
}

// RepoPlaceholders are the values an in_repo tool's fixed Args may name, such
// as {head}: the pinned commits and pull request number of the run, which the
// model cannot change.
var RepoPlaceholders = []string{"base", "head", "pr"}

var placeholder = regexp.MustCompile(`\{[^{}]*\}`)

// Param is an argument the model may supply. With Flag it becomes the single
// argv element Flag=value (a boolean becomes Flag alone, when true); without,
// it is a positional argument, appended in declaration order.
type Param struct {
	Name        string   `json:"name"`
	Type        string   `json:"type"` // string, integer or boolean.
	Description string   `json:"description"`
	Required    bool     `json:"required,omitempty"`
	Flag        string   `json:"flag,omitempty"`
	Enum        []string `json:"enum,omitempty"`       // Strings only.
	Pattern     string   `json:"pattern,omitempty"`    // Strings only; anchored ^...$, matched against the whole value.
	MaxLength   int      `json:"max_length,omitempty"` // Strings only, in bytes; default 256.
}

var (
	paramName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	flagName  = regexp.MustCompile(`^--?[A-Za-z0-9][A-Za-z0-9._-]*$`)
	envName   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	toolName  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`) // What both providers accept.
)

func (p Param) maxLength() int {
	if p.MaxLength == 0 {
		return DefaultMaxLength
	}
	return p.MaxLength
}

// cleanString reports whether s is usable as one argument: UTF-8, no NUL or
// other control characters.
func cleanString(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsFunc(s, unicode.IsControl)
}

func (p Param) positional() bool { return p.Flag == "" }

func (c *CommandSpec) validate(id string) error {
	where := fmt.Sprintf("tool %q", id)
	switch {
	case !toolName.MatchString(id):
		return fmt.Errorf("%s: a command tool id must match %s", where, toolName)
	case !c.ReadOnly:
		return fmt.Errorf(`%s: command must declare "read_only": true; the operator is responsible for the command not changing anything`, where)
	case strings.TrimSpace(c.Executable) == "" || !cleanString(c.Executable):
		return fmt.Errorf("%s: executable is required and must not contain control characters", where)
	case c.TimeoutSeconds < 0 || c.TimeoutSeconds > MaxCommandTimeoutSeconds:
		return fmt.Errorf("%s: timeout_seconds must be between 0 and %d", where, MaxCommandTimeoutSeconds)
	case c.MaxOutputBytes < 0 || c.MaxOutputBytes > MaxMaxOutputBytes:
		return fmt.Errorf("%s: max_output_bytes must be between 0 and %d", where, MaxMaxOutputBytes)
	case !cleanString(c.WorkDir):
		return fmt.Errorf("%s: workdir must not contain control characters", where)
	}
	if c.InRepo && c.WorkDir != "" {
		return fmt.Errorf("%s: in_repo and workdir are exclusive", where)
	}
	for _, a := range c.Args {
		if !cleanString(a) {
			return fmt.Errorf("%s: fixed args must not contain control characters", where)
		}
		for _, m := range placeholder.FindAllString(a, -1) {
			// Braces mean nothing to other tools, so only in_repo ones are checked.
			if c.InRepo && !slices.Contains(RepoPlaceholders, m[1:len(m)-1]) {
				return fmt.Errorf("%s: arg %q: unknown placeholder %s (want one of %v)", where, a, m, RepoPlaceholders)
			}
		}
	}
	seenEnv := map[string]bool{}
	for _, n := range c.Env {
		if !envName.MatchString(n) || seenEnv[n] {
			return fmt.Errorf("%s: env %q is not a unique variable name", where, n)
		}
		seenEnv[n] = true
	}
	seen := map[string]bool{}
	for _, p := range c.Params {
		pw := fmt.Sprintf("%s param %q", where, p.Name)
		if !paramName.MatchString(p.Name) || seen[p.Name] {
			return fmt.Errorf("%s: name must be unique and match %s", pw, paramName)
		}
		seen[p.Name] = true
		if strings.TrimSpace(p.Description) == "" {
			return fmt.Errorf("%s: description is required", pw)
		}
		if p.Flag != "" && !flagName.MatchString(p.Flag) {
			return fmt.Errorf("%s: flag must look like --name and contain no '='", pw)
		}
		switch p.Type {
		case "string":
		case "integer", "boolean":
			if p.Enum != nil || p.Pattern != "" || p.MaxLength != 0 {
				return fmt.Errorf("%s: enum, pattern and max_length apply only to strings", pw)
			}
			if p.Type == "boolean" && p.Flag == "" {
				return fmt.Errorf("%s: a boolean needs a flag", pw)
			}
		default:
			return fmt.Errorf("%s: type must be string, integer or boolean", pw)
		}
		if p.positional() && !p.Required {
			// An omitted optional positional would shift the later ones.
			return fmt.Errorf("%s: a positional param (no flag) must be required", pw)
		}
		if p.MaxLength < 0 || p.MaxLength > MaxMaxLength {
			return fmt.Errorf("%s: max_length must be between 0 and %d", pw, MaxMaxLength)
		}
		if p.Pattern != "" {
			if !strings.HasPrefix(p.Pattern, "^") || !strings.HasSuffix(p.Pattern, "$") {
				return fmt.Errorf("%s: pattern must be anchored with ^ and $", pw)
			}
			if _, err := regexp.Compile(p.Pattern); err != nil {
				return fmt.Errorf("%s: pattern: %w", pw, err)
			}
		}
		for _, v := range p.Enum {
			if v == "" || !cleanString(v) || len(v) > p.maxLength() || (p.positional() && v[0] == '-') {
				return fmt.Errorf("%s: enum value %q is empty, unclean, too long, or starts with '-' for a positional param", pw, v)
			}
		}
	}
	return nil
}

// Schema returns the JSON Schema of the arguments the model may supply.
func (c *CommandSpec) Schema() json.RawMessage {
	type prop struct {
		Type        string   `json:"type"`
		Description string   `json:"description"`
		Enum        []string `json:"enum,omitempty"`
		Pattern     string   `json:"pattern,omitempty"`
		MaxLength   int      `json:"maxLength,omitempty"`
	}
	props, required := map[string]prop{}, []string{}
	for _, p := range c.Params {
		pr := prop{Type: p.Type, Description: p.Description, Enum: p.Enum, Pattern: p.Pattern}
		if p.Type == "string" {
			pr.MaxLength = p.maxLength()
		}
		props[p.Name] = pr
		if p.Required {
			required = append(required, p.Name)
		}
	}
	data, _ := json.Marshal(map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false})
	return data
}

// Argv validates the model's JSON arguments against the declaration and
// returns the full argument list (after the executable). Every failure wraps
// ErrToolRefused.
func (c *CommandSpec) Argv(input json.RawMessage) ([]string, error) {
	args, err := c.argv(input)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrToolRefused, err)
	}
	return args, nil
}

func (c *CommandSpec) argv(input json.RawMessage) ([]string, error) {
	var given map[string]json.RawMessage
	if len(bytes.TrimSpace(input)) == 0 {
		input = json.RawMessage("{}")
	}
	if err := json.Unmarshal(input, &given); err != nil || given == nil {
		return nil, errors.New("arguments must be a JSON object")
	}
	for name := range given {
		if !slices.ContainsFunc(c.Params, func(p Param) bool { return p.Name == name }) {
			return nil, fmt.Errorf("unknown parameter %q", name)
		}
	}
	argv := slices.Clone(c.Args)
	for _, p := range c.Params {
		raw, ok := given[p.Name]
		if !ok {
			if p.Required {
				return nil, fmt.Errorf("missing required parameter %q", p.Name)
			}
			continue
		}
		var v string
		switch p.Type {
		case "string":
			var err error
			if v, err = p.stringValue(raw); err != nil {
				return nil, fmt.Errorf("parameter %q: %w", p.Name, err)
			}
		case "integer":
			if _, err := strconv.ParseInt(string(raw), 10, 64); err != nil {
				return nil, fmt.Errorf("parameter %q must be an integer", p.Name)
			}
			v = string(raw)
		case "boolean":
			switch string(raw) {
			case "true":
				argv = append(argv, p.Flag)
				continue
			case "false":
				continue
			}
			return nil, fmt.Errorf("parameter %q must be a boolean", p.Name)
		}
		switch {
		case !p.positional():
			argv = append(argv, p.Flag+"="+v)
		case strings.HasPrefix(v, "-"):
			return nil, fmt.Errorf("parameter %q must not start with '-'", p.Name)
		default:
			argv = append(argv, v)
		}
	}
	return argv, nil
}

func (p Param) stringValue(raw json.RawMessage) (string, error) {
	var v string
	if err := json.Unmarshal(raw, &v); err != nil || string(raw) == "null" {
		return "", errors.New("must be a string")
	}
	switch {
	case v == "":
		return "", errors.New("must not be empty")
	case !cleanString(v):
		return "", errors.New("must not contain control characters")
	case len(v) > p.maxLength():
		return "", fmt.Errorf("longer than %d bytes", p.maxLength())
	case p.Enum != nil && !slices.Contains(p.Enum, v):
		return "", fmt.Errorf("must be one of %q", p.Enum)
	}
	if p.Pattern != "" {
		// Group the pattern: in ^a|b$ the anchors bind to one alternative each,
		// so on its own it would accept any value that starts with a.
		if re, err := regexp.Compile(`\A(?:` + p.Pattern + `)\z`); err != nil || !re.MatchString(v) {
			return "", errors.New("does not match the required pattern")
		}
	}
	return v, nil
}

// CommandResult is the JSON output of a command tool, as returned to the
// model and journaled. ExitCode is -1 when the command did not exit normally
// (timeout, signal). Output beyond the limit is dropped, and the matching
// Truncated field says so; the Bytes fields count everything produced.
type CommandResult struct {
	ExitCode        int    `json:"exit_code"`
	TimedOut        bool   `json:"timed_out,omitempty"`
	Stdout          string `json:"stdout"`
	Stderr          string `json:"stderr"`
	StdoutBytes     int64  `json:"stdout_bytes"`
	StderrBytes     int64  `json:"stderr_bytes"`
	StdoutTruncated bool   `json:"stdout_truncated,omitempty"`
	StderrTruncated bool   `json:"stderr_truncated,omitempty"`
}

// resolve makes the executable (when it is a path) and the working directory
// absolute against base, the configuration file's directory. A bare name is
// left for lookup on PATH at startup; nothing is resolved against the
// working directory of the process.
func (c *CommandSpec) resolve(base string) {
	if strings.ContainsAny(c.Executable, `/\`) && !filepath.IsAbs(c.Executable) {
		c.Executable = filepath.Join(base, c.Executable)
	}
	switch {
	case c.InRepo:
		// The directory comes from --repo when the tools are built.
	case c.WorkDir == "":
		c.WorkDir = base
	case !filepath.IsAbs(c.WorkDir):
		c.WorkDir = filepath.Join(base, c.WorkDir)
	}
}
