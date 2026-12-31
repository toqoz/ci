package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// output runs a command and returns its stdout without the final newline.
// Other whitespace stays, because it can be part of a path. The error contains
// what the command wrote to stderr.
func output(dir, name string, args ...string) (string, error) {
	out, err := rawOutput(context.Background(), dir, nil, name, args...)
	return strings.TrimSuffix(string(out), "\n"), err
}

// rawOutput is output, but returns every byte. It kills the command when ctx
// ends. If env is nil, the command has the environment of ci.
func rawOutput(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.WaitDelay = time.Second // Its child processes can keep the output open.
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("%s: %w", name, context.Cause(ctx))
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return nil, commandError(name, err, string(exit.Stderr))
		}
		return nil, err
	}
	return out, nil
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
// the runner calls it, so nothing else uses the working tree meanwhile. store
// stores the process group of each command that changes the working tree.
func (s *store) checkout(ctx context.Context, gitDir, commit string, store func(processGroup) error) (string, error) {
	if _, err := output(gitDir, "git", "cat-file", "-e", commit+"^{commit}"); err != nil {
		return "", err
	}
	path := s.worktreePath(gitDir)
	exists, err := checkOwnWorktree(path, gitDir)
	if err != nil {
		return "", err
	}
	// The hooks of the user are not meant for this working tree.
	git := func(dir string, args ...string) error {
		return runGroup(ctx, store, dir, "git", append([]string{"-c", "core.hooksPath=" + os.DevNull}, args...)...)
	}
	var nested []nestedRepository
	if exists {
		admin, err := output(path, "git", "rev-parse", "--absolute-git-dir")
		if err != nil {
			return "", err
		}
		if err := removeLocks(admin); err != nil {
			return "", err
		}
		if nested, err = findNested(path, filepath.Join(admin, "modules")); err != nil {
			return "", err
		}
	}
	update := func() error {
		if err := checkBeforeCheckout(path, commit, nested); err != nil {
			return err
		}
		// The steps of the last run may have changed files.
		if err := git(path, "checkout", "--quiet", "--force", "--detach", commit); err != nil {
			return err
		}
		// The commit can have other rules for ignored files.
		if err := checkBeforeClean(path, nested); err != nil {
			return err
		}
		return git(path, "clean", "--quiet", "-ffd")
	}
	if exists {
		err = update()
	}
	if errors.As(err, new(foreignError)) {
		return "", err
	}
	if !exists || err != nil {
		if err := context.Cause(ctx); err != nil {
			return "", err
		}
		if exists {
			if repo := foreign(nested); repo != "" {
				return "", foreignError{repo}
			}
			// It is broken. Move it first. If ci is killed meanwhile, a part of
			// it would not look like a working tree of ci anymore.
			trash, err := os.MkdirTemp(filepath.Dir(path), "deleted-")
			if err != nil {
				return "", err
			}
			if err := os.Rename(path, filepath.Join(trash, "tree")); err != nil {
				return "", err
			}
			if err := os.RemoveAll(trash); err != nil {
				return "", err
			}
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return "", err
		}
		// git stores the reason of the lock before anything else, so even an
		// incomplete working tree has it. The second --force replaces a locked
		// registration that is left in the repository.
		reason := "managed by ci, " + rand.Text()
		if err := os.WriteFile(path+ownerSuffix, []byte(reason), 0o600); err != nil {
			return "", err
		}
		if err := git(gitDir, "worktree", "add", "--quiet", "--force", "--force", "--lock", "--reason", reason, "--detach", path, commit); err != nil {
			return "", err
		}
	}

	if _, err := os.Lstat(filepath.Join(path, ".gitmodules")); errors.Is(err, fs.ErrNotExist) {
		return path, nil // The commit declares no submodules.
	} else if err != nil {
		return "", err
	}
	// --checkout overrides the setting update, which can be none.
	// A failure here can come from the network, so it is no reason to delete the
	// working tree with its caches.
	if err := git(path, "submodule", "--quiet", "update", "--init", "--recursive", "--force", "--checkout"); err != nil {
		return "", fmt.Errorf("cannot update the submodules: %w", err)
	}
	if err := checkBeforeClean(path, nested); err != nil {
		return "", err
	}
	if err := git(path, "submodule", "--quiet", "foreach", "--recursive", "git clean --quiet -ffd"); err != nil {
		return "", fmt.Errorf("cannot clean the submodules: %w", err)
	}
	return path, nil
}

