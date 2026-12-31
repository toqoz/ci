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
	index  int
	output *os.File
	// signals passes on the signals that ci receives, and SIGTERM if
	// --fail-fast stops the step.
	signals chan os.Signal
	result  result
}

func (j *job) stop(sig os.Signal) {
	select {
	case j.signals <- sig:
	default:
		// The signals in the channel already kill the step.
	}
}

// runParallel runs the steps from first up to end, at most limit at the same
// time. It starts them in order and prints the output of each one when it
// finishes. Only this goroutine prints and changes r.
func (r *runner) runParallel(first, end, limit int) {
	var running []*job
	done := make(chan *job)
	stopAll := func(sig os.Signal) {
		for _, j := range running {
			j.stop(sig)
		}
	}
	interrupt := func(sig syscall.Signal) {
		if r.signal == 0 {
			r.signal = sig
		}
		stopAll(sig)
	}

	isTerminal := term.IsTerminal(int(os.Stdout.Fd())) && os.Getenv("TERM") != "dumb"
	var tick <-chan time.Time
	if isTerminal {
		ticker := time.NewTicker(progressInterval)
		defer ticker.Stop()
		tick = ticker.C
	}

	next := first
	for {
		// Do not start a step if a signal has already arrived.
		if sig := pending(r.signals); sig != 0 {
			interrupt(sig)
		}
		for next < end && len(running) < limit && !r.stopping() {
			if !isTerminal {
				fmt.Printf("--- %s started\n", r.title(next))
			}
			j := r.startJob(next)
			running = append(running, j)
			next++
			if j.err != nil {
				break // Handle the failure before another step starts.
			}
			go func() {
				j.result, _ = j.wait(j.signals)
				done <- j
			}()
		}
		if len(running) == 0 {
			break
		}

		var finished *job
		if last := running[len(running)-1]; last.err != nil {
			last.result, _ = last.wait(nil)
			finished = last
		} else {
			if isTerminal {
				printProgress(running)
			}
			select {
			case finished = <-done:
			case sig := <-r.signals:
				interrupt(sig.(syscall.Signal))
			case <-tick:
			}
			if isTerminal {
				clearProgress()
			}
		}
		if finished == nil {
			continue
		}
		running = slices.DeleteFunc(running, func(j *job) bool { return j == finished })
		wasStopping := r.stopping()
		r.results[finished.index] = finished.result
		r.printHeader(finished.index)
		if finished.output != nil {
			printOutput(finished.output)
			finished.output.Close()
		}
		r.printResult(finished.index)
		// A second signal would kill the steps without a grace period.
		if !wasStopping && r.stopping() {
			stopAll(syscall.SIGTERM)
		}
	}
	if next > first {
		r.check()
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

// printProgress shows the running steps on the current line of the terminal.
func printProgress(running []*job) {
	var steps []string
	for _, j := range running {
		steps = append(steps, fmt.Sprintf("%s %ds", escapeControl(string(j.step.Name)), int(time.Since(j.started).Seconds())))
	}
	// Turn off line wrapping meanwhile. A second row would not be cleared.
	fmt.Printf("\r\x1b[K\x1b[?7lRunning: %s\x1b[?7h", strings.Join(steps, ", "))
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

func clearProgress() {
	fmt.Print("\r\x1b[K")
}
