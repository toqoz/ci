package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// stopGrace is how long a step may take to exit before it is killed.
const stopGrace = 5 * time.Second

type status string

const (
	passed      status = "passed"
	failed      status = "failed"
	timedOut    status = "timeout"
	interrupted status = "interrupted"
	notRun      status = "not run"
	// inProgress appears only in the record of a run that has not finished.
	inProgress status = "running"
)

type result struct {
	step    step
	status  status
	elapsed time.Duration
	detail  string
	// notStarted is true if the step failed because it could not start.
	notStarted bool
}

func (r result) outcome() string {
	if r.detail == "" {
		return string(r.status)
	}
	return fmt.Sprintf("%s (%s)", r.status, r.detail)
}

// checkResult has a result for every selected step of a check, in config order.
type checkResult struct {
	check check
	// slots has the slots that the check has taken. It is empty until it starts.
	slots   []takenSlot
	steps   []result
	elapsed time.Duration
}

// status sums up the steps. A check fails as soon as one of its steps does.
func (c checkResult) status() status {
	count := map[status]int{}
	for _, s := range c.steps {
		count[s.status]++
	}
	switch {
	case count[failed]+count[timedOut] > 0:
		return failed
	case count[passed] == len(c.steps):
		return passed
	case count[notRun] == len(c.steps):
		return notRun
	}
	return interrupted
}

type report struct {
	// checks has a result for every selected check, in config order.
	checks  []checkResult
	elapsed time.Duration
	// signal is the signal that stopped the run, or 0.
	signal syscall.Signal
}

func (r report) countPassed() int {
	n := 0
	for _, c := range r.checks {
		if c.status() == passed {
			n++
		}
	}
	return n
}

func (r report) passed() bool {
	return r.countPassed() == len(r.checks)
}

func formatDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%.2fs", d.Seconds())
	}
	seconds := int(d.Seconds())
	return fmt.Sprintf("%dm%02ds", seconds/60, seconds%60)
}

// runner runs checks and collects the results.
type runner struct {
	dir      string
	env      []string
	launcher launcher
	pools    map[text]pool
	failFast bool
	signals  <-chan os.Signal
	// logs has the path of the log file of each check.
	logs []string
	// store stores a process group before a step starts in it.
	store func(processGroup) error
	// changed is called after a step or a check has started or finished.
	changed func(active []*activeCheck)
	// abort is closed when --fail-fast stops the run.
	abort   chan struct{}
	aborted bool
	// report has every check and step from the start.
	report
}

func newRunner(checks []check, pools map[text]pool, dir string, env []string) *runner {
	r := &runner{dir: dir, env: env, pools: pools, abort: make(chan struct{})}
	for _, c := range checks {
		steps := make([]result, len(c.Steps))
		for i, s := range c.Steps {
			steps[i] = result{step: s, status: notRun}
		}
		r.checks = append(r.checks, checkResult{check: c, steps: steps})
	}
	return r
}

// stopping reports whether no more steps may start.
func (r *runner) stopping() bool {
	return r.signal != 0 || r.aborted
}

// fail records that a step failed. With --fail-fast, it stops the running steps
// and keeps others from starting.
func (r *runner) fail() {
	// If a signal is already stopping the steps, leave them their grace period.
	if r.failFast && !r.stopping() {
		r.aborted = true
		close(r.abort)
	}
}

// header returns the line before the output of step i.
func (c *checkResult) header(i int) string {
	return fmt.Sprintf("==> [%d/%d] %s\n", i+1, len(c.steps), c.steps[i].step.Name)
}

// footer returns the line after the output of step i.
func (c *checkResult) footer(i int) string {
	res := c.steps[i]
	return fmt.Sprintf("<== %s in %s\n\n", res.outcome(), formatDuration(res.elapsed))
}

// pending returns a signal that is already in the channel, or 0.
func pending(signals <-chan os.Signal) syscall.Signal {
	select {
	case sig := <-signals:
		return sig.(syscall.Signal)
	default:
		return 0
	}
}

// process is a step that has started.
type process struct {
	step    step
	started time.Time
	cmd     *exec.Cmd
	exited  chan struct{}
	group   processGroup
	// err is the reason why the step could not start.
	err error
}

