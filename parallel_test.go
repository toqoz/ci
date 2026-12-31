package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/toqoz/gopwt/v3/assert"
)

// waitFor is a shell function that waits for files, for 10 seconds at most.
const waitFor = `wait_for() { for f; do n=0; while [ ! -e "$f" ]; do n=$((n+1)); [ $n -lt 500 ] || exit 9; sleep 0.02; done; done; }; `

// parallelConfig returns a config with checks in one group, each with one step.
// checks alternates names and scripts. A step has the name of its check. The
// scripts can call wait_for. More checks can follow.
func parallelConfig(limit int, checks ...string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "groups:\n  g:\n    concurrency: %d\nchecks:\n", limit)
	for i := 0; i < len(checks); i += 2 {
		b.WriteString(groupedCheck(checks[i], "run: |\n          "+waitFor+checks[i+1]))
	}
	return b.String()
}

// groupedCheck returns another check for parallelConfig. body has the keys of
// its step other than the name.
func groupedCheck(name, body string) string {
	return fmt.Sprintf("  - name: %[1]s\n    group: g\n    steps:\n      - name: %[1]s\n        %[2]s\n", name, body)
}

func (f *fixture) exists(name string) bool {
	_, err := os.Stat(filepath.Join(f.repo, name))
	return err == nil
}

func TestStepsRunInOrderWithinParallelChecks(t *testing.T) {
	f := newFixture(t, `
checks:
  - name: Slow
    steps:
      - {name: First, run: sleep 0.5; echo first >> log}
      - {name: Bad, run: echo bad >> log; exit 3}
      - {name: Last, run: sleep 0.5; echo last >> log; printf partial}
  - name: Fast
    steps:
      - {name: First, run: echo quick; echo oops >&2}
`)
	got := f.ci("--no-signoff")
	log, err := os.ReadFile(filepath.Join(f.repo, "log"))
	must(t, err)
	assert.OK(t, got.code == 1)
	assert.OK(t, got.stderr == "")
	assert.OK(t, string(log) == "first\nbad\nlast\n")
	// The blocks are in the order of completion, the summary is not.
	const took = ` in \d+\.\d\ds\n`
	assert.OK(t, matches(`\A--- \[1/2\] Slow started\n--- \[2/2\] Fast started\n`+
		`=== \[2/2\] Fast\n==> \[1/1\] First\nquick\noops\n<== passed`+took+`\n=== \[2/2\] Fast passed`+took+`\n`+
		`=== \[1/2\] Slow\n==> \[1/3\] First\n<== passed`+took+`\n==> \[2/3\] Bad\n<== failed \(exit 3\)`+took+
		`\n==> \[3/3\] Last\npartial\n<== passed`+took+`\n=== \[1/2\] Slow failed`+took+`\nSummary\n`, got.stdout))
	assert.OK(t, matches(`^Summary\n  failed +Slow .*\n  passed +First .*\n  failed +Bad .*  exit 3\n  passed +Last .*\n`+
		`  passed +Fast .*\n  passed +First .*\nFailed: Slow / Bad\n1/2 checks passed in `, got.stdout))
}

func TestChecksWithoutGroupRunConcurrently(t *testing.T) {
	// Every check waits for all of the others. The one in the group does not
	// take a slot from them.
	f := newFixture(t, `
groups: {one: {concurrency: 1}}
checks:
  - {name: A, group: one, steps: [{name: s, run: '`+waitFor+`touch a; wait_for b c d'}]}
  - {name: B, steps: [{name: s, run: '`+waitFor+`touch b; wait_for a c d'}]}
  - {name: C, steps: [{name: s, run: '`+waitFor+`touch c; wait_for a b d'}]}
  - {name: D, steps: [{name: s, run: '`+waitFor+`touch d; wait_for a b c'}]}
`)
	got := f.ci()
	assert.OK(t, got.code == 0)
}

