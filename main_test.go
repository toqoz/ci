package main

import (
	"bytes"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/toqoz/gopwt/v3/assert"
)

// TestMain lets the tests run this binary as ci.
func TestMain(m *testing.M) {
	// A daemon starts without environment variables.
	if os.Getenv("CI_TEST_RUN_MAIN") != "" || len(os.Args) > 1 && slices.Contains([]string{daemonCommand, launchCommand}, os.Args[1]) {
		main()
	}
	os.Exit(m.Run())
}

type fixture struct {
	t    *testing.T
	repo string
	env  []string
	// exe is the program to run as ci. The default is this one.
	exe string
	// store is the state directory of the test.
	store *store
}

type outcome struct {
	code   int
	stdout string
	stderr string
}

func newFixture(t *testing.T, config string) *fixture {
	t.Helper()
	f := &fixture{t: t, repo: filepath.Join(t.TempDir(), "repo")}
	must(t, os.Mkdir(f.repo, 0o755))
	for _, entry := range os.Environ() {
		// A hook that runs these tests may export GIT_DIR and similar variables.
		if !strings.HasPrefix(entry, "GIT_") && !strings.HasPrefix(entry, "CI=") {
			f.env = append(f.env, entry)
		}
	}
	f.setenv("CI_TEST_RUN_MAIN", "1")
	// With -race, every process would otherwise sleep for a second at its end.
	f.setenv("GORACE", "atexit_sleep_ms=0")
	f.setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	f.setenv("GIT_CONFIG_NOSYSTEM", "1")
	f.git("init", "-q", "-b", "main")
	f.write("ci.yaml", config)
	f.commit()
	f.useState(t.TempDir())
	return f
}

// useState sets the state directory. At the end of the test, it stops the
// daemon.
func (f *fixture) useState(dir string) {
	f.setenv("XDG_STATE_HOME", dir)
	f.store = &store{dir: filepath.Join(dir, "ci")}
	f.t.Cleanup(func() {
		// Without the queue, a signal does not make it start another one.
		runs, _ := f.store.all()
		for _, r := range slices.Backward(runs) {
			if r.State == queued {
				f.ci("cancel", strconv.Itoa(r.ID))
			}
		}
		assert.OK(f.t, eventually(func() bool {
			// The PID is 0 while a daemon starts. That would mean this process group.
			if pid := f.daemonPID(); pid > 1 && f.daemonActive() {
				syscall.Kill(pid, syscall.SIGTERM)
			}
			// A successor has the first lock until it has the second one.
			return !f.locked(startLockName) && !f.locked(lockName)
		}))
	})
}

func (f *fixture) daemonActive() bool {
	return f.locked(lockName)
}

// locked reports whether a process has locked a file in the state directory.
func (f *fixture) locked(name string) bool {
	path := filepath.Join(f.store.dir, name)
	if _, err := os.Stat(path); err != nil {
		return false
	}
	lock, err := lockFile(path)
	must(f.t, err)
	if lock == nil {
		return true
	}
	lock.Close()
	return false
}

// daemonPID returns the process ID of the daemon, or 0 while it starts.
func (f *fixture) daemonPID() int {
	data, _ := os.ReadFile(filepath.Join(f.store.dir, lockName))
	pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
	return pid
}

// killDaemon kills the daemon without a chance to clean up.
func (f *fixture) killDaemon() {
	f.t.Helper()
	pid := f.daemonPID()
	assert.Require(f.t, pid > 1)
	must(f.t, syscall.Kill(pid, syscall.SIGKILL))
	assert.Require(f.t, eventually(func() bool { return !f.daemonActive() }))
}

func output(dir, name string, args ...string) (string, error) {
	return clientTools().text(dir, name, args...)
}

// commit commits everything in the working tree.
func (f *fixture) commit() {
	f.t.Helper()
	f.git("add", "-A")
	f.git("commit", "-q", "--allow-empty", "-m", "Change")
}

// tree returns the managed working tree of the repository.
func (f *fixture) tree() string {
	f.t.Helper()
	gitDir, err := clientTools().commonGitDir(f.repo)
	must(f.t, err)
	return f.store.worktreePath(gitDir)
}

func (f *fixture) exists(name string) bool {
	_, err := os.Stat(filepath.Join(f.tree(), name))
	return err == nil
}

// touch creates a file for which a step waits.
func (f *fixture) touch(name string) {
	f.t.Helper()
	must(f.t, os.WriteFile(filepath.Join(f.tree(), name), nil, 0o644))
}

// enqueue queues a run and returns its ID.
func (f *fixture) enqueue(args ...string) string {
	f.t.Helper()
	got := f.ci(args...)
	if got.code != 0 {
		f.t.Fatalf("ci %v: %+v", args, got)
	}
	return f.queuedID(got)
}

// queuedID returns the ID from the output of a command that queued a run.
func (f *fixture) queuedID(got outcome) string {
	f.t.Helper()
	match := regexp.MustCompile(`\Arun (\d+) queued\n\z`).FindStringSubmatch(got.stdout)
	if match == nil {
		f.t.Fatalf("unexpected output: %+v", got)
	}
	return match[1]
}

// run commits all changes, queues a run, and waits for it. The result is that
// of ci wait, with the logs before the summary and the messages of both
// commands.
func (f *fixture) run(args ...string) outcome {
	f.t.Helper()
	if f.git("status", "--porcelain") != "" {
		f.commit()
	}
	queued := f.ci(args...)
	if queued.code != 0 {
		return queued
	}
	id := f.queuedID(queued)
	got := f.ci("wait", id)
	got.stdout = f.ci("logs", id).stdout + got.stdout
	got.stderr = queued.stderr + got.stderr
	return got
}

// oneStep returns a config with a single step. The lines of body are the keys
// of the step other than its name.
func oneStep(name, body string) string {
	return "checks:\n  - name: Main\n    steps:\n      - name: " + name +
		"\n        " + strings.ReplaceAll(body, "\n", "\n        ") + "\n"
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) setenv(key, value string) {
	f.env = append(f.env, key+"="+value)
}

