package main

import (
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"golang.org/x/term"
)

// progressInterval is the time between updates of the progress line.
const progressInterval = 500 * time.Millisecond

// activeCheck is a check that has started and not finished. It occupies a slot
// of its group.
type activeCheck struct {
	*checkResult
	index   int
	started time.Time
	// next is the index of the step that starts next.
	next int
	// job is the running step, or nil between two steps.
	job *job
	// outputs has the file with the output of each step that has started. A
	// path is empty if the file could not be created.
	outputs []string
}

// job is a running step.
type job struct {
	*process
	// signals passes on the signals that ci receives.
	signals chan os.Signal
	result  result
}

// event tells the scheduler that the running step of a check reached its
// timeout or finished.
type event struct {
	check    *activeCheck
	finished bool
}

// runParallel runs the checks at the same time, within the limits of their
// groups. It starts them in order and prints the output of each one when it
// finishes. Only this goroutine changes r. It never waits for stdout while a
// step is running, so that it can always stop the steps.
func (r *runner) runParallel() {
	var active []*activeCheck
	started := make([]bool, len(r.checks))
	steps := 0
	for _, c := range r.checks {
		steps += len(c.steps)
	}
	// A step sends at most two events, so sending never blocks.
	events := make(chan event, 2*steps)
	// If this fails, dir is empty and startJob reports the same problem.
	dir, _ := os.MkdirTemp("", "ci-output-")
	defer os.RemoveAll(dir)

	out := newPrinter(len(r.checks))
	stepRunning := func(a *activeCheck) bool { return a.job != nil }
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
		a.next++
		if res.status == failed || res.status == timedOut {
			r.fail()
		}
		if !slices.ContainsFunc(active, stepRunning) {
			r.watch()
		}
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

	var tick <-chan time.Time
	if out.isTerminal {
		ticker := time.NewTicker(progressInterval)
		defer ticker.Stop()
		tick = ticker.C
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
		case err := <-out.failed:
			r.failWrite(err)
			continue
		default:
		}
		// Continue or finish the checks that are between two steps.
		if i := slices.IndexFunc(active, func(a *activeCheck) bool { return a.job == nil }); i >= 0 {
			a := active[i]
			if a.next < len(a.steps) && !r.stopping() {
				r.startJob(a, dir, events)
			} else {
				active = slices.Delete(active, i, i+1)
				out.block(r.title(a.index), a, active)
			}
			continue
		}
		if i := r.nextCheck(started, active); i >= 0 && !r.stopping() {
			started[i] = true
			out.started(r.title(i))
			active = append(active, &activeCheck{checkResult: &r.checks[i], index: i, started: time.Now()})
			continue
		}
		if len(active) == 0 {
			break
		}
		out.progress(active)
		select {
		case e := <-events:
			handle(e)
		case sig := <-r.signals:
			interrupt(sig.(syscall.Signal))
		case err := <-out.failed:
			r.failWrite(err)
		case <-tick:
		}
	}

	// No step is running, but stdout can still be blocked.
	flushed := out.close()
	for {
		select {
		case err := <-out.failed:
			r.failWrite(err)
		case <-flushed:
			// The last write may have failed just now.
			if out.stdout.err != nil {
				r.failWrite(out.stdout.err)
			}
			return
		case sig := <-r.signals:
			if r.signal != 0 {
				// This is not the first one, so do not wait for stdout.
				os.RemoveAll(dir)
				os.Exit(128 + int(sig.(syscall.Signal)))
			}
			interrupt(sig.(syscall.Signal))
		}
	}
}

// nextCheck returns the index of the first check that has not started and whose
// group has a free slot, or -1.
func (r *runner) nextCheck(started []bool, active []*activeCheck) int {
	busy := map[text]int{}
	for _, a := range active {
		busy[a.check.Group.text]++
	}
	for i, c := range r.checks {
		if started[i] {
			continue
		}
		// A check without a group has no limit.
		g, limited := r.groups[c.check.Group.text]
		if !limited || busy[c.check.Group.text] < int(*g.Concurrency) {
			return i
		}
	}
	return -1
}

func (r *runner) title(i int) string {
	return fmt.Sprintf("[%d/%d] %s", i+1, len(r.checks), r.checks[i].check.Name.text)
}

// startJob starts the next step of a with its output in a new file in dir. The
// step reports to events.
func (r *runner) startJob(a *activeCheck, dir string, events chan<- event) {
	s := a.steps[a.next].step
	j := &job{signals: make(chan os.Signal, 2)}
	a.job = j
	output, err := os.CreateTemp(dir, "ci-output-")
	if err != nil {
		a.outputs = append(a.outputs, "")
		j.process = &process{step: s, started: time.Now(), err: err}
	} else {
		// The step has its own descriptor. Many finished checks can wait for a
		// slow stdout, so do not keep one open for each step.
		defer output.Close()
		a.outputs = append(a.outputs, output.Name())
		// One file for both keeps stdout and stderr in the order of the writes.
		j.process = startStep(s, r.dir, output, output)
	}
	if j.err != nil {
		// Report this before another check can start.
		j.result, _ = j.wait(nil, nil, nil)
		events <- event{a, true}
		return
	}
	go func() {
		j.result, _ = j.wait(j.signals, r.abort, func() { events <- event{a, false} })
		events <- event{a, true}
	}()
}

