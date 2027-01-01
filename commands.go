package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// listedRuns is the number of finished runs that ci list shows.
const listedRuns = 20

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

// find returns the run for a request: the one with the ID, or the one that was
// queued last in any working tree of the repository. The run is not deleted
// until the caller calls release.
func (s *store) find(req request) (r *runRecord, err error) {
	err = s.locked(func() error {
		if r, err = s.lookUp(req); err != nil {
			return err
		}
		if s.readers == nil {
			s.readers = map[int]int{}
		}
		s.readers[r.ID]++
		return nil
	})
	return r, err
}

func (s *store) lookUp(req request) (*runRecord, error) {
	if req.ID != 0 {
		return s.load(req.ID)
	}
	runs, err := s.all()
	if err != nil {
		return nil, err
	}
	for _, r := range slices.Backward(runs) {
		if r.GitDir == req.GitDir {
			return r, nil
		}
	}
	return nil, fmt.Errorf("no run was queued in the repository %s", req.GitDir)
}

// follow calls f with the current state of a run until f returns true or an
// error, or until ctx ends.
func (s *store) follow(ctx context.Context, id int, f func(*runRecord) (bool, error)) error {
	for {
		r, err := s.load(id)
		if err != nil {
			return err
		}
		if done, err := f(r); done || err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			// The run can have finished just before the daemon stops.
			if r, err := s.load(id); err == nil && context.Cause(ctx) == errStopped {
				if done, err := f(r); done || err != nil {
					return err
				}
			}
			return context.Cause(ctx)
		case <-time.After(pollInterval):
		}
	}
}

// wait waits for a run, prints its summary, and returns its exit code.
func (s *store) wait(ctx context.Context, r *runRecord, out reply) (int, error) {
	err := s.follow(ctx, r.ID, func(now *runRecord) (bool, error) {
		r = now
		return r.State == finished, nil
	})
	if err != nil {
		return exitFailed, err
	}
	r.print(out)
	for _, status := range r.Statuses {
		if status.State == "success" {
			fmt.Fprintf(out, "Signed off %.12s as %q\n", r.Commit, status.Context)
		} else {
			fmt.Fprintf(out, "Set %q to %s for %.12s: %s\n", status.Context, status.State, r.Commit, status.Description)
		}
	}
	for _, problem := range r.Problems {
		out.complain("%s", problem)
	}
	return *r.ExitCode, nil
}

// print writes the summary.
func (r *runRecord) print(out io.Writer) {
	fmt.Fprintln(out, "Summary")
	const indent = "  " // Shows which steps belong to a check.
	width := 0
	for _, c := range r.Checks {
		width = max(width, len([]rune(c.Name)))
		for _, s := range c.Steps {
			width = max(width, len([]rune(indent+s.Name)))
		}
	}
	line := func(st status, name string, seconds float64, detail string) {
		duration := "-"
		if st != notRun {
			duration = formatSeconds(seconds)
		}
		line := fmt.Sprintf("  %-11s  %-*s  %8s  %s", st, width, name, duration, detail)
		fmt.Fprintln(out, strings.TrimRight(line, " "))
	}
	var failures []string
	countPassed := 0
	for _, c := range r.Checks {
		line(c.Status, c.Name, c.Seconds, "")
		if c.Status == passed {
			countPassed++
		}
		for _, s := range c.Steps {
			line(s.Status, indent+s.Name, s.Seconds, s.Detail)
			if s.Status == failed || s.Status == timedOut {
				failures = append(failures, fmt.Sprintf("%s / %s", c.Name, s.Name))
			}
		}
	}
	if len(failures) > 0 {
		fmt.Fprintln(out, "Failed:", strings.Join(failures, ", "))
	}
	fmt.Fprintf(out, "%d/%d checks passed in %s\n", countPassed, len(r.Checks), formatSeconds(r.Seconds))
}

func formatSeconds(seconds float64) string {
	return formatDuration(time.Duration(seconds * float64(time.Second)))
}