func TestFullGroupDoesNotHoldBackOthers(t *testing.T) {
	// B has to wait for A, which has to wait for C and D.
	f := newFixture(t, parallelConfig(1, "A", "wait_for c d; test ! -e b", "B", "touch b")+`
  - {name: C, steps: [{name: s, run: touch c}]}
  - {name: D, group: h, steps: [{name: s, run: touch d}]}
`)
	config, err := os.ReadFile(filepath.Join(f.repo, "ci.yaml"))
	must(t, err)
	f.write("ci.yaml", strings.Replace(string(config), "groups:\n", "groups:\n  h: {concurrency: 1}\n", 1))
	got := f.ci()
	assert.OK(t, got.code == 0)
	assert.OK(t, strings.Index(got.stdout, "] C started") < strings.Index(got.stdout, "] B started"))
}

func TestSingleSelectedCheckStreams(t *testing.T) {
	f := newFixture(t, parallelConfig(2, "A", "echo out; echo err >&2; touch ready; wait_for go", "B", "true"))
	cmd, _, stderr := f.command(".", "--check", "a")
	stdout := bufio.NewReader(f.startWithPipe(cmd))
	// The output has to arrive while the step is still running.
	for _, want := range []string{"==> [1/1] A\n", "out\n"} {
		line, err := stdout.ReadString('\n')
		must(t, err)
		assert.OK(t, line == want)
	}
	f.write("go", "")
	_, err := io.Copy(io.Discard, stdout)
	must(t, err)
	cmd.Wait()
	assert.OK(t, cmd.ProcessState.ExitCode() == 0)
	assert.OK(t, strings.HasPrefix(stderr.String(), "err\n"))
}

func TestParallelLimit(t *testing.T) {
	// Each step records how many steps are running, itself included.
	const script = `mkdir "run.$$"; ls -d run.* | wc -l >> counts; sleep 0.3; ls -d run.* | wc -l >> counts; rmdir "run.$$"`
	for limit, want := range map[int]string{1: "1", 2: "2", 3: "3"} {
		t.Run(want, func(t *testing.T) {
			f := newFixture(t, parallelConfig(limit,
				"A", script, "B", script, "C", script, "D", script, "E", script, "F", script))
			got := f.ci()
			data, err := os.ReadFile(filepath.Join(f.repo, "counts"))
			must(t, err)
			most := ""
			for _, n := range strings.Fields(string(data)) {
				most = max(most, n)
			}
			assert.OK(t, got.code == 0)
			assert.OK(t, most == want)
		})
	}
}

func TestChecksStartInOrder(t *testing.T) {
	// B frees a slot, and C has to take it before D.
	f := newFixture(t, parallelConfig(2,
		"A", "wait_for d", "B", "true", "C", "test ! -e d", "D", "touch d"))
	got := f.ci()
	assert.OK(t, got.code == 0)
	var started []string
	for line := range strings.Lines(got.stdout) {
		if strings.HasPrefix(line, "--- ") {
			started = append(started, strings.TrimSpace(line))
		}
	}
	assert.OK(t, strings.Join(started, "\n") ==
		"--- [1/4] A started\n--- [2/4] B started\n--- [3/4] C started\n--- [4/4] D started")
	assert.OK(t, !strings.Contains(got.stdout, "\x1b"))
}

func TestParallelOutputIsNotInterleaved(t *testing.T) {
	// The steps take turns, so their writes are interleaved in time.
	f := newFixture(t, parallelConfig(2,
		"A", "echo a1; touch 1; wait_for 2; echo a2 >&2; touch 3; wait_for 4; printf a3",
		"B", "wait_for 1; echo b1; touch 2; wait_for 3; echo b2 >&2; touch 4; exit 3"))
	got := f.ci("--no-signoff")
	assert.OK(t, got.code == 1)
	assert.OK(t, got.stderr == "")
	assert.OK(t, matches(`^=== \[1/2\] A\n==> \[1/1\] A\na1\na2\na3\n<== passed in `, got.stdout))
	assert.OK(t, matches(`^=== \[2/2\] B\n==> \[1/1\] B\nb1\nb2\n<== failed \(exit 3\) in `, got.stdout))
}

