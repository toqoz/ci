package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"time"
)

// keepRuns is the number of finished runs whose records and logs are kept.
const keepRuns = 50

// The names of the files in the directory of a run, next to the logs.
const (
	recordName = "run.json"
	// envName holds the environment of the shell that queued the run. It can
	// contain secrets, so it is deleted when the run finishes.
	envName = "env.json"
	// cancelName exists once someone asked the runner to stop the run.
	cancelName = "cancel"
)

type runState string

const (
	queued   runState = "queued"
	running  runState = "running"
	finished runState = "finished"
)

// runRecord is a run as run.json stores it. While the run is queued, a process
// needs the queue lock to change the file. Afterwards only the runner writes it.
type runRecord struct {
	ID int `json:"id"`
	// Repo is the root of the working tree in which the run was queued.
	Repo string `json:"repo"`
	// GitDir is the git directory that all working trees of the repository share.
	GitDir string `json:"git_dir"`
	Commit string `json:"commit"`
	// Config is the path of the config file in the commit.
	Config     string   `json:"config"`
	OnlyChecks []string `json:"only_checks,omitempty"`
	OnlySteps  []string `json:"only_steps,omitempty"`
	FailFast   bool     `json:"fail_fast,omitempty"`
	// Signoff has the meaning of options.signoff.
	Signoff *bool `json:"signoff,omitempty"`

	State    runState   `json:"state"`
	QueuedAt time.Time  `json:"queued_at"`
	Started  *time.Time `json:"started_at,omitempty"`
	Finished *time.Time `json:"finished_at,omitempty"`
	// ExitCode is nil until the run has finished.
	ExitCode *int    `json:"exit_code,omitempty"`
	Seconds  float64 `json:"seconds"`
	// Checks has every selected check and step from the start.
	Checks []checkRecord `json:"checks"`
	// SignedOff has the names of the commit statuses that were set.
	SignedOff []string `json:"signed_off,omitempty"`
	// Problems has the messages about the run other than failed steps.
	Problems []string `json:"problems,omitempty"`
}

type checkRecord struct {
	Name string `json:"name"`
	// Log is the name of the log file in the directory of the run.
	Log     string       `json:"log"`
	Status  status       `json:"status"`
	Seconds float64      `json:"seconds"`
	Steps   []stepRecord `json:"steps"`
}

type stepRecord struct {
	Name    string  `json:"name"`
	Status  status  `json:"status"`
	Seconds float64 `json:"seconds"`
	Detail  string  `json:"detail,omitempty"`
}

// finish sets the final state. Steps that are still marked as running lost
// their runner.
func (r *runRecord) finish(code int) {
	now := time.Now()
	r.State, r.Finished, r.ExitCode = finished, &now, &code
	for i := range r.Checks {
		c := &r.Checks[i]
		if c.Status == inProgress {
			c.Status = interrupted
		}
		for j := range c.Steps {
			if c.Steps[j].Status == inProgress {
				c.Steps[j].Status = interrupted
			}
		}
	}
}

// store is the state directory, which all repositories of the user share.
type store struct {
	dir string
}

func openStore() (*store, error) {
	// The XDG specification says to ignore relative paths.
	base := os.Getenv("XDG_STATE_HOME")
	if !filepath.IsAbs(base) {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("cannot find the state directory: %w", err)
		}
		base = filepath.Join(home, ".local", "state")
	}
	s := &store{dir: filepath.Join(base, "ci")}
	// Logs and environments can contain secrets.
	if err := os.MkdirAll(filepath.Join(s.dir, "runs"), 0o700); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *store) runDir(id int) string {
	return filepath.Join(s.dir, "runs", strconv.Itoa(id))
}