func (f *fixture) write(name, content string) {
	f.t.Helper()
	must(f.t, os.WriteFile(filepath.Join(f.repo, name), []byte(content), 0o644))
}

func (f *fixture) command(dir string, args ...string) (*exec.Cmd, *bytes.Buffer, *bytes.Buffer) {
	f.t.Helper()
	exe := f.exe
	if exe == "" {
		var err error
		exe, err = os.Executable()
		must(f.t, err)
	}
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(exe, args...)
	cmd.Dir = filepath.Join(f.repo, dir)
	cmd.Env = f.env
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	// Do not wait forever for a step that outlives ci and holds the pipes.
	cmd.WaitDelay = 10 * time.Second
	return cmd, &stdout, &stderr
}

func (f *fixture) ciIn(dir string, args ...string) outcome {
	f.t.Helper()
	cmd, stdout, stderr := f.command(dir, args...)
	var exit *exec.ExitError
	if err := cmd.Run(); err != nil && !errors.As(err, &exit) {
		f.t.Fatal(err)
	}
	return outcome{cmd.ProcessState.ExitCode(), stdout.String(), stderr.String()}
}

func (f *fixture) ci(args ...string) outcome {
	f.t.Helper()
	return f.ciIn(".", args...)
}

func (f *fixture) git(args ...string) string {
	f.t.Helper()
	cmd := exec.Command("git", append([]string{
		"-c", "user.name=Test", "-c", "user.email=test@example.com",
	}, args...)...)
	cmd.Dir = f.repo
	cmd.Env = f.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// pid reads a process ID that a step wrote to the file "pid".
func (f *fixture) pid() int {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.tree(), "pid"))
	must(f.t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	must(f.t, err)
	return pid
}

