package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// processSettings are properties of the shell that queued a run which a process
// inherits from the one that starts it. The daemon has those of another shell, so
// every program of a run gets them explicitly.
type processSettings struct {
	// Umask is octal, such as 0022.
	Umask string `json:"umask"`
	// Limits has the soft resource limits by name.
	Limits map[string]uint64 `json:"limits"`
}

// limit is a resource limit. Its option is that of the shell command ulimit.
type limit struct {
	name, option string
	resource     int
}

// limits has the last ones at the end, because they can keep ci itself from
// allocating memory or starting a thread.
var limits = []limit{
	{"cpu", "-t", unix.RLIMIT_CPU},
	{"fsize", "-f", unix.RLIMIT_FSIZE},
	{"core", "-c", unix.RLIMIT_CORE},
	{"stack", "-s", unix.RLIMIT_STACK},
	{"nofile", "-n", unix.RLIMIT_NOFILE},
	{"memlock", "-l", unix.RLIMIT_MEMLOCK},
	{"nproc", "-u", unix.RLIMIT_NPROC},
	{"data", "-d", unix.RLIMIT_DATA},
	{"as", "-v", unix.RLIMIT_AS},
}

// ownSettings returns the settings that this process got from its shell.
func ownSettings() (*processSettings, error) {
	mask := syscall.Umask(0)
	syscall.Umask(mask)
	s := &processSettings{Umask: fmt.Sprintf("%04o", mask), Limits: map[string]uint64{}}
	for _, l := range limits {
		var value syscall.Rlimit
		if err := syscall.Getrlimit(l.resource, &value); err != nil {
			return nil, fmt.Errorf("cannot read the limit %s: %w", l.name, err)
		}
		s.Limits[l.name] = value.Cur
	}
	// Go raises this one for itself when it starts, but not for the programs
	// that it runs.
	out, err := exec.Command("/bin/sh", "-c", "ulimit -S -n").Output()
	if err != nil {
		return nil, fmt.Errorf("cannot read the limit nofile: %w", err)
	}
	text := strings.TrimSpace(string(out))
	if text == "unlimited" {
		s.Limits["nofile"] = unix.RLIM_INFINITY
	} else if s.Limits["nofile"], err = strconv.ParseUint(text, 10, 64); err != nil {
		return nil, fmt.Errorf("cannot read the limit nofile: %w", err)
	}
	return s, nil
}

// fit returns the settings with each limit lowered to the hard limit of this
// process, which it cannot exceed, and a message for each of these limits.
func (s processSettings) fit() (fitted processSettings, problems []string, err error) {
	fitted = processSettings{Umask: s.Umask, Limits: map[string]uint64{}}
	for _, l := range limits {
		want, ok := s.Limits[l.name]
		if !ok {
			continue
		}
		var value syscall.Rlimit
		if err := syscall.Getrlimit(l.resource, &value); err != nil {
			return fitted, nil, fmt.Errorf("cannot read the limit %s: %w", l.name, err)
		}
		if want > value.Max {
			wanted := strconv.FormatUint(want, 10)
			if want == unix.RLIM_INFINITY {
				wanted = "unlimited"
			}
			problems = append(problems, fmt.Sprintf("the limit %s (ulimit %s) was %d instead of %s, because the daemon cannot exceed its hard limit; "+
				"to change that, use ci daemon restart in a shell with a higher one", l.name, l.option, value.Max, wanted))
			want = value.Max
		}
		fitted.Limits[l.name] = want
	}
	return fitted, problems, nil
}

// launchCommand is the argument with which ci starts itself to apply settings
// and then become another program. The daemon cannot change its own settings
// meanwhile, because it does other things at the same time.
const launchCommand = "__launch"

// launcher starts the programs of a run with its settings. The zero value starts
// them with those of this process.
type launcher struct {
	// program is a file of ci that stays the same while the daemon runs.
	program  string
	settings processSettings
}

