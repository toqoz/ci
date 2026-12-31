package main

import (
	"fmt"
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

// parallelConfig returns a config with one group. steps alternates names and
// scripts. The scripts can call wait_for.
func parallelConfig(limit int, steps ...string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "groups:\n  - name: Group\n    parallel: %d\n    steps:\n", limit)
	for i := 0; i < len(steps); i += 2 {
		fmt.Fprintf(&b, "      - name: %s\n        run: |\n          %s%s\n", steps[i], waitFor, steps[i+1])
	}
	return b.String()
}

func (f *fixture) exists(name string) bool {
	_, err := os.Stat(filepath.Join(f.repo, name))
	return err == nil
}

func TestGroupsRunInOrder(t *testing.T) {
	f := newFixture(t, `
groups:
  - name: Z
    parallel: 2
    steps:
      - {name: Slow, run: sleep 0.5; echo slow >> log}
      - {name: Fast, run: echo fast >> log}
  - name: A
    steps:
      - {name: Middle, run: echo middle >> log}
  - name: M
    parallel: 2
    steps:
      - {name: Last, run: echo last >> log}
`)
	got := f.ci()
	log, err := os.ReadFile(filepath.Join(f.repo, "log"))
	must(t, err)
	assert.OK(t, got.code == 0)
	assert.OK(t, string(log) == "fast\nslow\nmiddle\nlast\n")
	// The blocks are in the order of completion, the summary is not.
	assert.OK(t, strings.Index(got.stdout, "==> [2/4] Fast") < strings.Index(got.stdout, "==> [1/4] Slow"))
	assert.OK(t, matches(`^Summary\n  passed +Slow .*\n  passed +Fast .*\n  passed +Middle .*\n  passed +Last .*\n4/4 passed`, got.stdout))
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

func TestParallelStepsStartInOrder(t *testing.T) {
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
	got := f.ci()
	assert.OK(t, got.code == 1)
	assert.OK(t, got.stderr == "")
	assert.OK(t, matches(`^==> \[1/2\] A\na1\na2\na3\n<== passed in `, got.stdout))
	assert.OK(t, matches(`^==> \[2/2\] B\nb1\nb2\n<== failed \(exit 3\) in `, got.stdout))
}

func TestParallelStepDoesNotWaitForBackgroundProcess(t *testing.T) {
	f := newFixture(t, parallelConfig(2, "A", "sleep 60 & echo $! > pid; echo done"))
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
	assert.OK(t, strings.Contains(got.stdout, "\nFailed: Bad\n2/3 passed"))
}

func TestParallelFailFast(t *testing.T) {
	const slow = "trap 'echo cleaned up; exit 1' TERM; sleep 60 & echo $! > pid; touch ready; wait"
	for name, bad := range map[string]string{
		"exit":    "run: |\n          " + waitFor + "wait_for ready; exit 7",
		"timeout": "run: sleep 60\n        timeout: 2s",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, parallelConfig(2, "Slow", slow)+
				"      - name: Bad\n        "+bad+`
      - {name: Later, run: touch reached}
  - {name: Next, steps: [{name: Other, run: touch reached}]}
`)
			started := time.Now()
			got := f.ci("--fail-fast")
			assert.OK(t, time.Since(started) < 30*time.Second)
			assert.OK(t, got.code == 1)
			assert.OK(t, !f.exists("reached"))
			assert.OK(t, strings.Contains(got.stdout, "\ncleaned up\n<== interrupted in "))
			assert.OK(t, matches(`^  interrupted +Slow `, got.stdout))
			assert.OK(t, matches(`^  (failed|timeout) +Bad `, got.stdout))
			assert.OK(t, matches(`^  not run +Later +-$`, got.stdout))
			assert.OK(t, matches(`^  not run +Other +-$`, got.stdout))
			assert.OK(t, strings.Contains(got.stdout, "\nFailed: Bad\n0/4 passed"))
			assert.OK(t, gone(f.pid()))
		})
	}
}

func TestParallelFailFastWhenStepCannotStart(t *testing.T) {
	f := newFixture(t, parallelConfig(3, "Slow", "sleep 60")+`
      - {name: Bad, run: [ci-test-no-such-command]}
      - {name: Later, run: touch reached}
`)
	got := f.ci("--fail-fast")
	assert.OK(t, got.code == 1)
	assert.OK(t, !f.exists("reached"))
	assert.OK(t, matches(`^  interrupted +Slow `, got.stdout))
	assert.OK(t, matches(`^  failed +Bad .*executable file not found`, got.stdout))
	assert.OK(t, matches(`^  not run +Later `, got.stdout))
}

func TestParallelTimeout(t *testing.T) {
	f := newFixture(t, `
groups:
  - name: Group
    parallel: 2
    steps:
      - name: Slow
        run: echo partial; sleep 60 & echo $! > pid; wait
        timeout: 500ms
      - name: Good
        run: sleep 1; echo reached
`)
	started := time.Now()
	got := f.ci()
	assert.OK(t, time.Since(started) < 30*time.Second)
	assert.OK(t, got.code == 1)
	assert.OK(t, strings.Contains(got.stdout, "==> [1/2] Slow\npartial\n<== timeout (after 500ms) in "))
	assert.OK(t, matches(`^  passed +Good `, got.stdout))
	assert.OK(t, strings.Contains(got.stdout, "\nFailed: Slow\n1/2 passed"))
	assert.OK(t, gone(f.pid()))
}

func TestSignalStopsParallelGroup(t *testing.T) {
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
	assert.OK(t, matches(`^  interrupted +A .*\n  interrupted +B .*\n  not run +Later `, stdout.String()))
	assert.OK(t, gone(f.pid()))
}

func TestSelectInParallelGroup(t *testing.T) {
	f := newFixture(t, parallelConfig(2, "A", "touch a", "B", "touch b", "C", "touch c")+
		"  - {name: Other, steps: [{name: D, run: touch d}]}\n")
	got := f.ci("--step", "a", "--step", "C")
	assert.OK(t, got.code == 0)
	assert.OK(t, f.exists("a") && !f.exists("b") && f.exists("c") && !f.exists("d"))
	assert.OK(t, strings.Contains(got.stdout, "\n2/2 passed in "))

	got = f.ci("--group", "group")
	assert.OK(t, got.code == 0)
	assert.OK(t, f.exists("b") && !f.exists("d"))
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
