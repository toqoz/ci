package main

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/toqoz/gopwt/v3/assert"
)

func TestSlotVariables(t *testing.T) {
	t.Parallel()
	f := newFixture(t, `
pools:
  my-phone: {slots: [phone-a, phone-b]}
  build: {slots: 2}
  desk_1: {slots: 1}
checks:
  - name: one
    use: [my-phone, build]
    steps:
      - {name: shell, run: 'env | grep ^CI_SLOT_ | sort; touch one; while [ ! -e two ]; do sleep 0.02; done'}
      - {name: list, run: [sh, -c, 'echo "$CI_SLOT_MY_PHONE again"']}
  - name: two
    use: [my-phone, build]
    steps:
      - {name: shell, run: 'while [ ! -e one ]; do sleep 0.02; done; env | grep ^CI_SLOT_ | sort; touch two'}
  - name: other
    use: desk_1
    steps:
      - {name: own, run: 'echo "$CI_SLOT_DESK_1"', env: {CI_SLOT_DESK_1: mine}}
  - name: none
    steps:
      - {name: none, run: 'env | grep ^CI_SLOT_ || echo nothing'}
`)
	// A variable of the shell does not win over the slot.
	f.setenv("CI_SLOT_BUILD", "wrong")
	id := f.enqueue("--no-signoff", "--check", "one", "--check", "two", "--check", "other")
	assert.OK(t, f.ci("wait", id).code == 0)
	log := func(check string) string { return f.ci("logs", id, "--check", check).stdout }
	assert.OK(t, strings.Contains(log("one"), "] shell\nCI_SLOT_BUILD=1\nCI_SLOT_MY_PHONE=phone-a\n<=="))
	assert.OK(t, strings.Contains(log("one"), "] list\nphone-a again\n"))
	assert.OK(t, strings.Contains(log("two"), "] shell\nCI_SLOT_BUILD=2\nCI_SLOT_MY_PHONE=phone-b\n<=="))
	assert.OK(t, strings.Contains(log("other"), "] own\nmine\n"))
	checks := f.record(id).Checks
	assert.OK(t, maps.Equal(checks[0].Slots, map[string]string{"my-phone": "phone-a", "build": "1"}))
	assert.OK(t, maps.Equal(checks[2].Slots, map[string]string{"desk_1": "1"}))

	// Without a pool, ci adds no variable.
	f.setenv("CI_SLOT_BUILD", "kept")
	assert.OK(t, strings.Contains(f.run("--no-signoff", "--check", "none").stdout, "] none\nCI_SLOT_BUILD=kept\n<=="))
}

func TestSlotsAreExclusive(t *testing.T) {
	t.Parallel()
	// A check fails if its slot is taken. Each slot is free again afterwards.
	var config strings.Builder
	config.WriteString("pools:\n  p: {slots: [a, b, c]}\nchecks:\n")
	for i := range 12 {
		fmt.Fprintf(&config, "  - {name: c%d, use: p, steps: [{name: s, run: 'mkdir \"$CI_SLOT_P\"; sleep 0.05; rmdir \"$CI_SLOT_P\"; echo \"$CI_SLOT_P\" >> used'}]}\n", i)
	}
	f := newFixture(t, config.String())
	assert.OK(t, f.run("--no-signoff").code == 0)
	data, err := os.ReadFile(filepath.Join(f.tree(), "used"))
	must(t, err)
	used := strings.Fields(string(data))
	assert.OK(t, len(used) == 12)
	slices.Sort(used)
	assert.OK(t, slices.Equal(slices.Compact(used), []string{"a", "b", "c"}))
}

func TestChecksTakeAllSlotsAtOnce(t *testing.T) {
	t.Parallel()
	// The checks name the pools in opposite orders. If one could hold a slot
	// while it waits for the other, they would block each other. The third one
	// needs only b, which the waiting check must not hold.
	f := newFixture(t, `
pools:
  a: {slots: 1}
  b: {slots: 1}
checks:
  - {name: first, use: a, steps: [{name: s, run: '`+waitFor+`wait_for third; touch first'}]}
  - {name: both, use: [b, a], steps: [{name: s, run: test -e first}]}
  - {name: third, use: b, steps: [{name: s, run: touch third}]}
  - {name: reverse, use: [a, b], steps: [{name: s, run: test -e first}]}
`)
	assert.OK(t, f.run("--no-signoff").code == 0)
}
