package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// runnerCommand is the argument with which ci starts itself as the runner.
const runnerCommand = "__runner"

// pollInterval is the time between two looks at the files of a run.
const pollInterval = 100 * time.Millisecond

// newRun returns a run for HEAD of the repository that contains the config. An
// error means that there is nothing that could be queued.
func newRun(opts options) (*runRecord, error) {
	path := opts.config
	if path == "" {
		var err error
		if path, err = findConfig(); err != nil {
			return nil, err
		}
	}
	path, links, err := followSymlinks(path)
	if err != nil {
		return nil, fmt.Errorf("cannot load the config: %w", err)
	}
	dir := filepath.Dir(path)
	r := &runRecord{
		OnlyChecks: opts.checks,
		OnlySteps:  opts.steps,
		FailFast:   opts.failFast,
		Signoff:    opts.signoff,
		State:      queued,
		QueuedAt:   time.Now(),
	}
	if r.Repo, err = output(dir, "git", "rev-parse", "--show-toplevel"); err != nil {
		return nil, fmt.Errorf("cannot find the repository of %s: %w", path, err)
	}
	// A symlink must not lead to another repository. If it is not committed, ci
	// would otherwise look for changes only in the other one.
	for _, link := range links {
		root, err := output(filepath.Dir(link), "git", "rev-parse", "--show-toplevel")
		if err == nil && root != r.Repo {
			return nil, fmt.Errorf("%s is a symlink to another repository, %s", link, r.Repo)
		}
	}
	if r.GitDir, err = commonGitDir(dir); err != nil {
		return nil, err
	}
	if r.Commit, err = output(dir, "git", "rev-parse", "--verify", "--quiet", "HEAD^{commit}"); err != nil {
		return nil, fmt.Errorf("%s has no commit to run", r.Repo)
	}
	if dirty, err := isDirty(r.Repo); err != nil {
		return nil, err
	} else if dirty {
		return nil, errors.New("the working tree has uncommitted or untracked changes, but ci runs the commit; commit, stash, or ignore them first")
	}
	// The working tree is clean, so its symlinks are those of the commit.
	prefix, err := output(dir, "git", "rev-parse", "--show-prefix")
	if err != nil {
		return nil, err
	}
	r.Config = prefix + filepath.Base(path)
	conf, err := loadCommittedConfig(r.GitDir, r.Commit, r.Config)
	if err != nil {
		return nil, err
	}
	checks, err := selectChecks(conf.Checks, r.OnlyChecks, r.OnlySteps)
	if err != nil {
		return nil, err
	}
	if opts.signoff != nil && *opts.signoff && !slices.ContainsFunc(checks, check.signsOff) {
		complain("nothing to sign off: signoff is false for every selected check")
	}
	logs := logNames(checks)
	for i, c := range newRunner(checks, nil, "").checks {
		r.Checks = append(r.Checks, c.record(logs[i], nil))
	}
	return r, nil
}

// runEnvironment returns the environment for a run that is queued now. It leaves
// out the variables that bind git to a repository. A git hook that runs ci
// exports them, and they would lead away from the managed working tree.
func runEnvironment() ([]string, error) {
	local, err := output(".", "git", "rev-parse", "--local-env-vars")
	if err != nil {
		return nil, err
	}
	names := strings.Fields(local)
	return slices.DeleteFunc(os.Environ(), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return slices.Contains(names, name)
	}), nil
}

// logNames returns a different file name for each check that is safe on every
// file system.
func logNames(checks []check) []string {
	var names []string
	for _, c := range checks {
		base := strings.Map(func(r rune) rune {
			switch {
			case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', strings.ContainsRune("._-", r):
				return r
			}
			return '-'
		}, string(c.Name.text))
		if len(base) > 100 {
			base = base[:100]
		}
		if strings.HasPrefix(base, ".") {
			base = "-" + base[1:]
		}
		name := base + ".log"
		for n := 2; slices.ContainsFunc(names, func(other string) bool { return strings.EqualFold(name, other) }); n++ {
			name = fmt.Sprintf("%s-%d.log", base, n)
		}
		names = append(names, name)
	}
	return names
}