func eventually(condition func() bool) bool {
	// This is long, because the tests run in parallel.
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
		if condition() {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

func gone(pid int) bool {
	return eventually(func() bool { return syscall.Kill(pid, 0) == syscall.ESRCH })
}

func matches(pattern, text string) bool {
	return regexp.MustCompile("(?m)" + pattern).MatchString(text)
}

func TestRunsStepsInOrder(t *testing.T) {
	t.Parallel()
	f := newFixture(t, `
checks:
  - name: Main
    steps:
      - name: One
        run: echo first; echo oops >&2
      - name: Two
        run: ["echo", "$HOME and *"]
`)
	got := f.run("--no-signoff")
	assert.OK(t, got.code == 0)
	assert.OK(t, strings.HasPrefix(got.stdout, "==> [1/2] One\nfirst\noops\n<== passed"))
	assert.OK(t, strings.Contains(got.stdout, "\n==> [2/2] Two\n$HOME and *\n"))
	assert.OK(t, got.stderr == "")
	assert.OK(t, matches(`^  passed +Main +\d+\.\d\ds\n  passed +One +\d+\.\d\ds\n  passed +Two +\d+\.\d\ds$`, got.stdout))
	assert.OK(t, matches(`^1/1 checks passed in \d+\.\d\ds$`, got.stdout))
}

func TestContinuesAfterFailure(t *testing.T) {
	t.Parallel()
	f := newFixture(t, `
checks:
  - name: Main
    steps:
      - name: Bad
        run: exit 7
      - name: Killed
        run: kill -KILL $$
      - name: Good
        run: echo reached
`)
	got := f.run()
	assert.OK(t, got.code == 1)
	assert.OK(t, strings.Contains(got.stdout, "\nreached\n"))
	assert.OK(t, matches(`^  failed +Bad .*  exit 7$`, got.stdout))
	assert.OK(t, matches(`^  failed +Killed .*  signal: killed$`, got.stdout))
	assert.OK(t, strings.Contains(got.stdout, "\nFailed: Main / Bad, Main / Killed\n0/1 checks passed"))
}

func TestFailFast(t *testing.T) {
	t.Parallel()
	f := newFixture(t, `
checks:
  - name: Main
    steps:
      - name: Bad
        run: 'false'
      - name: Later
        run: echo reached
`)
	got := f.run("--fail-fast")
	assert.OK(t, got.code == 1)
	assert.OK(t, !strings.Contains(got.stdout, "reached"))
	assert.OK(t, matches(`^  not run +Later +-$`, got.stdout))
}

func TestScriptStopsAtFirstFailingLine(t *testing.T) {
	t.Parallel()
	f := newFixture(t, oneStep("Script", "run: |\n  false\n  echo reached"))
	got := f.run()
	assert.OK(t, got.code == 1)
	assert.OK(t, !strings.Contains(got.stdout, "reached"))
}

func TestStepThatCannotStartFails(t *testing.T) {
	t.Parallel()
	f := newFixture(t, `
checks:
  - name: Main
    steps:
      - name: No command
        run: ["ci-test-no-such-command"]
      - name: No directory
        run: 'true'
        cwd: missing
      - name: Good
        run: 'true'
`)
	got := f.run()
	assert.OK(t, got.code == 1)
	assert.OK(t, strings.Contains(got.stdout, "Failed: Main / No command, Main / No directory\n0/1 checks passed"))
}

func TestCwdEnvAndStdin(t *testing.T) {
	t.Parallel()
	f := newFixture(t, `
checks:
  - name: Main
    steps:
      - name: With
        run: echo "$(basename "$PWD") $CI"
        cwd: sub
        env:
          CI: "true"
      - name: Without
        run: cat; echo "$(basename "$PWD") ${CI-unset}"
`)
	must(t, os.Mkdir(filepath.Join(f.repo, "sub"), 0o755))
	f.write("sub/file", "")
	got := f.run()
	assert.OK(t, got.code == 0)
	assert.OK(t, strings.Contains(got.stdout, "\nsub true\n"))
	assert.OK(t, matches(`^repo-[0-9a-f]{12} unset$`, got.stdout))
}

func TestFindsProgramInStepPath(t *testing.T) {
	f := newFixture(t, `
checks:
  - name: Main
    steps:
      - name: Step PATH
        run: ["tool", "a b"]
        env:
          PATH: "tools:/usr/bin:/bin"
      - name: Own PATH
        run: ["tool"]
      - name: Not in step PATH
        run: ["tool"]
        env:
          PATH: "/usr/bin:/bin"
      - name: Relative to cwd
        run: ["./tool"]
        cwd: tools
`)
	bin := t.TempDir()
	must(t, os.Mkdir(filepath.Join(f.repo, "tools"), 0o755))
	must(t, os.WriteFile(filepath.Join(bin, "tool"), []byte("#!/bin/sh\necho own\n"), 0o755))
	must(t, os.WriteFile(filepath.Join(f.repo, "tools", "tool"), []byte("#!/bin/sh\necho \"step $1\"\n"), 0o755))
	f.setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	got := f.run()
	assert.OK(t, got.code == 1)
	assert.OK(t, strings.Contains(got.stdout, "] Step PATH\nstep a b\n"))
	assert.OK(t, strings.Contains(got.stdout, "] Own PATH\nown\n"))
	assert.OK(t, strings.Contains(got.stdout, "] Relative to cwd\nstep \n"))
	assert.OK(t, strings.Contains(got.stdout, "\nFailed: Main / Not in step PATH\n0/1 checks passed"))
}

func TestStepPathsFollowSymlinks(t *testing.T) {
	f := newFixture(t, "")
	// The system resolves link/.. to other. Removing ".." from the text gives
	// the repository, which has a tool with the same name.
	other := filepath.Join(f.repo, "..", "other")
	must(t, os.MkdirAll(filepath.Join(other, "sub"), 0o755))
	must(t, os.Symlink(filepath.Join(other, "sub"), filepath.Join(f.repo, "link")))
	must(t, os.WriteFile(filepath.Join(other, "tool"), []byte("#!/bin/sh\necho right\n"), 0o755))
	must(t, os.WriteFile(filepath.Join(f.repo, "tool"), []byte("#!/bin/sh\necho wrong\n"), 0o755))

	for name, step := range map[string]string{
		"cwd":           "run: [./tool]\ncwd: 'link/..'",
		"absolute cwd":  "run: [./tool]\ncwd: '" + f.repo + "/link/..'",
		"PATH":          "run: [tool]\nenv: { PATH: 'link/..:/usr/bin:/bin' }",
		"absolute PATH": "run: [tool]\nenv: { PATH: '" + f.repo + "/link/..:/usr/bin:/bin' }",
		"cwd and PATH":  "run: [tool]\ncwd: 'link'\nenv: { PATH: '..:/usr/bin:/bin' }",
	} {
		t.Run(name, func(t *testing.T) {
			f.write("ci.yaml", oneStep("Tool", step))
			got := f.run()
			assert.OK(t, got.code == 0)
			assert.OK(t, strings.Contains(got.stdout, "\nright\n"))
		})
	}
}

func TestFindsConfigInDirectoryWithTrailingSpace(t *testing.T) {
	t.Parallel()
	f := newFixture(t, oneStep("Neighbor", "run: 'true'"))
	for _, name := range []string{"repo ", "repo\n"} {
		f.git("init", "-q", "../"+name)
		f.write("../"+name+"/ci.yaml", oneStep("Own", "run: 'true'"))
		got := f.ciIn("../"+name, "--list")
		assert.OK(t, got.code == 0)
		assert.OK(t, got.stdout == "Main\n  Own\n      true\n")
	}
}

func TestTimeoutStopsProcessGroup(t *testing.T) {
	t.Parallel()
	f := newFixture(t, `
checks:
  - name: Main
    steps:
      - name: Slow
        run: sleep 60 & echo $! > pid; wait
        timeout: 1
      - name: Next
        run: echo reached
        timeout: 30.5
`)
	got := f.run()
	// It did not need the grace period after its timeout of a second.
	assert.OK(t, f.record("1").Checks[0].Steps[0].Seconds < 1+stopGrace.Seconds())
	assert.OK(t, got.code == 1)
	assert.OK(t, matches(`^  timeout +Slow .*  after 1s$`, got.stdout))
	assert.OK(t, strings.Contains(got.stdout, "\nFailed: Main / Slow\n"))
	assert.OK(t, strings.Contains(got.stdout, "\nreached\n"))
	assert.OK(t, gone(f.pid()))
}

func TestTimeoutKillsStepThatIgnoresSIGTERM(t *testing.T) {
	t.Parallel()
	f := newFixture(t, `
checks:
  - name: Main
    steps:
      - name: Stubborn
        run: trap '' TERM; sleep 60 & echo $! > pid; wait
        timeout: 0.5
`)
	started := time.Now()
	got := f.run()
	assert.OK(t, time.Since(started) < 30*time.Second)
	assert.OK(t, got.code == 1)
	assert.OK(t, gone(f.pid()))
}

func TestSelect(t *testing.T) {
	t.Parallel()
	f := newFixture(t, `
pools:
  slow: {slots: 1}
checks:
  - name: Style
    signoff: false
    steps:
      - name: Lint
        run: 'true'
  - name: Web
    use: slow
    steps:
      - name: Unit
        run: 'true'
      - name: Unit slow
        run: ["true", "a b"]
  - name: Server
    steps:
      - name: Unit
        run: 'true'
`)
	const (
		style  = "Style\n  Lint\n      true\n"
		web    = "Web (use: slow)\n"
		unit   = "  Unit\n      true\n"
		slow   = "  Unit slow\n      [\"true\" \"a b\"]\n"
		server = "Server\n" + unit
	)
	for _, c := range []struct {
		args []string
		want string
	}{
		{nil, style + web + unit + slow + server},
		{[]string{"--step", "UNIT"}, web + unit + server},
		{[]string{"--check", "web"}, web + unit + slow},
		{[]string{"--check", "server", "--check", "STYLE"}, style + server},
		{[]string{"--step", "unit", "--check", "server"}, server},
		{[]string{"--step", "unit", "--step", "unit slow", "--check", "web"}, web + unit + slow},
		{[]string{"--step", "unit", "--check", "web", "--check", "server"}, web + unit + server},
		{[]string{"--step", "unit", "--check", "web", "--check", "style"}, web + unit},
		{[]string{"--step", "unit slow", "--step", "lint"}, style + web + slow},
	} {
		t.Run(strings.Join(c.args, " "), func(t *testing.T) {
			got := f.ci(append([]string{"--list"}, c.args...)...)
			assert.OK(t, got.code == 0)
			assert.OK(t, got.stdout == c.want)
		})
	}
	for _, args := range [][]string{
		{"--step", "Uni"},
		{"--check", "Unit"},
		{"--check", "slow"},
		{"--check", ""},
		{"--step", "Unit", "--step", "x"},
		{"--check", "Style", "--step", "Unit"},
		{"--check", "Server", "--step", "Unit", "--step", "Lint"},
		{"--check", "x", "--step", "Unit"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			got := f.run(args...)
			assert.OK(t, got.code == 2)
			assert.OK(t, got.stdout == "")
			assert.OK(t, matches(`^ci: no (step|check) named `, got.stderr))
		})
	}
}

func TestInvalidCommandLine(t *testing.T) {
	t.Parallel()
	f := newFixture(t, oneStep("A", "run: 'true'"))
	for _, args := range [][]string{{"--unknown"}, {"--group", "A"}, {"A"}, {"--step"}} {
		got := f.run(args...)
		assert.OK(t, got.code == 2)
		assert.OK(t, got.stdout == "")
		assert.OK(t, strings.HasSuffix(got.stderr, "(see ci --help)\n"))
	}
}

func TestInvalidConfig(t *testing.T) {
	t.Parallel()
	const (
		check  = "checks:\n  - name: G\n"
		valid  = check + "    steps:\n      - name: A\n        run: ls\n"
		pooled = valid + "    use: g\npools:\n  g: "
		key    = "        " // Indentation of another key in step A.
	)
	for config, want := range map[string]string{
		"":                              "at least one check is required",
		"# Empty\n":                     "at least one check is required",
		"checks: []\n":                  "at least one check is required",
		"checks: [\n":                   "ci.yaml: yaml: line ",
		"checks: 1\n":                   "line 1: cannot unmarshal",
		"checks:\n":                     "line 1: a value is missing or null",
		check:                           `check "G": at least one step is required`,
		check + "    steps: []\n":       `check "G": at least one step is required`,
		"checks:\n  - steps: []\n":      "check 1: name is required",
		oneStep("A", "cwd: ."):          `step "A": run is required`,
		oneStep("A", "run: []"):         `step "A": run is required`,
		oneStep("A", "run: 1"):          "line 5: run must be a string or a list of strings",
		oneStep("A", "run: true"):       "line 5: run must be",
		oneStep("A", "run: {a: b}"):     "line 5: run must be",
		oneStep("A", "run: [a, 1]"):     "line 5: run must be",
		oneStep("A", "run: [a, [b]]"):   "line 5: run must be",
		oneStep("1", "run: ls"):         `line 4: expected a string, not "1"`,
		oneStep("' '", "run: ls"):       `check "Main": step 1: name is required`,
		oneStep("A", "run: ls\ncwd:"):   "line 6: a value is missing or null",
		oneStep("A", "run: ls\nrun: w"): "line 6: mapping key \"run\" already defined at line 5",

		oneStep("A", "run: !!map [echo, hello]"):     "line 5: a list cannot have the tag !!map",
		oneStep("A", "run: !!str [echo, hello]"):     "line 5: a list cannot have the tag !!str",
		oneStep("A", "run: !custom [echo, hello]"):   "line 5: a list cannot have the tag !custom",
		oneStep("A", "run: [echo, !!int hello]"):     `line 5: "hello" does not fit the tag !!int`,
		oneStep("A", "run: !!seq echo"):              "line 5: run must be",
		oneStep("A", "run: ls\nenv: !!seq {A: b}"):   "line 6: a mapping cannot have the tag !!seq",
		oneStep("A", "run: ls\n!!binary Y3dk: ."):    "line 6: a key must be a string",
		oneStep("A", "!!merge run: echo ok"):         "line 5: a key must be a string",
		oneStep("A", "!!int run: echo ok"):           "line 5: a key must be a string",
		oneStep("A", "!custom run: echo ok"):         "line 5: a key must be a string",
		oneStep("A", "!!null run: echo ok"):          "line 5: a value is missing or null",
		oneStep("A", "run: ls\nenv: {!!merge A: b}"): "line 6: a key must be a string",
		"!!merge checks: []\n":                       "line 1: a key must be a string",
		"checks: !!map [{name: G, steps: []}]\n":     "line 1: a list cannot have the tag !!map",
		"checks: [!!seq {name: G, steps: []}]\n":     "line 1: a mapping cannot have the tag !!seq",
		"!!seq {checks: []}\n":                       "line 1: a mapping cannot have the tag !!seq",
		valid + key + "timout: 3\n":                  "ci.yaml: line 6: field timout not found\n",
		valid + key + "group: G\n":                   "line 6: field group not found\n",
		valid + "    paralel: 2\n":                   "line 6: field paralel not found\n",
		valid + "    checks: []\n":                   "line 6: field checks not found\n",
		valid + "other: {}\n":                        "line 6: field other not found\n",
		valid + "signoff:\n  enabled: true\n":        "line 6: field signoff not found\n",

		valid + key + "timeout: 0\n":                           "line 6: timeout must be",
		valid + key + "timeout: -1s\n":                         "line 6: timeout must be",
		valid + key + "timeout: 1e-10\n":                       "line 6: timeout must be",
		valid + key + "timeout: 1e300\n":                       "line 6: timeout must be",
		valid + key + "timeout: .inf\n":                        "line 6: timeout must be",
		valid + key + "timeout: .nan\n":                        "line 6: timeout must be",
		valid + key + "timeout: true\n":                        "line 6: timeout must be",
		valid + key + "timeout: soon\n":                        "line 6: timeout must be",
		valid + key + "timeout: [1]\n":                         "line 6: timeout must be",
		valid + key + "env: {N: 1}\n":                          `line 6: expected a string, not "1"`,
		valid + key + "env: {N: true}\n":                       `line 6: expected a string, not "true"`,
		valid + key + "env: [N]\n":                             "line 6: cannot unmarshal",
		valid + key + "cwd: [a]\n":                             "line 6: expected a string",
		valid + "      - {name: a, run: ls}\n":                 `step "a": another step of the check has the same name`,
		valid + "  - {name: g, steps: [{name: B, run: ls}]}\n": `line 6: check "g": another check has the same name`,

		// The library does not see that an alias repeats a key.
		"checks:\n  - name: G\n    use: &g g\n    steps: [{name: A, run: ls}]\n" +
			"pools:\n  g: {slots: 1}\n  *g : {slots: 2}\n": `line 7: mapping key "g" already defined at line 6`,
		"checks:\n  - name: G\n    use: &g g\n    steps: [{name: A, run: ls}]\n" +
			"pools:\n  *g : {slots: 2}\n  g: {slots: 1}\n": `line 7: mapping key "g" already defined at line 6`,
		oneStep("&n A", "run: ls\nenv:\n  *n : a\n  A: b"): `line 8: mapping key "A" already defined at line 7`,
		oneStep("&n run", "run: ls\n*n : pwd"):             `line 6: mapping key "run" already defined at line 5`,
		"checks:\n  - name: G\n    use: &g g\n    steps: [{name: A, run: ls}]\n" +
			"pools:\n  *g : {}\n": `line 3: pool "g": slots is required`,

		// The library reports these without a line.
		valid + "    signoff: !!bool 1\n":       `ci.yaml: line 6: "1" does not fit the tag !!bool`,
		pooled + "{slots: !!int 2.5}\n":         `ci.yaml: line 8: "2.5" does not fit the tag !!int`,
		pooled + "!!int x\n":                    `ci.yaml: line 8: "x" does not fit the tag !!int`,
		valid + key + "timeout: !!float soon\n": `ci.yaml: line 6: "soon" does not fit the tag !!float`,
		pooled + "{slots: !!int 1e3}\n":         "ci.yaml: line 8: ",

		valid + "    parallel: 2\n":               "line 6: field parallel not found",
		valid + "    signoff: 1\n":                `line 6: expected true or false, not "1"`,
		valid + "    signoff: yes\n":              `line 6: expected true or false, not "yes"`,
		valid + "    signoff:\n":                  "line 6: a value is missing or null",
		valid + "    use: a\n":                    `line 6: check "G": pool "a" is not defined`,
		valid + "    use: ''\n":                   `line 6: check "G": pool "" is not defined`,
		pooled + "{}\n":                           `line 8: pool "g": slots is required`,
		pooled + "{slots: 0}\n":                   `line 8: slots must be at least 1`,
		pooled + "{slots: -2}\n":                  `line 8: slots must be at least 1`,
		pooled + "{slots: 2.5}\n":                 `line 8: slots must be an integer or a list of names, not "2.5"`,
		pooled + "{slots: '2'}\n":                 `line 8: slots must be an integer or a list of names, not "2"`,
		pooled + "{slots:}\n":                     "a value is missing or null",
		pooled + "{limit: 1}\n":                   "field limit not found",
		pooled + "1\n":                            "cannot unmarshal",
		pooled + "{slots: 1}\n  h: {slots: 1}\n":  `line 9: pool "h": no check uses this pool`,
		pooled + "{slots: 1}\n  g: {slots: 1}\n":  `mapping key "g" already defined at line 8`,
		pooled + "{slots: 1}\n  '': {slots: 1}\n": `line 9: pool "": a name can only have a-z, 0-9, - and _`,
		valid + "pools:\n  g: {slots: 1}\n":       `line 7: pool "g": no check uses this pool`,
		valid + "pools: &a {g: {slots: 1}}\n":     `line 6: pool "g": no check uses this pool`,
		"pools:\n  <<: {g: {slots: 1}}\n" + valid: `line 2: pool "g": no check uses this pool`,
		"pools:\n  - name: G\n    steps: []\n":    "line 2: cannot unmarshal",

		pooled + "{slots: []}\n":                             "line 8: at least one slot is required",
		pooled + "{slots: {a: b}}\n":                         "line 8: slots must be an integer or a list of names",
		pooled + "{slots: [1]}\n":                            "line 8: slots must be an integer or a list of names",
		pooled + "{slots: ['a b']}\n":                        `line 8: pool "g": slot "a b": a name can only have letters, digits, ., - and _`,
		pooled + "{slots: [a, b, a]}\n":                      `line 8: pool "g": slot "a" is already in pool "g"`,
		pooled + "{slots: 1, kind: x}\n":                     "line 8: field kind not found\n",
		valid + "    use: []\n":                              "line 6: use must name at least one pool",
		valid + "    use: {a: b}\n":                          "line 6: expected a string",
		valid + "    use: [g, g]\npools:\n  g: {slots: 1}\n": `line 6: check "G": pool "g" appears twice`,
		valid + "    use: [a-b, a_b]\npools:\n  a-b: {slots: 1}\n  a_b: {slots: 1}\n": `line 9: pool "a_b": pool "a-b" has the same variable, CI_SLOT_A_B`,
		valid + "    use: [a, b]\npools:\n  a: {slots: [x]}\n  b: {slots: [x]}\n":     `line 9: pool "b": slot "x" is already in pool "a"`,
		valid + "    use: A\npools:\n  A: {slots: 1}\n":                               `line 8: pool "A": a name can only have a-z, 0-9, - and _`,

		// The keys of earlier versions.
		"groups:\n  g: {concurrency: 1}\n" + valid: "ci.yaml: line 1: field groups not found (use pools instead, with slots for concurrency)\n",
		"pools:\n  g: {concurrency: 1}\n" + valid:  "ci.yaml: line 2: field concurrency not found (use slots instead)\n",
		valid + "    group: g\n":                   "ci.yaml: line 6: field group not found (use the key use instead)\n",

		valid + "---\n" + valid: "only one YAML document is allowed",
	} {
		t.Run(want, func(t *testing.T) {
			got := newFixture(t, config).ci()
			assert.OK(t, got.code == 2)
			assert.OK(t, got.stdout == "")
			assert.OK(t, strings.HasPrefix(got.stderr, "ci: "))
			assert.OK(t, strings.Contains(got.stderr, want))
		})
	}
}

func TestDuplicateNamesMatchLikeFilters(t *testing.T) {
	t.Parallel()
	// These are forms of the same letter, but their lower case differs.
	const a, b = "Σ", "ς"
	f := newFixture(t, oneStep(a, "run: ls"))
	got := f.ci("--list", "--step", b)
	assert.OK(t, got.code == 0)

	f.write("ci.yaml", oneStep(a, "run: ls")+"      - {name: "+b+", run: ls}\n")
	got = f.ci("--list")
	assert.OK(t, got.code == 2)
	assert.OK(t, strings.Contains(got.stderr, `step "ς": another step of the check has the same name`))

	f.write("ci.yaml", "checks:\n"+
		"  - {name: "+a+", steps: [{name: A, run: ls}]}\n"+
		"  - {name: "+b+", steps: [{name: B, run: ls}]}\n")
	got = f.ci("--list")
	assert.OK(t, got.code == 2)
	assert.OK(t, strings.Contains(got.stderr, `check "ς": another check has the same name`))
}

func TestDecodesConfig(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "ci.yaml")
	must(t, os.WriteFile(path, []byte(`
checks:
  - name: lint
    steps:
      - name: fmt
        run: go vet ./...
  - name: test
    use: &heavy heavy
    signoff: false
    steps:
      - name: unit
        run: |
          one
          two
        timeout: 1.5
        env: &env
          FOO: bar
      - name: other
        run: ["sh", "-c", "echo hi"]
        cwd: sub
        timeout: 20m
        env:
          <<: *env
          NUMBER: "1"
pools:
  *heavy : {slots: 2}
`), 0o644))
	c, err := loadConfig(path)
	must(t, err)
	assert.Require(t, len(c.Checks) == 2)
	lint, test := c.Checks[0], c.Checks[1]
	assert.OK(t, lint.Name.text == "lint" && lint.Use == nil && lint.signsOff() && len(lint.Steps) == 1)
	assert.OK(t, lint.Steps[0].Run.script == "go vet ./...")
	assert.OK(t, lint.Steps[0].Timeout.limit == 0)
	assert.Require(t, test.Name.text == "test" && test.Use.String() == "heavy" && !test.signsOff() && len(test.Steps) == 2)
	unit, other := test.Steps[0], test.Steps[1]
	assert.OK(t, unit.Run.script == "one\ntwo\n")
	assert.OK(t, unit.Timeout.limit == 1500*time.Millisecond)
	assert.OK(t, slices.Equal(other.Run.args, []string{"sh", "-c", "echo hi"}))
	assert.OK(t, other.Cwd == "sub")
	assert.OK(t, other.Timeout.limit == 20*time.Minute)
	assert.OK(t, maps.Equal(other.Env, map[text]text{"FOO": "bar", "NUMBER": "1"}))
	assert.OK(t, len(c.Pools) == 1 && c.Pools["heavy"].Slots.count == 2)
}

