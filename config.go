package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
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
	Groups map[text]group `yaml:"groups"`
	Checks []check        `yaml:"checks"`

	// groupLines has the line of each group in the config file.
	groupLines map[text]int
}

// group limits how many of the checks that name it run at the same time.
type group struct {
	Concurrency *count `yaml:"concurrency"`
}

type check struct {
	Name located `yaml:"name"`
	// Group is the zero value if the check is not in a group.
	Group   located `yaml:"group"`
	Signoff *toggle `yaml:"signoff"`
	Steps   []step  `yaml:"steps"`
}

// signsOff reports whether the check gets a commit status when it passes.
func (c check) signsOff() bool {
	return c.Signoff == nil || bool(*c.Signoff)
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

// located is a string with its line in the config file.
type located struct {
	text
	line int
}

func (l *located) UnmarshalYAML(node *yaml.Node) error {
	l.line = node.Line
	return l.text.UnmarshalYAML(node)
}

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
	// Decode fails if an explicit tag does not fit the value. Its error does
	// not always have a line.
	if !slices.Contains(tags, node.ShortTag()) || node.Decode(out) != nil {
		return fmt.Errorf("line %d: expected %s, not %q", node.Line, want, node.Value)
	}
	return nil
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
		return "", fmt.Errorf("cannot find the repository root: %w", err)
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

// followSymlinks returns path without symlinks, and the paths of the symlinks
// that it followed.
func followSymlinks(path string) (resolved string, links []string, err error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", nil, err
	}
	// How the shell got to the current directory does not matter.
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return "", nil, err
	}
	resolved = dir
	if filepath.IsAbs(path) {
		resolved = "/"
	}
	rest := strings.Split(path, "/")
	for len(rest) > 0 {
		name := rest[0]
		rest = rest[1:]
		if name == "" || name == "." {
			continue
		}
		next := filepath.Join(resolved, name) // Also right for "..".
		info, err := os.Lstat(next)
		if err != nil {
			return "", nil, err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			resolved = next
			continue
		}
		if links = append(links, next); len(links) > 255 {
			return "", nil, fmt.Errorf("%s: too many symlinks", path)
		}
		target, err := os.Readlink(next)
		if err != nil {
			return "", nil, err
		}
		if filepath.IsAbs(target) {
			resolved = "/"
		}
		rest = append(strings.Split(target, "/"), rest...)
	}
	return resolved, links, nil
}

// loadConfig reads a config file from the working tree.
func loadConfig(path string) (*config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("cannot load %s: %w", path, err)
	}
	return parseConfig(data, path)
}

// loadCommittedConfig reads a config file from a commit. The path is relative
// to the root of the repository.
func loadCommittedConfig(gitDir, commit, path string) (*config, error) {
	data, err := rawOutput(context.Background(), gitDir, nil, "git", "cat-file", "blob", commit+":"+path)
	if err != nil {
		return nil, fmt.Errorf("cannot load %s from the commit: %w", path, err)
	}
	return parseConfig(data, path)
}

// parseConfig reads a config. The path is only for error messages.
func parseConfig(data []byte, path string) (*config, error) {
	c := &config{}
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
	if err != nil {
		return err
	}
	c.groupLines = map[text]int{}
	if _, groups := findKey(root.Content[0], "groups"); groups != nil {
		for name := range c.Groups {
			if key, _ := findKey(groups, string(name)); key != nil {
				c.groupLines[name] = key.Line
			}
		}
	}
	return nil
}

// findKey returns the nodes of a key and its value in a mapping, or nil. It
// follows aliases and merge keys. An alias key gives the node with the anchor.
func findKey(mapping *yaml.Node, name string) (key, value *yaml.Node) {
	mapping = resolveAlias(mapping)
	if mapping.Kind == yaml.SequenceNode { // The value of a merge key.
		for _, source := range mapping.Content {
			if key, value = findKey(source, name); key != nil {
				return key, value
			}
		}
		return nil, nil
	}
	var merged *yaml.Node
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		key, value = resolveAlias(mapping.Content[i]), mapping.Content[i+1]
		if key.ShortTag() == "!!merge" {
			merged = value
		} else if key.Value == name {
			return key, value
		}
	}
	if merged != nil {
		return findKey(merged, name)
	}
	return nil, nil
}

// resolveAlias returns the node that an alias stands for, or node itself.
func resolveAlias(node *yaml.Node) *yaml.Node {
	if node.Kind == yaml.AliasNode {
		return node.Alias
	}
	return node
}

