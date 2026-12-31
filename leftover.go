package main

import (
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// processGroup has the processes of a step that did not leave its group. run.json
// lists the groups that may still exist, so that another runner can stop them.
type processGroup struct {
	ID        int       `json:"id"`
	StartedAt time.Time `json:"started_at"`
}

// exists reports whether a process group with this ID exists. It can belong to
// something else that reuses the ID. On macOS, kill fails for zombies.
func (g processGroup) exists() bool {
	return syscall.Kill(-g.ID, 0) == nil
}

// listedProcess is a process in the output of ps.
type listedProcess struct {
	pid, group int
	zombie     bool
	started    time.Time
}

func listProcesses() ([]listedProcess, error) {
	cmd := exec.Command("ps", "-A", "-o", "pid=,pgid=,stat=,lstart=")
	cmd.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC")
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("cannot list processes: %w", err)
	}
	var processes []listedProcess
	for line := range strings.Lines(string(out)) {
		fields := strings.Fields(line)
		if len(fields) != 8 {
			return nil, fmt.Errorf("cannot list processes: unexpected line %q from ps", line)
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil {
			return nil, fmt.Errorf("cannot list processes: %w", err)
		}
		group, err := strconv.Atoi(fields[1])
		if err != nil {
			return nil, fmt.Errorf("cannot list processes: %w", err)
		}
		started, err := time.Parse("Mon Jan 2 15:04:05 2006", strings.Join(fields[3:], " "))
		if err != nil {
			return nil, fmt.Errorf("cannot list processes: %w", err)
		}
		processes = append(processes, listedProcess{pid, group, strings.HasPrefix(fields[2], "Z"), started})
	}
	return processes, nil
}

// in reports whether processes has a running process of this group, and not of
// a later group with the same ID.
func (g processGroup) in(processes []listedProcess) bool {
	found := false
	for _, p := range processes {
		switch {
		case p.pid == 1 && g.StartedAt.Before(p.started):
			return false // The machine has restarted since.
		case p.pid == g.ID && p.started.After(g.StartedAt.Add(time.Minute)):
			// The first process of the group has the same ID as the group. The
			// tolerance is for ps, which rounds and is off after a clock change.
			return false
		case p.group == g.ID && !p.zombie:
			found = true
		}
	}
	return found
}

// stopLeftovers stops the process groups that still exist and returns when they
// are gone. It returns an error if it cannot make sure of that.
func stopLeftovers(groups []processGroup) error {
	// remaining removes the groups that are gone. It avoids ps if it can.
	remaining := func() error {
		groups = slices.DeleteFunc(slices.Clone(groups), func(g processGroup) bool { return !g.exists() })
		if len(groups) == 0 {
			return nil
		}
		processes, err := listProcesses()
		groups = slices.DeleteFunc(groups, func(g processGroup) bool { return err == nil && !g.in(processes) })
		return err
	}
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		if err := remaining(); err != nil || len(groups) == 0 {
			return err
		}
		for _, g := range groups {
			syscall.Kill(-g.ID, sig)
		}
		for deadline := time.Now().Add(stopGrace); len(groups) > 0 && time.Now().Before(deadline); {
			time.Sleep(20 * time.Millisecond)
			if err := remaining(); err != nil {
				return err
			}
		}
	}
	if len(groups) > 0 {
		return fmt.Errorf("cannot stop process group %d, which a step started", groups[0].ID)
	}
	return nil
}
