// Command ci runs the steps in ci.yaml, group by group, and reports the results.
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

const usage = `Usage: ci [options]

Run the steps in ci.yaml, group by group.

Options:
  --group NAME    run the steps in this group (repeatable)
  --step NAME     run this step (repeatable)
  --fail-fast     stop at the first failure
  --list          list the steps and exit
  --config PATH   read this file instead of ci.yaml
  --signoff       set a commit status on HEAD if every step passes
  --no-signoff    do not sign off, even if the config enables it
  --help          show this help
`

const (
	exitOK     = 0
	exitFailed = 1
	exitUsage  = 2
)

type options struct {
	config   string
	groups   []string
	steps    []string
	failFast bool
	list     bool
	// signoff is nil if the command line leaves the choice to the config.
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
	flags.Func("group", "", appendTo(&o.groups))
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
	groups, err := selectSteps(conf.Groups, opts.groups, opts.steps)
	if err != nil {
		complain("%v", err)
		return exitUsage
	}
	if opts.list {
		if err := printSteps(groups); err != nil {
			return writeFailed(err)
		}
		return exitOK
	}

	signoff := bool(conf.Signoff.Enabled)
	if opts.signoff != nil {
		signoff = *opts.signoff
	}
	var g *guard
	check := func() {}
	if signoff {
		g = newGuard(conf.dir)
		check = g.check
	}

	report := runGroups(groups, conf.dir, opts.failFast, check)
	if report.writeErr == nil {
		report.writeErr = report.print()
	}
	if report.signal != 0 {
		return 128 + int(report.signal)
	}
	if report.writeErr != nil {
		return writeFailed(report.writeErr)
	}
	if !report.passed() {
		if signoff {
			complain("no signoff: not every step passed")
		}
		return exitFailed
	}
	if !signoff {
		return exitOK
	}

	refusal := g.err
	if len(report.results) < countSteps(conf.Groups) {
		refusal = errors.New("only some of the steps were selected")
	}
	if refusal == nil {
		refusal = checkPushed(conf.dir, g.start.head)
	}
	if refusal == nil {
		// Printing and asking GitHub took time since the last check.
		g.check()
		refusal = g.err
	}
	if refusal != nil {
		complain("no signoff: %v", refusal)
		// An explicit request that was not met is an error. A default from the
		// config is not, so that partial and work-in-progress runs stay usable.
		if opts.signoff != nil {
			return exitFailed
		}
		return exitOK
	}

	description := fmt.Sprintf("%d/%d steps passed in %s",
		len(report.results), len(report.results), formatDuration(report.elapsed))
	if err := postSignoff(conf.dir, g.start.head, string(conf.Signoff.Context), description); err != nil {
		complain("signoff failed: %v", err)
		return exitFailed
	}
	if _, err := fmt.Printf("Signed off %.12s as %q\n", g.start.head, conf.Signoff.Context); err != nil {
		return writeFailed(err)
	}
	return exitOK
}

func printSteps(groups []group) error {
	out := &stdout{}
	for _, g := range groups {
		for _, s := range g.Steps {
			fmt.Fprintf(out, "%s [%s]\n", s.Name, g.Name)
			for line := range strings.Lines(s.Run.String()) {
				fmt.Fprintf(out, "    %s\n", strings.TrimRight(line, "\n"))
			}
		}
	}
	return out.err
}
