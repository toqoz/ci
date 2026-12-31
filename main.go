// Command ci runs the checks in ci.yaml, reports the results, and signs off the
// commit.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

const usage = `Usage: ci [options]

Run the checks in ci.yaml in parallel and sign off the ones that pass.

Options:
  --check NAME    run only this check (repeatable)
  --step NAME     run only the steps with this name, without signoff (repeatable)
  --fail-fast     stop at the first failure
  --list          list the checks and exit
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
	// Without this, a write to a closed pipe ends ci at once and leaves steps
	// running. The write returns an error instead. Do not ignore the signal,
	// because the steps would inherit that.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)

	opts, err := parseOptions(args)
	if errors.Is(err, flag.ErrHelp) {
		if _, err := fmt.Print(usage); err != nil {
			return writeFailed(err)
		}
		return exitOK
	}
	if err != nil {
		complain("%v (see ci --help)", err)
		return exitUsage
	}
	if opts.config == "" {
		if opts.config, err = findConfig(); err != nil {
			complain("%v", err)
			return exitUsage
		}
	}
	conf, err := loadConfig(opts.config)
	if err != nil {
		complain("%v", err)
		return exitUsage
	}
	checks, err := selectChecks(conf.Checks, opts.checks, opts.steps)
	if err != nil {
		complain("%v", err)
		return exitUsage
	}
	if opts.list {
		if err := printChecks(checks); err != nil {
			return writeFailed(err)
		}
		return exitOK
	}

	required := opts.signoff != nil && *opts.signoff
	signoff := opts.signoff == nil || *opts.signoff
	if signoff && !slices.ContainsFunc(checks, check.signsOff) {
		if required {
			complain("nothing to sign off: signoff is false for every selected check")
		}
		signoff = false
	}
	var g *guard
	watch := func() {}
	if signoff {
		g = newGuard(conf.dir)
		watch = g.check
	}

	report := runChecks(checks, conf.Groups, conf.dir, opts.failFast, watch)
	if report.writeErr == nil {
		report.writeErr = report.print()
	}
	if report.signal != 0 {
		return 128 + int(report.signal)
	}
	if report.writeErr != nil {
		return writeFailed(report.writeErr)
	}
	code := exitOK
	if !report.passed() {
		code = exitFailed
	}
	if signoff {
		if len(opts.steps) > 0 && g.err == nil {
			g.err = errors.New("--step selects only some of the steps")
		}
		if signoffCode := signOff(report, g, required); signoffCode != exitOK {
			code = signoffCode
		}
	}
	return code
}

// signOff sets a commit status for each check that passed, unless the check
// turns signoff off. It returns the exit code for the signoff alone.
func signOff(report report, g *guard, required bool) int {
	var ready []checkResult
	var notPassed []string
	for _, c := range report.checks {
		if !c.check.signsOff() {
			continue
		}
		if c.status() == passed {
			ready = append(ready, c)
		} else {
			notPassed = append(notPassed, strconv.Quote(string(c.check.Name.text)))
		}
	}
	if len(notPassed) > 0 {
		complain("no signoff for %s: not every step passed", strings.Join(notPassed, ", "))
	}
	if len(ready) == 0 {
		return exitOK // The failed checks already make ci fail.
	}

	if g.err == nil {
		g.err = checkPushed(g.dir, g.start.head)
	}
	code := exitOK
	for i, c := range ready {
		// Printing and asking GitHub took time since the last check.
		g.check()
		if g.err != nil {
			var names []string
			for _, c := range ready[i:] {
				names = append(names, strconv.Quote(string(c.check.Name.text)))
			}
			complain("no signoff for %s: %v", strings.Join(names, ", "), g.err)
			// An explicit request that was not met is an error. The default is
			// not, so that partial and work-in-progress runs stay usable.
			if required {
				code = exitFailed
			}
			break
		}
		context := "signoff/" + string(c.check.Name.text)
		description := fmt.Sprintf("%d/%d steps passed in %s",
			len(c.steps), len(c.steps), formatDuration(c.elapsed))
		if err := postSignoff(g.dir, g.start.head, context, description); err != nil {
			complain("signoff failed for %q: %v", c.check.Name.text, err)
			code = exitFailed
			continue
		}
		if _, err := fmt.Printf("Signed off %.12s as %q\n", g.start.head, context); err != nil {
			return writeFailed(err)
		}
	}
	return code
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