const signoffSteps = `
checks:
  - name: Main
    steps:
      - name: A
        run: eval "$STEP_A"
      - name: B
        run: eval "$STEP_B"
`

// fakeGH stands in for a repository octo/repo, unless GH_REPO names another one
// as it does for the real gh. It answers commit requests from GH_ORIGIN and
// records the arguments of status requests. A request that matches GH_FAIL fails.
const fakeGH = `#!/bin/sh
repo=${GH_REPO:-octo/repo}
case "$*" in
*"$GH_FAIL"*)
	echo "gh: Not Found (HTTP 404)" >&2
	exit 1
	;;
*/statuses/*)
	eval "$GH_POST_HOOK"
	printf '%s\n' "$@" | sed "s|{owner}/{repo}|$repo|" >> "$GH_LOG"
	;;
*/commits/*)
	eval "$GH_HOOK"
	for sha; do :; done # The path is the last argument.
	sha=${sha##*/}
	if ! git -C "$GH_ORIGIN" cat-file -e "$sha" 2>/dev/null; then
		echo "gh: No commit found for SHA: $sha (HTTP 422)" >&2
		exit 1
	fi
	;;
*full_name*)
	echo "$repo"
	;;
esac
`

type signoffFixture struct {
	*fixture
	log string
}

// newSignoffFixture returns a repository whose HEAD is pushed, with a gh on
// the PATH that records its arguments.
func newSignoffFixture(t *testing.T, config string) *signoffFixture {
	t.Helper()
	f := &signoffFixture{fixture: newFixture(t, config)}
	origin := filepath.Join(t.TempDir(), "origin.git")
	f.log = f.fakeGH(origin)
	f.setenv("STEP_A", "true")
	f.setenv("STEP_B", "true")

	f.git("init", "-q", "--bare", origin)
	f.git("remote", "add", "origin", origin)
	f.git("commit", "-q", "--allow-empty", "-m", "Second")
	f.git("push", "-q", "origin", "main")
	return f
}

