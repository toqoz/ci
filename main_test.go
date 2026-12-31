package main

import (
	"bytes"
	"errors"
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
	if os.Getenv("CI_TEST_RUN_MAIN") != "" {
		main()
	}
	os.Exit(m.Run())
}

type fixture struct {
	t    *testing.T
	repo string
	env  []string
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
	f.setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	f.setenv("GIT_CONFIG_NOSYSTEM", "1")
	f.git("init", "-q", "-b", "main")
	f.write("ci.toml", config)
	return f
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
	exe, err := os.Executable()
	must(f.t, err)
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
	data, err := os.ReadFile(filepath.Join(f.repo, "pid"))
	must(f.t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	must(f.t, err)
	return pid
}

func eventually(condition func() bool) bool {
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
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
	f := newFixture(t, `
[[step]]
name = "One"
run = "echo first; echo oops >&2"
[[step]]
name = "Two"
run = ["echo", "$HOME and *"]
`)
	got := f.ci()
	assert.OK(t, got.code == 0)
	assert.OK(t, strings.HasPrefix(got.stdout, "==> [1/2] One\nfirst\n<== passed"))
	assert.OK(t, strings.Contains(got.stdout, "\n==> [2/2] Two\n$HOME and *\n"))
	assert.OK(t, got.stderr == "oops\n")
	assert.OK(t, matches(`^  passed +One +\d+\.\d\ds$`, got.stdout))
	assert.OK(t, matches(`^2/2 passed in \d+\.\d\ds$`, got.stdout))
}

func TestContinuesAfterFailure(t *testing.T) {
	f := newFixture(t, `
[[step]]
name = "Bad"
run = "exit 7"
[[step]]
name = "Killed"
run = "kill -KILL $$"
[[step]]
name = "Good"
run = "echo reached"
`)
	got := f.ci()
	assert.OK(t, got.code == 1)
	assert.OK(t, strings.Contains(got.stdout, "\nreached\n"))
	assert.OK(t, matches(`^  failed +Bad .*  exit 7$`, got.stdout))
	assert.OK(t, matches(`^  failed +Killed .*  signal: killed$`, got.stdout))
	assert.OK(t, strings.Contains(got.stdout, "\nFailed: Bad, Killed\n1/3 passed"))
}

func TestFailFast(t *testing.T) {
	f := newFixture(t, `
[[step]]
name = "Bad"
run = "false"
[[step]]
name = "Later"
run = "echo reached"
`)
	got := f.ci("--fail-fast")
	assert.OK(t, got.code == 1)
	assert.OK(t, !strings.Contains(got.stdout, "reached"))
	assert.OK(t, matches(`^  not run +Later +-$`, got.stdout))
}

func TestScriptStopsAtFirstFailingLine(t *testing.T) {
	f := newFixture(t, "[[step]]\nname = 'Script'\nrun = '''\nfalse\necho reached\n'''\n")
	got := f.ci()
	assert.OK(t, got.code == 1)
	assert.OK(t, !strings.Contains(got.stdout, "reached"))
}

func TestStepThatCannotStartFails(t *testing.T) {
	f := newFixture(t, `
[[step]]
name = "No command"
run = ["ci-test-no-such-command"]
[[step]]
name = "No directory"
run = "true"
cwd = "missing"
[[step]]
name = "Good"
run = "true"
`)
	got := f.ci()
	assert.OK(t, got.code == 1)
	assert.OK(t, strings.Contains(got.stdout, "Failed: No command, No directory\n1/3 passed"))
}

func TestCwdEnvAndStdin(t *testing.T) {
	f := newFixture(t, `
[[step]]
name = "With"
run = 'echo "$(basename "$PWD") $CI"'
cwd = "sub"
env = { CI = "true" }
[[step]]
name = "Without"
run = 'cat; echo "$(basename "$PWD") ${CI-unset}"'
`)
	must(t, os.Mkdir(filepath.Join(f.repo, "sub"), 0o755))
	got := f.ci()
	assert.OK(t, got.code == 0)
	assert.OK(t, strings.Contains(got.stdout, "\nsub true\n"))
	assert.OK(t, strings.Contains(got.stdout, "\nrepo unset\n"))
}

func TestFindsProgramInStepPath(t *testing.T) {
	f := newFixture(t, `
[[step]]
name = "Step PATH"
run = ["tool", "a b"]
env = { PATH = "tools:/usr/bin:/bin" }
[[step]]
name = "Own PATH"
run = ["tool"]
[[step]]
name = "Not in step PATH"
run = ["tool"]
env = { PATH = "/usr/bin:/bin" }
[[step]]
name = "Relative to cwd"
run = ["./tool"]
cwd = "tools"
`)
	bin := t.TempDir()
	must(t, os.Mkdir(filepath.Join(f.repo, "tools"), 0o755))
	must(t, os.WriteFile(filepath.Join(bin, "tool"), []byte("#!/bin/sh\necho own\n"), 0o755))
	must(t, os.WriteFile(filepath.Join(f.repo, "tools", "tool"), []byte("#!/bin/sh\necho \"step $1\"\n"), 0o755))
	f.setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	got := f.ci()
	assert.OK(t, got.code == 1)
	assert.OK(t, strings.Contains(got.stdout, "] Step PATH\nstep a b\n"))
	assert.OK(t, strings.Contains(got.stdout, "] Own PATH\nown\n"))
	assert.OK(t, strings.Contains(got.stdout, "] Relative to cwd\nstep \n"))
	assert.OK(t, strings.Contains(got.stdout, "\nFailed: Not in step PATH\n3/4 passed"))
}

func TestStepPathsFollowSymlinks(t *testing.T) {
	f := newFixture(t, "")
	// The system resolves link/.. to other. Removing ".." from the text gives
	// the repository, which has a tool with the same name.
	other := filepath.Join(f.repo, "..", "other")
	must(t, os.MkdirAll(filepath.Join(other, "sub"), 0o755))
	must(t, os.Symlink("../other/sub", filepath.Join(f.repo, "link")))
	must(t, os.WriteFile(filepath.Join(other, "tool"), []byte("#!/bin/sh\necho right\n"), 0o755))
	must(t, os.WriteFile(filepath.Join(f.repo, "tool"), []byte("#!/bin/sh\necho wrong\n"), 0o755))

	for name, step := range map[string]string{
		"cwd":           "run = ['./tool']\ncwd = 'link/..'",
		"absolute cwd":  "run = ['./tool']\ncwd = '" + f.repo + "/link/..'",
		"PATH":          "run = ['tool']\nenv = { PATH = 'link/..:/usr/bin:/bin' }",
		"absolute PATH": "run = ['tool']\nenv = { PATH = '" + f.repo + "/link/..:/usr/bin:/bin' }",
		"cwd and PATH":  "run = ['tool']\ncwd = 'link'\nenv = { PATH = '..:/usr/bin:/bin' }",
	} {
		t.Run(name, func(t *testing.T) {
			f.write("ci.toml", "[[step]]\nname = 'Tool'\n"+step+"\n")
			got := f.ci()
			assert.OK(t, got.code == 0)
			assert.OK(t, strings.Contains(got.stdout, "\nright\n"))
		})
	}
}

func TestFindsConfig(t *testing.T) {
	f := newFixture(t, "[[step]]\nname = 'Where'\nrun = 'basename \"$PWD\"'\n")
	must(t, os.MkdirAll(filepath.Join(f.repo, "sub"), 0o755))
	f.write("sub/ci.toml", "[[step]]\nname = 'Sub'\nrun = 'true'\n")
	f.git("init", "-q", "inner")
	f.write("other.toml", "[[step]]\nname = 'Other'\nrun = 'true'\n")

	// The config in the root wins over the one in the current directory.
	got := f.ciIn("sub")
	assert.OK(t, got.code == 0)
	assert.OK(t, strings.Contains(got.stdout, "\nrepo\n"))
	assert.OK(t, !strings.Contains(got.stdout, "Sub"))

	// The search does not leave the repository.
	got = f.ciIn("inner")
	assert.OK(t, got.code == 2)
	assert.OK(t, strings.Contains(got.stderr, "inner/ci.toml: no such file"))

	got = f.ciIn("..")
	assert.OK(t, got.code == 2)
	assert.OK(t, strings.Contains(got.stderr, "cannot find the repository root"))

	got = f.ci("--config", "other.toml", "--list")
	assert.OK(t, got.code == 0)
	assert.OK(t, got.stdout == "Other\n    true\n")

	got = f.ci("--config", "missing.toml")
	assert.OK(t, got.code == 2)
	assert.OK(t, strings.Contains(got.stderr, "missing.toml"))
}

func TestFindsConfigInDirectoryWithTrailingSpace(t *testing.T) {
	f := newFixture(t, "[[step]]\nname = 'Neighbor'\nrun = 'true'\n")
	for _, name := range []string{"repo ", "repo\n"} {
		f.git("init", "-q", "../"+name)
		f.write("../"+name+"/ci.toml", "[[step]]\nname = 'Own'\nrun = 'true'\n")
		got := f.ciIn("../"+name, "--list")
		assert.OK(t, got.code == 0)
		assert.OK(t, got.stdout == "Own\n    true\n")
	}
}

func TestTimeoutStopsProcessGroup(t *testing.T) {
	f := newFixture(t, `
[[step]]
name = "Slow"
run = "sleep 60 & echo $! > pid; wait"
timeout = 1
[[step]]
name = "Next"
run = "echo reached"
timeout = 30.5
`)
	started := time.Now()
	got := f.ci()
	assert.OK(t, time.Since(started) < 4*time.Second)
	assert.OK(t, got.code == 1)
	assert.OK(t, matches(`^  timeout +Slow .*  after 1s$`, got.stdout))
	assert.OK(t, strings.Contains(got.stdout, "\nFailed: Slow\n"))
	assert.OK(t, strings.Contains(got.stdout, "\nreached\n"))
	assert.OK(t, gone(f.pid()))
}

func TestTimeoutKillsStepThatIgnoresSIGTERM(t *testing.T) {
	f := newFixture(t, `
[[step]]
name = "Stubborn"
run = "trap '' TERM; sleep 60 & echo $! > pid; wait"
timeout = 0.5
`)
	started := time.Now()
	got := f.ci()
	assert.OK(t, time.Since(started) < 30*time.Second)
	assert.OK(t, got.code == 1)
	assert.OK(t, gone(f.pid()))
}

func TestSignalStopsRun(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			f := newFixture(t, `
[[step]]
name = "Slow"
run = '''
trap 'echo cleaned up; exit 1' INT TERM
sleep 60 &
echo $! > pid
touch started
while :; do sleep 0.1; done
'''
[[step]]
name = "Later"
run = "echo reached"
`)
			cmd, stdout, _ := f.command(".")
			must(t, cmd.Start())
			ready := eventually(func() bool {
				_, err := os.Stat(filepath.Join(f.repo, "started"))
				return err == nil
			})
			signaled := time.Now()
			must(t, cmd.Process.Signal(sig))
			cmd.Wait()

			assert.OK(t, ready)
			assert.OK(t, time.Since(signaled) < 4*time.Second, "waited for the grace period")
			assert.OK(t, cmd.ProcessState.ExitCode() == 128+int(sig))
			assert.OK(t, strings.Contains(stdout.String(), "\ncleaned up\n"))
			assert.OK(t, !strings.Contains(stdout.String(), "reached"))
			assert.OK(t, matches(`^  interrupted +Slow `, stdout.String()))
			assert.OK(t, matches(`^  not run +Later `, stdout.String()))
			assert.OK(t, gone(f.pid()))
		})
	}
}