// logs prints the logs of a run, or of one check. With follow, it waits for
// each check to finish. The logs appear one after another, in config order.
func (s *store) logs(ctx context.Context, r *runRecord, checkName string, follow bool, out reply) (int, error) {
	var selected []int
	for i, c := range r.Checks {
		if checkName == "" || text(c.Name).matches(text(checkName)) {
			selected = append(selected, i)
		}
	}
	if len(selected) == 0 {
		return exitUsage, fmt.Errorf("no check named %q in run %d", checkName, r.ID)
	}
	printed := false
	for _, i := range selected {
		var log *os.File
		err := s.follow(ctx, r.ID, func(now *runRecord) (bool, error) {
			// Look at the status before reading, so that nothing is missed.
			c := now.Checks[i]
			done := !follow || now.State == finished || c.Status != notRun && c.Status != inProgress
			if log == nil {
				var err error
				log, err = os.Open(filepath.Join(s.runDir(r.ID), c.Log))
				if errors.Is(err, fs.ErrNotExist) {
					return done, nil
				} else if err != nil {
					return false, err
				}
				if len(selected) > 1 {
					fmt.Fprintf(out, "=== %s\n", c.Name)
				}
				printed = true
			}
			_, err := io.Copy(out, log)
			return done, err
		})
		if log != nil {
			log.Close()
		}
		if err != nil {
			return exitFailed, err
		}
	}
	if !printed {
		out.complain("run %d has no output yet, or it ended before the check started", r.ID)
	}
	return exitOK, nil
}

// list prints the runs that have not finished and those that finished last, in
// the order in which they were queued.
func (s *store) list(home string, out reply) (int, error) {
	runs, err := s.all()
	if err != nil {
		return exitFailed, err
	}
	var done []*runRecord
	for _, r := range runs {
		if r.State == finished {
			done = append(done, r)
		}
	}
	sortByFinish(done)
	hidden := map[int]bool{}
	for _, r := range done[:max(0, len(done)-listedRuns)] {
		hidden[r.ID] = true
	}
	const format = "%-5v  %-11s  %-7s  %4s  %s\n"
	fmt.Fprintf(out, format, "ID", "STATE", "COMMIT", "AGE", "REPOSITORY")
	for _, r := range runs {
		if hidden[r.ID] {
			continue
		}
		repo := r.Repo
		if rest, ok := strings.CutPrefix(repo, home+"/"); ok && home != "" {
			repo = "~/" + rest
		}
		fmt.Fprintf(out, format, r.ID, r.summary(), r.Commit[:7], formatAge(time.Since(r.QueuedAt)), repo)
	}
	return exitOK, nil
}

// summary returns the state of a run, or its outcome if it has finished.
func (r *runRecord) summary() string {
	switch {
	case r.State != finished:
		return string(r.State)
	case *r.ExitCode == exitOK:
		return string(passed)
	case *r.ExitCode > 128:
		return string(interrupted)
	}
	return string(failed)
}

func formatAge(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

// cancel removes a run from the queue, or asks the main loop to stop it. If
// retried is true, an earlier request may already have done so.
func (s *store) cancel(id int, retried bool, out reply) (int, error) {
	const canceledCode = 128 + int(syscall.SIGTERM)
	code, message := exitUsage, ""
	err := s.locked(func() error {
		r, err := s.load(id)
		if err != nil {
			return err
		}
		code = exitFailed
		switch r.State {
		case finished:
			if retried && *r.ExitCode == canceledCode {
				message = fmt.Sprintf("Canceled run %d", id)
				return nil
			}
			return fmt.Errorf("run %d has already finished", id)
		case running:
			if r.Plan != nil {
				return fmt.Errorf("run %d has finished its checks and is being signed off", id)
			}
			message = fmt.Sprintf("Stopping run %d", id)
			return os.WriteFile(filepath.Join(s.runDir(id), cancelName), nil, 0o600)
		}
		message = fmt.Sprintf("Canceled run %d", id)
		r.Problems = append(r.Problems, "the run was canceled before it started")
		return s.end(r, canceledCode)
	})
	if err != nil {
		return code, err
	}
	fmt.Fprintln(out, message)
	return exitOK, nil
}
