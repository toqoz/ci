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

func (r report) print() {
	fmt.Println("Summary")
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
		fmt.Println(strings.TrimRight(line, " "))
		if result.status == failed || result.status == timedOut {
			failures = append(failures, result.step.Name)
		}
	}
	if len(failures) > 0 {
		fmt.Println("Failed:", strings.Join(failures, ", "))
	}
	fmt.Printf("%d/%d passed in %s\n", r.count(passed), len(r.results), formatDuration(r.elapsed))
}

func formatDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%.2fs", d.Seconds())
	}
	seconds := int(d.Seconds())
	return fmt.Sprintf("%dm%02ds", seconds/60, seconds%60)
}

// runSteps runs the steps in order and calls afterStep after each one.
func runSteps(steps []step, dir string, failFast bool, afterStep func()) report {
	signals := make(chan os.Signal, 2)
	for _, sig := range []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
		// Leave signals alone that the caller ignores, as nohup does.
		if !signal.Ignored(sig) {
			signal.Notify(signals, sig)
		}
	}

	started := time.Now()
	var r report
	for i, s := range steps {
		// A signal may have arrived while no step was running.
		if r.signal = pending(signals); r.signal != 0 {
			break
		}
		fmt.Printf("==> [%d/%d] %s\n", i+1, len(steps), s.Name)
		var res result
		res, r.signal = runStep(s, dir, signals)
		r.results = append(r.results, res)
		fmt.Printf("<== %s in %s\n\n", res.outcome(), formatDuration(res.elapsed))
		afterStep()
		if r.signal != 0 || (failFast && res.status != passed) {
			break
		}
	}
	for _, s := range steps[len(r.results):] {
		r.results = append(r.results, result{step: s, status: notRun})
	}
	r.elapsed = time.Since(started)

	// After Stop returns, signals have their default effect again. One that
	// arrived just after the last step is still in the channel.
	signal.Stop(signals)
	if sig := pending(signals); sig != 0 {
		r.signal = sig
	}
	return r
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

// runStep runs one step. It also returns the signal that interrupted ci
// meanwhile, or 0.
func runStep(s step, dir string, signals <-chan os.Signal) (result, syscall.Signal) {
	started := time.Now()
	finish := func(st status, detail string) result {
		return result{step: s, status: st, elapsed: time.Since(started), detail: detail}
	}

	argv := s.Run.argv()
	cwd := s.Cwd
	if !filepath.IsAbs(cwd) {
		cwd = filepath.Join(dir, cwd)
	}
	searchPath, ok := s.Env["PATH"]
	if !ok {
		searchPath = os.Getenv("PATH")
	}
	program, err := findProgram(argv[0], searchPath, cwd)
	if err != nil {
		return finish(failed, err.Error()), 0
	}
	cmd := &exec.Cmd{Path: program, Args: argv, Dir: cwd}
	cmd.Env = cmd.Environ()
	for key, value := range s.Env {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	// Each step gets its own session so that a timeout can stop everything
	// it started. The session has no terminal, so stdin stays empty, and ci
	// forwards the signals it receives.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	if err := cmd.Start(); err != nil {
		return finish(failed, err.Error()), 0
	}
	exited := make(chan struct{})
	go func() {
		cmd.Wait() // The outcome is in cmd.ProcessState.
		close(exited)
	}()

	var timeout <-chan time.Time
	if limit := s.timeout(); limit > 0 {
		timeout = time.After(limit)
	}
	select {
	case <-exited:
		if cmd.ProcessState.Success() {
			return finish(passed, ""), 0
		}
		return finish(failed, describeExit(cmd.ProcessState)), 0
	case <-timeout:
		sig := stopGroup(cmd.Process.Pid, syscall.SIGTERM, exited, signals)
		return finish(timedOut, fmt.Sprintf("after %gs", *s.Timeout)), sig
	case sig := <-signals:
		stopGroup(cmd.Process.Pid, sig.(syscall.Signal), exited, signals)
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
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(cwd, dir)
		}
		if program, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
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