func TestSelect(t *testing.T) {
	f := newFixture(t, `
[[step]]
name = "Lint"
group = "Style"
run = "true"
[[step]]
name = "Unit"
group = "Test"
run = "true"
[[step]]
name = "Unit slow"
group = "Test"
run = ["true", "a b"]
`)
	const (
		lint = "Lint [Style]\n    true\n"
		unit = "Unit [Test]\n    true\n"
		slow = "Unit slow [Test]\n    [\"true\" \"a b\"]\n"
	)
	for _, c := range []struct {
		args []string
		want string
	}{
		{nil, lint + unit + slow},
		{[]string{"--step", "UNIT"}, unit},
		{[]string{"--group", "test"}, unit + slow},
		{[]string{"--step", "unit", "--group", "style"}, lint + unit},
		{[]string{"--step", "unit slow", "--step", "lint"}, lint + slow},
	} {
		t.Run(strings.Join(c.args, " "), func(t *testing.T) {
			got := f.ci(append([]string{"--list"}, c.args...)...)
			assert.OK(t, got.code == 0)
			assert.OK(t, got.stdout == c.want)
		})
	}
	for _, args := range [][]string{
		{"--step", "Uni"},
		{"--group", "Unit"},
		{"--group", ""},
		{"--step", "Unit", "--step", "x"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			got := f.ci(args...)
			assert.OK(t, got.code == 2)
			assert.OK(t, got.stdout == "")
			assert.OK(t, matches(`^ci: no (step|group) named `, got.stderr))
		})
	}
}

