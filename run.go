package main

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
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
)

type result struct {
	step    step
	status  status
	elapsed time.Duration
	detail  string
}

func (r result) outcome() string {
	if r.detail == "" {
		return string(r.status)
	}
	return fmt.Sprintf("%s (%s)", r.status, r.detail)
}

type report struct {
	results []result
	elapsed time.Duration
	// signal is the signal that stopped the run, or 0.
	signal syscall.Signal
	// writeErr is the error that kept ci from writing to stdout, or nil.
	writeErr error
}

func (r report) count(s status) int {
	n := 0
	for _, result := range r.results {
		if result.status == s {
			n++
		}
	}
	return n
}

func (r report) passed() bool {
	return r.count(passed) == len(r.results)
}

func (r report) print() error {
	out := &stdout{}
	fmt.Fprintln(out, "Summary")
	width := 0
	for _, result := range r.results {
		width = max(width, len([]rune(result.step.Name)))
	}
	var failures []string
	for _, result := range r.results {
		elapsed := "-"
		if result.status != notRun {
			elapsed = formatDuration(result.elapsed)
		}
		line := fmt.Sprintf("  %-11s  %-*s  %8s  %s",
			result.status, width, result.step.Name, elapsed, result.detail)
		fmt.Fprintln(out, strings.TrimRight(line, " "))
		if result.status == failed || result.status == timedOut {
			failures = append(failures, string(result.step.Name))
		}
	}
	if len(failures) > 0 {
		fmt.Fprintln(out, "Failed:", strings.Join(failures, ", "))
	}
	fmt.Fprintf(out, "%d/%d passed in %s\n", r.count(passed), len(r.results), formatDuration(r.elapsed))
	return out.err
}

// stdout writes to os.Stdout until a write fails. It keeps the error.
type stdout struct {
	err error
}

func (s *stdout) Write(data []byte) (int, error) {
	if s.err != nil {
		return 0, s.err
	}
	n, err := os.Stdout.Write(data)
	s.err = err
	return n, err
}

func formatDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%.2fs", d.Seconds())
	}
	seconds := int(d.Seconds())
	return fmt.Sprintf("%dm%02ds", seconds/60, seconds%60)
}

// runner runs groups of steps and collects the results.
type runner struct {
	dir      string
	failFast bool
	signals  chan os.Signal
	// check runs before and after each step or parallel group.
	check func()
	// abort is closed when --fail-fast or a failed write stops the run.
	abort   chan struct{}
	aborted bool
	// report has a result for every step from the start, in config order.
	report
}

// runGroups runs the groups in order. It calls check before and after each step
// or parallel group, while no step is running.
func runGroups(groups []group, dir string, failFast bool, check func()) report {
	r := &runner{dir: dir, failFast: failFast, check: check, signals: make(chan os.Signal, 2), abort: make(chan struct{})}
	for _, sig := range []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
		// Leave signals alone that the caller ignores, as nohup does.
		if !signal.Ignored(sig) {
			signal.Notify(r.signals, sig)
		}
	}
	// Without this, a write to a closed pipe ends ci and leaves the steps
	// running. The write returns an error instead. Do not ignore the signal,
	// because the steps would inherit that.
	brokenPipe := make(chan os.Signal, 1)
	signal.Notify(brokenPipe, syscall.SIGPIPE)
	defer signal.Stop(brokenPipe)

	for _, g := range groups {
		for _, s := range g.Steps {
			r.results = append(r.results, result{step: s, status: notRun})
		}
	}

	started := time.Now()
	first := 0
	for _, g := range groups {
		end := first + len(g.Steps)
		if g.limit() > 1 {
			r.runParallel(first, end, g.limit())
		} else {
			r.runSequential(first, end)
		}
		first = end
	}
	r.elapsed = time.Since(started)

	// After Stop returns, signals have their default effect again. One that
	// arrived just after the last step is still in the channel.
	signal.Stop(r.signals)
	if sig := pending(r.signals); sig != 0 {
		r.signal = sig
	}
	return r.report
}

// stopping reports whether no more steps may start.
func (r *runner) stopping() bool {
	return r.signal != 0 || r.aborted
}

// fail records that a step failed. With --fail-fast, it stops the others.
func (r *runner) fail() {
	if r.failFast {
		r.stop()
	}
}

// failWrite records that ci cannot write to stdout and stops the run.
func (r *runner) failWrite(err error) {
	r.writeErr = err
	r.stop()
}

// stop stops the running steps and keeps others from starting.
func (r *runner) stop() {
	// If a signal is already stopping the steps, leave them their grace period.
	if !r.stopping() {
		r.aborted = true
		close(r.abort)
	}
}

func (r *runner) title(i int) string {
	return fmt.Sprintf("[%d/%d] %s", i+1, len(r.results), r.results[i].step.Name)
}

