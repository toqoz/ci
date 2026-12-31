package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

const configName = "ci.yaml"

type config struct {
	Groups  []group       `yaml:"groups"`
	Signoff signoffConfig `yaml:"signoff"`

	// dir is the directory of the config file. Steps run relative to it.
	dir string
}

type signoffConfig struct {
	Enabled toggle `yaml:"enabled"`
	Context text   `yaml:"context"`
}

type group struct {
	Name text `yaml:"name"`
	// Parallel is how many steps may run at the same time, or nil for one.
	Parallel *count `yaml:"parallel"`
	Steps    []step `yaml:"steps"`
}

// limit returns how many steps of the group may run at the same time.
func (g group) limit() int {
	if g.Parallel == nil {
		return 1
	}
	return int(*g.Parallel)
}

type step struct {
	Name    text          `yaml:"name"`
	Run     command       `yaml:"run"`
	Cwd     text          `yaml:"cwd"`
	Env     map[text]text `yaml:"env"`
	Timeout timeout       `yaml:"timeout"`
}

// The YAML library converts between scalar types. For example, it reads 1 as a
// string and 2.5 as the integer 2. The types below accept only their own type.
type (
	text   string
	count  int
	toggle bool
)

// matches reports whether two names are the same, ignoring case.
func (t text) matches(other text) bool {
	return strings.EqualFold(string(t), string(other))
}

func (t *text) UnmarshalYAML(node *yaml.Node) error {
	return decodeScalar(node, (*string)(t), "a string", "!!str")
}

func (c *count) UnmarshalYAML(node *yaml.Node) error {
	return decodeScalar(node, (*int)(c), "an integer", "!!int")
}

func (t *toggle) UnmarshalYAML(node *yaml.Node) error {
	return decodeScalar(node, (*bool)(t), "true or false", "!!bool")
}

func decodeScalar(node *yaml.Node, out any, want string, tags ...string) error {
	if node.Kind != yaml.ScalarNode {
		return fmt.Errorf("line %d: expected %s", node.Line, want)
	}
	if !slices.Contains(tags, node.ShortTag()) {
		return fmt.Errorf("line %d: expected %s, not %q", node.Line, want, node.Value)
	}
	return node.Decode(out)
}

// timeout is the limit for a step. The zero value means no limit.
type timeout struct {
	limit time.Duration
	// label is the limit as the config spells it, with a unit.
	label string
}

func (t *timeout) UnmarshalYAML(node *yaml.Node) error {
	errInvalid := fmt.Errorf("line %d: timeout must be a positive duration such as 90s or 20m, or a number of seconds", node.Line)
	if node.Kind != yaml.ScalarNode {
		return errInvalid
	}
	switch node.ShortTag() {
	case "!!str":
		limit, err := time.ParseDuration(node.Value)
		if err != nil {
			return errInvalid
		}
		*t = timeout{limit, node.Value}
	case "!!int", "!!float":
		var seconds float64
		// The comparison is also false for NaN.
		if err := node.Decode(&seconds); err != nil || !(seconds < math.MaxInt64/float64(time.Second)) {
			return errInvalid
		}
		*t = timeout{time.Duration(seconds * float64(time.Second)), fmt.Sprintf("%gs", seconds)}
	}
	// A tiny number of seconds becomes 0, which would mean no limit.
	if t.limit <= 0 {
		return errInvalid
	}
	return nil
}

// command is either a shell script or an argument list.
type command struct {
	script string
	args   []string
}

func (c *command) UnmarshalYAML(node *yaml.Node) error {
	errInvalid := fmt.Errorf("line %d: run must be a string or a list of strings", node.Line)
	switch node.Kind {
	case yaml.ScalarNode:
		if node.ShortTag() != "!!str" {
			return errInvalid
		}
		c.script = node.Value
	case yaml.SequenceNode:
		var args []text
		if err := node.Decode(&args); err != nil {
			return errInvalid
		}
		for _, arg := range args {
			c.args = append(c.args, string(arg))
		}
	default:
		return errInvalid
	}
	return nil
}

func (c command) empty() bool {
	if c.args != nil {
		return c.args[0] == ""
	}
	return strings.TrimSpace(c.script) == ""
}

func (c command) argv() []string {
	if c.args != nil {
		return c.args
	}
	// -e keeps a failing line in a multi-line script from being ignored.
	return []string{"/bin/sh", "-e", "-c", c.script}
}

func (c command) String() string {
	if c.args != nil {
		return fmt.Sprintf("%q", c.args)
	}
	return strings.TrimSpace(c.script)
}

// findConfig returns the path of ci.yaml in the root of the git repository.
func findConfig() (string, error) {
	root, err := output(".", "git", "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("cannot find the repository root: %w (use --config outside a repository)", err)
	}
	return filepath.Join(root, configName), nil
}

// joinPath returns path relative to dir, unless path is absolute. It keeps
// "..". filepath.Join removes ".." together with the symlink before it, but the
// system follows the symlink first.
func joinPath(dir, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return dir + "/" + path
}