// startStep starts a step. If that fails, wait returns the failure.
func startStep(s step, dir string, env []string, launcher launcher, output *os.File, store func(processGroup) error) *process {
	p := &process{step: s, started: time.Now(), exited: make(chan struct{})}
	if p.cmd, p.err = newCommand(s, dir, env); p.err != nil {
		return p
	}
	// This is a file, so Wait does not wait for background processes that keep
	// it open. Using it for both keeps the writes in order.
	p.cmd.Stdout = output
	p.cmd.Stderr = output
	if p.group, p.err = startGroup(store); p.err != nil {
		return p
	}
	// A timeout can stop everything in the group. The daemon has no terminal, so
	// stdin stays empty, and it forwards the signals it receives.
	p.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: p.group.ID}
	if p.err = launcher.start(p.cmd); p.err != nil {
		p.group.release()
		return p
	}
	go func() {
		p.cmd.Wait() // The outcome is in cmd.ProcessState.
		close(p.exited)
	}()
	return p
}

func newCommand(s step, dir string, env []string) (*exec.Cmd, error) {
	argv := s.Run.argv()
	cwd, err := filepath.EvalSymlinks(joinPath(dir, string(s.Cwd)))
	if err != nil {
		return nil, err
	}
	searchPath, ok := s.Env["PATH"]
	if !ok {
		searchPath = text(getenv(env, "PATH"))
	}
	program, err := findProgram(argv[0], string(searchPath), cwd)
	if err != nil {
		return nil, err
	}
	cmd := &exec.Cmd{Path: program, Args: argv, Dir: cwd}
	cmd.Env = append(slices.Clip(env), "PWD="+cwd)
	for key, value := range s.Env {
		cmd.Env = append(cmd.Env, string(key+"="+value))
	}
	return cmd, nil
}

// wait waits until the step exits, reaches its timeout, or has to stop because
// of a signal or abort. It calls onTimeout before it stops a step that reached
// its timeout. It also returns the signal that arrived meanwhile, or 0.
func (p *process) wait(signals <-chan os.Signal, abort <-chan struct{}, onTimeout func()) (result, syscall.Signal) {
	finish := func(st status, detail string) result {
		return result{step: p.step, status: st, elapsed: time.Since(p.started), detail: detail}
	}
	if p.err != nil {
		res := finish(failed, p.err.Error())
		res.notStarted = true
		return res, 0
	}

	var expired <-chan time.Time
	if limit := p.step.Timeout.limit; limit > 0 {
		expired = time.After(limit)
	}
	select {
	case <-p.exited:
		if p.cmd.ProcessState.Success() {
			return finish(passed, ""), 0
		}
		return finish(failed, describeExit(p.cmd.ProcessState)), 0
	case <-expired:
		onTimeout()
		sig := p.stop(syscall.SIGTERM, signals)
		return finish(timedOut, "after "+p.step.Timeout.label), sig
	case <-abort:
		sig := p.stop(syscall.SIGTERM, signals)
		return finish(interrupted, ""), sig
	case sig := <-signals:
		p.stop(sig.(syscall.Signal), signals)
		return finish(interrupted, ""), sig.(syscall.Signal)
	}
}

// findProgram looks for name in searchPath, the PATH that the step receives.
// exec.Command would use the PATH of the daemon instead. Relative entries start
// at cwd.
func findProgram(name, searchPath, cwd string) (string, error) {
	if strings.Contains(name, "/") {
		return name, nil
	}
	for _, dir := range filepath.SplitList(searchPath) {
		if program, err := exec.LookPath(joinPath(cwd, dir) + "/" + name); err == nil {
			return program, nil
		}
	}
	return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
}

// stop sends sig to the process group of the step and waits until only the guard
// is left. It kills what is left after stopGrace, or as soon as the daemon
// receives another signal, which it returns.
func (p *process) stop(sig syscall.Signal, signals <-chan os.Signal) syscall.Signal {
	var second syscall.Signal
	p.group.signal(sig)
	grace := time.After(stopGrace)
	poll := time.NewTicker(20 * time.Millisecond)
	defer poll.Stop()

	leader := p.exited
	for {
		if state, err := p.group.inspect(); err == nil && (state == groupGone || state == groupIdle) {
			break
		}
		select {
		case <-leader:
			leader = nil
			if sig != syscall.SIGTERM {
				// Shells start background jobs with SIGINT ignored.
				p.group.signal(syscall.SIGTERM)
			}
			continue
		case <-poll.C:
			continue
		case s := <-signals:
			second = s.(syscall.Signal)
		case <-grace:
		}
		p.group.signal(syscall.SIGKILL)
		p.cmd.Process.Kill() // In case the guard is gone.
		break
	}
	<-p.exited
	return second
}

func describeExit(state *os.ProcessState) string {
	if ws, ok := state.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return "signal: " + ws.Signal().String()
	}
	return fmt.Sprintf("exit %d", state.ExitCode())
}
