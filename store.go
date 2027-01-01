package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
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
	// cancelName exists once someone asked the daemon to stop the run.
	cancelName = "cancel"
)

type runState string

const (
	queued   runState = "queued"
	running  runState = "running"
	finished runState = "finished"
)

// runRecord is a run as run.json stores it.
type runRecord struct {
	ID int `json:"id"`
	// Key is a random value from the client. If a client has to ask again, the
	// daemon recognizes the run.
	Key string `json:"key,omitempty"`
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
	// Settings are those of the shell that queued the run.
	Settings *processSettings `json:"settings,omitempty"`

	State    runState   `json:"state"`
	QueuedAt time.Time  `json:"queued_at"`
	Started  *time.Time `json:"started_at,omitempty"`
	Finished *time.Time `json:"finished_at,omitempty"`
	// ExitCode is nil until the run has finished.
	ExitCode *int    `json:"exit_code,omitempty"`
	Seconds  float64 `json:"seconds"`
	// Checks has every selected check and step from the start.
	Checks []checkRecord `json:"checks"`
	// Plan is not nil while the daemon sets statuses. Then it is too late to
	// cancel the run.
	Plan *signoffPlan `json:"signoff_plan,omitempty"`
	// Statuses has the commit statuses that were set.
	Statuses []commitStatus `json:"statuses,omitempty"`
	// Problems has the messages about the run other than failed steps.
	Problems []string `json:"problems,omitempty"`
	// Groups has the process groups of steps that may still exist. The next run
	// does not start before they are gone.
	Groups []processGroup `json:"process_groups,omitempty"`
}

// signoffPlan has everything that is necessary to finish the signoff of a run
// whose checks have finished. If the daemon is killed, the next one does that.
type signoffPlan struct {
	// Pending has the statuses that are not set yet.
	Pending []commitStatus `json:"pending"`
	// ExitCode is that of the run if all requests succeed.
	ExitCode int `json:"exit_code"`
}

type commitStatus struct {
	// Repo is the owner and the name of the GitHub repository.
	Repo        string `json:"repo"`
	Context     string `json:"context"`
	State       string `json:"state"`
	Description string `json:"description"`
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
// their daemon.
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

// store is the state directory, which all repositories of the user share. Only the
// daemon changes the files in it.
type store struct {
	dir string
	mu  sync.Mutex
	// readers has the number of clients that read each run.
	readers map[int]int
	// closed is true once this daemon must not change anything anymore, because
	// another one can start.
	closed bool
	// closing is true once the daemon adds nothing to the queue anymore.
	closing bool
	// launcher is the program for processSettings.
	launcher string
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

// errClosed means that the client has to ask another daemon.
var errClosed = errors.New("the daemon is exiting")

// locked calls f with the lock of the store, or returns errClosed. It protects every change of the
// files in runs, except that only the main loop changes the running run. Hold it
// only for a short time.
func (s *store) locked(f func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errClosed
	}
	return f()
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
		if s.closing {
			return errClosed
		}
		ids, err := s.ids()
		if err != nil {
			return err
		}
		runs, err := s.all()
		if err != nil {
			return err
		}
		for _, known := range runs {
			if r.Key != "" && known.Key == r.Key {
				r.ID = known.ID
				return nil
			}
		}
		r.ID = 1
		if len(ids) > 0 {
			r.ID = ids[len(ids)-1] + 1 // prune never removes the highest one.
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
// lock.
func (s *store) end(r *runRecord, code int) error {
	for _, name := range []string{envName, cancelName} {
		// The environment can contain secrets, so do not hide a failure.
		if err := os.Remove(filepath.Join(s.runDir(r.ID), name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			r.Problems = append(r.Problems, fmt.Sprintf("cannot delete a file of the run: %v", err))
		}
	}
	r.Plan = nil
	r.finish(code)
	if err := s.save(r); err != nil {
		return err
	}
	return s.prune()
}

// release ends the effect of find.
func (s *store) release(id int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.readers[id]--
}

// prune deletes the runs that finished first, except those that a client still
// reads. Another call deletes these later.
func (s *store) prune() error {
	runs, err := s.all()
	if err != nil || len(runs) == 0 {
		return err
	}
	highest := runs[len(runs)-1].ID // The next ID depends on it.
	runs = slices.DeleteFunc(runs, func(r *runRecord) bool { return r.State != finished })
	sortByFinish(runs)
	for _, r := range runs[:max(0, len(runs)-keepRuns)] {
		if r.ID == highest || len(r.Groups) > 0 || s.readers[r.ID] > 0 {
			continue
		}
		if err := os.RemoveAll(s.runDir(r.ID)); err != nil {
			return err
		}
	}
	return nil
}

// sortByFinish sorts finished runs. The one that finished first comes first.
func sortByFinish(runs []*runRecord) {
	slices.SortStableFunc(runs, func(a, b *runRecord) int { return a.Finished.Compare(*b.Finished) })
}

// canceled reports whether someone asked to stop the run.
func (s *store) canceled(id int) bool {
	_, err := os.Stat(filepath.Join(s.runDir(id), cancelName))
	return err == nil
}