// record returns the check as run.json stores it. active is not nil while the
// check is running.
func (c checkResult) record(log string, active *activeCheck) checkRecord {
	rec := checkRecord{Name: string(c.check.Name.text), Log: log, Status: c.status(), Seconds: c.elapsed.Seconds()}
	for _, s := range c.steps {
		rec.Steps = append(rec.Steps, stepRecord{string(s.step.Name), s.status, s.elapsed.Seconds(), s.detail})
	}
	if active != nil {
		rec.Status = inProgress
		if active.job != nil {
			rec.Steps[active.next].Status = inProgress
		}
	}
	return rec
}

// runQueue is the runner. It runs everything in the queue and returns when the
// queue is empty, or at once if there is another runner.
func runQueue(s *store) error {
	quit := make(chan os.Signal, 2)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)

	var lock *os.File
	err := s.locked(func() (err error) {
		if lock, err = s.lockRunner(); err != nil || lock == nil {
			return err
		}
		return s.clearWanted()
	})
	if err != nil || lock == nil {
		return err
	}
	if err := s.recover(); err != nil {
		return err
	}
	for {
		select {
		case <-quit:
			if err := s.locked(s.clearWanted); err != nil {
				return err
			}
			return s.handOver(lock)
		default:
		}
		r, err := s.next(lock)
		if err != nil || r == nil {
			return err
		}
		stopped, err := s.execute(r, quit)
		if err != nil {
			return err
		}
		if stopped {
			return s.handOver(lock)
		}
	}
}

