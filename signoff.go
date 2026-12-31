package main

import (
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
)

type worktree struct {
	head  string
	dirty bool
	// reflog lists the commits that HEAD pointed to, newest first.
	reflog []string
}

func readWorktree(dir string) (worktree, error) {
	head, err := output(dir, "git", "rev-parse", "HEAD")
	if err != nil {
		return worktree{}, err
	}
	changes, err := output(dir, "git", "status", "--porcelain",
		"--untracked-files=normal", "--ignore-submodules=none")
	if err != nil {
		return worktree{}, err
	}
	reflog, err := output(dir, "git", "reflog", "show", "--format=%H", "HEAD")
	if err != nil {
		return worktree{}, err
	}
	return worktree{head: head, dirty: changes != "", reflog: strings.Fields(reflog)}, nil
}

// movedSince reports whether HEAD pointed to another commit at any time since
// start. The reflog shows moves that were undone before w was read.
func (w worktree) movedSince(start worktree) bool {
	if w.head != start.head {
		return true
	}
	added := max(0, len(w.reflog)-len(start.reflog))
	return slices.ContainsFunc(w.reflog[:added], func(commit string) bool {
		return commit != start.head
	})
}

// guard watches whether every step runs against the same clean commit.
type guard struct {
	dir   string
	start worktree
	// err is the first reason not to sign off. Later checks do not clear it.
	err error
}

func newGuard(dir string) *guard {
	g := &guard{dir: dir}
	g.start, g.err = readWorktree(dir)
	if g.err == nil && g.start.dirty {
		g.err = errors.New("the working tree had uncommitted changes when the run started")
	}
	return g
}

// check compares the working tree with the start of the run. Call it after
// each step. The result also holds for the start of the next step.
func (g *guard) check() {
	if g.err != nil {
		return
	}
	now, err := readWorktree(g.dir)
	switch {
	case err != nil:
		g.err = err
	case now.movedSince(g.start):
		g.err = errors.New("HEAD moved during the run")
	case now.dirty:
		g.err = errors.New("the working tree had uncommitted changes after a step")
	}
}

var errNotPushed = errors.New("HEAD is not pushed to the GitHub repository")

// checkPushed asks GitHub for the commit in the repository that receives the
// status. Local remote-tracking branches can be stale or belong to another
// remote. It returns errNotPushed if the repository does not have the commit.
func checkPushed(dir, sha string) error {
	_, err := output(dir, "gh", "api", "--silent", "repos/{owner}/{repo}/commits/"+sha)
	if err != nil && strings.Contains(err.Error(), "(HTTP 422)") {
		return errNotPushed
	}
	return err
}

func postSignoff(dir, sha, context, description string) error {
	_, err := output(dir, "gh", "api", "--silent", "--method", "POST",
		"repos/{owner}/{repo}/statuses/"+sha,
		"-f", "state=success",
		"-f", "context="+context,
		"-f", "description="+description)
	return err
}

// output runs a command and returns its trimmed stdout. The error contains
// what the command wrote to stderr.
func output(dir, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			if message := strings.TrimSpace(string(exit.Stderr)); message != "" {
				return "", errors.New(message)
			}
			return "", fmt.Errorf("%s: %w", name, err)
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}