func (r *runner) header(i int) string {
	return fmt.Sprintf("==> %s\n", r.title(i))
}

func (r *runner) footer(i int) string {
	res := r.results[i]
	return fmt.Sprintf("<== %s in %s\n\n", res.outcome(), formatDuration(res.elapsed))
}

// runSequential runs the steps from first up to end one after another. Their
// output goes directly to the output of ci.
func (r *runner) runSequential(first, end int) {
	for i := first; i < end; i++ {
		// A signal may have arrived while no step was running.
		if r.signal == 0 {
			r.signal = pending(r.signals)
		}
		if r.stopping() {
			return
		}
		if _, err := fmt.Print(r.header(i)); err != nil {
			r.failWrite(err)
			return
		}
		// Printing can take any amount of time, so check on both sides of it.
		r.check()
		p := startStep(r.results[i].step, r.dir, os.Stdout, os.Stderr)
		r.results[i], r.signal = p.wait(r.signals, nil, func() {})
		r.check()
		if r.results[i].status != passed {
			r.fail()
		}
		if _, err := fmt.Print(r.footer(i)); err != nil {
			r.failWrite(err)
		}
	}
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
	// err is the reason why the step could not start.
	err error
}

// startStep starts a step. If that fails, wait returns the failure.
func startStep(s step, dir string, stdout, stderr *os.File) *process {
	p := &process{step: s, started: time.Now(), exited: make(chan struct{})}
	if p.cmd, p.err = newCommand(s, dir); p.err != nil {
		return p
	}
	// These are files, so Wait does not wait for background processes that
	// keep them open.
	p.cmd.Stdout = stdout
	p.cmd.Stderr = stderr
	if p.err = p.cmd.Start(); p.err != nil {
		return p
	}
	go func() {
		p.cmd.Wait() // The outcome is in cmd.ProcessState.
		close(p.exited)
	}()
	return p
}

func newCommand(s step, dir string) (*exec.Cmd, error) {
	argv := s.Run.argv()
	cwd, err := filepath.EvalSymlinks(joinPath(dir, string(s.Cwd)))
	if err != nil {
		return nil, err
	}
	searchPath, ok := s.Env["PATH"]
	if !ok {
		searchPath = text(os.Getenv("PATH"))
	}
	program, err := findProgram(argv[0], string(searchPath), cwd)
	if err != nil {
		return nil, err
	}
	cmd := &exec.Cmd{Path: program, Args: argv, Dir: cwd}
	cmd.Env = cmd.Environ()
	for key, value := range s.Env {
		cmd.Env = append(cmd.Env, string(key+"="+value))
	}
	// Each step gets its own session so that a timeout can stop everything
	// it started. The session has no terminal, so stdin stays empty, and ci
	// forwards the signals it receives.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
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
		return finish(failed, p.err.Error()), 0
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
		sig := stopGroup(p.cmd.Process.Pid, syscall.SIGTERM, p.exited, signals)
		return finish(timedOut, "after "+p.step.Timeout.label), sig
	case <-abort:
		sig := stopGroup(p.cmd.Process.Pid, syscall.SIGTERM, p.exited, signals)
		return finish(interrupted, ""), sig
	case sig := <-signals:
		stopGroup(p.cmd.Process.Pid, sig.(syscall.Signal), p.exited, signals)
		return finish(interrupted, ""), sig.(syscall.Signal)
	}
}

// findProgram looks for name in searchPath, the PATH that the step receives.
// exec.Command would use the PATH of ci instead. Relative entries start at cwd.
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

// stopGroup sends sig to a process group and waits for all of it to exit.
// It kills what is left after stopGrace, or as soon as ci receives another
// signal, which it returns.
func stopGroup(pgid int, sig syscall.Signal, exited <-chan struct{}, signals <-chan os.Signal) syscall.Signal {
	var second syscall.Signal
	syscall.Kill(-pgid, sig)
	grace := time.After(stopGrace)
	poll := time.NewTicker(20 * time.Millisecond)
	defer poll.Stop()

	leader := exited
	// Kill fails once the group is empty. On macOS it also fails when only
	// zombies are left.
	for syscall.Kill(-pgid, 0) == nil {
		select {
		case <-leader:
			leader = nil
			if sig != syscall.SIGTERM {
				// Shells start background jobs with SIGINT ignored.
				syscall.Kill(-pgid, syscall.SIGTERM)
			}
			continue
		case <-poll.C:
			continue
		case s := <-signals:
			second = s.(syscall.Signal)
		case <-grace:
		}
		syscall.Kill(-pgid, syscall.SIGKILL)
		break
	}
	<-exited
	return second
}

func describeExit(state *os.ProcessState) string {
	if ws, ok := state.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return "signal: " + ws.Signal().String()
	}
	return fmt.Sprintf("exit %d", state.ExitCode())
}