func TestInvalidCommandLine(t *testing.T) {
	f := newFixture(t, "[[step]]\nname = 'A'\nrun = 'true'\n")
	for _, args := range [][]string{{"--unknown"}, {"A"}, {"--step"}} {
		got := f.ci(args...)
		assert.OK(t, got.code == 2)
		assert.OK(t, got.stdout == "")
		assert.OK(t, strings.HasSuffix(got.stderr, "(see ci --help)\n"))
	}
}

func TestInvalidConfig(t *testing.T) {
	const valid = "[[step]]\nname = 'A'\nrun = 'true'\n"
	for config, want := range map[string]string{
		"":                                             "at least one [[step]]",
		"[[step]\n":                                    "ci.toml",
		"[[step]]\nname = 'A'\n":                       "run is required",
		"[[step]]\nrun = 'true'\n":                     "name is required",
		"[[step]]\nname = 'A'\nrun = []\n":             "run is required",
		"[[step]]\nname = 'A'\nrun = 1\n":              "run must be",
		"[[step]]\nname = 'A'\nrun = ['a',1]":          "run must be",
		valid + "timout = 3\n":                         `unknown key "step.timout"`,
		valid + "timeout = 0\n":                        "timeout must be",
		valid + "timeout = 1e-10\n":                    "timeout must be",
		valid + "timeout = inf\n":                      "timeout must be",
		valid + "timeout = nan\n":                      "timeout must be",
		valid + "timeout = true\n":                     "timeout",
		valid + "env = { N = 1 }\n":                    "env",
		valid + "[[step]]\nname = 'a'\nrun = 'true'\n": "another step has the same name",
		valid + "[signoff]\nenabled = 1\n":             "enabled",
		valid + "[signoff]\ncontext = ''\n":            "context must not be empty",
		valid + "[other]\n":                            `unknown key "other"`,
	} {
		t.Run(want, func(t *testing.T) {
			got := newFixture(t, config).ci()
			assert.OK(t, got.code == 2)
			assert.OK(t, got.stdout == "")
			assert.OK(t, strings.Contains(got.stderr, want))
		})
	}
}