func loadConfig(path string) (*config, error) {
	dir, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	resolved, err := filepath.EvalSymlinks(joinPath(dir, path))
	if err != nil {
		return nil, fmt.Errorf("cannot load %s: %w", path, err)
	}
	data, err := os.ReadFile(resolved)
	if err != nil {
		return nil, fmt.Errorf("cannot load %s: %w", path, err)
	}
	c := &config{
		Signoff: signoffConfig{Context: "signoff"},
		dir:     filepath.Dir(resolved),
	}
	if err := decode(data, c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// decode reads the only YAML document in data. An empty file leaves c as it is.
func decode(data []byte, c *config) error {
	var root yaml.Node
	documents := yaml.NewDecoder(bytes.NewReader(data))
	if err := documents.Decode(&root); err == io.EOF {
		return nil
	} else if err != nil {
		return err
	}
	if err := documents.Decode(new(yaml.Node)); err == nil {
		return errors.New("only one YAML document is allowed")
	} else if err != io.EOF {
		return err
	}
	if err := checkNodes(&root); err != nil {
		return err
	}

	// Only a Decoder can reject unknown keys, so root.Decode does not work.
	strict := yaml.NewDecoder(bytes.NewReader(data))
	strict.KnownFields(true)
	err := strict.Decode(c)
	var mismatch *yaml.TypeError
	if errors.As(err, &mismatch) {
		// The rest of the message names a Go type.
		message, _, _ := strings.Cut(mismatch.Errors[0], " in type ")
		return errors.New(message)
	}
	return err
}

// checkNodes returns an error for what the library accepts silently. It treats
// a key without a value as absent, and it ignores explicit tags on lists and
// mappings. The types of the config check the tags of other values.
func checkNodes(node *yaml.Node) error {
	tag := node.ShortTag()
	switch {
	case node.Kind == yaml.ScalarNode && tag == "!!null":
		return fmt.Errorf("line %d: a value is missing or null", node.Line)
	case node.Kind == yaml.SequenceNode && tag != "!!seq":
		return fmt.Errorf("line %d: a list cannot have the tag %s", node.Line, tag)
	case node.Kind == yaml.MappingNode && tag != "!!map":
		return fmt.Errorf("line %d: a mapping cannot have the tag %s", node.Line, tag)
	}
	if node.Kind == yaml.MappingNode {
		for i := 0; i < len(node.Content); i += 2 {
			key := node.Content[i]
			tag := key.ShortTag()
			// The library reads any other key with the tag !!merge as a string.
			merge := tag == "!!merge" && key.Value == "<<"
			if tag != "!!str" && tag != "!!null" && !merge {
				return fmt.Errorf("line %d: a key must be a string", key.Line)
			}
		}
	}
	for _, child := range node.Content {
		if err := checkNodes(child); err != nil {
			return err
		}
	}
	return nil
}

func (c *config) validate() error {
	if len(c.Groups) == 0 {
		return errors.New("at least one group is required")
	}
	if c.Signoff.Context == "" {
		return errors.New("signoff: context must not be empty")
	}
	var groups, steps []text
	for i, g := range c.Groups {
		if strings.TrimSpace(string(g.Name)) == "" {
			return fmt.Errorf("group %d: name is required", i+1)
		}
		if slices.ContainsFunc(groups, g.Name.matches) {
			return fmt.Errorf("group %q: another group has the same name", g.Name)
		}
		groups = append(groups, g.Name)
		if g.limit() < 1 {
			return fmt.Errorf("group %q: parallel must be at least 1", g.Name)
		}
		if len(g.Steps) == 0 {
			return fmt.Errorf("group %q: at least one step is required", g.Name)
		}
		for j, s := range g.Steps {
			if strings.TrimSpace(string(s.Name)) == "" {
				return fmt.Errorf("group %q: step %d: name is required", g.Name, j+1)
			}
			if slices.ContainsFunc(steps, s.Name.matches) {
				return fmt.Errorf("step %q: another step has the same name", s.Name)
			}
			steps = append(steps, s.Name)
			if s.Run.empty() {
				return fmt.Errorf("step %q: run is required", s.Name)
			}
		}
	}
	return nil
}

func countSteps(groups []group) int {
	n := 0
	for _, g := range groups {
		n += len(g.Steps)
	}
	return n
}

// selectSteps returns the steps in any of the named groups or with any of the
// names. They stay in their groups. Groups without such a step are left out.
func selectSteps(groups []group, groupNames, stepNames []string) ([]group, error) {
	if len(groupNames) == 0 && len(stepNames) == 0 {
		return groups, nil
	}
	foundGroups := make([]bool, len(groupNames))
	foundSteps := make([]bool, len(stepNames))
	// match marks every wanted name that equals name.
	match := func(name text, wanted []string, found []bool) bool {
		matched := false
		for i, want := range wanted {
			if name.matches(text(want)) {
				found[i], matched = true, true
			}
		}
		return matched
	}
	var result []group
	for _, g := range groups {
		wholeGroup := match(g.Name, groupNames, foundGroups)
		var steps []step
		for _, s := range g.Steps {
			if match(s.Name, stepNames, foundSteps) || wholeGroup {
				steps = append(steps, s)
			}
		}
		if len(steps) > 0 {
			g.Steps = steps
			result = append(result, g)
		}
	}
	if i := slices.Index(foundGroups, false); i >= 0 {
		return nil, fmt.Errorf("no group named %q (see ci --list)", groupNames[i])
	}
	if i := slices.Index(foundSteps, false); i >= 0 {
		return nil, fmt.Errorf("no step named %q (see ci --list)", stepNames[i])
	}
	return result, nil
}