func TestParallelStepDoesNotWaitForBackgroundProcess(t *testing.T) {
	f := newFixture(t, parallelConfig(2, "A", "sleep 60 & echo $! > pid; echo done", "B", "true"))
	started := time.Now()
	got := f.ci()
	syscall.Kill(f.pid(), syscall.SIGKILL)
	assert.OK(t, time.Since(started) < 10*time.Second)
	assert.OK(t, got.code == 0)
	assert.OK(t, strings.Contains(got.stdout, "\ndone\n<== passed"))
}

func TestParallelContinuesAfterFailure(t *testing.T) {
	f := newFixture(t, parallelConfig(2, "Bad", "exit 7", "Good", "true", "Later", "echo reached"))
	got := f.ci()
	assert.OK(t, got.code == 1)
	assert.OK(t, strings.Contains(got.stdout, "\nreached\n"))
	assert.OK(t, strings.Contains(got.stdout, "\nFailed: Bad / Bad\n2/3 checks passed"))
}

func TestParallelFailFast(t *testing.T) {
	const slow = "trap 'echo cleaned up; exit 1' TERM; sleep 60 & echo $! > pid; touch ready; wait"
	for name, bad := range map[string]string{
		"exit":    "run: |\n          " + waitFor + "wait_for ready; exit 7",
		"timeout": "run: sleep 60\n        timeout: 2s",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, parallelConfig(2, "Slow", slow)+groupedCheck("Bad", bad+`
      - {name: Same check, run: touch reached}`)+
				groupedCheck("Later", "run: touch reached"))
			started := time.Now()
			got := f.ci("--fail-fast")
			assert.OK(t, time.Since(started) < 30*time.Second)
			assert.OK(t, got.code == 1)
			assert.OK(t, !f.exists("reached"))
			assert.OK(t, strings.Contains(got.stdout, "\ncleaned up\n<== interrupted in "))
			assert.OK(t, matches(`^  interrupted +Slow `, got.stdout))
			assert.OK(t, matches(`^  (failed|timeout) +Bad `, got.stdout))
			assert.OK(t, matches(`^  not run +Later +-$`, got.stdout))
			assert.OK(t, matches(`^  not run +Same check +-$`, got.stdout))
			assert.OK(t, strings.Contains(got.stdout, "\nFailed: Bad / Bad\n0/3 checks passed"))
			assert.OK(t, gone(f.pid()))
		})
	}
}

func TestParallelFailFastWhenStepCannotStart(t *testing.T) {
	f := newFixture(t, parallelConfig(3, "Slow", "sleep 60")+
		groupedCheck("Bad", "run: [ci-test-no-such-command]")+
		groupedCheck("Later", "run: touch reached"))
	got := f.ci("--fail-fast")
	assert.OK(t, got.code == 1)
	assert.OK(t, !f.exists("reached"))
	assert.OK(t, matches(`^  interrupted +Slow `, got.stdout))
	assert.OK(t, matches(`^  failed +Bad .*executable file not found`, got.stdout))
	assert.OK(t, matches(`^  not run +Later `, got.stdout))
}

func TestParallelTimeout(t *testing.T) {
	f := newFixture(t, `
checks:
  - name: Slow
    steps:
      - name: Hang
        run: echo partial; sleep 60 & echo $! > pid; wait
        timeout: 500ms
      - name: Next
        run: echo next
  - name: Good
    steps:
      - name: Good
        run: sleep 1; echo reached
`)
	started := time.Now()
	got := f.ci()
	assert.OK(t, time.Since(started) < 30*time.Second)
	assert.OK(t, got.code == 1)
	assert.OK(t, strings.Contains(got.stdout, "=== [1/2] Slow\n==> [1/2] Hang\npartial\n<== timeout (after 500ms) in "))
	assert.OK(t, matches(`^  passed +Good `, got.stdout))
	assert.OK(t, strings.Contains(got.stdout, "==> [2/2] Next\nnext\n<== passed in "))
	assert.OK(t, matches(`^  failed +Slow .*\n  timeout +Hang .*  after 500ms\n  passed +Next `, got.stdout))
	assert.OK(t, strings.Contains(got.stdout, "\nFailed: Slow / Hang\n1/2 checks passed"))
	assert.OK(t, gone(f.pid()))
}