// fakeGH puts the fake gh on the PATH and returns the path of its log.
func (f *fixture) fakeGH(origin string) string {
	f.t.Helper()
	bin := f.t.TempDir()
	log := filepath.Join(bin, "gh.log")
	must(f.t, os.WriteFile(filepath.Join(bin, "gh"), []byte(fakeGH), 0o755))
	f.setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	f.setenv("GH_LOG", log)
	f.setenv("GH_FAIL", "no request")
	f.setenv("GH_ORIGIN", origin)
	return log
}

// contexts returns the contexts of the status requests in order. Those with a
// state other than success start with the state.
func (f *signoffFixture) contexts() []string {
	var contexts []string
	state := ""
	for _, arg := range f.request() {
		if value, ok := strings.CutPrefix(arg, "state="); ok {
			state = strings.TrimPrefix(value+" ", "success ")
		}
		if context, ok := strings.CutPrefix(arg, "context="); ok {
			contexts = append(contexts, state+context)
		}
	}
	return contexts
}

// request returns the arguments of the status requests, or nil.
func (f *signoffFixture) request() []string {
	data, err := os.ReadFile(f.log)
	if err != nil {
		return nil
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func TestSignoffPostsStatusForHead(t *testing.T) {
	f := newSignoffFixture(t, signoffSteps)
	got := f.run("--signoff")
	args := f.request()
	assert.OK(t, got.code == 0)
	assert.Require(t, len(args) > 0)
	assert.OK(t, args[0] == "api")
	assert.OK(t, slices.Contains(args, "POST"))
	assert.OK(t, slices.Contains(args, "repos/octo/repo/statuses/"+f.git("rev-parse", "HEAD")))
	assert.OK(t, slices.Contains(args, "state=success"))
	assert.OK(t, slices.Contains(args, "context=signoff/Main"))
}

func TestSignoffAllowsNewBranchAtSameCommit(t *testing.T) {
	f := newSignoffFixture(t, signoffSteps)
	f.setenv("STEP_A", "git switch -q -c other")
	got := f.run("--signoff")
	assert.OK(t, got.code == 0)
	assert.OK(t, f.request() != nil)
}

func TestSignoffIsOnByDefault(t *testing.T) {
	f := newSignoffFixture(t, signoffSteps)
	got := f.run("--no-signoff")
	assert.OK(t, got.code == 0)
	assert.OK(t, got.stderr == "")
	assert.OK(t, f.request() == nil)

	got = f.run()
	assert.OK(t, got.code == 0)
	assert.OK(t, slices.Equal(f.contexts(), []string{"signoff/Main"}))
}

// signoffChecks has two checks that sign off and one that does not.
const signoffChecks = `
checks:
  - {name: web, steps: [{name: test, run: eval "$STEP_A"}]}
  - {name: lint, signoff: false, steps: [{name: test, run: eval "$STEP_LINT"}]}
  - {name: my server, steps: [{name: build, run: 'true'}, {name: test, run: eval "$STEP_B"}]}
`

func TestSignoffPerCheck(t *testing.T) {
	for name, c := range map[string]struct {
		env      string // Name of a step script that fails.
		args     []string
		code     int
		contexts []string
		stderr   string
	}{
		"all pass":            {contexts: []string{"signoff/web", "signoff/my server"}},
		"required":            {args: []string{"--signoff"}, contexts: []string{"signoff/web", "signoff/my server"}},
		"one fails":           {env: "STEP_A", code: 1, contexts: []string{"failure signoff/web", "signoff/my server"}},
		"required, one fails": {env: "STEP_A", args: []string{"--signoff"}, code: 1, contexts: []string{"failure signoff/web", "signoff/my server"}},
		"other check fails":   {env: "STEP_LINT", code: 1, contexts: []string{"signoff/web", "signoff/my server"}},
		"selected check":      {args: []string{"--check", "WEB", "--signoff"}, contexts: []string{"signoff/web"}},
		"selected checks":     {args: []string{"--check", "lint", "--check", "my server"}, contexts: []string{"signoff/my server"}},
		"not eligible":        {args: []string{"--check", "lint"}},
		"required but not eligible": {
			args:   []string{"--check", "lint", "--signoff"},
			stderr: "ci: nothing to sign off: signoff is false for every selected check\n",
		},
		"off": {args: []string{"--no-signoff"}},
		"step": {
			args:   []string{"--step", "build"},
			stderr: `ci: no signoff for "my server": --step selects only some of the steps` + "\n",
		},
		"every step": {
			args:   []string{"--step", "build", "--step", "test"},
			stderr: `ci: no signoff for "web", "my server": --step selects only some of the steps` + "\n",
		},
		"check and step": {
			args:   []string{"--check", "web", "--step", "test", "--signoff"},
			code:   1,
			stderr: `ci: no signoff for "web": --step selects only some of the steps` + "\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSignoffFixture(t, signoffChecks)
			f.setenv("STEP_LINT", "true")
			if c.env != "" {
				f.setenv(c.env, "false")
			}
			got := f.run(c.args...)
			assert.OK(t, got.code == c.code)
			assert.OK(t, got.stderr == c.stderr)
			assert.OK(t, slices.Equal(f.contexts(), c.contexts))
		})
	}
}

func TestSignoffContinuesAfterFailedRequest(t *testing.T) {
	f := newSignoffFixture(t, signoffChecks)
	f.setenv("GH_FAIL", "context=signoff/web")
	f.setenv("STEP_LINT", "true")
	got := f.run()
	assert.OK(t, got.code == 1)
	assert.OK(t, got.stderr == `ci: signoff failed for "web": gh: Not Found (HTTP 404)`+"\n")
	assert.OK(t, slices.Equal(f.contexts(), []string{"signoff/my server"}))
}

func TestSignoffPostsAfterAllChecks(t *testing.T) {
	// A signoff right after the first check would exist before the second ends.
	f := newSignoffFixture(t, `
checks:
  - {name: fast, steps: [{name: a, run: 'true'}]}
  - {name: slow, steps: [{name: b, run: 'sleep 1; test ! -e "$GH_LOG"'}]}
`)
	got := f.run("--signoff")
	assert.OK(t, got.code == 0)
	assert.OK(t, slices.Equal(f.contexts(), []string{"signoff/fast", "signoff/slow"}))
}

func TestSignoffRequestFails(t *testing.T) {
	for _, args := range [][]string{{"--signoff"}, nil} {
		f := newSignoffFixture(t, signoffSteps)
		f.setenv("GH_FAIL", "/statuses/")
		got := f.run(args...)
		assert.OK(t, got.code == 1)
		assert.OK(t, got.stderr == `ci: signoff failed for "Main": gh: Not Found (HTTP 404)`+"\n")
		assert.OK(t, f.request() == nil)
	}
}

func TestSignoffRefusedWhenPushCannotBeChecked(t *testing.T) {
	for name, c := range map[string]struct {
		setup func(*signoffFixture)
		want  string
	}{
		"request fails": {
			setup: func(f *signoffFixture) { f.setenv("GH_FAIL", "/commits/") },
			want:  "cannot check whether the commit is pushed: gh: Not Found (HTTP 404)",
		},
		"gh is missing": {
			setup: func(f *signoffFixture) {
				git, err := exec.LookPath("git")
				must(f.t, err)
				bin := f.t.TempDir()
				must(f.t, os.Symlink(git, filepath.Join(bin, "git")))
				f.setenv("PATH", bin)
			},
			want: `cannot find the GitHub repository: exec: "gh": executable file not found in $PATH`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSignoffFixture(t, signoffSteps)
			c.setup(f)
			want := `ci: no signoff for "Main": ` + c.want + "\n"

			got := f.run()
			assert.OK(t, got.code == 0)
			assert.OK(t, got.stderr == want)

			got = f.run("--signoff")
			assert.OK(t, got.code == 1)
			assert.OK(t, got.stderr == want)
			assert.OK(t, f.request() == nil)
		})
	}
}

