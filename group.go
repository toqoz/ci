package main

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// processGroup is the group in which a command runs. run.json lists the groups
// that may still exist, so that another runner can stop them.
//
// The first process of a group is its guard, which only waits. ci stores the
// group before the command joins it, so there is never a command that nobody
// knows of. While the guard exists, the system does not give the ID of the
// group to anything else. ci therefore sends signals only to a group whose guard
// it recognizes.
type processGroup struct {
	// ID is the ID of the group and of its guard.
	ID int `json:"id"`
	// Start is the exact time at which the guard started, as the system has it.
	// No other process has the same ID and time.
	Start string `json:"start"`
	// Session is the session of the runner. A process cannot leave it without
	// leaving the group as well.
	Session int `json:"session"`
}

// groupMember is a process in a group. A zombie has exited, but its parent has
// not noticed yet.
type groupMember struct {
	pid    int
	start  string
	zombie bool
}

// guardScript ignores the signals that stop a step. It exits if the runner is
// killed before it has stored the group. Afterwards it waits until it is
// killed: it reads from a pipe whose other end only the guard itself has.
const guardScript = `trap '' HUP INT QUIT PIPE ALRM TERM USR1 USR2; echo; read -r x || exit; read -r x <&3`

// startGroup starts a group and passes it to store. If store fails, there is no
// group.
func startGroup(store func(processGroup) error) (g processGroup, err error) {
	var files []*os.File
	defer func() {
		for _, file := range files {
			file.Close()
		}
	}()
	for range 3 { // Input, output, and the pipe that never ends.
		r, w, err := os.Pipe()
		if err != nil {
			return g, err
		}
		files = append(files, r, w)
	}
	guard := &exec.Cmd{
		Path:        "/bin/sh",
		Args:        []string{"/bin/sh", "-c", guardScript, "ci-guard"},
		Env:         []string{"PATH=/usr/bin:/bin"},
		Dir:         "/",
		Stdin:       files[0],
		Stdout:      files[3],
		ExtraFiles:  files[4:],
		SysProcAttr: &syscall.SysProcAttr{Setpgid: true},
	}
	if err := guard.Start(); err != nil {
		return g, err
	}
	go guard.Wait()
	files[3].Close() // Otherwise the read below would not end if the guard fails.
	err = func() error {
		if _, err := bufio.NewReader(files[2]).ReadByte(); err != nil {
			return fmt.Errorf("the guard of a process group did not start: %w", err)
		}
		g.ID = guard.Process.Pid
		if g.Session, err = unix.Getsid(0); err != nil {
			return err
		}
		members, err := groupMembers(g.ID)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(members, func(m groupMember) bool { return m.pid == g.ID })
		if i < 0 {
			return fmt.Errorf("the guard of process group %d is gone", g.ID)
		}
		g.Start = members[i].start
		if err := store(g); err != nil {
			return err
		}
		_, err = files[1].WriteString("\n")
		return err
	}()
	if err != nil {
		guard.Process.Kill()
	}
	return g, err
}

type groupState int

const (
	// groupGone means that no process of the group is left.
	groupGone groupState = iota
	// groupIdle means that only the guard is left.
	groupIdle
	groupBusy
	// groupUnknown means that the guard is gone, but that there are processes
	// that could belong to the group.
	groupUnknown
)

func (g processGroup) inspect() (groupState, error) {
	members, err := groupMembers(g.ID)
	if err != nil {
		return groupUnknown, fmt.Errorf("cannot look at process group %d: %w", g.ID, err)
	}
	guard, others := false, 0
	for _, m := range members {
		if m.pid == g.ID && m.start == g.Start {
			guard = true
		} else if !m.zombie {
			others++
		}
	}
	switch {
	case guard && others > 0:
		return groupBusy, nil
	case guard:
		return groupIdle, nil
	}
	for _, m := range members {
		if m.zombie {
			continue
		}
		session, err := unix.Getsid(m.pid)
		if err == unix.ESRCH {
			continue // It has exited just now.
		}
		if err != nil {
			return groupUnknown, fmt.Errorf("cannot look at process %d: %w", m.pid, err)
		}
		if session == g.Session {
			return groupUnknown, nil
		}
	}
	return groupGone, nil // Something else uses the ID.
}

// signal sends a signal to the group, but only if it is certainly the group.
func (g processGroup) signal(sig syscall.Signal) {
	if state, err := g.inspect(); err == nil && (state == groupBusy || state == groupIdle) {
		syscall.Kill(-g.ID, sig)
	}
}

// release ends the group if its command has not left any processes.
func (g processGroup) release() {
	if state, err := g.inspect(); err == nil && state == groupIdle {
		syscall.Kill(-g.ID, syscall.SIGKILL)
	}
}

// withoutGone returns the groups that may still have processes.
func withoutGone(groups []processGroup) []processGroup {
	return slices.DeleteFunc(slices.Clone(groups), func(g processGroup) bool {
		state, err := g.inspect()
		return err == nil && state == groupGone
	})
}

// stopLeftovers stops the groups and returns when they are gone. It returns an
// error if it cannot make sure of that.
func stopLeftovers(groups []processGroup) error {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		for _, g := range groups {
			g.signal(sig)
		}
		for deadline := time.Now().Add(stopGrace); ; time.Sleep(20 * time.Millisecond) {
			for _, g := range groups {
				g.release()
			}
			if groups = withoutGone(groups); len(groups) == 0 {
				return nil
			}
			if time.Now().After(deadline) {
				break
			}
		}
	}
	return fmt.Errorf("process group %d may still have processes of a step, and ci cannot stop them safely; stop them yourself", groups[0].ID)
}
