package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/toqoz/gopwt/v3/assert"
)

// inShell runs ci in a shell after a shell command, such as ulimit.
func (f *fixture) inShell(prepare string, args ...string) outcome {
	f.t.Helper()
	cmd, stdout, stderr := f.command(".", args...)
	cmd.Args = append([]string{"sh", "-c", prepare + ` && exec "$0" "$@"`, cmd.Path}, args...)
	cmd.Path = "/bin/sh"
	cmd.Run()
	return outcome{cmd.ProcessState.ExitCode(), stdout.String(), stderr.String()}
}

func TestStepsHaveSettingsOfShell(t *testing.T) {
	t.Parallel()
	f := newFixture(t, `
checks:
  - name: Main
    steps:
      - {name: Shell, run: umask; ulimit -S -n; ulimit -S -c; touch file; ls -l file | cut -c1-10}
      - {name: Program, run: [sh, -c, "umask; ulimit -S -n"]}
`)
	// Another shell starts the daemon.
	assert.Require(t, f.inShell("umask 022; ulimit -S -n 200", "list").code == 0)
	for _, c := range []struct{ umask, nofile, mode string }{
		{"0077", "123", "-rw-------"},
		{"0002", "150", "-rw-rw-r--"},
	} {
		got := f.inShell("umask "+c.umask+"; ulimit -S -n "+c.nofile+"; ulimit -S -c 0", "--no-signoff")
		assert.Require(t, got.code == 0)
		id := strings.TrimSpace(got.stdout)
		got = f.ci("wait", id)
		assert.OK(t, got.code == 0 && got.stderr == "")
		out := f.ci("logs", id).stdout
		assert.OK(t, strings.Contains(out, "] Shell\n"+c.umask+"\n"+c.nofile+"\n0\n"+c.mode+"\n"))
		assert.OK(t, strings.Contains(out, "] Program\n"+c.umask+"\n"+c.nofile+"\n"))
	}
}

func TestLimitAboveHardLimitOfDaemon(t *testing.T) {
	t.Parallel()
	f := newFixture(t, oneStep("Step", "run: ulimit -S -n"))
	assert.Require(t, f.inShell("ulimit -n 200", "list").code == 0)
	assert.Require(t, f.inShell("ulimit -S -n 220", "--no-signoff").code == 0)
	// The run gets what is possible, and the result says so.
	got := f.ci("wait", "1")
	assert.OK(t, got.code == 0)
	assert.OK(t, strings.HasPrefix(got.stderr, "ci: the limit nofile (ulimit -n) was 200 instead of 220, because the daemon"))
	assert.OK(t, strings.Contains(f.ci("logs", "1").stdout, "] Step\n200\n"))

	// A restart in this shell, which has a higher hard limit, helps.
	assert.OK(t, f.ci("daemon", "restart").code == 0)
	assert.Require(t, f.inShell("ulimit -S -n 220", "--no-signoff").code == 0)
	got = f.ci("wait", "2")
	assert.OK(t, got.code == 0 && got.stderr == "")
	assert.OK(t, strings.Contains(f.ci("logs", "2").stdout, "] Step\n220\n"))
}

func TestUnlimitedSettings(t *testing.T) {
	t.Parallel()
	var nofile syscall.Rlimit
	must(t, syscall.Getrlimit(syscall.RLIMIT_NOFILE, &nofile))
	f := newFixture(t, oneStep("Step", "run: ulimit -S -n; echo started"))
	hard := "ulimit -S -n $(ulimit -H -n)"
	got := f.inShell(hard, "--no-signoff")
	assert.Require(t, got.code == 0)
	got = f.ci("wait", "1")
	assert.OK(t, got.code == 0 && got.stderr == "")
	want, err := exec.Command("/bin/sh", "-c", hard+"; ulimit -S -n").Output()
	must(t, err)
	assert.OK(t, strings.Contains(f.ci("logs", "1").stdout, "] Step\n"+string(want)+"started\n"))
}

func TestLauncherReportsProgramThatCannotStart(t *testing.T) {
	t.Parallel()
	f := newFixture(t, oneStep("Step", "run: [./ci.yaml]"))
	got := f.run("--no-signoff")
	assert.OK(t, got.code == 1)
	assert.OK(t, matches(`^  failed +Step .*  exec \./ci\.yaml: permission denied$`, got.stdout))
}

func TestLauncherSurvivesDeletedProgram(t *testing.T) {
	f, marker := newBlockedFixture(t)
	config, err := os.ReadFile(filepath.Join(f.repo, "ci.yaml"))
	must(t, err)
	f.write("ci.yaml", string(config)+"      - {name: Next, run: echo reached}\n")
	f.commit()
	other := f.otherVersion()
	id := other.enqueue("--no-signoff")
	other.waitReady()
	must(t, os.Remove(other.exe))
	must(t, os.WriteFile(marker, nil, 0o644))
	assert.OK(t, f.ci("wait", id).code == 0)
	assert.OK(t, strings.Contains(f.ci("logs", id).stdout, "\nreached\n"))
}

func TestCopyProgram(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	from, to := filepath.Join(dir, "from"), filepath.Join(dir, "to")
	must(t, os.WriteFile(from, []byte("program"), 0o600))
	must(t, copyProgram(from, to))
	data, err := os.ReadFile(to)
	must(t, err)
	info, err := os.Stat(to)
	must(t, err)
	assert.OK(t, string(data) == "program" && fmt.Sprint(info.Mode()) == "-rwx------")
}

func TestLauncherIsIndependentFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	exe := filepath.Join(dir, "ci")
	must(t, os.WriteFile(exe, []byte("one"), 0o700))
	stat := func(path string) os.FileInfo {
		info, err := os.Stat(path)
		must(t, err)
		return info
	}
	path, err := installLauncher(exe, dir)
	must(t, err)
	first := stat(path)
	assert.OK(t, !os.SameFile(stat(exe), first))

	// The same program does not need a new file.
	_, err = installLauncher(exe, dir)
	must(t, err)
	assert.OK(t, os.SameFile(first, stat(path)))

	// Another program does, and so does a link to the program.
	must(t, os.WriteFile(exe, []byte("two"), 0o700))
	_, err = installLauncher(exe, dir)
	must(t, err)
	data, err := os.ReadFile(path)
	must(t, err)
	assert.OK(t, string(data) == "two" && !os.SameFile(first, stat(path)))
	must(t, os.Remove(path))
	must(t, os.Link(exe, path))
	_, err = installLauncher(exe, dir)
	must(t, err)
	assert.OK(t, !os.SameFile(stat(exe), stat(path)))
}

func TestLauncherIsReplacedIfItCannotRun(t *testing.T) {
	t.Parallel()
	for _, mode := range []os.FileMode{0o600, 0o300, 0o000} {
		t.Run(fmt.Sprintf("%04o", mode), func(t *testing.T) {
			f := newFixture(t, oneStep("Step", "run: 'true'"))
			assert.Require(t, f.run("--no-signoff").code == 0)
			assert.Require(t, f.ci("daemon", "stop").code == 0)
			path := filepath.Join(f.store.dir, launcherName)
			must(t, os.Chmod(path, mode))
			got := f.run("--no-signoff")
			assert.OK(t, got.code == 0 && got.stderr == "")
			info, err := os.Stat(path)
			must(t, err)
			assert.OK(t, info.Mode().Perm() == 0o700)
		})
	}
}
