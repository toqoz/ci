package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

type worktree struct {
	head  string
	dirty bool
	// reflog has one line for each move of HEAD, newest first. A line starts
	// with the commit that HEAD moved to.
	reflog []string
}

var errNoReflog = errors.New("the reflog of HEAD is missing, empty, or incomplete, so ci cannot tell whether HEAD moved during a step")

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
	// Git appends to an existing reflog even if core.logAllRefUpdates is false,
	// so this check is more precise than reading the setting.
	if _, err := output(dir, "git", "reflog", "exists", "HEAD"); err != nil {
		return worktree{}, errNoReflog
	}
	// If the reflog of HEAD is empty, git shows the one of the branch instead.
	// Only the size of the file tells them apart. The reftable format has no
	// such file.
	path, err := output(dir, "git", "rev-parse", "--git-path", "logs/HEAD")
	if err != nil {
		return worktree{}, err
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	if info, err := os.Stat(path); err == nil && info.Size() == 0 {
		return worktree{}, errNoReflog
	}
	reflog, err := output(dir, "git", "reflog", "show",
		"--no-show-signature", "--date=raw", "--format=%H %gD %gs", "HEAD")
	if err != nil {
		return worktree{}, err
	}
	return worktree{head: head, dirty: changes != "", reflog: strings.Split(reflog, "\n")}, nil
}

// checkHead returns an error unless HEAD pointed to the same commit all the
// time since start. The reflog shows moves that were undone before w was read.
func (w worktree) checkHead(start worktree) error {
	errMoved := errors.New("HEAD moved during the run")
	if w.head != start.head {
		return errMoved
	}
	added := len(w.reflog) - len(start.reflog)
	if added < 0 || !slices.Equal(w.reflog[added:], start.reflog) {
		return errNoReflog
	}
	for _, line := range w.reflog[:added] {
		if !strings.HasPrefix(line, start.head+" ") {
			return errMoved
		}
	}
	return nil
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
// each step, or after all steps of a parallel group. The result also holds for
// the start of the next step or group.
func (g *guard) check() {
	if g.err != nil {
		return
	}
	now, err := readWorktree(g.dir)
	if err == nil {
		err = now.checkHead(g.start)
	}
	if err == nil && now.dirty {
		err = errors.New("the working tree had uncommitted changes after a step")
	}
	g.err = err
}

// checkPushed asks GitHub for the commit in the repository that receives the
// status. Local remote-tracking branches can be stale or belong to another
// remote.
func checkPushed(dir, sha string) error {
	_, err := output(dir, "gh", "api", "--silent", "repos/{owner}/{repo}/commits/"+sha)
	if err == nil {
		return nil
	}
	if strings.Contains(err.Error(), "(HTTP 422)") {
		return errors.New("HEAD is not pushed to the GitHub repository")
	}
	return fmt.Errorf("cannot check whether HEAD is pushed: %w", err)
}

func postSignoff(dir, sha, context, description string) error {
	_, err := output(dir, "gh", "api", "--silent", "--method", "POST",
		"repos/{owner}/{repo}/statuses/"+sha,
		"-f", "state=success",
		"-f", "context="+context,
		"-f", "description="+description)
	return err
}

// output runs a command and returns its stdout without the final newline.
// Other whitespace stays, because it can be part of a path. The error contains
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
	return strings.TrimSuffix(string(out), "\n"), nil
}