// printOutput copies the file to stdout, ends it with a newline, and deletes
// the file.
func (p *printer) printOutput(path string) {
	defer os.Remove(path)
	file, err := os.Open(path)
	if err != nil {
		complain("cannot read the output of the step: %v", err)
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		complain("cannot read the output of the step: %v", err)
		return
	}
	size := info.Size()
	if size == 0 {
		return
	}
	// Background processes can still write, so stop at the current size.
	if _, err := io.CopyN(p.stdout, file, size); err != nil && p.stdout.err == nil {
		complain("cannot read the output of the step: %v", err)
	}
	last := make([]byte, 1)
	if _, err := file.ReadAt(last, size-1); err == nil && last[0] != '\n' {
		fmt.Fprintln(p.stdout)
	}
}

// printer writes to stdout in its own goroutine, in the order of the calls. Its
// methods do not wait for the writes.
type printer struct {
	isTerminal bool
	messages   chan message
	done       chan struct{}
	// failed receives the error of the first write that fails. Later messages
	// are dropped.
	failed chan error
	// stdout belongs to the goroutine until done is closed.
	stdout *stdout
}

type message struct {
	header string
	// check is a finished check whose steps to print, or nil.
	check  *activeCheck
	footer string
	// progress is the progress line to show afterwards, if any.
	progress string
}

func newPrinter(checks int) *printer {
	p := &printer{
		isTerminal: term.IsTerminal(int(os.Stdout.Fd())) && os.Getenv("TERM") != "dumb",
		// There is room for the start and the block of each check, and for one
		// progress line.
		messages: make(chan message, 2*checks+1),
		done:     make(chan struct{}),
		failed:   make(chan error, 1),
		stdout:   &stdout{},
	}
	go func() {
		defer close(p.done)
		for m := range p.messages {
			p.print(m)
		}
		p.print(message{}) // Clear the progress line.
	}()
	return p
}

func (p *printer) print(m message) {
	if p.stdout.err != nil {
		return
	}
	defer func() {
		if p.stdout.err != nil {
			p.failed <- p.stdout.err
		}
	}()
	if p.isTerminal {
		fmt.Fprint(p.stdout, "\r\x1b[K")
	}
	fmt.Fprint(p.stdout, m.header)
	if m.check != nil {
		for i, output := range m.check.outputs {
			fmt.Fprint(p.stdout, m.check.header(i))
			if output != "" {
				p.printOutput(output)
			}
			fmt.Fprint(p.stdout, m.check.footer(i))
		}
	}
	fmt.Fprint(p.stdout, m.footer)
	if p.isTerminal && m.progress != "" {
		// Turn off line wrapping meanwhile. A second row would not be cleared.
		fmt.Fprintf(p.stdout, "\x1b[?7l%s\x1b[?7h", m.progress)
	}
}

// started prints that a check started. In a terminal, the progress line shows it.
func (p *printer) started(title string) {
	if !p.isTerminal {
		p.messages <- message{header: "--- " + title + " started\n"}
	}
}

// block prints the steps of a finished check, and then the checks in active.
// Nothing may change the finished check afterwards.
func (p *printer) block(title string, finished *activeCheck, active []*activeCheck) {
	p.messages <- message{
		header:   "=== " + title + "\n",
		check:    finished,
		footer:   fmt.Sprintf("=== %s %s in %s\n\n", title, finished.status(), formatDuration(finished.elapsed)),
		progress: progressLine(active),
	}
}

// progress updates the progress line, unless older messages are still waiting.
func (p *printer) progress(active []*activeCheck) {
	if p.isTerminal && len(p.messages) == 0 {
		p.messages <- message{progress: progressLine(active)}
	}
}

// close returns a channel that is closed when everything is printed.
func (p *printer) close() <-chan struct{} {
	close(p.messages)
	return p.done
}

func progressLine(active []*activeCheck) string {
	if len(active) == 0 {
		return ""
	}
	var checks []string
	for _, a := range active {
		checks = append(checks, fmt.Sprintf("%s %ds",
			escapeControl(string(a.check.Name.text)), int(time.Since(a.started).Seconds())))
	}
	return "Running: " + strings.Join(checks, ", ")
}

// escapeControl replaces control characters, such as newlines, with Go escape
// sequences. They would move the cursor away from the progress line.
func escapeControl(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsControl(r) {
			b.WriteString(strings.Trim(strconv.QuoteRune(r), "'"))
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}