const signoffSteps = `
[[step]]
name = "A"
run = 'eval "$STEP_A"'
[[step]]
name = "B"
run = 'eval "$STEP_B"'
`

// fakeGH answers commit requests from the repository in GH_ORIGIN and records
// the arguments of status requests. A request that matches GH_FAIL fails.
const fakeGH = `#!/bin/sh
case "$*" in
*"$GH_FAIL"*)
	echo "gh: Not Found (HTTP 404)" >&2
	exit 1
	;;
*/statuses/*)
	printf '%s\n' "$@" > "$GH_LOG"
	;;
*/commits/*)
	for sha; do :; done # The path is the last argument.
	sha=${sha##*/}
	if ! git -C "$GH_ORIGIN" cat-file -e "$sha" 2>/dev/null; then
		echo "gh: No commit found for SHA: $sha (HTTP 422)" >&2
		exit 1
	fi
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
	bin := t.TempDir()
	f.log = filepath.Join(bin, "gh.log")
	must(t, os.WriteFile(filepath.Join(bin, "gh"), []byte(fakeGH), 0o755))
	f.setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	f.setenv("GH_LOG", f.log)
	f.setenv("GH_FAIL", "no request")
	f.setenv("STEP_A", "true")
	f.setenv("STEP_B", "true")

	origin := filepath.Join(bin, "origin.git")
	f.setenv("GH_ORIGIN", origin)
	f.git("init", "-q", "--bare", origin)
	f.git("remote", "add", "origin", origin)
	f.git("add", "ci.toml")
	f.git("commit", "-q", "-m", "Add config")
	f.git("commit", "-q", "--allow-empty", "-m", "Second")
	f.git("push", "-q", "origin", "main")
	return f
}

// request returns the arguments of the status request, or nil.
func (f *signoffFixture) request() []string {
	data, err := os.ReadFile(f.log)
	if err != nil {
		return nil
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func TestSignoffPostsStatusForHead(t *testing.T) {
	f := newSignoffFixture(t, signoffSteps)
	got := f.ci("--signoff")
	args := f.request()
	assert.OK(t, got.code == 0)
	assert.Require(t, len(args) > 0)
	assert.OK(t, args[0] == "api")
	assert.OK(t, slices.Contains(args, "POST"))
	assert.OK(t, slices.Contains(args, "repos/{owner}/{repo}/statuses/"+f.git("rev-parse", "HEAD")))
	assert.OK(t, slices.Contains(args, "state=success"))
	assert.OK(t, slices.Contains(args, "context=signoff"))
}

func TestSignoffAllowsNewBranchAtSameCommit(t *testing.T) {
	f := newSignoffFixture(t, signoffSteps)
	f.setenv("STEP_A", "git switch -q -c other")
	got := f.ci("--signoff")
	assert.OK(t, got.code == 0)
	assert.OK(t, f.request() != nil)
}

func TestSignoffIsOffByDefault(t *testing.T) {
	f := newSignoffFixture(t, signoffSteps)
	got := f.ci()
	assert.OK(t, got.code == 0)
	assert.OK(t, f.request() == nil)
}

func TestSignoffFromConfig(t *testing.T) {
	f := newSignoffFixture(t, signoffSteps+"[signoff]\nenabled = true\ncontext = 'ci/local'\n")
	got := f.ci("--no-signoff")
	assert.OK(t, got.code == 0)
	assert.OK(t, f.request() == nil)

	got = f.ci()
	assert.OK(t, got.code == 0)
	assert.OK(t, slices.Contains(f.request(), "context=ci/local"))
}

func TestSignoffRefused(t *testing.T) {
	untracked := func(f *signoffFixture) { f.write("new.txt", "") }
	stepA := func(script string) func(*signoffFixture) {
		return func(f *signoffFixture) { f.setenv("STEP_A", script) }
	}
	const moveAndRestore = "git checkout -q --detach HEAD~ && git checkout -q main"
	noReflog := func(f *signoffFixture) {
		f.git("config", "core.logAllRefUpdates", "false")
		must(f.t, os.RemoveAll(filepath.Join(f.repo, ".git", "logs")))
	}
	stepB := func(script string) func(*signoffFixture) {
		return func(f *signoffFixture) { f.setenv("STEP_B", script) }
	}
	for name, c := range map[string]struct {
		setup []func(*signoffFixture)
		args  []string
		want  string
	}{
		"failed step":     {setup: []func(*signoffFixture){stepB("false")}, want: "not every step passed"},
		"partial run":     {args: []string{"--step", "A"}, want: "only some of the steps were selected"},
		"untracked file":  {setup: []func(*signoffFixture){untracked}, want: "had uncommitted changes when the run started"},
		"cleaned by step": {setup: []func(*signoffFixture){untracked, stepB("rm new.txt")}, want: "had uncommitted changes when the run started"},
		"dirtied by step": {setup: []func(*signoffFixture){stepB("touch new.txt")}, want: "the working tree had uncommitted changes after a step"},
		"dirtied and cleaned by steps": {
			setup: []func(*signoffFixture){stepA("touch new.txt"), stepB("rm new.txt")},
			want:  "the working tree had uncommitted changes after a step",
		},
		"HEAD moved and restored by steps": {
			setup: []func(*signoffFixture){stepA("git checkout -q --detach HEAD~"), stepB("git checkout -q main")},
			want:  "HEAD moved during the run",
		},
		"HEAD moved and restored within a step": {
			setup: []func(*signoffFixture){stepA(moveAndRestore)},
			want:  "HEAD moved during the run",
		},
		"HEAD moved and restored without a reflog": {
			setup: []func(*signoffFixture){noReflog, stepA(moveAndRestore)},
			want:  "the reflog of HEAD is missing",
		},
		"HEAD moved and restored with the reflog disabled later": {
			setup: []func(*signoffFixture){
				func(f *signoffFixture) { f.git("config", "core.logAllRefUpdates", "false") },
				stepA(moveAndRestore),
			},
			want: "HEAD moved during the run",
		},
		"reflog emptied and refilled by step": {
			setup: []func(*signoffFixture){stepA("git reflog expire --expire=all HEAD && " + moveAndRestore)},
			want:  "the reflog of HEAD is missing, empty, or incomplete",
		},
		"reflog emptied before the run": {
			setup: []func(*signoffFixture){
				func(f *signoffFixture) { f.git("reflog", "expire", "--expire=all", "HEAD") },
				stepA(moveAndRestore),
			},
			want: "the reflog of HEAD is missing, empty, or incomplete",
		},
		"reflog emptied by step": {
			setup: []func(*signoffFixture){stepA(moveAndRestore + " && git reflog expire --expire=all HEAD")},
			want:  "the reflog of HEAD is missing, empty, or incomplete",
		},
		"moved HEAD": {
			setup: []func(*signoffFixture){stepB("git -c user.name=Test -c user.email=test@example.com commit -q --allow-empty -m Move")},
			want:  "HEAD moved during the run",
		},
		"unpushed HEAD": {
			setup: []func(*signoffFixture){func(f *signoffFixture) { f.git("commit", "-q", "--allow-empty", "-m", "Local") }},
			want:  "HEAD is not pushed",
		},
		"stale remote-tracking branch": {
			setup: []func(*signoffFixture){func(f *signoffFixture) {
				f.git("commit", "-q", "--allow-empty", "-m", "Local")
				f.git("update-ref", "refs/remotes/origin/main", "HEAD")
			}},
			want: "HEAD is not pushed",
		},
		"HEAD pushed to another remote": {
			setup: []func(*signoffFixture){func(f *signoffFixture) {
				other := filepath.Join(f.t.TempDir(), "other.git")
				f.git("init", "-q", "--bare", other)
				f.git("remote", "add", "other", other)
				f.git("commit", "-q", "--allow-empty", "-m", "Local")
				f.git("push", "-q", "other", "main")
			}},
			want: "HEAD is not pushed",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSignoffFixture(t, signoffSteps)
			for _, setup := range c.setup {
				setup(f)
			}
			got := f.ci(append(c.args, "--signoff")...)
			assert.OK(t, got.code == 1)
			assert.OK(t, strings.Contains(got.stderr, "ci: no signoff: "))
			assert.OK(t, strings.Contains(got.stderr, c.want))
			assert.OK(t, f.request() == nil)
		})
	}
}

func TestConfigPathWithSymlink(t *testing.T) {
	f := newSignoffFixture(t, signoffSteps)
	const where = "[[step]]\nname = 'Where'\nrun = 'pwd -P'\n"
	must(t, os.MkdirAll(filepath.Join(f.repo, "..", "other", "sub"), 0o755))
	f.write("../other/extra.toml", where)
	must(t, os.Symlink("../other/sub", filepath.Join(f.repo, "link")))
	must(t, os.Symlink("../other/extra.toml", filepath.Join(f.repo, "extra-link.toml")))
	f.git("add", ".")
	f.git("commit", "-q", "-m", "Add symlinks")
	f.git("push", "-q", "origin", "main")
	other, err := filepath.EvalSymlinks(filepath.Join(f.repo, "..", "other"))
	must(t, err)

	// The system opens other/extra.toml for each path. The steps have to run
	// there, and ci must not sign off the repository it was started in.
	check := func(got outcome) {
		t.Helper()
		assert.OK(t, got.code == 1)
		assert.OK(t, strings.Contains(got.stdout, "\n"+other+"\n"))
		assert.OK(t, strings.Contains(got.stderr, "ci: no signoff: "))
		assert.OK(t, f.request() == nil)
	}
	check(f.ci("--signoff", "--config", "link/../extra.toml"))
	check(f.ci("--signoff", "--config", f.repo+"/link/../extra.toml"))
	check(f.ci("--signoff", "--config", "extra-link.toml"))

	// A shell sets PWD to the path with the symlink.
	f.setenv("PWD", filepath.Join(f.repo, "link"))
	check(f.ciIn("link", "--signoff", "--config", "../extra.toml"))
}

func TestSignoffRefusedFromConfigIsNotAnError(t *testing.T) {
	f := newSignoffFixture(t, signoffSteps+"[signoff]\nenabled = true\n")
	got := f.ci("--step", "A")
	assert.OK(t, got.code == 0)
	assert.OK(t, got.stderr == "ci: no signoff: only some of the steps were selected\n")
	assert.OK(t, f.request() == nil)
}

func TestSignoffRequestFails(t *testing.T) {
	for _, args := range [][]string{{"--signoff"}, nil} {
		f := newSignoffFixture(t, signoffSteps+"[signoff]\nenabled = true\n")
		f.setenv("GH_FAIL", "/statuses/")
		got := f.ci(args...)
		assert.OK(t, got.code == 1)
		assert.OK(t, got.stderr == "ci: signoff failed: gh: Not Found (HTTP 404)\n")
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
			want:  "gh: Not Found (HTTP 404)",
		},
		"gh is missing": {
			setup: func(f *signoffFixture) {
				git, err := exec.LookPath("git")
				must(f.t, err)
				bin := f.t.TempDir()
				must(f.t, os.Symlink(git, filepath.Join(bin, "git")))
				f.setenv("PATH", bin)
			},
			want: `exec: "gh": executable file not found in $PATH`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSignoffFixture(t, signoffSteps+"[signoff]\nenabled = true\n")
			c.setup(f)
			want := "ci: no signoff: cannot check whether HEAD is pushed: " + c.want + "\n"

			got := f.ci()
			assert.OK(t, got.code == 0)
			assert.OK(t, got.stderr == want)

			got = f.ci("--signoff")
			assert.OK(t, got.code == 1)
			assert.OK(t, got.stderr == want)
			assert.OK(t, f.request() == nil)
		})
	}
}
