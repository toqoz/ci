package main

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

const configName = "ci.toml"

type config struct {
	Steps   []step        `toml:"step"`
	Signoff signoffConfig `toml:"signoff"`

	// dir is the directory of the config file. Steps run relative to it.
	dir string
}

type signoffConfig struct {
	Enabled bool   `toml:"enabled"`
	Context string `toml:"context"`
}

type step struct {
	Name    string            `toml:"name"`
	Run     command           `toml:"run"`
	Group   string            `toml:"group"`
	Cwd     string            `toml:"cwd"`
	Env     map[string]string `toml:"env"`
	Timeout *float64          `toml:"timeout"`
}

// timeout returns the limit for the step, or 0 if it has none.
func (s step) timeout() time.Duration {
	if s.Timeout == nil {
		return 0
	}
	return time.Duration(*s.Timeout * float64(time.Second))
}

// command is either a shell script or an argument list.
type command struct {
	script string
	args   []string
}

func (c *command) UnmarshalTOML(value any) error {
	switch value := value.(type) {
	case string:
		c.script = value
		return nil
	case []any:
		for _, item := range value {
			arg, ok := item.(string)
			if !ok {
				return errors.New("run must be a string or an array of strings")
			}
			c.args = append(c.args, arg)
		}
		return nil
	}
	return errors.New("run must be a string or an array of strings")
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

// findConfig returns the path of ci.toml in the root of the git repository.
func findConfig() (string, error) {
	root, err := output(".", "git", "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("cannot find the repository root: %w (use --config outside a repository)", err)
	}
	return filepath.Join(root, configName), nil
}

// resolvePath returns the absolute path of the file that the system opens for
// path. filepath.Abs is not enough: it removes ".." together with the symlink
// before it, but the system follows the symlink first.
func resolvePath(path string) (string, error) {
	if !filepath.IsAbs(path) {
		dir, err := os.Getwd()
		if err != nil {
			return "", err
		}
		// Do not use filepath.Join here. It also removes "..".
		path = dir + "/" + path
	}
	return filepath.EvalSymlinks(path)
}

func loadConfig(path string) (*config, error) {
	resolved, err := resolvePath(path)
	if err != nil {
		return nil, fmt.Errorf("cannot load %s: %w", path, err)
	}
	c := &config{
		Signoff: signoffConfig{Context: "signoff"},
		dir:     filepath.Dir(resolved),
	}
	meta, err := toml.DecodeFile(resolved, c)
	if err != nil {
		return nil, fmt.Errorf("cannot load %s: %w", path, err)
	}
	if unknown := meta.Undecoded(); len(unknown) > 0 {
		return nil, fmt.Errorf("%s: unknown key %q", path, unknown[0].String())
	}
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

func (c *config) validate() error {
	if len(c.Steps) == 0 {
		return errors.New("at least one [[step]] is required")
	}
	if c.Signoff.Context == "" {
		return errors.New("signoff: context must not be empty")
	}
	for i, s := range c.Steps {
		if strings.TrimSpace(s.Name) == "" {
			return fmt.Errorf("step %d: name is required", i+1)
		}
		if s.Run.empty() {
			return fmt.Errorf("step %q: run is required", s.Name)
		}
		// The comparisons are also false for NaN. A tiny value becomes 0 as a
		// time.Duration, which would mean no limit.
		if t := s.Timeout; t != nil && !(*t > 0 && *t < math.MaxInt64/float64(time.Second) && s.timeout() > 0) {
			return fmt.Errorf("step %q: timeout must be a positive number of seconds", s.Name)
		}
		for _, other := range c.Steps[:i] {
			if strings.EqualFold(s.Name, other.Name) {
				return fmt.Errorf("step %q: another step has the same name", s.Name)
			}
		}
	}
	return nil
}

// selectSteps returns the steps in any of the groups or with any of the names.
func selectSteps(steps []step, groups, names []string) ([]step, error) {
	if len(groups) == 0 && len(names) == 0 {
		return steps, nil
	}
	selected := make([]bool, len(steps))
	mark := func(kind, want string, value func(step) string) error {
		found := false
		for i, s := range steps {
			if v := value(s); v != "" && strings.EqualFold(v, want) {
				selected[i], found = true, true
			}
		}
		if !found {
			return fmt.Errorf("no %s named %q (see ci --list)", kind, want)
		}
		return nil
	}
	for _, group := range groups {
		if err := mark("group", group, func(s step) string { return s.Group }); err != nil {
			return nil, err
		}
	}
	for _, name := range names {
		if err := mark("step", name, func(s step) string { return s.Name }); err != nil {
			return nil, err
		}
	}
	var result []step
	for i, s := range steps {
		if selected[i] {
			result = append(result, s)
		}
	}
	return result, nil
}