func TestSignoffRefused(t *testing.T) {
	const (
		dirty = "the steps left uncommitted or untracked changes"
		moved = "a step moved HEAD to another commit"
	)
	stepA := func(script string) func(*signoffFixture) {
		return func(f *signoffFixture) { f.setenv("STEP_A", script) }
	}
	for name, c := range map[string]struct {
		setup func(*signoffFixture)
		args  []string
		want  string
	}{
		"partial run":  {args: []string{"--step", "A"}, want: "--step selects only some of the steps"},
		"new file":     {setup: stepA("touch new.txt"), want: dirty},
		"changed file": {setup: stepA("echo '#' >> ci.yaml"), want: dirty},
		"moved HEAD":   {setup: stepA("git checkout -q --detach HEAD~"), want: moved},
		"unpushed commit": {
			setup: func(f *signoffFixture) { f.commit() },
			want:  "the commit is not pushed",
		},
		"stale remote-tracking branch": {
			setup: func(f *signoffFixture) {
				f.commit()
				f.git("update-ref", "refs/remotes/origin/main", "HEAD")
			},
			want: "the commit is not pushed",
		},
		"commit pushed to another remote": {
			setup: func(f *signoffFixture) {
				other := filepath.Join(f.t.TempDir(), "other.git")
				f.git("init", "-q", "--bare", other)
				f.git("remote", "add", "other", other)
				f.commit()
				f.git("push", "-q", "other", "main")
			},
			want: "the commit is not pushed",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSignoffFixture(t, signoffSteps)
			if c.setup != nil {
				c.setup(f)
			}
			got := f.run(append(c.args, "--signoff")...)
			assert.OK(t, got.code == 1)
			assert.OK(t, strings.Contains(got.stderr, `ci: no signoff for "Main": `+c.want))
			assert.OK(t, f.request() == nil)

			// Without --signoff, this is not an error.
			got = f.run(c.args...)
			assert.OK(t, got.code == 0)
			assert.OK(t, strings.Contains(got.stderr, c.want))
			assert.OK(t, f.request() == nil)
		})
	}
}

