package main

import (
	"fmt"
	"os"
	"path/filepath"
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

func TestChecksWithoutGroupRunConcurrently(t *testing.T) {
	t.Parallel()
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
	got := f.run()
	assert.OK(t, got.code == 0)
}

func TestFullGroupDoesNotHoldBackOthers(t *testing.T) {
	t.Parallel()
	// B has to wait for A, which has to wait for C and D.
	f := newFixture(t, parallelConfig(1, "A", "wait_for c d; test ! -e b", "B", "touch b")+`
  - {name: C, steps: [{name: s, run: touch c}]}
  - {name: D, group: h, steps: [{name: s, run: touch d}]}
`)
	config, err := os.ReadFile(filepath.Join(f.repo, "ci.yaml"))
	must(t, err)
	f.write("ci.yaml", strings.Replace(string(config), "groups:\n", "groups:\n  h: {concurrency: 1}\n", 1))
	got := f.run()
	assert.OK(t, got.code == 0)
}

func TestParallelLimit(t *testing.T) {
	t.Parallel()
	// Each step records how many steps are running, itself included.
	const script = `mkdir "run.$$"; ls -d run.* | wc -l >> counts; sleep 0.3; ls -d run.* | wc -l >> counts; rmdir "run.$$"`
	for limit, want := range map[int]string{1: "1", 2: "2", 3: "3"} {
		t.Run(want, func(t *testing.T) {
			f := newFixture(t, parallelConfig(limit,
				"A", script, "B", script, "C", script, "D", script, "E", script, "F", script))
			got := f.run()
			data, err := os.ReadFile(filepath.Join(f.tree(), "counts"))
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
	t.Parallel()
	// B frees a slot, and C has to take it before D.
	f := newFixture(t, parallelConfig(2,
		"A", "wait_for d", "B", "true", "C", "test ! -e d", "D", "touch d"))
	got := f.run()
	assert.OK(t, got.code == 0)
}

func TestParallelStepDoesNotWaitForBackgroundProcess(t *testing.T) {
	t.Parallel()
	f := newFixture(t, parallelConfig(2, "A", "sleep 60 & echo $! > pid; echo done", "B", "true"))
	started := time.Now()
	got := f.run()
	assert.OK(t, gone(f.pid())) // The runner stopped it after the last step.
	assert.OK(t, time.Since(started) < 10*time.Second)
	assert.OK(t, got.code == 0)
	assert.OK(t, strings.Contains(got.stdout, "\ndone\n<== passed"))
}

func TestParallelContinuesAfterFailure(t *testing.T) {
	t.Parallel()
	f := newFixture(t, parallelConfig(2, "Bad", "exit 7", "Good", "true", "Later", "echo reached"))
	got := f.run()
	assert.OK(t, got.code == 1)
	assert.OK(t, strings.Contains(got.stdout, "\nreached\n"))
	assert.OK(t, strings.Contains(got.stdout, "\nFailed: Bad / Bad\n2/3 checks passed"))
}

func TestParallelFailFast(t *testing.T) {
	t.Parallel()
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
			got := f.run("--fail-fast")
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
	t.Parallel()
	f := newFixture(t, parallelConfig(3, "Slow", "sleep 60")+
		groupedCheck("Bad", "run: [ci-test-no-such-command]")+
		groupedCheck("Later", "run: touch reached"))
	got := f.run("--fail-fast")
	assert.OK(t, got.code == 1)
	assert.OK(t, !f.exists("reached"))
	assert.OK(t, matches(`^  interrupted +Slow `, got.stdout))
	assert.OK(t, matches(`^  failed +Bad .*executable file not found`, got.stdout))
	assert.OK(t, matches(`^  not run +Later `, got.stdout))
}

func TestParallelTimeout(t *testing.T) {
	t.Parallel()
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
	got := f.run()
	assert.OK(t, time.Since(started) < 30*time.Second)
	assert.OK(t, got.code == 1)
	assert.OK(t, strings.Contains(got.stdout, "=== Slow\n==> [1/2] Hang\npartial\n<== timeout (after 500ms) in "))
	assert.OK(t, matches(`^  passed +Good `, got.stdout))
	assert.OK(t, strings.Contains(got.stdout, "==> [2/2] Next\nnext\n<== passed in "))
	assert.OK(t, matches(`^  failed +Slow .*\n  timeout +Hang .*  after 500ms\n  passed +Next `, got.stdout))
	assert.OK(t, strings.Contains(got.stdout, "\nFailed: Slow / Hang\n1/2 checks passed"))
	assert.OK(t, gone(f.pid()))
}

func TestSelectInParallel(t *testing.T) {
	t.Parallel()
	f := newFixture(t, parallelConfig(2, "A", "touch a", "B", "touch b", "C", "touch c"))
	got := f.run("--check", "a", "--check", "C")
	assert.OK(t, got.code == 0)
	assert.OK(t, f.exists("a") && !f.exists("b") && f.exists("c"))
	assert.OK(t, strings.Contains(got.stdout, "\n2/2 checks passed in "))
}

func TestParallelFailFastStopsOthersWhenTimeoutFires(t *testing.T) {
	t.Parallel()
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
	got := f.run("--fail-fast")
	assert.OK(t, got.code == 1)
	assert.OK(t, !f.exists("reached"))
	assert.OK(t, matches(`^  failed +Stubborn .*\n  timeout +s .*  after 1s$`, got.stdout))
	assert.OK(t, matches(`^  interrupted +Slow `, got.stdout))
	assert.OK(t, matches(`^  interrupted +Short `, got.stdout))
	assert.OK(t, matches(`^  not run +Later `, got.stdout))
}

func TestStepsDoNotIgnoreSIGPIPE(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"--check", "Pipe"}, nil} {
		f := newFixture(t, parallelConfig(2, "Pipe", "kill -PIPE $$; echo reached", "Other", "true"))
		got := f.run(args...)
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

func TestEachCheckHasItsOwnLog(t *testing.T) {
	t.Parallel()
	// The steps take turns, so their writes are interleaved in time.
	f := newFixture(t, parallelConfig(2,
		"A", "echo a1; touch 1; wait_for 2; echo a2 >&2; touch 3; wait_for 4; printf a3",
		"B", "wait_for 1; echo b1; touch 2; wait_for 3; echo b2 >&2; touch 4; exit 3")+
		"      - {name: Next, run: printf partial}\n")
	got := f.run("--no-signoff")
	assert.OK(t, got.code == 1)
	assert.OK(t, got.stderr == "")
	const took = ` in \d+\.\d\ds\n\n`
	a := `==> \[1/1\] A\na1\na2\na3\n<== passed` + took
	b := `==> \[1/2\] B\nb1\nb2\n<== failed \(exit 3\)` + took + `==> \[2/2\] Next\npartial\n<== passed` + took
	for name, want := range map[string]string{"A": a, "B": b} {
		data, err := os.ReadFile(filepath.Join(f.store.runDir(1), name+".log"))
		must(t, err)
		assert.OK(t, matches(`\A`+want+`\z`, string(data)))
		assert.OK(t, f.ci("logs", "1", "--check", strings.ToLower(name)).stdout == string(data))
	}
	assert.OK(t, matches(`\A=== A\n`+a+`=== B\n`+b+`Summary\n`, got.stdout))
	assert.OK(t, matches(`^Summary\n  passed +A .*\n  passed +A .*\n  failed +B .*\n  failed +B .*  exit 3\n  passed +Next .*\n`+
		`Failed: B / B\n1/2 checks passed in \d+\.\d\ds\n\z`, got.stdout))
}