// flock opens a lock file and locks it. The lock ends when the file is closed or
// the process exits. Programs that ci starts do not inherit it. If wait is false
// and another process has the lock, flock returns nil.
func (s *store) flock(name string, wait bool) (*os.File, error) {
	file, err := os.OpenFile(filepath.Join(s.dir, name), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	how := syscall.LOCK_EX
	if !wait {
		how |= syscall.LOCK_NB
	}
	for {
		err = syscall.Flock(int(file.Fd()), how)
		if err == nil {
			return file, nil
		}
		if err == syscall.EINTR {
			continue
		}
		file.Close()
		if err == syscall.EWOULDBLOCK {
			return nil, nil
		}
		return nil, fmt.Errorf("cannot lock %s: %w", file.Name(), err)
	}
}

// locked calls f with the queue lock. The lock protects queued runs and every
// attempt to take or release the runner lock. Hold it only for a short time.
func (s *store) locked(f func() error) error {
	lock, err := s.flock("queue.lock", true)
	if err != nil {
		return err
	}
	defer lock.Close()
	return f()
}

// lockRunner takes the lock that the only runner holds until it exits. It
// returns nil if there already is a runner. Call it with the queue lock.
func (s *store) lockRunner() (*os.File, error) {
	return s.flock("runner.lock", false)
}

// ids returns the IDs of all runs in the order in which they were queued.
func (s *store) ids() ([]int, error) {
	entries, err := os.ReadDir(filepath.Join(s.dir, "runs"))
	if err != nil {
		return nil, err
	}
	var ids []int
	for _, entry := range entries {
		if id, err := strconv.Atoi(entry.Name()); err == nil {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids, nil
}

func (s *store) load(id int) (*runRecord, error) {
	data, err := os.ReadFile(filepath.Join(s.runDir(id), recordName))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("no run %d (see ci list)", id)
	}
	if err != nil {
		return nil, err
	}
	r := &runRecord{}
	if err := json.Unmarshal(data, r); err != nil {
		return nil, fmt.Errorf("cannot read run %d: %w", id, err)
	}
	return r, nil
}

// all returns the runs in the order in which they were queued. It leaves out
// runs that it cannot read, so that one broken file does not block the queue.
func (s *store) all() ([]*runRecord, error) {
	ids, err := s.ids()
	if err != nil {
		return nil, err
	}
	var runs []*runRecord
	for _, id := range ids {
		if r, err := s.load(id); err == nil {
			runs = append(runs, r)
		}
	}
	return runs, nil
}

// writeJSON replaces a file at once, so that readers never see a part of it.
func writeJSON(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(path+".new", append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(path+".new", path)
}

func (s *store) save(r *runRecord) error {
	return writeJSON(filepath.Join(s.runDir(r.ID), recordName), r)
}

// add queues a run and sets its ID.
func (s *store) add(r *runRecord, env []string) error {
	return s.locked(func() error {
		ids, err := s.ids()
		if err != nil {
			return err
		}
		r.ID = 1
		if len(ids) > 0 {
			r.ID = ids[len(ids)-1] + 1 // prune never removes the last one.
		}
		// The run appears in the queue only when it is complete.
		dir, err := os.MkdirTemp(filepath.Join(s.dir, "runs"), "new-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		if err := writeJSON(filepath.Join(dir, envName), env); err != nil {
			return err
		}
		if err := writeJSON(filepath.Join(dir, recordName), r); err != nil {
			return err
		}
		return os.Rename(dir, s.runDir(r.ID))
	})
}

// end stores the final state of a run and deletes old runs. Call it with the
// queue lock.
func (s *store) end(r *runRecord, code int) error {
	r.finish(code)
	if err := s.save(r); err != nil {
		return err
	}
	os.Remove(filepath.Join(s.runDir(r.ID), envName))
	os.Remove(filepath.Join(s.runDir(r.ID), cancelName))
	return s.prune()
}

func (s *store) prune() error {
	runs, err := s.all()
	if err != nil {
		return err
	}
	runs = slices.DeleteFunc(runs, func(r *runRecord) bool { return r.State != finished })
	for len(runs) > keepRuns {
		if err := os.RemoveAll(s.runDir(runs[0].ID)); err != nil {
			return err
		}
		runs = runs[1:]
	}
	return nil
}

// canceled reports whether someone asked to stop the run.
func (s *store) canceled(id int) bool {
	_, err := os.Stat(filepath.Join(s.runDir(id), cancelName))
	return err == nil
}

// ensureRunner starts a runner if a run has not finished and no runner is
// active. A runner that is about to exit needs the queue lock to do so. It
// therefore either sees every run that was added before this call, or has
// already released the runner lock.
func (s *store) ensureRunner() error {
	return s.locked(func() error {
		runs, err := s.all()
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(runs, func(r *runRecord) bool { return r.State != finished }) {
			return nil
		}
		lock, err := s.lockRunner()
		if err != nil || lock == nil {
			return err
		}
		lock.Close()
		return s.startRunner()
	})
}

// startRunner starts this program again as a runner that outlives the terminal.
// Two of them can start at the same time, but the second one exits at once.
func (s *store) startRunner() error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("cannot start the runner: %w", err)
	}
	// The runner writes here only if it cannot store a problem in the run.
	log, err := os.OpenFile(filepath.Join(s.dir, "runner.log"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("cannot start the runner: %w", err)
	}
	defer log.Close()
	cmd := exec.Command(exe, runnerCommand)
	cmd.Dir = s.dir
	cmd.Stdout = log
	cmd.Stderr = log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("cannot start the runner: %w", err)
	}
	// Nobody waits for the runner, except that a long ci wait should not keep
	// a zombie.
	go cmd.Wait()
	return nil
}