func TestSignalStopsParallelChecks(t *testing.T) {
	f := newFixture(t, parallelConfig(2,
		"A", "echo $$ > pid; touch a; sleep 60",
		"B", "touch b; sleep 60",
		"Later", "touch reached"))
	cmd, stdout, _ := f.command(".")
	must(t, cmd.Start())
	ready := eventually(func() bool { return f.exists("a") && f.exists("b") })
	must(t, cmd.Process.Signal(syscall.SIGINT))
	cmd.Wait()
	assert.OK(t, ready)
	assert.OK(t, cmd.ProcessState.ExitCode() == 130)
	assert.OK(t, !f.exists("reached"))
	assert.OK(t, matches(`^  interrupted +A .*\n  interrupted +A .*\n  interrupted +B .*\n  interrupted +B .*\n  not run +Later `, stdout.String()))
	assert.OK(t, gone(f.pid()))
}

func TestSelectInParallel(t *testing.T) {
	f := newFixture(t, parallelConfig(2, "A", "touch a", "B", "touch b", "C", "touch c"))
	got := f.ci("--check", "a", "--check", "C")
	assert.OK(t, got.code == 0)
	assert.OK(t, f.exists("a") && !f.exists("b") && f.exists("c"))
	assert.OK(t, strings.Contains(got.stdout, "\n2/2 checks passed in "))
}

// inTerminal runs ci in a terminal and returns what it writes there.
func (f *fixture) inTerminal() string {
	f.t.Helper()
	exe, err := os.Executable()
	must(f.t, err)
	args := []string{"-q", "-e", "-c", "exec '" + exe + "'", "/dev/null"}
	if runtime.GOOS == "darwin" {
		args = []string{"-q", "/dev/null", exe}
	}
	cmd := exec.Command("script", args...)
	cmd.Dir = f.repo
	cmd.Env = append(f.env, "TERM=xterm")
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("script: %v\n%s", err, out)
	}
	return string(out)
}

func TestProgressLineEscapesControlCharacters(t *testing.T) {
	f := newFixture(t, parallelConfig(2, `"a\nb\r\e[2Jc"`, "sleep 1", "Other", "sleep 1"))
	out := f.inTerminal()
	assert.OK(t, strings.Contains(out, `Running: a\nb\r\x1b[2Jc 0s, Other 0s`))
	// Line wrapping is off exactly while ci writes the progress line.
	for _, rest := range strings.Split(out, "\x1b[?7l")[1:] {
		line, _, found := strings.Cut(rest, "\x1b[?7h")
		assert.OK(t, found)
		assert.OK(t, !strings.ContainsAny(line, "\n\r\x1b"))
	}
}

func TestParallelFailFastStopsOthersWhenTimeoutFires(t *testing.T) {
	// Stubborn needs the whole grace period to stop after its timeout.
	f := newFixture(t, `
groups:
  g: {concurrency: 3}
checks:
  - {name: Stubborn, group: g, steps: [{name: s, run: trap '' TERM; sleep 60, timeout: 1s}]}
  - {name: Slow, group: g, steps: [{name: s, run: sleep 60}]}
  - {name: Short, group: g, steps: [{name: s, run: sleep 3}]}
  - {name: Later, group: g, steps: [{name: s, run: touch reached}]}
`)
	got := f.ci("--fail-fast")
	assert.OK(t, got.code == 1)
	assert.OK(t, !f.exists("reached"))
	assert.OK(t, matches(`^  failed +Stubborn .*\n  timeout +s .*  after 1s$`, got.stdout))
	assert.OK(t, matches(`^  interrupted +Slow `, got.stdout))
	assert.OK(t, matches(`^  interrupted +Short `, got.stdout))
	assert.OK(t, matches(`^  not run +Later `, got.stdout))
	// Slow stopped while Stubborn was still in its grace period.
	slow, stubborn := strings.Index(got.stdout, "=== [2/4] Slow"), strings.Index(got.stdout, "=== [1/4] Stubborn")
	assert.OK(t, slow >= 0 && slow < stubborn)
}