// checkNodes returns an error for what the library accepts silently. It treats
// a key without a value as absent, ignores explicit tags on lists and mappings,
// and misses duplicate keys if one of them is an alias. It also returns an error
// with a line for a scalar that does not fit its explicit tag. The types of the
// config check the tags of other values.
func checkNodes(node *yaml.Node) error {
	tag := node.ShortTag()
	switch {
	case node.Kind == yaml.ScalarNode && tag == "!!null":
		return fmt.Errorf("line %d: a value is missing or null", node.Line)
	case node.Kind == yaml.ScalarNode && node.Decode(new(any)) != nil:
		return fmt.Errorf("line %d: %q does not fit the tag %s", node.Line, node.Value, tag)
	case node.Kind == yaml.SequenceNode && tag != "!!seq":
		return fmt.Errorf("line %d: a list cannot have the tag %s", node.Line, tag)
	case node.Kind == yaml.MappingNode && tag != "!!map":
		return fmt.Errorf("line %d: a mapping cannot have the tag %s", node.Line, tag)
	}
	if node.Kind == yaml.MappingNode {
		lines := map[string]int{}
		for i := 0; i < len(node.Content); i += 2 {
			key := node.Content[i]
			tag := key.ShortTag()
			// The library reads any other key with the tag !!merge as a string.
			merge := tag == "!!merge" && key.Value == "<<"
			if tag != "!!str" && tag != "!!null" && !merge {
				return fmt.Errorf("line %d: a key must be a string", key.Line)
			}
			name := resolveAlias(key).Value
			if first, ok := lines[name]; ok {
				return fmt.Errorf("line %d: mapping key %q already defined at line %d", key.Line, name, first)
			}
			lines[name] = key.Line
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
	if len(c.Checks) == 0 {
		return errors.New("at least one check is required")
	}
	groups := slices.SortedFunc(maps.Keys(c.Groups), func(a, b text) int {
		return c.groupLines[a] - c.groupLines[b]
	})
	for _, name := range groups {
		if strings.TrimSpace(string(name)) == "" {
			return fmt.Errorf("line %d: a group name must not be empty", c.groupLines[name])
		}
		limit := c.Groups[name].Concurrency
		if limit == nil {
			return fmt.Errorf("line %d: group %q: concurrency is required", c.groupLines[name], name)
		}
		if *limit < 1 {
			return fmt.Errorf("line %d: group %q: concurrency must be at least 1", c.groupLines[name], name)
		}
	}
	var names []text
	used := map[text]bool{}
	for i, check := range c.Checks {
		name := check.Name.text
		if strings.TrimSpace(string(name)) == "" {
			return fmt.Errorf("check %d: name is required", i+1)
		}
		if slices.ContainsFunc(names, name.matches) {
			return fmt.Errorf("line %d: check %q: another check has the same name", check.Name.line, name)
		}
		names = append(names, name)
		if check.Group != (located{}) {
			if _, ok := c.Groups[check.Group.text]; !ok {
				return fmt.Errorf("line %d: check %q: group %q is not defined", check.Group.line, name, check.Group.text)
			}
			used[check.Group.text] = true
		}
		if err := validateSteps(check.Steps); err != nil {
			return fmt.Errorf("check %q: %w", name, err)
		}
	}
	for _, name := range groups {
		if !used[name] {
			return fmt.Errorf("line %d: group %q: no check uses this group", c.groupLines[name], name)
		}
	}
	return nil
}

func validateSteps(steps []step) error {
	if len(steps) == 0 {
		return errors.New("at least one step is required")
	}
	var names []text
	for i, s := range steps {
		if strings.TrimSpace(string(s.Name)) == "" {
			return fmt.Errorf("step %d: name is required", i+1)
		}
		if slices.ContainsFunc(names, s.Name.matches) {
			return fmt.Errorf("step %q: another step of the check has the same name", s.Name)
		}
		names = append(names, s.Name)
		if s.Run.empty() {
			return fmt.Errorf("step %q: run is required", s.Name)
		}
	}
	return nil
}

// selectChecks returns the checks with any of the check names, and in them the
// steps with any of the step names. An empty list of names matches everything.
// Checks without a matching step are left out.
func selectChecks(checks []check, checkNames, stepNames []string) ([]check, error) {
	foundChecks := make([]bool, len(checkNames))
	foundSteps := make([]bool, len(stepNames))
	// match marks every wanted name that equals name.
	match := func(name text, wanted []string, found []bool) bool {
		matched := len(wanted) == 0
		for i, want := range wanted {
			if name.matches(text(want)) {
				found[i], matched = true, true
			}
		}
		return matched
	}
	var result []check
	for _, c := range checks {
		if !match(c.Name.text, checkNames, foundChecks) {
			continue
		}
		var steps []step
		for _, s := range c.Steps {
			if match(s.Name, stepNames, foundSteps) {
				steps = append(steps, s)
			}
		}
		if len(steps) > 0 {
			c.Steps = steps
			result = append(result, c)
		}
	}
	if i := slices.Index(foundChecks, false); i >= 0 {
		return nil, fmt.Errorf("no check named %q (see ci --list)", checkNames[i])
	}
	if i := slices.Index(foundSteps, false); i >= 0 {
		if len(checkNames) > 0 {
			return nil, fmt.Errorf("no step named %q in the selected checks (see ci --list)", stepNames[i])
		}
		return nil, fmt.Errorf("no step named %q (see ci --list)", stepNames[i])
	}
	return result, nil
}
