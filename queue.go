package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// pollInterval is the time between two looks at the files of a run.
const pollInterval = 100 * time.Millisecond

// newRun returns a run for HEAD of the repository that contains the config. An
// error means that there is nothing that could be queued.
func newRun(opts options) (*runRecord, error) {
	t := clientTools()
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
		Key:        rand.Text(),
		OnlyChecks: opts.checks,
		OnlySteps:  opts.steps,
		FailFast:   opts.failFast,
		Signoff:    opts.signoff,
		State:      queued,
		QueuedAt:   time.Now(),
	}
	if r.Repo, err = t.text(dir, "git", "rev-parse", "--show-toplevel"); err != nil {
		return nil, fmt.Errorf("cannot find the repository of %s: %w", path, err)
	}
	// A symlink must not lead to another repository. If it is not committed, ci
	// would otherwise look for changes only in the other one.
	for _, link := range links {
		root, err := t.text(filepath.Dir(link), "git", "rev-parse", "--show-toplevel")
		if err == nil && root != r.Repo {
			return nil, fmt.Errorf("%s is a symlink to another repository, %s", link, r.Repo)
		}
	}
	if r.GitDir, err = t.commonGitDir(dir); err != nil {
		return nil, err
	}
	if r.Commit, err = t.text(dir, "git", "rev-parse", "--verify", "--quiet", "HEAD^{commit}"); err != nil {
		return nil, fmt.Errorf("%s has no commit to run", r.Repo)
	}
	if dirty, err := t.isDirty(r.Repo); err != nil {
		return nil, err
	} else if dirty {
		return nil, errors.New("the working tree has uncommitted or untracked changes, but ci runs the commit; commit, stash, or ignore them first")
	}
	// The working tree is clean, so its symlinks are those of the commit.
	prefix, err := t.text(dir, "git", "rev-parse", "--show-prefix")
	if err != nil {
		return nil, err
	}
	r.Config = prefix + filepath.Base(path)
	conf, err := t.loadCommittedConfig(r.GitDir, r.Commit, r.Config)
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
	for i, c := range newRunner(checks, nil, "", nil).checks {
		r.Checks = append(r.Checks, c.record(logs[i], nil))
	}
	if r.Settings, err = ownSettings(); err != nil {
		return nil, err
	}
	return r, nil
}

