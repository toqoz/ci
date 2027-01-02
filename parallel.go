package main

import (
	"fmt"
	"os"
	"slices"
	"syscall"
	"time"
)

// activeCheck is a check that has started and not finished. It occupies a slot
// of each pool that it uses.
type activeCheck struct {
	*checkResult
	index   int
	started time.Time
	// next is the index of the step that starts next.
	next int
	// job is the running step, or nil between two steps.
	job *job
	// log receives the output of all steps. It is nil if logErr is not.
	log    *os.File
	logErr error
}

// job is a running step.
type job struct {
	*process
	// signals passes on the signals that the daemon receives.
	signals chan os.Signal
	result  result
}

// event tells the scheduler that the running step of a check reached its
// timeout or finished.
type event struct {
	check    *activeCheck
	finished bool
}

// run runs the checks at the same time, within the limits of their pools. It
// starts them in order. Each check writes to its own log while it runs. Only
// this goroutine changes r.
func (r *runner) run() {
	begin := time.Now()
	var active []*activeCheck
	started := make([]bool, len(r.checks))
	steps := 0
	for _, c := range r.checks {
		steps += len(c.steps)
	}
	// A step sends at most two events, so sending never blocks.
	events := make(chan event, 2*steps)

	handle := func(e event) {
		if !e.finished {
			r.fail() // Do not wait until the step has stopped.
			return
		}
		a := e.check
		res := a.job.result
		a.steps[a.next] = res
		a.elapsed = time.Since(a.started)
		a.job = nil
		a.endLog()
		a.next++
		if res.status == failed || res.status == timedOut {
			r.fail()
		}
		r.changed(active)
	}
	interrupt := func(sig syscall.Signal) {
		if r.signal == 0 {
			r.signal = sig
		}
		for _, a := range active {
			if a.job == nil {
				continue
			}
			select {
			case a.job.signals <- sig:
			default: // The signals in the channel already kill the step.
			}
		}
	}

	for {
		// Handle everything that has happened before starting another step.
		select {
		case e := <-events:
			handle(e)
			continue
		case sig := <-r.signals:
			interrupt(sig.(syscall.Signal))
			continue
		default:
		}
		// Continue or finish the checks that are between two steps.
		if i := slices.IndexFunc(active, func(a *activeCheck) bool { return a.job == nil }); i >= 0 {
			a := active[i]
			if a.next < len(a.steps) && !r.stopping() {
				r.startJob(a, events)
			} else {
				active = slices.Delete(active, i, i+1)
				if a.log != nil {
					a.log.Close()
				}
			}
			r.changed(active)
			continue
		}
		if i, taken := r.nextCheck(started, active); i >= 0 && !r.stopping() {
			started[i] = true
			r.checks[i].slots = taken
			a := &activeCheck{checkResult: &r.checks[i], index: i, started: time.Now()}
			// Appending keeps the lines of ci and those of background processes
			// from overwriting each other.
			a.log, a.logErr = os.OpenFile(r.logs[i], os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o600)
			active = append(active, a)
			continue
		}
		if len(active) == 0 {
			break
		}
		select {
		case e := <-events:
			handle(e)
		case sig := <-r.signals:
			interrupt(sig.(syscall.Signal))
		}
	}
	r.elapsed = time.Since(begin)
}

// nextCheck returns the index of the first check that has not started and that
// finds a free slot in each of its pools, and these slots. The index is -1 if
// there is no such check.
func (r *runner) nextCheck(started []bool, active []*activeCheck) (int, []takenSlot) {
	for i, c := range r.checks {
		if started[i] {
			continue
		}
		if taken, ok := r.takeSlots(c.check, active); ok {
			return i, taken
		}
	}
	return -1, nil
}

// env returns the environment of the steps, before their own variables.
func (c *checkResult) env(base []string) []string {
	env := slices.Clip(base)
	for _, s := range c.slots {
		env = append(env, slotVariable(s.pool)+"="+s.value)
	}
	return env
}

// startJob starts the next step of a. The step reports to events.
func (r *runner) startJob(a *activeCheck, events chan<- event) {
	s := a.steps[a.next].step
	// One signal stops the step and a second one kills it.
	j := &job{signals: make(chan os.Signal, 2)}
	a.job = j
	if a.logErr != nil {
		j.process = &process{step: s, started: time.Now(), err: a.logErr}
	} else {
		fmt.Fprint(a.log, a.header(a.next))
		j.process = startStep(s, r.dir, a.env(r.env), r.launcher, a.log, r.store)
	}
	if j.err != nil {
		// Report this before another check can start.
		j.result, _ = j.wait(nil, nil, nil)
		events <- event{a, true}
		return
	}
	go func() {
		j.result, _ = j.wait(j.signals, r.abort, func() { events <- event{a, false} })
		// Background processes can stay until the run ends.
		j.group.release()
		events <- event{a, true}
	}()
}

// endLog writes the line after the output of the current step. It starts a new
// line if the output does not end with one.
func (a *activeCheck) endLog() {
	if a.logErr != nil {
		return
	}
	if info, err := a.log.Stat(); err == nil && info.Size() > 0 {
		last := make([]byte, 1)
		if _, err := a.log.ReadAt(last, info.Size()-1); err == nil && last[0] != '\n' {
			fmt.Fprintln(a.log)
		}
	}
	fmt.Fprint(a.log, a.footer(a.next))
}
