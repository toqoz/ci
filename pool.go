package main

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// pool is something that only a limited number of checks can use at the same
// time. Each check that uses it takes one of its slots.
type pool struct {
	Slots slots `yaml:"slots"`
}

// slots are either a number of slots that are all the same, or the names of
// different ones. The zero value means that the config does not have them.
type slots struct {
	count count
	names []string
	line  int
}

func (s *slots) UnmarshalYAML(node *yaml.Node) error {
	s.line = node.Line
	switch node.Kind {
	case yaml.ScalarNode:
		if err := s.count.UnmarshalYAML(node); err != nil {
			return fmt.Errorf("line %d: slots must be an integer or a list of names, not %q", node.Line, node.Value)
		}
		if s.count < 1 {
			return fmt.Errorf("line %d: slots must be at least 1", node.Line)
		}
	case yaml.SequenceNode:
		var names []text
		if err := node.Decode(&names); err != nil {
			return fmt.Errorf("line %d: slots must be an integer or a list of names", node.Line)
		}
		if len(names) == 0 {
			return fmt.Errorf("line %d: at least one slot is required", node.Line)
		}
		for _, name := range names {
			s.names = append(s.names, string(name))
		}
	default:
		return fmt.Errorf("line %d: slots must be an integer or a list of names", node.Line)
	}
	return nil
}

func (s slots) len() int {
	return max(int(s.count), len(s.names))
}

// value returns what a check gets for slot i: its name, or its number from 1.
func (s slots) value(i int) string {
	if s.names != nil {
		return s.names[i]
	}
	return strconv.Itoa(i + 1)
}

// uses has the names of the pools that a check uses.
type uses []located

func (u *uses) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.SequenceNode {
		var name located
		if err := name.UnmarshalYAML(node); err != nil {
			return err
		}
		*u = uses{name}
		return nil
	}
	var names []located
	if err := node.Decode(&names); err != nil {
		return fmt.Errorf("line %d: use must be the name of a pool or a list of names", node.Line)
	}
	if len(names) == 0 {
		return fmt.Errorf("line %d: use must name at least one pool", node.Line)
	}
	*u = names
	return nil
}

func (u uses) String() string {
	var names []string
	for _, name := range u {
		names = append(names, string(name.text))
	}
	return strings.Join(names, ", ")
}

var (
	// A pool name becomes a part of a variable name.
	poolName = regexp.MustCompile(`^[a-z0-9_-]+$`)
	slotName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

// slotVariable returns the name of the variable with the slot of a pool.
func slotVariable(pool text) string {
	return "CI_SLOT_" + strings.ReplaceAll(strings.ToUpper(string(pool)), "-", "_")
}

// validatePools checks each pool by itself. names are in the order of the file.
func (c *config) validatePools(names []text) error {
	variables := map[string]text{}
	owners := map[string]text{}
	for _, name := range names {
		fail := func(format string, args ...any) error {
			return fmt.Errorf("line %d: pool %q: %w", c.poolLines[name], name, fmt.Errorf(format, args...))
		}
		if !poolName.MatchString(string(name)) {
			return fail("a name can only have a-z, 0-9, - and _")
		}
		if other, ok := variables[slotVariable(name)]; ok {
			return fail("pool %q has the same variable, %s", other, slotVariable(name))
		}
		variables[slotVariable(name)] = name
		s := c.Pools[name].Slots
		if s.len() == 0 {
			return fail("slots is required")
		}
		for _, slot := range s.names {
			if !slotName.MatchString(slot) {
				return fmt.Errorf("line %d: pool %q: slot %q: a name can only have letters, digits, ., - and _", s.line, name, slot)
			}
			if other, ok := owners[slot]; ok {
				return fmt.Errorf("line %d: pool %q: slot %q is already in pool %q", s.line, name, slot, other)
			}
			owners[slot] = name
		}
	}
	return nil
}

// validateUse checks the pools of a check and adds them to used.
func (c *config) validateUse(check text, u uses, used map[text]bool) error {
	for i, name := range u {
		fail := func(reason string) error {
			return fmt.Errorf("line %d: check %q: pool %q %s", name.line, check, name.text, reason)
		}
		if _, ok := c.Pools[name.text]; !ok {
			return fail("is not defined")
		}
		if slices.ContainsFunc(u[:i], func(other located) bool { return other.text == name.text }) {
			return fail("appears twice")
		}
		used[name.text] = true
	}
	return nil
}

// takenSlot is a slot that a check holds from its first step to its last.
type takenSlot struct {
	pool  text
	index int
	value string
}

// takeSlots returns a free slot of each pool that the check uses. It returns
// false if one of them has none. A check never waits while it holds a slot, so
// two checks cannot block each other.
func (r *runner) takeSlots(c check, active []*activeCheck) ([]takenSlot, bool) {
	var taken []takenSlot
	for _, name := range c.Use {
		s := r.pools[name.text].Slots
		free := 0
		for ; free < s.len(); free++ {
			busy := slices.ContainsFunc(active, func(a *activeCheck) bool {
				return slices.ContainsFunc(a.slots, func(t takenSlot) bool { return t.pool == name.text && t.index == free })
			})
			if !busy {
				break
			}
		}
		if free == s.len() {
			return nil, false
		}
		taken = append(taken, takenSlot{name.text, free, s.value(free)})
	}
	return taken, true
}

// explainOldKey adds what to use instead of a key that earlier versions had.
func explainOldKey(message, goType string) error {
	switch {
	case goType == "main.config" && strings.HasSuffix(message, "field groups not found"):
		message += " (use pools instead, with slots for concurrency)"
	case goType == "main.check" && strings.HasSuffix(message, "field group not found"):
		message += " (use the key use instead)"
	case goType == "main.pool" && strings.HasSuffix(message, "field concurrency not found"):
		message += " (use slots instead)"
	}
	return errors.New(message)
}
