package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// output runs a command and returns its stdout without the final newline.
// Other whitespace stays, because it can be part of a path. The error contains
// what the command wrote to stderr.
func output(dir, name string, args ...string) (string, error) {
	return outputContext(context.Background(), dir, name, args...)
}

// outputContext is output, but kills the command when ctx ends.
func outputContext(ctx context.Context, dir, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.WaitDelay = time.Second // Its child processes can keep the output open.
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("%s: %w", name, context.Cause(ctx))
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return "", commandError(name, err, string(exit.Stderr))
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

// checkout puts the managed working tree of a repository and its submodules at a
// commit and returns its path. It keeps ignored files, such as build caches. Only
// the runner calls it, so nothing else uses the working tree meanwhile. launched
// receives the process group of each command that changes the working tree.
func (s *store) checkout(ctx context.Context, gitDir, commit string, launched func(processGroup)) (string, error) {
	if _, err := output(gitDir, "git", "cat-file", "-e", commit+"^{commit}"); err != nil {
		return "", err
	}
	path := s.worktreePath(gitDir)
	exists, intact, err := inspectWorktree(path, gitDir)
	if err != nil {
		return "", err
	}
	// The hooks of the user are not meant for this working tree.
	git := func(dir string, args ...string) error {
		return runGroup(ctx, launched, dir, "git", append([]string{"-c", "core.hooksPath=" + os.DevNull}, args...)...)
	}
	update := func() error {
		// The steps of the last run may have changed files.
		if err := git(path, "checkout", "--quiet", "--force", "--detach", commit); err != nil {
			return err
		}
		return git(path, "clean", "--quiet", "-ffd")
	}
	if !intact || update() != nil {
		if err := context.Cause(ctx); err != nil {
			return "", err
		}
		// It does not exist or is broken, for example because a step was killed
		// while git had locked the index.
		if exists {
			// Move it first. If ci is killed meanwhile, a part of it would not
			// look like a working tree of ci anymore.
			old := path + ".old"
			if err := os.RemoveAll(old); err != nil {
				return "", err
			}
			if err := os.Rename(path, old); err != nil {
				return "", err
			}
			if err := os.RemoveAll(old); err != nil {
				return "", err
			}
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return "", err
		}
		// --force replaces a registration that is left in the repository.
		if err := git(gitDir, "worktree", "add", "--quiet", "--force", "--detach", path, commit); err != nil {
			return "", err
		}
	}

	if _, err := os.Lstat(filepath.Join(path, ".gitmodules")); errors.Is(err, fs.ErrNotExist) {
		return path, nil // The commit declares no submodules.
	} else if err != nil {
		return "", err
	}
	// A failure here can come from the network, so it is no reason to delete the
	// working tree with its caches.
	if err := removeSubmoduleLocks(path); err != nil {
		return "", err
	}
	if err := git(path, "submodule", "--quiet", "update", "--init", "--recursive", "--force"); err != nil {
		return "", fmt.Errorf("cannot update the submodules: %w", err)
	}
	if err := git(path, "submodule", "--quiet", "foreach", "--recursive", "git clean --quiet -ffd"); err != nil {
		return "", fmt.Errorf("cannot clean the submodules: %w", err)
	}
	return path, nil
}

// removeSubmoduleLocks deletes the lock files that a killed git left in the
// repositories of the submodules. No process of an earlier run exists anymore.
// These repositories belong only to the managed working tree.
func removeSubmoduleLocks(tree string) error {
	admin, err := output(tree, "git", "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	return filepath.WalkDir(filepath.Join(admin, "modules"), func(path string, entry fs.DirEntry, err error) error {
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil // There are no submodules.
		case err != nil:
			return err
		case entry.IsDir() && entry.Name() == "objects":
			return filepath.SkipDir
		case entry.Type().IsRegular() && strings.HasSuffix(path, ".lock"):
			return os.Remove(path)
		}
		return nil
	})
}

