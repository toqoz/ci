package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// nestedRepository is a repository or a working tree inside the managed one.
type nestedRepository struct {
	path string
	// submodule is true if ci has cloned it as a submodule. Everything else
	// belongs to someone else, such as the user or a build tool.
	submodule bool
	// nested has the repositories in a submodule.
	nested []nestedRepository
}

// foreign returns the first repository that ci has not cloned, or an empty path.
func foreign(repos []nestedRepository) string {
	for _, repo := range repos {
		if !repo.submodule {
			return repo.path
		}
		if path := foreign(repo.nested); path != "" {
			return path
		}
	}
	return ""
}

// foreignError means that ci would have to delete something of someone else.
type foreignError struct {
	path string
}

func (e foreignError) Error() string {
	return e.path + " is a repository inside the managed working tree, and ci would have to delete it; move it away"
}

// findNested returns the repositories in the working tree dir. It does not look
// inside repositories that ci has not cloned. modules is the directory with the
// repositories of the submodules.
func findNested(dir, modules string) ([]nestedRepository, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrPermission) {
		return nil, nil // git cannot delete anything there either.
	}
	if err != nil {
		return nil, err
	}
	var repos []nestedRepository
	for _, entry := range entries {
		if !entry.IsDir() || entry.Name() == ".git" {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		repo := nestedRepository{path: path, submodule: isSubmodule(path, modules)}
		if repo.submodule || !isRepository(path) {
			nested, err := findNested(path, modules)
			if err != nil {
				return nil, err
			}
			if !repo.submodule {
				repos = append(repos, nested...)
				continue
			}
			repo.nested = nested
		}
		repos = append(repos, repo)
	}
	return repos, nil
}

// isRepository reports whether dir is a working tree or a bare repository. A
// working tree counts even if its repository is gone.
func isRepository(dir string) bool {
	exists := func(name string) bool {
		_, err := os.Lstat(filepath.Join(dir, name))
		return err == nil
	}
	return exists(".git") || exists("HEAD") && exists("objects") && exists("refs")
}

func isSubmodule(dir, modules string) bool {
	repo, ok := readGitFile(dir)
	if !ok {
		return false
	}
	// One of the paths can have symlinks.
	repo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		return false
	}
	modules, err = filepath.EvalSymlinks(modules)
	return err == nil && strings.HasPrefix(repo, modules+"/")
}

// readGitFile returns the directory that the file .git in a working tree names.
func readGitFile(tree string) (string, bool) {
	link := filepath.Join(tree, ".git")
	if info, err := os.Lstat(link); err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	data, err := os.ReadFile(link)
	if err != nil {
		return "", false
	}
	dir, ok := strings.CutPrefix(strings.TrimSuffix(string(data), "\n"), "gitdir: ")
	return filepath.Clean(joinPath(tree, dir)), ok
}

// checkBeforeCheckout returns a foreignError if git would overwrite one of the
// repositories when it checks out commit in the working tree dir.
func (t tools) checkBeforeCheckout(dir, commit string, repos []nestedRepository) error {
	for _, repo := range repos {
		path := foreign([]nestedRepository{repo})
		if path == "" {
			continue
		}
		name, err := filepath.Rel(dir, repo.path)
		if err != nil {
			return err
		}
		if t.inCommit(dir, commit, name, repo.submodule) {
			return foreignError{path}
		}
	}
	return nil
}

// checkBeforeClean returns a foreignError if git would delete one of the
// repositories when it deletes untracked files in the working tree dir. Ignored
// repositories can stay, because build tools keep some in their caches.
func (t tools) checkBeforeClean(dir string, repos []nestedRepository) error {
	for _, repo := range repos {
		path := foreign([]nestedRepository{repo})
		if path == "" {
			continue
		}
		name, err := filepath.Rel(dir, repo.path)
		if err != nil {
			return err
		}
		if repo.submodule {
			commit, err := t.submoduleCommit(dir, name)
			if err != nil {
				return err
			}
			if commit != "" {
				// ci updates this submodule and cleans it separately.
				if err := t.checkBeforeCheckout(repo.path, commit, repo.nested); err != nil {
					return err
				}
				if err := t.checkBeforeClean(repo.path, repo.nested); err != nil {
					return err
				}
				continue
			}
		}
		// git check-ignore also fails if the path is not ignored.
		if _, err = t.text(dir, "git", "check-ignore", "--quiet", "--", "./"+name); context.Cause(t.ctx) != nil {
			return err
		} else if err != nil {
			return foreignError{path}
		}
	}
	return nil
}

// submoduleCommit returns the commit that the index has for a submodule, or an
// empty string if there is no submodule at the path.
func (t tools) submoduleCommit(dir, path string) (string, error) {
	// Format: mode, object, stage, tab, path.
	entry, err := t.text(dir, "git", "ls-files", "--stage", "--", "./"+path)
	if fields := strings.Fields(entry); err == nil && len(fields) > 1 && fields[0] == "160000" {
		return fields[1], nil
	}
	return "", err
}

// inCommit reports whether checking out a commit writes to a path that has a
// repository: because the commit has something there, or a file at a directory
// above it. A submodule can stay a submodule.
func (t tools) inCommit(dir, commit, path string, submodule bool) bool {
	parts := strings.Split(path, "/")
	for i := range parts {
		// Format: mode, type, object, tab, path.
		entry, err := t.text(dir, "git", "ls-tree", commit, "--", "./"+strings.Join(parts[:i+1], "/"))
		fields := strings.Fields(entry)
		if err != nil || len(fields) < 2 {
			return false // The commit of a submodule may not be here yet.
		}
		if fields[1] != "tree" {
			return !(submodule && fields[1] == "commit" && i == len(parts)-1)
		}
	}
	return true
}
