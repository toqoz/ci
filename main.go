// Command ci queues the checks in ci.yaml for the current commit, runs one queue
// per machine in the background, and signs off the commit.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
)

const usage = `Usage:
  ci [options]                        queue the checks in ci.yaml for HEAD and print the run ID
  ci wait [ID]                        wait for a run, print its summary, and exit with its code
  ci logs [ID] [--check NAME] [-f]    print the output of a run; -f follows it
  ci list                             list queued, running, and recent runs
  ci cancel ID                        remove a run from the queue or stop it

Without ID, wait and logs use the last run that was queued in this working tree.

Options:
  --check NAME    run only this check (repeatable)
  --step NAME     run only the steps with this name, without signoff (repeatable)
  --fail-fast     stop at the first failure
  --list          list the checks in ci.yaml and exit
  --config PATH   read this file instead of ci.yaml
  --signoff       fail if a check with signoff enabled cannot be signed off
  --no-signoff    do not sign off any check
  --help          show this help
`

const (
	exitOK     = 0
	exitFailed = 1
	exitUsage  = 2
)

type options struct {
	config   string
	checks   []string
	steps    []string
	failFast bool
	list     bool
	// signoff is true if signoff is required, false if it is off, and nil if
	// ci signs off when it can.
	signoff *bool
}

func parseOptions(args []string) (options, error) {
	var o options
	flags := flag.NewFlagSet("ci", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&o.config, "config", "", "")
	flags.BoolVar(&o.failFast, "fail-fast", false, "")
	flags.BoolVar(&o.list, "list", false, "")
	appendTo := func(list *[]string) func(string) error {
		return func(value string) error {
			*list = append(*list, value)
			return nil
		}
	}
	flags.Func("check", "", appendTo(&o.checks))
	flags.Func("step", "", appendTo(&o.steps))
	setSignoff := func(enable bool) func(string) error {
		return func(value string) error {
			on, err := strconv.ParseBool(value)
			on = on == enable
			o.signoff = &on
			return err
		}
	}
	flags.BoolFunc("signoff", "", setSignoff(true))
	flags.BoolFunc("no-signoff", "", setSignoff(false))

	if err := flags.Parse(args); err != nil {
		return o, err
	}
	if flags.NArg() > 0 {
		return o, fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	return o, nil
}

func complain(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "ci: "+format+"\n", args...)
}

func main() {
	os.Exit(run(os.Args[1:]))
}

// writeFailed returns the exit code for an error from writing to stdout.
func writeFailed(err error) int {
	if errors.Is(err, syscall.EPIPE) {
		return 128 + int(syscall.SIGPIPE)
	}
	complain("cannot write the output: %v", err)
	return exitFailed
}

func run(args []string) int {
	// Without this, a write to a closed pipe ends ci at once. The write returns
	// an error instead. Do not ignore the signal, because the steps would
	// inherit that.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)

	if len(args) > 0 && args[0] == runnerCommand {
		s, err := openStore()
		if err == nil {
			err = runQueue(s)
		}
		if err != nil {
			complain("%v", err)
			return exitFailed
		}
		return exitOK
	}
	code, err := dispatch(args)
	if errors.Is(err, flag.ErrHelp) {
		if _, err := fmt.Print(usage); err != nil {
			return writeFailed(err)
		}
		return exitOK
	}
	if err != nil {
		complain("%v", err)
	}
	return code
}

// dispatch runs the command that args select. It returns the exit code, and an
// error to print, if any.
func dispatch(args []string) (int, error) {
	if len(args) > 0 {
		switch args[0] {
		case "wait", "logs", "list", "cancel":
			return runSubcommand(args[0], args[1:])
		}
	}
	opts, err := parseOptions(args)
	if err != nil {
		return exitUsage, seeHelp(err)
	}
	if opts.list {
		if opts.config == "" {
			if opts.config, err = findConfig(); err != nil {
				return exitUsage, err
			}
		}
		conf, err := loadConfig(opts.config)
		if err != nil {
			return exitUsage, err
		}
		checks, err := selectChecks(conf.Checks, opts.checks, opts.steps)
		if err != nil {
			return exitUsage, err
		}
		if err := printChecks(checks); err != nil {
			return writeFailed(err), nil
		}
		return exitOK, nil
	}

	r, err := newRun(opts)
	if err != nil {
		return exitUsage, err
	}
	env, err := runEnvironment()
	if err != nil {
		return exitFailed, err
	}
	s, err := openStore()
	if err != nil {
		return exitFailed, err
	}
	if err := s.add(r, env); err != nil {
		return exitFailed, fmt.Errorf("cannot queue the run: %w", err)
	}
	_, writeErr := fmt.Println(r.ID)
	if err := s.ensureRunner(); err != nil {
		return exitFailed, fmt.Errorf("run %d is in the queue, but: %w", r.ID, err)
	}
	if writeErr != nil {
		return writeFailed(writeErr), nil
	}
	return exitOK, nil
}

func seeHelp(err error) error {
	if errors.Is(err, flag.ErrHelp) {
		return err
	}
	return fmt.Errorf("%w (see ci --help)", err)
}

func runSubcommand(name string, args []string) (int, error) {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var check string
	var follow bool
	if name == "logs" {
		flags.StringVar(&check, "check", "", "")
		flags.BoolVar(&follow, "f", false, "")
	}
	// Options can come before and after the ID.
	id := 0
	for {
		if err := flags.Parse(args); err != nil {
			return exitUsage, seeHelp(err)
		}
		if flags.NArg() == 0 {
			break
		}
		arg := flags.Arg(0)
		if id != 0 || name == "list" {
			return exitUsage, seeHelp(fmt.Errorf("unexpected argument %q", arg))
		}
		var err error
		if id, err = strconv.Atoi(arg); err != nil || id < 1 {
			return exitUsage, seeHelp(fmt.Errorf("%q is not the ID of a run", arg))
		}
		args = flags.Args()[1:]
	}
	if name == "cancel" && id == 0 {
		return exitUsage, seeHelp(errors.New("cancel needs the ID of a run"))
	}

	s, err := openStore()
	if err != nil {
		return exitFailed, err
	}
	if name == "cancel" {
		// Do this first, so that a new runner does not start the run.
		if code, err := cancel(s, id); code != exitOK || err != nil {
			return code, err
		}
	}
	// A restart of the machine leaves runs in the queue without a runner.
	if err := s.ensureRunner(); err != nil {
		return exitFailed, err
	}
	switch name {
	case "wait":
		return wait(s, id)
	case "logs":
		return logs(s, id, check, follow)
	case "list":
		return list(s)
	}
	return exitOK, nil
}

func printChecks(checks []check) error {
	out := &stdout{}
	for _, c := range checks {
		fmt.Fprint(out, c.Name.text)
		if c.Group != (located{}) {
			fmt.Fprintf(out, " (group: %s)", c.Group.text)
		}
		fmt.Fprintln(out)
		for _, s := range c.Steps {
			fmt.Fprintf(out, "  %s\n", s.Name)
			for line := range strings.Lines(s.Run.String()) {
				fmt.Fprintf(out, "      %s\n", strings.TrimRight(line, "\n"))
			}
		}
	}
	return out.err
}