// removeLocks deletes the lock files that a killed git left for the managed
// working tree and its submodules. No process of an earlier run exists anymore.
// admin is the directory of the working tree in the repository. Nothing else
// uses it.
func removeLocks(admin string) error {
	return filepath.WalkDir(admin, func(path string, entry fs.DirEntry, err error) error {
		switch {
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

// runGroup runs a command in its own process group. When ctx ends, it stops the
// whole group. What does not stop in time stays in the stored group.
func runGroup(ctx context.Context, store func(processGroup) error, dir, name string, args ...string) error {
	group, err := startGroup(store)
	if err != nil {
		return err
	}
	defer group.release()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Stderr = &stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: group.ID}
	// git deletes its lock files and incomplete clones on SIGTERM.
	cmd.Cancel = func() error {
		group.signal(syscall.SIGTERM)
		return nil
	}
	cmd.WaitDelay = stopGrace
	err = cmd.Run()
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

// ownerSuffix is added to the path of a managed working tree. The file has the
// reason with which ci locked it in the repository. The reason is random, so no
// other working tree has it.
const ownerSuffix = ".owner"

// checkOwnWorktree returns an error if something is at the path of a managed
// working tree that is not certainly the one that ci created, because checkout
// would delete files there. It does not follow a symlink. exists is false if
// there is nothing except an empty directory.
func checkOwnWorktree(path, gitDir string) (exists bool, err error) {
	errForeign := fmt.Errorf("%s is not a working tree that ci created; move it away", path)
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, errForeign
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return false, err
	}
	if len(entries) == 0 {
		return false, nil
	}
	// In a working tree from git worktree add, .git is a file. It names a
	// directory in the repository, whose file gitdir points back.
	link := filepath.Join(path, ".git")
	admin, ok := readGitFile(path)
	if !ok {
		return false, errForeign
	}
	parent := filepath.Dir(admin)
	if filepath.Base(parent) != "worktrees" || !sameFile(filepath.Dir(parent), gitDir) {
		return false, errForeign
	}
	back, err := os.ReadFile(filepath.Join(admin, "gitdir"))
	if err != nil || !sameFile(joinPath(admin, strings.TrimSuffix(string(back), "\n")), link) {
		return false, errForeign
	}
	reason, err := os.ReadFile(filepath.Join(admin, "locked"))
	if err != nil {
		return false, errForeign
	}
	owner, err := os.ReadFile(path + ownerSuffix)
	if err != nil || len(owner) == 0 || strings.TrimSpace(string(reason)) != string(owner) {
		return false, errForeign
	}
	// The setting core.worktree could lead elsewhere.
	if root, err := output(path, "git", "rev-parse", "--show-toplevel"); err != nil || !sameFile(root, path) {
		return false, errForeign
	}
	return true, nil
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

// gh runs a request to GitHub in a working tree and returns what it prints.
func gh(ctx context.Context, tree string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, ghTimeout, errGHTimeout)
	defer cancel()
	// GH_REPO would win over the repository of the working tree.
	env := slices.DeleteFunc(os.Environ(), func(entry string) bool { return strings.HasPrefix(entry, "GH_REPO=") })
	out, err := rawOutput(ctx, tree, env, "gh", append([]string{"api"}, args...)...)
	return strings.TrimSpace(string(out)), err
}

// githubRepository returns the owner and the name of the repository that
// receives the statuses. gh chooses it from the remotes of the working tree.
func githubRepository(ctx context.Context, tree string) (string, error) {
	repo, err := gh(ctx, tree, "repos/{owner}/{repo}", "--jq", ".full_name")
	if err != nil {
		return "", fmt.Errorf("cannot find the GitHub repository: %w", err)
	}
	if strings.Count(repo, "/") != 1 {
		return "", fmt.Errorf("cannot find the GitHub repository: unexpected name %q", repo)
	}
	return repo, nil
}

// checkPushed asks GitHub for the commit. Local remote-tracking branches can be
// stale or belong to another remote.
func checkPushed(ctx context.Context, tree, repo, sha string) error {
	_, err := gh(ctx, tree, "--silent", "repos/"+repo+"/commits/"+sha)
	if err == nil {
		return nil
	}
	if strings.Contains(err.Error(), "(HTTP 422)") {
		return fmt.Errorf("the commit is not pushed to the GitHub repository %s", repo)
	}
	return fmt.Errorf("cannot check whether the commit is pushed: %w", err)
}

// postSignoff does not stop when the run is canceled, because nobody would know
// whether GitHub has set the status.
func postSignoff(tree, repo, sha, name, description string) error {
	_, err := gh(context.Background(), tree, "--silent", "--method", "POST",
		"repos/"+repo+"/statuses/"+sha,
		"-f", "state=success",
		"-f", "context="+name,
		"-f", "description="+description)
	return err
}
