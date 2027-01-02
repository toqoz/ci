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
	"strings"
	"sync"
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

// sameTarget reports whether one of the statuses replaces the other on the same
// commit. GitHub ignores case in both names.
func (s commitStatus) sameTarget(other commitStatus) bool {
	return strings.EqualFold(s.Repo, other.Repo) && strings.EqualFold(s.Context, other.Context)
}

type checkRecord struct {
	Name string `json:"name"`
	// Log is the name of the log file in the directory of the run.
	Log     string  `json:"log"`
	Status  status  `json:"status"`
	Seconds float64 `json:"seconds"`
	// Slots has the slot of each pool, once the check has started.
	Slots map[string]string `json:"slots,omitempty"`
	Steps []stepRecord      `json:"steps"`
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
	// sync is syncFully, unless a test replaces it.
	sync func(*os.File) error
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

// writeJSON replaces a file at once, so that readers never see a part of it. sync
// writes a file or a directory to the disk. It makes sure that the file has its
// content before it replaces the old one, and that the change itself lasts. If
// only the latter fails, the file is replaced nevertheless, so this is no error.
func writeJSON(path string, value any, sync func(*os.File) error) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	file, err := os.OpenFile(path+".new", os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(append(data, '\n'))
	if err == nil {
		err = sync(file)
	}
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	if err := os.Rename(path+".new", path); err != nil {
		return err
	}
	if err := syncDirectory(filepath.Dir(path), sync); err != nil {
		complain("a change of %s could be lost in a power failure: %v", path, err)
	}
	return nil
}

func syncDirectory(path string, sync func(*os.File) error) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(sync(dir), dir.Close())
}

// syncFully waits until the data survives a power failure.
func syncFully(file *os.File) error {
	// On macOS, this also empties the cache of the disk, which takes some
	// milliseconds. Not every file system supports that.
	err := file.Sync()
	if errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTTY) {
		return syncQuickly(file)
	}
	return err
}

// syncQuickly keeps the order of changes if the system crashes. On macOS, a
// power failure can still undo the last ones.
func syncQuickly(file *os.File) error {
	for {
		switch err := syscall.Fsync(int(file.Fd())); err {
		case syscall.EINTR:
		case syscall.ENOTSUP, syscall.EINVAL:
			return nil // Some file systems cannot do this for directories.
		default:
			return err
		}
	}
}

// save stores a run so that it survives a power failure.
func (s *store) save(r *runRecord) error {
	return writeJSON(filepath.Join(s.runDir(r.ID), recordName), r, syncFully)
}

// saveProgress stores a change that happens often and that a later daemon does
// not need after a power failure, such as the state of a step.
func (s *store) saveProgress(r *runRecord) error {
	return writeJSON(filepath.Join(s.runDir(r.ID), recordName), r, syncQuickly)
}

// notSyncedError means that a run is in the queue, but that it is not certain
// whether it survives a power failure.
type notSyncedError struct {
	err error
}

func (e notSyncedError) Error() string {
	return fmt.Sprintf("it could be lost in a power failure: %v", e.err)
}

// add queues a run and sets its ID. If it returns a notSyncedError, the run is in
// the queue.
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
		if err := writeJSON(filepath.Join(dir, envName), env, syncFully); err != nil {
			return err
		}
		if err := writeJSON(filepath.Join(dir, recordName), r, syncFully); err != nil {
			return err
		}
		if err := os.Rename(dir, s.runDir(r.ID)); err != nil {
			return err
		}
		sync := syncFully
		if s.sync != nil {
			sync = s.sync
		}
		if err := syncDirectory(filepath.Dir(dir), sync); err != nil {
			return notSyncedError{err}
		}
		return nil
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
