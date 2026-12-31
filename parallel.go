package main

import (
	"fmt"
	"io"
	"os"
	"os/signal"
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
	index  int
	output *os.File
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
		default:
		}
		if next < end && len(running) < limit && !r.stopping() {
			out.started(r.title(next))
			j := r.startJob(next)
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
		case <-tick:
		}
	}
	if next > first {
		r.check()
	}

	// No step is running, but stdout can still be blocked.
	flushed := out.close()
	for {
		if r.signal != 0 {
			// Let another signal end ci instead of waiting for stdout.
			signal.Stop(r.signals)
		}
		select {
		case <-flushed:
			return
		case sig := <-r.signals:
			interrupt(sig.(syscall.Signal))
		}
	}
}

// startJob starts step i with its output in a temporary file.
func (r *runner) startJob(i int) *job {
	j := &job{index: i, signals: make(chan os.Signal, 2)}
	s := r.results[i].step
	output, err := os.CreateTemp("", "ci-output-")
	if err != nil {
		j.process = &process{step: s, started: time.Now(), err: err}
		return j
	}
	// The open file stays usable, and nothing is left behind if ci is killed.
	os.Remove(output.Name())
	j.output = output
	// One file for both keeps stdout and stderr in the order of the writes.
	j.process = startStep(s, r.dir, output, output)
	return j
}

// printOutput copies the file to stdout and ends it with a newline.
func printOutput(file *os.File) {
	info, err := file.Stat()
	if err != nil {
		complain("cannot read the output of the step: %v", err)
		return
	}
	size := info.Size()
	if size == 0 {
		return
	}
	// Background processes can share the file offset, so do not move it.
	if _, err := io.Copy(os.Stdout, io.NewSectionReader(file, 0, size)); err != nil {
		complain("cannot print the output of the step: %v", err)
	}
	last := make([]byte, 1)
	if _, err := file.ReadAt(last, size-1); err == nil && last[0] != '\n' {
		fmt.Println()
	}
}

// printer writes to stdout in its own goroutine, in the order of the calls. Its
// methods do not wait for the writes.
type printer struct {
	isTerminal bool
	messages   chan message
	done       chan struct{}
}

type message struct {
	header string
	output *os.File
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
	if p.isTerminal {
		fmt.Print("\r\x1b[K")
	}
	fmt.Print(m.header)
	if m.output != nil {
		printOutput(m.output)
		m.output.Close()
	}
	fmt.Print(m.footer)
	if p.isTerminal && m.progress != "" {
		// Turn off line wrapping meanwhile. A second row would not be cleared.
		fmt.Printf("\x1b[?7l%s\x1b[?7h", m.progress)
	}
}

// started prints that a step started. In a terminal, the progress line shows it.
func (p *printer) started(title string) {
	if !p.isTerminal {
		p.messages <- message{header: "--- " + title + " started\n"}
	}
}

// block prints the output of a finished step, and then the steps in running.
func (p *printer) block(header string, output *os.File, footer string, running []*job) {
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