// startWithPipe starts cmd and returns the end of the pipe that reads its stdout.
func (f *fixture) startWithPipe(cmd *exec.Cmd) *os.File {
	f.t.Helper()
	r, w, err := os.Pipe()
	must(f.t, err)
	f.t.Cleanup(func() { r.Close() })
	cmd.Stdout = w
	must(f.t, cmd.Start())
	f.t.Cleanup(func() { cmd.Process.Kill() })
	w.Close()
	return r
}

// startStalled starts ci with a stdout that nobody reads, and waits until the
// output of the check Big fills it.
func (f *fixture) startStalled(args ...string) (*exec.Cmd, *bufio.Reader) {
	f.t.Helper()
	cmd, _, _ := f.command(".", args...)
	return cmd, f.stall(cmd)
}

// stall starts cmd as startStalled does.
func (f *fixture) stall(cmd *exec.Cmd) *bufio.Reader {
	f.t.Helper()
	r := f.startWithPipe(cmd)
	// ci is stuck in the middle of the block once its header has arrived.
	stdout := bufio.NewReaderSize(r, 16)
	for {
		line, err := stdout.ReadString('\n')
		must(f.t, err)
		if strings.HasPrefix(line, "==> [1/") {
			return stdout
		}
	}
}

// big writes more than a pipe can hold.
const big = "head -c 1000000 /dev/zero | tr '\\0' x"

func TestParallelFailFastWithStalledOutput(t *testing.T) {
	f := newFixture(t, parallelConfig(3,
		"Big", "wait_for pid; "+big,
		"Slow", "echo $$ > pid.new; mv pid.new pid; exec sleep 60",
		"Bad", "wait_for go; exit 7",
		"Later", "touch later; wait_for never",
		"Last", "touch reached"))
	cmd, stdout := f.startStalled("--fail-fast")
	assert.OK(t, eventually(func() bool { return f.exists("later") }))
	f.write("go", "")
	assert.OK(t, gone(f.pid()))

	rest, err := io.ReadAll(stdout)
	must(t, err)
	cmd.Wait()
	assert.OK(t, cmd.ProcessState.ExitCode() == 1)
	assert.OK(t, !f.exists("reached"))
	assert.OK(t, strings.Count(string(rest), "x") > 999_000)
	assert.OK(t, matches(`^  passed +Big .*\n  passed +Big .*\n  interrupted +Slow .*\n  interrupted +Slow .*\n  failed +Bad .*\n  failed +Bad .*\n  interrupted +Later .*\n  interrupted +Later .*\n  not run +Last `, string(rest)))
}

func TestSignalWithStalledOutput(t *testing.T) {
	config := parallelConfig(2,
		"Big", "wait_for pid; "+big,
		"Slow", "echo $$ > pid.new; mv pid.new pid; exec sleep 60",
		"Later", "touch later; exec sleep 60",
		"Last", "touch reached")

	t.Run("once", func(t *testing.T) {
		f := newFixture(t, config)
		cmd, stdout := f.startStalled()
		assert.OK(t, eventually(func() bool { return f.exists("later") }))
		must(t, cmd.Process.Signal(syscall.SIGINT))
		assert.OK(t, gone(f.pid()))
		_, err := io.Copy(io.Discard, stdout)
		must(t, err)
		cmd.Wait()
		assert.OK(t, cmd.ProcessState.ExitCode() == 130)
		assert.OK(t, !f.exists("reached"))
	})

	t.Run("until ci exits", func(t *testing.T) {
		f := newFixture(t, config)
		tmp := t.TempDir()
		f.setenv("TMPDIR", tmp)
		cmd, _ := f.startStalled()
		exited := make(chan struct{})
		go func() {
			cmd.Wait()
			close(exited)
		}()
		assert.OK(t, eventually(func() bool {
			cmd.Process.Signal(syscall.SIGINT)
			select {
			case <-exited:
				return true
			default:
				return false
			}
		}))
		assert.OK(t, cmd.ProcessState.ExitCode() == 130)
		assert.OK(t, gone(f.pid()))
		assert.OK(t, isEmpty(t, tmp))
	})
}

