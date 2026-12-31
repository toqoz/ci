package main

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

type worktree struct {
	head  string
	dirty bool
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
	return worktree{head: head, dirty: changes != ""}, nil
}

// checkSignoff returns an error unless the run that started at before vouches
// for a pushed HEAD.
func checkSignoff(dir string, before worktree, partial bool) error {
	if partial {
		return errors.New("only some of the steps were selected")
	}
	if before.dirty {
		return errors.New("the working tree had uncommitted changes when the run started")
	}
	after, err := readWorktree(dir)
	if err != nil {
		return err
	}
	if after.head != before.head {
		return errors.New("HEAD moved during the run")
	}
	if after.dirty {
		return errors.New("the working tree has uncommitted changes")
	}
	refs, err := output(dir, "git", "for-each-ref", "--count=1", "--contains", after.head, "refs/remotes")
	if err != nil {
		return err
	}
	if refs == "" {
		return errors.New("HEAD is not pushed")
	}
	return nil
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
