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

// job is a running step of a parallel group.
type job struct {
	*process
	index int
	// output is the path of the file with the output, or empty.
	output string
	// signals passes on the signals that ci receives.
	signals chan os.Signal
	result  result
}

// event tells the scheduler that a job reached its timeout or finished.
type event struct {
	job      *job
	finished bool
}

// runParallel runs the steps from first up to end, at most limit at the same
// time. It starts them in order and prints the output of each one when it
// finishes. Only this goroutine changes r. It never waits for stdout while a
// step is running, so that it can always stop the steps.
func (r *runner) runParallel(first, end, limit int) {
	if r.stopping() {
		return
	}
	var running []*job
	// A job sends at most two events, so sending never blocks.
	events := make(chan event, 2*(end-first))
	// If this fails, dir is empty and startJob reports the same problem.
	dir, _ := os.MkdirTemp("", "ci-output-")
	defer os.RemoveAll(dir)

	out := newPrinter(end - first)
	handle := func(e event) {
		if !e.finished {
			r.fail() // Do not wait until the step has stopped.
			return
		}
		j := e.job
		running = slices.DeleteFunc(running, func(other *job) bool { return other == j })
		r.results[j.index] = j.result
		if j.result.status == failed || j.result.status == timedOut {
			r.fail()
		}
		out.block(r.header(j.index), j.output, r.footer(j.index), running)
	}
	interrupt := func(sig syscall.Signal) {
		if r.signal == 0 {
			r.signal = sig
		}
		for _, j := range running {
			select {
			case j.signals <- sig:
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

	r.check() // Printing the previous group can take any amount of time.
	next := first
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
		if next < end && len(running) < limit && !r.stopping() {
			out.started(r.title(next))
			j := r.startJob(next, dir)
			running = append(running, j)
			next++
			if j.err != nil {
				j.result, _ = j.wait(nil, nil, nil)
				events <- event{j, true}
				continue
			}
			go func() {
				j.result, _ = j.wait(j.signals, r.abort, func() { events <- event{j, false} })
				events <- event{j, true}
			}()
			continue
		}
		if len(running) == 0 {
			break
		}
		out.progress(running)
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
	if next > first {
		r.check()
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

// startJob starts step i with its output in a new file in dir.
func (r *runner) startJob(i int, dir string) *job {
	j := &job{index: i, signals: make(chan os.Signal, 2)}
	s := r.results[i].step
	output, err := os.CreateTemp(dir, "ci-output-")
	if err != nil {
		j.process = &process{step: s, started: time.Now(), err: err}
		return j
	}
	// The step has its own descriptor. Many finished steps can wait for a slow
	// stdout, so do not keep one open for each.
	defer output.Close()
	j.output = output.Name()
	// One file for both keeps stdout and stderr in the order of the writes.
	j.process = startStep(s, r.dir, output, output)
	return j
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
	output string
	footer string
	// progress is the progress line to show afterwards, if any.
	progress string
}

func newPrinter(steps int) *printer {
	p := &printer{
		isTerminal: term.IsTerminal(int(os.Stdout.Fd())) && os.Getenv("TERM") != "dumb",
		// There is room for the start and the block of each step, and for one
		// progress line.
		messages: make(chan message, 2*steps+1),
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
	if m.output != "" {
		p.printOutput(m.output)
	}
	fmt.Fprint(p.stdout, m.footer)
	if p.isTerminal && m.progress != "" {
		// Turn off line wrapping meanwhile. A second row would not be cleared.
		fmt.Fprintf(p.stdout, "\x1b[?7l%s\x1b[?7h", m.progress)
	}
}

// started prints that a step started. In a terminal, the progress line shows it.
func (p *printer) started(title string) {
	if !p.isTerminal {
		p.messages <- message{header: "--- " + title + " started\n"}
	}
}

// block prints the output of a finished step, and then the steps in running.
func (p *printer) block(header, output, footer string, running []*job) {
	p.messages <- message{header, output, footer, progressLine(running)}
}

// progress updates the progress line, unless older messages are still waiting.
func (p *printer) progress(running []*job) {
	if p.isTerminal && len(p.messages) == 0 {
		p.messages <- message{progress: progressLine(running)}
	}
}

// close returns a channel that is closed when everything is printed.
func (p *printer) close() <-chan struct{} {
	close(p.messages)
	return p.done
}

func progressLine(running []*job) string {
	if len(running) == 0 {
		return ""
	}
	var steps []string
	for _, j := range running {
		steps = append(steps, fmt.Sprintf("%s %ds",
			escapeControl(string(j.step.Name)), int(time.Since(j.started).Seconds())))
	}
	return "Running: " + strings.Join(steps, ", ")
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