// recover cleans up after a runner that was killed. No step of its run may be
// left when the next run starts. There is no other runner meanwhile.
func (s *store) recover() error {
	runs, err := s.all()
	if err != nil {
		return err
	}
	for _, r := range runs {
		if r.State != running && len(r.Groups) == 0 {
			continue
		}
		// This can take a while, so do not hold the queue lock.
		if err := stopLeftovers(r.Groups); err != nil {
			return fmt.Errorf("cannot clean up after run %d: %w", r.ID, err)
		}
		r.Groups = nil
		err := s.locked(func() error {
			if r.State != running {
				return s.save(r)
			}
			r.Problems = append(r.Problems, "the runner was killed or the machine stopped before the run finished")
			return s.end(r, 128+int(syscall.SIGKILL))
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// handOver releases the runner lock after a signal. Runs that were in the queue
// before the signal stay there until the next ci command. But if a command has
// relied on this runner since, it starts another one.
func (s *store) handOver(lock *os.File) error {
	return s.locked(func() error {
		lock.Close()
		if _, err := os.Stat(s.wantedPath()); errors.Is(err, fs.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		return s.startRunner()
	})
}

// next marks the first queued run as running and returns it. If there is none,
// it releases the runner lock and returns nil. Both happen with the queue lock,
// so that ensureRunner cannot see a runner that takes no more runs.
func (s *store) next(lock *os.File) (first *runRecord, err error) {
	err = s.locked(func() error {
		runs, err := s.all()
		if err != nil {
			return err
		}
		i := slices.IndexFunc(runs, func(r *runRecord) bool { return r.State == queued })
		if i < 0 {
			return lock.Close()
		}
		first = runs[i]
		now := time.Now()
		first.State, first.Started = running, &now
		return s.save(first)
	})
	return first, err
}

// execute runs r and stores the result. It reports whether the runner itself
// received a signal. An error means that the state directory is unusable.
func (s *store) execute(r *runRecord, quit <-chan os.Signal) (stopped bool, err error) {
	// The run receives signals to the runner and requests to cancel it.
	signals := make(chan os.Signal, 2)
	ctx, stop := context.WithCancelCause(context.Background())
	defer stop(nil)
	send := func(sig syscall.Signal) {
		stop(stopSignal(sig))
		select {
		case signals <- sig:
		default:
		}
	}
	done, watcher := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(watcher)
		ticker := time.NewTicker(pollInterval)
		defer ticker.Stop()
		canceled := false
		for {
			select {
			case <-done:
				return
			case sig := <-quit:
				if !stopped {
					stopped = true
					if err := s.locked(s.clearWanted); err != nil {
						complain("%v", err)
					}
				}
				send(sig.(syscall.Signal))
			case <-ticker.C:
				if !canceled && s.canceled(r.ID) {
					canceled = true
					send(syscall.SIGTERM)
				}
			}
		}
	}()

	code, err := s.perform(ctx, r, signals)
	if err != nil {
		r.Problems = append(r.Problems, err.Error())
		code = exitFailed
	}
	// The runner has to exit if this fails. The next one tries again.
	leftoverErr := stopLeftovers(r.Groups)
	if leftoverErr == nil {
		r.Groups = nil
	} else {
		r.Problems = append(r.Problems, leftoverErr.Error())
	}
	close(done)
	<-watcher
	err = s.locked(func() error {
		// ci cancel said that it stops the run, even if this came too late to
		// stop a step.
		if s.canceled(r.ID) && code < 128 {
			code = 128 + int(syscall.SIGTERM)
		}
		return s.end(r, code)
	})
	return stopped, errors.Join(err, leftoverErr)
}

// stopSignal is the signal that stops a run, as the cause of a canceled context.
type stopSignal syscall.Signal

func (s stopSignal) Error() string {
	return "the run was canceled or interrupted"
}

// perform runs the checks of r and signs them off. It returns the exit code. An
// error means that the checks could not start.
func (s *store) perform(ctx context.Context, r *runRecord, signals <-chan os.Signal) (int, error) {
	var env []string
	data, err := os.ReadFile(filepath.Join(s.runDir(r.ID), envName))
	if err == nil {
		err = json.Unmarshal(data, &env)
	}
	if err != nil {
		return 0, fmt.Errorf("cannot read the environment of the run: %w", err)
	}
	// Runs never overlap, so each one can have the whole process environment.
	os.Clearenv()
	for _, entry := range env {
		name, value, _ := strings.Cut(entry, "=")
		os.Setenv(name, value)
	}

	// Store each group at once, in case the runner is killed.
	launched := func(g processGroup) {
		r.Groups = slices.DeleteFunc(r.Groups, func(g processGroup) bool { return !g.exists() })
		r.Groups = append(r.Groups, g)
		if err := s.save(r); err != nil {
			complain("cannot store the progress of run %d: %v", r.ID, err)
		}
	}
	tree, err := s.checkout(ctx, r.GitDir, r.Commit, launched)
	if sig, ok := context.Cause(ctx).(stopSignal); ok {
		return 128 + int(sig), nil
	}
	if err != nil {
		return 0, fmt.Errorf("cannot check out %.12s: %w", r.Commit, err)
	}
	conf, err := loadCommittedConfig(r.GitDir, r.Commit, r.Config)
	if err != nil {
		return 0, err
	}
	checks, err := selectChecks(conf.Checks, r.OnlyChecks, r.OnlySteps)
	if err != nil {
		return 0, err
	}
	run := newRunner(checks, conf.Groups, filepath.Join(tree, filepath.Dir(r.Config)))
	run.failFast = r.FailFast
	run.signals = signals
	for _, c := range r.Checks {
		run.logs = append(run.logs, filepath.Join(s.runDir(r.ID), c.Log))
	}
	var saveErr error
	run.launched = launched
	run.changed = func(active []*activeCheck) {
		// Forget groups early, because their IDs can be used again.
		r.Groups = slices.DeleteFunc(r.Groups, func(g processGroup) bool { return !g.exists() })
		for i := range r.Checks {
			var current *activeCheck
			if j := slices.IndexFunc(active, func(a *activeCheck) bool { return a.index == i }); j >= 0 {
				current = active[j]
			}
			r.Checks[i] = run.checks[i].record(r.Checks[i].Log, current)
		}
		saveErr = s.save(r)
	}
	run.run()
	r.Seconds = run.elapsed.Seconds()
	if saveErr != nil {
		complain("cannot store the progress of run %d: %v", r.ID, saveErr)
	}

	// Background processes of the steps could still change the working tree.
	if err := stopLeftovers(r.Groups); err != nil {
		return 0, err
	}
	r.Groups = nil

	if run.signal == 0 {
		run.signal = pending(signals)
	}
	if run.signal != 0 {
		return 128 + int(run.signal), nil
	}
	code := exitOK
	if !run.passed() {
		code = exitFailed
	}
	if r.Signoff == nil || *r.Signoff {
		signoffCode := s.signOff(ctx, r, run.report, tree)
		if signoffCode != exitOK {
			code = signoffCode
		}
	}
	return code, nil
}

// signOff sets a commit status for each check that passed, unless the check
// turns signoff off. It returns the exit code for the signoff alone.
func (s *store) signOff(ctx context.Context, r *runRecord, report report, tree string) int {
	required := r.Signoff != nil && *r.Signoff
	problem := func(format string, args ...any) {
		r.Problems = append(r.Problems, fmt.Sprintf(format, args...))
	}
	var ready []checkResult
	var notPassed, names []string
	for _, c := range report.checks {
		if !c.check.signsOff() {
			continue
		}
		name := strconv.Quote(string(c.check.Name.text))
		if c.status() == passed {
			ready = append(ready, c)
			names = append(names, name)
		} else {
			notPassed = append(notPassed, name)
		}
	}
	if len(notPassed) > 0 {
		problem("no signoff for %s: not every step passed", strings.Join(notPassed, ", "))
	}
	if len(ready) == 0 {
		return exitOK // The failed checks already make the run fail.
	}

	var err error
	if len(r.OnlySteps) > 0 {
		err = errors.New("--step selects only some of the steps")
	}
	if err == nil {
		err = checkUnchanged(tree, r.Commit)
	}
	if err == nil {
		err = checkPushed(ctx, tree, r.Commit)
	}
	if err == nil {
		err = s.startSigningOff(ctx, r)
	}
	// If the run was stopped, that is the reason, even if it made gh fail.
	if cause := context.Cause(ctx); cause != nil && !r.SigningOff {
		err = cause
	}
	if sig, ok := err.(stopSignal); ok {
		problem("no signoff for %s: %v", strings.Join(names, ", "), sig)
		return 128 + int(sig)
	}
	if err != nil {
		problem("no signoff for %s: %v", strings.Join(names, ", "), err)
		// An explicit request that was not met is an error. The default is not,
		// so that partial and work-in-progress runs stay usable.
		if required {
			return exitFailed
		}
		return exitOK
	}
	code := exitOK
	for i, c := range ready {
		name := "signoff/" + string(c.check.Name.text)
		description := fmt.Sprintf("%d/%d steps passed in %s",
			len(c.steps), len(c.steps), formatDuration(c.elapsed))
		if err := postSignoff(tree, r.Commit, name, description); err != nil {
			problem("signoff failed for %s: %v", names[i], err)
			code = exitFailed
			continue
		}
		r.SignedOff = append(r.SignedOff, name)
		if err := s.save(r); err != nil {
			complain("cannot store the signoff of run %d: %v", r.ID, err)
		}
	}
	return code
}

// startSigningOff marks the point after which the run cannot be canceled. A run
// is therefore either canceled or signed off, but never both.
func (s *store) startSigningOff(ctx context.Context, r *runRecord) error {
	return s.locked(func() error {
		if s.canceled(r.ID) {
			return stopSignal(syscall.SIGTERM)
		}
		if err := context.Cause(ctx); err != nil {
			return err
		}
		r.SigningOff = true
		if err := s.save(r); err != nil {
			r.SigningOff = false
			return err
		}
		return nil
	})
}