func isEmpty(t *testing.T, dir string) bool {
	t.Helper()
	entries, err := os.ReadDir(dir)
	must(t, err)
	return len(entries) == 0
}

func TestStalledOutputDoesNotHoldFileDescriptors(t *testing.T) {
	checks := []string{"Big", big}
	for i := range 56 {
		checks = append(checks, fmt.Sprintf("Check %d", i), fmt.Sprintf("echo output %d", i))
	}
	checks = append(checks, "Last", "touch last")
	f := newFixture(t, parallelConfig(2, checks...))
	tmp := t.TempDir()
	f.setenv("TMPDIR", tmp)

	cmd, _, _ := f.command(".")
	cmd.Args = append([]string{"sh", "-c", `ulimit -n 32; exec "$0" "$@"`}, cmd.Path)
	cmd.Path = "/bin/sh"
	stdout := f.stall(cmd)
	// Every check can run while the output of the first one is still waiting.
	assert.OK(t, eventually(func() bool { return f.exists("last") }))
	rest, err := io.ReadAll(stdout)
	must(t, err)
	cmd.Wait()
	assert.OK(t, cmd.ProcessState.ExitCode() == 0)
	assert.OK(t, strings.Contains(string(rest), "\n58/58 checks passed in "))
	assert.OK(t, strings.Contains(string(rest), "] Check 55\noutput 55\n<== passed"))
	assert.OK(t, isEmpty(t, tmp))
}