// start starts cmd. It returns an error if the program does not start, as
// cmd.Start does.
func (l launcher) start(cmd *exec.Cmd) error {
	if l.program == "" {
		return cmd.Start()
	}
	settings, err := json.Marshal(l.settings)
	if err != nil {
		return err
	}
	// The pipe is closed without data when the program replaces ci.
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	defer r.Close()
	cmd.Args = append([]string{l.program, launchCommand, string(settings), cmd.Path}, cmd.Args...)
	cmd.Path = l.program
	cmd.ExtraFiles = []*os.File{w}
	err = cmd.Start()
	w.Close()
	if err != nil {
		return err
	}
	message, err := io.ReadAll(r)
	if err == nil && len(message) > 0 {
		err = errors.New(string(message))
	}
	if err != nil {
		cmd.Process.Kill()
		cmd.Wait()
	}
	return err
}

// launch applies settings and becomes another program. It returns only if that
// fails. Its arguments are the settings, the path of the program, and the
// arguments of the program including its name.
func launch(args []string) {
	// Linux and macOS number descriptors alike: ExtraFiles start at 3.
	status := os.NewFile(3, "status")
	syscall.CloseOnExec(3)
	if err := tryLaunch(args); err != nil {
		fmt.Fprint(status, err)
	}
	os.Exit(exitFailed)
}

func tryLaunch(args []string) error {
	if len(args) < 3 {
		return errors.New("ci starts this command itself")
	}
	var s processSettings
	if err := json.Unmarshal([]byte(args[0]), &s); err != nil {
		return err
	}
	mask, err := strconv.ParseUint(s.Umask, 8, 32)
	if err != nil {
		return fmt.Errorf("cannot set the umask: %w", err)
	}
	env := os.Environ()
	syscall.Umask(int(mask))
	for _, l := range limits {
		want, ok := s.Limits[l.name]
		if !ok {
			continue
		}
		var value syscall.Rlimit
		err := syscall.Getrlimit(l.resource, &value)
		if err == nil {
			value.Cur = want
			// After this call, Go does not restore its own limit for nofile.
			err = syscall.Setrlimit(l.resource, &value)
		}
		if err != nil {
			return fmt.Errorf("cannot set the limit %s to %d: %w", l.name, want, err)
		}
	}
	return &os.PathError{Op: "exec", Path: args[1], Err: syscall.Exec(args[1], args[2:], env)}
}

// launcherName is the file of ci in the state directory that starts programs.
const launcherName = "ci-launch"

const launcherMode = 0o700

// installLauncher copies the program file of the daemon to a path that stays
// while the daemon runs, even if someone deletes or replaces ci. A link is not
// enough: if another process adds or removes a link to a file, macOS sometimes
// kills a program that is just starting from it.
func installLauncher(exe, dir string) (string, error) {
	path := filepath.Join(dir, launcherName)
	if isLauncher(path, exe) {
		return path, nil // The system has already checked this file.
	}
	temporary := path + ".new"
	if err := os.RemoveAll(temporary); err != nil {
		return "", err
	}
	if err := copyProgram(exe, temporary); err != nil {
		return "", err
	}
	return path, os.Rename(temporary, path)
}

// isLauncher reports whether path is an independent copy of exe that can run. If
// it cannot tell, a new copy is the answer as well.
func isLauncher(path, exe string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != launcherMode || sameFile(exe, path) {
		return false
	}
	want, err := os.ReadFile(exe)
	if err != nil {
		return false
	}
	got, err := os.ReadFile(path)
	return err == nil && bytes.Equal(got, want)
}

func copyProgram(from, to string) error {
	source, err := os.Open(from)
	if err != nil {
		return err
	}
	defer source.Close()
	target, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, launcherMode)
	if err != nil {
		return err
	}
	_, err = io.Copy(target, source)
	if err == nil {
		err = target.Chmod(launcherMode) // The umask can have removed a part of it.
	}
	return errors.Join(err, target.Close())
}
