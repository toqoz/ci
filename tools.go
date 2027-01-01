package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// tools runs programs such as git and gh.
type tools struct {
	// ctx stops the programs when it ends.
	ctx context.Context
	env []string
	// store is nil in a client. In the daemon, every program runs in a process
	// group that store has stored, as the steps do.
	store func(processGroup) error
	// launcher applies the settings of the run.
	launcher launcher
}

// clientTools returns the tools for a client. They have its environment.
func clientTools() tools {
	return tools{ctx: context.Background(), env: os.Environ()}
}

// getenv returns the value of a variable in env. The last one counts.
func getenv(env []string, name string) string {
	for _, entry := range slices.Backward(env) {
		if value, ok := strings.CutPrefix(entry, name+"="); ok {
			return value
		}
	}
	return ""
}

// output runs a program and returns its stdout. The error contains what it wrote
// to stderr.
func (t tools) output(dir, name string, args ...string) ([]byte, error) {
	program, err := findProgram(name, getenv(t.env, "PATH"), dir)
	if err != nil {
		return nil, err
	}
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(t.ctx, program, args...)
	cmd.Args[0] = name
	cmd.Dir = dir
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.Env = slices.Clip(t.env)
	if filepath.IsAbs(dir) {
		cmd.Env = append(cmd.Env, "PWD="+dir)
	}
	cmd.WaitDelay = stopGrace // Its child processes can keep the output open.
	if t.store != nil {
		group, err := startGroup(t.store)
		if err != nil {
			return nil, err
		}
		// What does not stop in time stays in the stored group.
		defer group.release()
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: group.ID}
		// git deletes its lock files and incomplete clones on SIGTERM.
		cmd.Cancel = func() error {
			group.signal(syscall.SIGTERM)
			return nil
		}
	}
	err = t.launcher.start(cmd)
	if err == nil {
		err = cmd.Wait()
	}
	if err != nil {
		if t.ctx.Err() != nil {
			return nil, fmt.Errorf("%s: %w", name, context.Cause(t.ctx))
		}
		if !errors.As(err, new(*exec.ExitError)) {
			return nil, err
		}
		if message := strings.TrimSpace(stderr.String()); message != "" {
			return nil, errors.New(message)
		}
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return stdout.Bytes(), nil
}

// text is output without the final newline. Other whitespace stays, because it
// can be part of a path.
func (t tools) text(dir, name string, args ...string) (string, error) {
	out, err := t.output(dir, name, args...)
	return strings.TrimSuffix(string(out), "\n"), err
}

// ghTimeout keeps a request that hangs from blocking the queue.
const ghTimeout = time.Minute

var errGHTimeout = fmt.Errorf("no answer after %v", ghTimeout)

// gh runs a request to GitHub in a working tree and returns what it prints.
func (t tools) gh(tree string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeoutCause(t.ctx, ghTimeout, errGHTimeout)
	defer cancel()
	t.ctx = ctx
	// GH_REPO would win over the repository of the working tree.
	t.env = slices.DeleteFunc(slices.Clone(t.env), func(entry string) bool { return strings.HasPrefix(entry, "GH_REPO=") })
	return t.text(tree, "gh", append([]string{"api"}, args...)...)
}