func TestSignoffIgnoresChangesInOwnWorktree(t *testing.T) {
	f := newSignoffFixture(t, signoffSteps)
	commit := f.git("rev-parse", "HEAD")
	marker := filepath.Join(t.TempDir(), "go")
	f.setenv("STEP_A", waitFor+"wait_for '"+marker+"'")
	id := f.enqueue("--signoff")
	f.write("new.txt", "")
	f.commit()
	f.write("ci.yaml", "broken")
	must(t, os.WriteFile(marker, nil, 0o644))
	got := f.ci("wait", id)
	assert.OK(t, got.code == 0)
	assert.OK(t, strings.HasSuffix(got.stdout, "Signed off "+commit[:12]+` as "signoff/Main"`+"\n"))
	assert.OK(t, slices.Contains(f.request(), "repos/octo/repo/statuses/"+commit))
}

func TestFindsConfig(t *testing.T) {
	t.Parallel()
	f := newFixture(t, oneStep("Where", `run: pwd -P`))
	must(t, os.MkdirAll(filepath.Join(f.repo, "sub"), 0o755))
	f.write("sub/ci.yaml", oneStep("Sub", "run: pwd -P"))
	must(t, os.Symlink("sub/ci.yaml", filepath.Join(f.repo, "link.yaml")))
	f.commit()

	// The config in the root wins over the one in the current directory.
	got := f.ciIn("sub", "--list")
	assert.OK(t, got.code == 0)
	assert.OK(t, got.stdout == "Main\n  Where\n      pwd -P\n")

	// Steps run in the directory of the config, after following symlinks.
	for _, args := range [][]string{
		{".", "--config", "sub/ci.yaml"},
		{"sub", "--config", "ci.yaml"},
		{".", "--config", "link.yaml"},
		{"..", "--config", "repo/sub/ci.yaml"},
	} {
		got = f.ciIn(args[0], args[1:]...)
		assert.Require(t, got.code == 0)
		id := f.queuedID(got)
		assert.OK(t, f.ci("wait", id).code == 0)
		sub, err := filepath.EvalSymlinks(filepath.Join(f.tree(), "sub"))
		must(t, err)
		assert.OK(t, strings.Contains(f.ci("logs", id).stdout, "] Sub\n"+sub+"\n"))
	}

	f.git("init", "-q", "../inner")
	for _, c := range []struct {
		dir  string
		args []string
		want string
	}{
		{"../inner", nil, "inner/ci.yaml: no such file"}, // The search does not leave the repository.
		{"..", nil, "cannot find the repository root"},
		{".", []string{"--config", "missing.yaml"}, "missing.yaml"},
	} {
		for _, args := range [][]string{c.args, append([]string{"--list"}, c.args...)} {
			got = f.ciIn(c.dir, args...)
			assert.OK(t, got.code == 2)
			assert.OK(t, strings.Contains(got.stderr, c.want))
		}
	}

	// ci has no commit to run for a file outside a repository.
	f.write("../extra.yaml", oneStep("Extra", "run: ls"))
	got = f.ci("--config", "../extra.yaml")
	assert.OK(t, got.code == 2)
	assert.OK(t, strings.Contains(got.stderr, "cannot find the repository of"))
}