// runGroup runs a command in its own process group and reports the group to
// launched. When ctx ends, it stops the whole group.
func runGroup(ctx context.Context, launched func(processGroup), dir, name string, args ...string) error {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Stderr = &stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// git deletes its lock files and incomplete clones on SIGTERM.
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = stopGrace
	started := time.Now()
	if err := cmd.Start(); err != nil {
		return err
	}
	launched(processGroup{cmd.Process.Pid, started})
	err := cmd.Wait()
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return commandError(name, err, stderr.String())
}

// commandError returns what a command wrote to stderr as the error, if it wrote
// anything and failed.
func commandError(name string, err error, stderr string) error {
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return err
	}
	if message := strings.TrimSpace(stderr); message != "" {
		return errors.New(message)
	}
	return fmt.Errorf("%s: %w", name, err)
}

// inspectWorktree looks at the path of a managed working tree without following
// it if it is a symlink. It returns an error if something is there that ci did
// not create, because checkout would delete files. exists is false if nothing is
// there except an empty directory. intact is true if git uses the directory as a
// working tree of the repository.
func inspectWorktree(path, gitDir string) (exists, intact bool, err error) {
	foreign := fmt.Errorf("%s is not a working tree that ci created; move it away", path)
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if !info.IsDir() {
		return false, false, foreign
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return false, false, err
	}
	if len(entries) == 0 {
		return false, false, nil
	}
	// In a working tree from git worktree add, .git is a file. It names a
	// directory in the repository, whose file gitdir points back.
	link := filepath.Join(path, ".git")
	if info, err := os.Lstat(link); err != nil || !info.Mode().IsRegular() {
		return false, false, foreign
	}
	data, err := os.ReadFile(link)
	if err != nil {
		return false, false, err
	}
	admin, ok := strings.CutPrefix(strings.TrimSuffix(string(data), "\n"), "gitdir: ")
	if !ok {
		return false, false, foreign
	}
	admin = filepath.Clean(joinPath(path, admin))
	parent := filepath.Dir(admin)
	if filepath.Base(parent) != "worktrees" || !sameFile(filepath.Dir(parent), gitDir) {
		return false, false, foreign
	}
	// From here on, ci may replace the directory. It must not run git there if
	// the entry belongs to another working tree by now.
	back, err := os.ReadFile(filepath.Join(admin, "gitdir"))
	if err != nil {
		return true, false, nil
	}
	if !sameFile(joinPath(admin, strings.TrimSuffix(string(back), "\n")), link) {
		return true, false, nil
	}
	// The setting core.worktree could lead elsewhere.
	root, err := output(path, "git", "rev-parse", "--show-toplevel")
	return true, err == nil && sameFile(root, path), nil
}

// sameFile reports whether two paths lead to the same existing file.
func sameFile(a, b string) bool {
	infoA, errA := os.Stat(a)
	infoB, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(infoA, infoB)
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

// ghTimeout keeps a request that hangs from blocking the queue.
const ghTimeout = time.Minute

var errGHTimeout = fmt.Errorf("no answer after %v", ghTimeout)

// checkPushed asks GitHub for the commit in the repository that receives the
// status. Local remote-tracking branches can be stale or belong to another
// remote.
func checkPushed(ctx context.Context, dir, sha string) error {
	ctx, cancel := context.WithTimeoutCause(ctx, ghTimeout, errGHTimeout)
	defer cancel()
	_, err := outputContext(ctx, dir, "gh", "api", "--silent", "repos/{owner}/{repo}/commits/"+sha)
	if err == nil {
		return nil
	}
	if strings.Contains(err.Error(), "(HTTP 422)") {
		return errors.New("the commit is not pushed to the GitHub repository")
	}
	return fmt.Errorf("cannot check whether the commit is pushed: %w", err)
}

// postSignoff does not stop when the run is canceled, because nobody would know
// whether GitHub has set the status.
func postSignoff(dir, sha, name, description string) error {
	ctx, cancel := context.WithTimeoutCause(context.Background(), ghTimeout, errGHTimeout)
	defer cancel()
	_, err := outputContext(ctx, dir, "gh", "api", "--silent", "--method", "POST",
		"repos/{owner}/{repo}/statuses/"+sha,
		"-f", "state=success",
		"-f", "context="+name,
		"-f", "description="+description)
	return err
}