// runEnvironment returns the environment for a run that is queued now. It leaves
// out the variables that bind git to a repository. A git hook that runs ci
// exports them, and they would lead away from the managed working tree.
func runEnvironment() ([]string, error) {
	local, err := clientTools().text(".", "git", "rev-parse", "--local-env-vars")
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
	for _, s := range c.slots {
		if rec.Slots == nil {
			rec.Slots = map[string]string{}
		}
		rec.Slots[string(s.pool)] = s.value
	}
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

// recover ends the run of a daemon that was killed, and stops everything that the
// daemon had started for it. If its checks had finished and the daemon had begun
// to set statuses, recover sets the others, and the run ends normally.
func (s *store) recover() error {
	runs, err := s.all()
	if err != nil {
		return err
	}
	for _, r := range runs {
		if r.State != running {
			continue
		}
		r.stopGroups()
		if r.Plan != nil {
			code := s.resumeSignoff(r)
			r.stopGroups() // gh can have left processes.
			if err := s.locked(func() error { return s.end(r, code) }); err != nil {
				return err
			}
			continue
		}
		r.Problems = append(r.Problems, "the daemon was killed or the machine stopped before the run finished")
		err := s.locked(func() error {
			if s.canceled(r.ID) {
				return s.end(r, 128+int(syscall.SIGTERM))
			}
			return s.end(r, 128+int(syscall.SIGKILL))
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// stopGroups stops what the run has left. If that is not possible, the record
// keeps the groups. This can take a while, so do not hold the lock.
func (r *runRecord) stopGroups() {
	if err := stopLeftovers(r.Groups); err != nil {
		r.Groups = withoutGone(r.Groups)
		r.Problems = append(r.Problems, err.Error())
		return
	}
	r.Groups = nil
}

// checkLeftovers returns an error if processes of a finished run may be left.
func (s *store) checkLeftovers() error {
	runs, err := s.all()
	if err != nil {
		return err
	}
	for _, r := range runs {
		if r.State != finished || len(r.Groups) == 0 {
			continue
		}
		if err := stopLeftovers(r.Groups); err != nil {
			return fmt.Errorf("cannot start after run %d: %w", r.ID, err)
		}
		r.Groups = nil
		if err := s.save(r); err != nil {
			return err
		}
	}
	return nil
}

// execute runs r and stores the result. It reports whether the daemon itself
// received a signal. An error means that the state directory is unusable.
func (s *store) execute(r *runRecord, quit <-chan os.Signal) (stopped bool, err error) {
	// The run receives signals to the daemon and requests to cancel it.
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
				stopped = true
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
	var sig stopSignal
	if errors.As(err, &sig) {
		code = 128 + int(sig) // The signal made a program such as git fail.
	} else if err != nil {
		r.Problems = append(r.Problems, err.Error())
		code = exitFailed
	}
	r.stopGroups()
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
	return stopped, err
}

// stopSignal is the signal that stops a run, as the cause of a canceled context.
type stopSignal syscall.Signal

func (s stopSignal) Error() string {
	return "the run was canceled or interrupted"
}

// runTools returns the tools for the programs of a run, which have the environment
// and the settings of the shell that queued it. problems has a message for each
// setting that this daemon cannot apply.
func (s *store) runTools(ctx context.Context, r *runRecord) (t tools, problems []string, err error) {
	t.ctx = ctx
	t.store = func(g processGroup) error {
		r.Groups = append(withoutGone(r.Groups), g)
		return s.saveProgress(r)
	}
	data, err := os.ReadFile(filepath.Join(s.runDir(r.ID), envName))
	if err == nil {
		err = json.Unmarshal(data, &t.env)
	}
	if err != nil {
		return t, nil, fmt.Errorf("cannot read the environment of the run: %w", err)
	}
	if r.Settings != nil {
		t.launcher.program = s.launcher
		if t.launcher.settings, problems, err = r.Settings.fit(); err != nil {
			return t, nil, err
		}
	}
	return t, problems, nil
}

// perform runs the checks of r and signs them off. It returns the exit code. An
// error means that the checks could not start.
func (s *store) perform(ctx context.Context, r *runRecord, signals <-chan os.Signal) (int, error) {
	if err := s.checkLeftovers(); err != nil {
		return 0, err
	}
	t, problems, err := s.runTools(ctx, r)
	if err != nil {
		return 0, err
	}
	r.Problems = append(r.Problems, problems...)
	tree, err := s.checkout(t, r.GitDir, r.Commit)
	if err != nil {
		return 0, fmt.Errorf("cannot check out %.12s: %w", r.Commit, err)
	}
	conf, err := t.loadCommittedConfig(r.GitDir, r.Commit, r.Config)
	if err != nil {
		return 0, err
	}
	checks, err := selectChecks(conf.Checks, r.OnlyChecks, r.OnlySteps)
	if err != nil {
		return 0, err
	}
	run := newRunner(checks, conf.Pools, filepath.Join(tree, filepath.Dir(r.Config)), t.env)
	run.launcher = t.launcher
	run.failFast = r.FailFast
	run.signals = signals
	for _, c := range r.Checks {
		run.logs = append(run.logs, filepath.Join(s.runDir(r.ID), c.Log))
	}
	var saveErr error
	run.store = t.store
	run.changed = func(active []*activeCheck) {
		r.Groups = withoutGone(r.Groups)
		for i := range r.Checks {
			var current *activeCheck
			if j := slices.IndexFunc(active, func(a *activeCheck) bool { return a.index == i }); j >= 0 {
				current = active[j]
			}
			r.Checks[i] = run.checks[i].record(r.Checks[i].Log, current)
		}
		saveErr = s.saveProgress(r)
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
		code = s.signOff(t, r, run.report, tree, code)
	}
	return code, nil
}

// signOff sets a commit status for each check that passed or failed, unless the
// check turns signoff off. code is the exit code of the checks. It returns that of
// the run.
func (s *store) signOff(t tools, r *runRecord, report report, tree string, code int) int {
	// skip removes checks and gives the reason. An explicit request that was not
	// met is an error. The default is not, so that partial and work-in-progress
	// runs stay usable. A check that failed makes the run fail in any case.
	required := r.Signoff != nil && *r.Signoff
	skip := func(checks []checkResult, which func(checkResult) bool, reason error) []checkResult {
		var names []string
		checks = slices.DeleteFunc(checks, func(c checkResult) bool {
			if !which(c) {
				return false
			}
			names = append(names, strconv.Quote(string(c.check.Name.text)))
			if required && c.status() == passed {
				code = exitFailed
			}
			return true
		})
		if len(names) > 0 {
			r.Problems = append(r.Problems, fmt.Sprintf("no signoff for %s: %v", strings.Join(names, ", "), reason))
		}
		return checks
	}
	all := func(checkResult) bool { return true }
	hasPassed := func(c checkResult) bool { return c.status() == passed }

	checks := slices.DeleteFunc(slices.Clone(report.checks), func(c checkResult) bool { return !c.check.signsOff() })
	// With --fail-fast, a failure stops the other checks.
	checks = skip(checks, func(c checkResult) bool { return !hasPassed(c) && c.status() != failed }, errors.New("the check did not finish"))
	if len(r.OnlySteps) > 0 {
		skip(checks, all, errors.New("--step selects only some of the steps"))
		return code
	}
	var changed error
	if slices.ContainsFunc(checks, hasPassed) {
		changed = t.checkUnchanged(tree, r.Commit)
	}
	if changed != nil && context.Cause(t.ctx) == nil {
		// The checks may have passed only because of the change. A failure stays
		// a failure.
		checks = skip(checks, hasPassed, changed)
	}
	if len(checks) == 0 {
		return code
	}

	repo, err := t.githubRepository(tree)
	if err == nil {
		err = t.checkPushed(tree, repo, r.Commit)
	}
	if err == nil {
		plan := &signoffPlan{ExitCode: code}
		for _, c := range checks {
			status := commitStatus{Repo: repo, Context: "signoff/" + string(c.check.Name.text), State: "success", Description: c.description()}
			if !hasPassed(c) {
				status.State = "failure"
			}
			plan.Pending = append(plan.Pending, status)
		}
		err = s.startSigningOff(t.ctx, r, plan)
	}
	// If the run was stopped, that is the reason, even if it made gh fail.
	if cause := context.Cause(t.ctx); cause != nil && r.Plan == nil {
		err = cause
	}
	if err != nil {
		skip(checks, all, err)
		if sig, ok := err.(stopSignal); ok {
			return 128 + int(sig)
		}
		return code
	}
	return s.carryOut(t, r, tree)
}

// carryOut sets the statuses of the plan that are still pending, and returns the
// exit code of the run. It stores each step. If the daemon is killed between a
// request and the next save, the same status is set twice, which does no harm.
func (s *store) carryOut(t tools, r *runRecord, tree string) int {
	plan := r.Plan
	for len(plan.Pending) > 0 {
		status := plan.Pending[0]
		if err := t.postStatus(tree, r.Commit, status); err != nil {
			r.Problems = append(r.Problems, fmt.Sprintf("signoff failed for %q: %v", strings.TrimPrefix(status.Context, "signoff/"), err))
			plan.ExitCode = exitFailed
		} else {
			r.Statuses = append(r.Statuses, status)
		}
		plan.Pending = plan.Pending[1:]
		if err := s.save(r); err != nil {
			complain("cannot store the signoff of run %d: %v", r.ID, err)
		}
	}
	return plan.ExitCode
}

// dropSuperseded removes the pending statuses for which a later run has a result
// that is already set or about to be set. Otherwise, a signoff that resumes late
// would replace it with an older one. A later run that is still in the queue does
// not count: it sets its statuses afterwards, or none at all if it is canceled.
func (s *store) dropSuperseded(r *runRecord) error {
	runs, err := s.all()
	if err != nil {
		return err
	}
	r.Plan.Pending = slices.DeleteFunc(r.Plan.Pending, func(pending commitStatus) bool {
		for _, later := range slices.Backward(runs) {
			if later.ID <= r.ID || later.Commit != r.Commit {
				continue
			}
			statuses := slices.Clone(later.Statuses)
			if later.Plan != nil {
				statuses = append(statuses, later.Plan.Pending...)
			}
			if slices.ContainsFunc(statuses, pending.sameTarget) {
				r.Problems = append(r.Problems, fmt.Sprintf("no signoff for %q: run %d has a newer result",
					strings.TrimPrefix(pending.Context, "signoff/"), later.ID))
				return true
			}
		}
		return false
	})
	return nil
}

// resumeSignoff carries out the rest of a plan that another daemon has started.
func (s *store) resumeSignoff(r *runRecord) int {
	if err := s.dropSuperseded(r); err != nil {
		r.Problems = append(r.Problems, fmt.Sprintf("cannot finish the signoff: %v", err))
		return exitFailed
	}
	if len(r.Plan.Pending) == 0 {
		return r.Plan.ExitCode // The environment may be deleted already.
	}
	t, _, err := s.runTools(context.Background(), r)
	if err != nil {
		r.Problems = append(r.Problems, fmt.Sprintf("cannot finish the signoff: %v", err))
		return exitFailed
	}
	// The plan names the repository, so gh does not need the working tree.
	tree := s.worktreePath(r.GitDir)
	if _, err := os.Stat(tree); err != nil {
		tree = s.dir
	}
	return s.carryOut(t, r, tree)
}

// maxDescription is the number of characters that GitHub allows.
const maxDescription = 140

// description sums up a check that has finished. It is public, so it does not
// contain error messages, which can have paths of this machine.
func (c checkResult) description() string {
	if c.status() == passed {
		return fmt.Sprintf("%d/%d steps passed in %s", len(c.steps), len(c.steps), formatDuration(c.elapsed))
	}
	var failures []string
	for _, s := range c.steps {
		if s.status != failed && s.status != timedOut {
			continue
		}
		reason := s.detail
		if s.notStarted {
			reason = "could not start"
		} else if s.status == timedOut {
			reason = "timeout " + reason
		}
		name := strings.Join(strings.Fields(string(s.step.Name)), " ")
		failures = append(failures, fmt.Sprintf("%s (%s)", name, reason))
	}
	text := []rune(fmt.Sprintf("%d/%d steps failed: %s", len(failures), len(c.steps), strings.Join(failures, ", ")))
	if len(text) > maxDescription {
		text = append(text[:maxDescription-1], '…')
	}
	return string(text)
}

// startSigningOff stores the plan. From then on, the run cannot be canceled, and
// another daemon finishes the signoff if this one is killed. A run is therefore
// either interrupted or gets its statuses, but never both.
func (s *store) startSigningOff(ctx context.Context, r *runRecord, plan *signoffPlan) error {
	return s.locked(func() error {
		if s.canceled(r.ID) {
			return stopSignal(syscall.SIGTERM)
		}
		if err := context.Cause(ctx); err != nil {
			return err
		}
		r.Plan = plan
		if err := s.save(r); err != nil {
			r.Plan = nil
			return err
		}
		return nil
	})
}
