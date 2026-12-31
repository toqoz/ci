package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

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

// commonGitDir returns the git directory that all working trees of a repository
// share.
func commonGitDir(dir string) (string, error) {
	return output(dir, "git", "rev-parse", "--path-format=absolute", "--git-common-dir")
}

// isDirty reports whether a working tree has uncommitted or untracked changes.
// Ignored files do not count.
func isDirty(dir string) (bool, error) {
	changes, err := output(dir, "git", "status", "--porcelain",
		"--untracked-files=normal", "--ignore-submodules=none")
	return changes != "", err
}

// worktreePath returns the working tree that ci manages for a repository.
func (s *store) worktreePath(gitDir string) string {
	// The name is only for people. The hash keeps repositories apart.
	name := filepath.Base(gitDir)
	if name == ".git" {
		name = filepath.Base(filepath.Dir(gitDir))
	}
	return filepath.Join(s.dir, "worktrees", fmt.Sprintf("%s-%.6x", name, sha256.Sum256([]byte(gitDir))))
}

// checkout puts the managed working tree of a repository at a commit and
// returns its path. It keeps ignored files, such as build caches. Only the
// runner calls it, so nothing else uses the working tree meanwhile.
func (s *store) checkout(gitDir, commit string) (string, error) {
	if _, err := output(gitDir, "git", "cat-file", "-e", commit+"^{commit}"); err != nil {
		return "", err
	}
	path := s.worktreePath(gitDir)
	// The hooks of the user are not meant for this working tree.
	git := func(dir string, args ...string) error {
		_, err := output(dir, "git", append([]string{"-c", "core.hooksPath=" + os.DevNull}, args...)...)
		return err
	}
	update := func() error {
		// Without this comparison, git could find a repository around path.
		if owner, err := commonGitDir(path); err != nil {
			return err
		} else if owner != gitDir {
			return fmt.Errorf("%s belongs to %s", path, owner)
		}
		// The steps of the last run may have changed files.
		if err := git(path, "checkout", "--quiet", "--force", "--detach", commit); err != nil {
			return err
		}
		return git(path, "clean", "--quiet", "-ffd")
	}
	if _, err := os.Stat(path); err == nil && update() == nil {
		return path, nil
	}
	// It does not exist or is broken, for example because a step was killed
	// while git had locked the index. --force replaces a registration that is
	// left in the repository.
	if err := os.RemoveAll(path); err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	if err := git(gitDir, "worktree", "add", "--quiet", "--force", "--detach", path, commit); err != nil {
		return "", err
	}
	return path, nil
}

// checkUnchanged returns an error if a step left the working tree in another
// state than the commit.
func checkUnchanged(tree, commit string) error {
	head, err := output(tree, "git", "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if head != commit {
		return errors.New("a step moved HEAD to another commit")
	}
	dirty, err := isDirty(tree)
	if err == nil && dirty {
		err = errors.New("the steps left uncommitted or untracked changes")
	}
	return err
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
		return errors.New("the commit is not pushed to the GitHub repository")
	}
	return fmt.Errorf("cannot check whether the commit is pushed: %w", err)
}

func postSignoff(dir, sha, context, description string) error {
	_, err := output(dir, "gh", "api", "--silent", "--method", "POST",
		"repos/{owner}/{repo}/statuses/"+sha,
		"-f", "state=success",
		"-f", "context="+context,
		"-f", "description="+description)
	return err
}