func TestSignoffChecksBeforeStepStarts(t *testing.T) {
	// The first step leaves a process that fills stdout, so ci gets stuck when
	// it prints the result of the step.
	f := newSignoffFixture(t, `
checks:
  - name: Main
    steps:
      - {name: Big, run: "(`+strings.ReplaceAll(big, `\`, `\\`)+`) & sleep 1"}
      - {name: Move, run: mv new.txt ../moved.txt}
`)
	cmd, _, stderr := f.command(".", "--signoff")
	stdout := f.stall(cmd)
	time.Sleep(3 * time.Second) // Let ci finish the check after the step.
	f.write("new.txt", "")
	_, err := io.Copy(io.Discard, stdout)
	must(t, err)
	cmd.Wait()
	assert.OK(t, f.exists("../moved.txt"))
	assert.OK(t, cmd.ProcessState.ExitCode() == 1)
	assert.OK(t, stderr.String() == `ci: no signoff for "Main": the working tree had uncommitted changes during the run`+"\n")
	assert.OK(t, f.request() == nil)
}

func TestSignoffChecksAfterOutputAndPushCheck(t *testing.T) {
	const want = ": the working tree had uncommitted changes during the run\n"

	t.Run("output", func(t *testing.T) {
		f := newSignoffFixture(t, parallelConfig(2, "Big", big, "Other", "true"))
		cmd, _, stderr := f.command(".", "--signoff")
		stdout := f.stall(cmd)
		// Let ci look at the working tree after the last check.
		time.Sleep(2 * time.Second)
		f.write("new.txt", "")
		_, err := io.Copy(io.Discard, stdout)
		must(t, err)
		cmd.Wait()
		assert.OK(t, cmd.ProcessState.ExitCode() == 1)
		assert.OK(t, stderr.String() == `ci: no signoff for "Big", "Other"`+want)
		assert.OK(t, f.request() == nil)
	})

	t.Run("push check", func(t *testing.T) {
		f := newSignoffFixture(t, signoffSteps)
		f.setenv("GH_HOOK", "touch new.txt")
		got := f.ci("--signoff")
		assert.OK(t, f.exists("new.txt"))
		assert.OK(t, got.code == 1)
		assert.OK(t, got.stderr == `ci: no signoff for "Main"`+want)
		assert.OK(t, f.request() == nil)
	})
}

func TestClosedStdoutStopsParallelChecks(t *testing.T) {
	const slow = "echo $$ > pid.new; mv pid.new pid; exec sleep 60"
	for name, script := range map[string]string{
		"before a block": "wait_for pid go; echo hi",
		"in a block":     "wait_for pid; " + big,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, parallelConfig(2, "First", script, "Slow", slow, "Later", "wait_for never", "Last", "touch reached"))
			tmp := t.TempDir()
			f.setenv("TMPDIR", tmp)
			cmd, _, stderr := f.command(".")
			r := f.startWithPipe(cmd)
			assert.OK(t, eventually(func() bool { return f.exists("pid") }))
			if name == "in a block" {
				time.Sleep(time.Second) // Let the block fill the pipe.
			}
			r.Close()
			f.write("go", "")
			cmd.Wait()
			assert.OK(t, cmd.ProcessState.ExitCode() == 128+int(syscall.SIGPIPE))
			assert.OK(t, stderr.String() == "")
			assert.OK(t, gone(f.pid()))
			assert.OK(t, !f.exists("reached"))
			assert.OK(t, isEmpty(t, tmp))
		})
	}
}

func TestClosedStdoutStopsSingleCheck(t *testing.T) {
	f := newFixture(t, parallelConfig(1, "First", "touch ready; wait_for go")+
		"      - {name: Later, run: touch reached}\n")
	cmd, _, _ := f.command(".")
	r := f.startWithPipe(cmd)
	assert.OK(t, eventually(func() bool { return f.exists("ready") }))
	r.Close()
	f.write("go", "")
	cmd.Wait()
	assert.OK(t, cmd.ProcessState.ExitCode() == 128+int(syscall.SIGPIPE))
	assert.OK(t, !f.exists("reached"))
}

func TestStepsDoNotIgnoreSIGPIPE(t *testing.T) {
	for _, args := range [][]string{{"--check", "Pipe"}, nil} {
		f := newFixture(t, parallelConfig(2, "Pipe", "kill -PIPE $$; echo reached", "Other", "true"))
		got := f.ci(args...)
		assert.OK(t, got.code == 1)
		assert.OK(t, matches(`^  failed +Pipe .*  signal: broken pipe$`, got.stdout))
	}
}

// brokenStdout returns files that fail when ci writes to them, with the exit
// code and the error that ci should report.
func brokenStdout(t *testing.T) map[*os.File]outcome {
	t.Helper()
	r, closed, err := os.Pipe()
	must(t, err)
	r.Close()
	readOnly, err := os.Open(os.DevNull)
	must(t, err)
	t.Cleanup(func() {
		closed.Close()
		readOnly.Close()
	})
	return map[*os.File]outcome{
		closed:   {code: 128 + int(syscall.SIGPIPE)},
		readOnly: {code: 1, stderr: "ci: cannot write the output: write /dev/stdout: bad file descriptor\n"},
	}
}

func TestBrokenStdoutStopsRun(t *testing.T) {
	for file, want := range brokenStdout(t) {
		for _, args := range [][]string{{"--check", "A"}, nil} {
			f := newFixture(t, parallelConfig(1, "A", "sleep 1")+
				"      - {name: Next, run: touch reached}\n"+groupedCheck("Later", "run: touch reached"))
			cmd, _, stderr := f.command(".", args...)
			cmd.Stdout = file
			cmd.Run()
			assert.OK(t, cmd.ProcessState.ExitCode() == want.code)
			assert.OK(t, stderr.String() == want.stderr)
			assert.OK(t, !f.exists("reached"))
		}
	}
}

func TestBrokenStdoutFailsListAndHelp(t *testing.T) {
	f := newFixture(t, oneStep("A", "run: ls"))
	for file, want := range brokenStdout(t) {
		for _, arg := range []string{"--list", "--help"} {
			cmd, _, stderr := f.command(".", arg)
			cmd.Stdout = file
			cmd.Run()
			assert.OK(t, cmd.ProcessState.ExitCode() == want.code)
			assert.OK(t, stderr.String() == want.stderr)
		}
	}
}
