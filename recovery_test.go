package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/toqoz/gopwt/v3/assert"
)

// strayConfig has a step that depends on MODE. It writes to the working tree
// until it is killed, or fails if anything else writes there.
var strayConfig = oneStep("Step", `run: |
  write() { while :; do touch stray; sleep 0.05; done; }
  case $MODE in
  foreground) trap '' TERM; echo $PPID > runner; echo $$ > pid; touch ready; write ;;
  background) write & echo $! > pid; echo $PPID > runner ;;
  orphan) write & echo $! > pid; echo $PPID > runner; touch ready ;;
  check) sleep 1; test ! -e stray ;;
  esac`) + `      - {name: Hold, run: 'if [ "$MODE" = orphan ]; then sleep 60; fi'}
`

func TestStopsStepsOfKilledDaemon(t *testing.T) {
	t.Parallel()
	// In the second case, the step that started the process has exited.
	for _, mode := range []string{"foreground", "orphan"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t, strayConfig)
			f.setenv("MODE", mode)
			first := f.enqueue("--no-signoff")
			f.waitReady()
			f.setenv("MODE", "check")
			second := f.enqueue("--no-signoff")
			pid := f.pid()
			t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
			must(t, syscall.Kill(f.daemonPID(), syscall.SIGKILL))
			assert.OK(t, f.ci("wait", first).code == 137)
			assert.OK(t, syscall.Kill(pid, 0) == syscall.ESRCH)
			assert.OK(t, f.ci("wait", second).code == 0)
		})
	}
}

func TestStopsBackgroundProcessesAfterRun(t *testing.T) {
	t.Parallel()
	f := newFixture(t, strayConfig)
	f.setenv("MODE", "background")
	assert.OK(t, f.run("--no-signoff").code == 0)
	pid := f.pid()
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
	assert.OK(t, syscall.Kill(pid, 0) == syscall.ESRCH)
	f.setenv("MODE", "check")
	assert.OK(t, f.run("--no-signoff").code == 0)
}

func TestQueueWhileDaemonStops(t *testing.T) {
	t.Parallel()
	f := newFixture(t, oneStep("Step", `run: |
  [ -z "$SLOW" ] && exit
  trap 'touch stopping; sleep 2; exit 1' TERM
  echo $PPID > runner
  touch ready
  while :; do sleep 0.05; done`))
	f.setenv("SLOW", "1")
	first := f.enqueue()
	f.waitReady()
	must(t, syscall.Kill(f.daemonPID(), syscall.SIGTERM))
	assert.OK(t, eventually(func() bool { return f.exists("stopping") }))
	f.setenv("SLOW", "")
	second := f.enqueue()
	assert.OK(t, f.record(first).State == running)
	// No other command starts a runner.
	assert.OK(t, eventually(func() bool { return f.record(second).State == finished }))
	assert.OK(t, *f.record(first).ExitCode == 143)
}

func TestCanceledRunIsNeverSignedOff(t *testing.T) {
	f := newSignoffFixture(t, signoffChecks)
	f.setenv("STEP_LINT", "true")
	marker := filepath.Join(t.TempDir(), "go")
	f.setenv("GH_POST_HOOK", waitFor+"touch ready; wait_for '"+marker+"'")
	id := f.enqueue()
	f.waitReady()
	canceled := f.ci("cancel", id)
	must(t, os.WriteFile(marker, nil, 0o644))
	got := f.ci("wait", id)
	r := f.record(id)
	assert.OK(t, got.code != 143 || r.Statuses == nil)
	// It is too late to take the first status back, so ci refuses.
	assert.OK(t, canceled == outcome{code: 1, stderr: "ci: run 1 has finished its checks and is being signed off\n"})
	assert.OK(t, got.code == 0)
	assert.OK(t, len(r.Statuses) == 2)
}

func TestConfigSymlinkToOtherRepository(t *testing.T) {
	t.Parallel()
	f := newFixture(t, oneStep("Own", "run: 'true'"))
	other := f.neighbor(oneStep("Other", "run: 'true'"))
	must(t, os.Mkdir(filepath.Join(f.repo, "sub"), 0o755))
	f.write("sub/ci.yaml", oneStep("Sub", "run: 'true'"))
	f.commit()

	check := func(args ...string) {
		t.Helper()
		got := f.ci(args...)
		assert.OK(t, got.code == 2)
		assert.OK(t, got.stdout == "" && strings.Contains(got.stderr, "is a symlink to another repository"))
		_, err := os.Stat(f.store.dir)
		assert.OK(t, os.IsNotExist(err))
	}
	for name, target := range map[string]string{"ci.yaml": other.repo + "/ci.yaml", "sub": other.repo} {
		must(t, os.RemoveAll(filepath.Join(f.repo, name)))
		must(t, os.Symlink(target, filepath.Join(f.repo, name)))
	}
	check()
	check("--config", "ci.yaml")
	check("--config", "sub/ci.yaml")
	check("--config", filepath.Join(f.repo, "sub/ci.yaml"))
	f.commit()
	check()
}

func TestWaitGetsResultDespitePruning(t *testing.T) {
	t.Parallel()
	f, marker := newBlockedFixture(t)
	id := f.enqueue()
	f.waitReady()
	start := func() (*exec.Cmd, func() string) {
		cmd, stdout, stderr := f.command(".", "wait", id)
		must(t, cmd.Start())
		return cmd, func() string { return stdout.String() + stderr.String() }
	}
	// These runs finish first, although they were queued later.
	template := *f.record(id)
	fill := func() {
		must(t, f.store.locked(func() error {
			for range keepRuns + 5 {
				r := template
				if err := f.addLocked(&r); err != nil {
					return err
				}
				if err := f.store.end(&r, 0); err != nil {
					return err
				}
			}
			return nil
		}))
	}
	fill()
	waiting, _ := start()
	paused, output := start()
	assert.OK(t, eventually(func() bool { return f.ci("list").code == 0 }))
	must(t, paused.Process.Signal(syscall.SIGSTOP))
	must(t, os.WriteFile(marker, nil, 0o644))
	waiting.Wait()
	assert.OK(t, waiting.ProcessState.ExitCode() == 0)

	// The other one has not looked at the result yet.
	assert.OK(t, eventually(func() bool { return f.record(id).State == finished }))
	fill()
	must(t, paused.Process.Signal(syscall.SIGCONT))
	paused.Wait()
	assert.OK(t, paused.ProcessState.ExitCode() == 0)
	assert.OK(t, strings.Contains(output(), "1/1 checks passed"))
}

// addLocked adds a run while the caller has the queue lock.
func (f *fixture) addLocked(r *runRecord) error {
	ids, err := f.store.ids()
	if err != nil {
		return err
	}
	r.ID = ids[len(ids)-1] + 1
	if err := os.Mkdir(f.store.runDir(r.ID), 0o700); err != nil {
		return err
	}
	return f.store.save(r)
}

func TestLastRunOfOtherWorktree(t *testing.T) {
	t.Parallel()
	f := newFixture(t, oneStep("Step", `run: exit "$CODE"`))
	f.setenv("CODE", "0")
	f.enqueue()
	f.git("worktree", "add", "-q", "../linked")
	f.setenv("CODE", "3")
	got := f.ciIn("../linked", "--no-signoff")
	assert.OK(t, got == outcome{stdout: "2\n"})
	for _, dir := range []string{".", "../linked", ".git"} {
		assert.OK(t, f.ciIn(dir, "wait").code == 1)
		assert.OK(t, strings.Contains(f.ciIn(dir, "logs").stdout, "(exit 3)"))
	}
}

func TestDoesNotTouchForeignWorktree(t *testing.T) {
	t.Parallel()
	for name, place := range map[string]func(f *fixture){
		"symlink to the working tree": func(f *fixture) {
			must(f.t, os.Symlink(f.repo, f.tree()))
		},
		"symlink to a linked working tree": func(f *fixture) {
			f.git("worktree", "add", "-q", "--detach", "../linked")
			must(f.t, os.Symlink(filepath.Join(f.repo, "../linked"), f.tree()))
		},
		"symlinked parent": func(f *fixture) {
			parent := filepath.Dir(f.tree())
			must(f.t, os.RemoveAll(parent))
			must(f.t, os.Symlink(f.t.TempDir(), parent))
			must(f.t, os.Symlink(f.repo, f.tree()))
		},
		"other repository": func(f *fixture) {
			f.git("init", "-q", "-b", "main", f.tree())
		},
		"unregistered": func(f *fixture) {
			f.git("worktree", "add", "-q", "--detach", f.tree())
			must(f.t, os.RemoveAll(filepath.Join(f.repo, ".git", "worktrees")))
		},
		".git of the repository": func(f *fixture) {
			must(f.t, os.Mkdir(f.tree(), 0o755))
			must(f.t, os.WriteFile(filepath.Join(f.tree(), ".git"), []byte("gitdir: "+filepath.Join(f.repo, ".git")+"\n"), 0o644))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, oneStep("Step", "run: 'true'"))
			must(t, os.MkdirAll(filepath.Dir(f.tree()), 0o700))
			// Another run keeps the queue busy until the files are there.
			busy, marker := newBlockedFixture(t)
			busy.useState(filepath.Dir(f.store.dir))
			place(f)
			busy.enqueue()
			busy.waitReady()
			id := f.enqueue()
			f.write("untracked", "")
			must(t, os.WriteFile(filepath.Join(f.tree(), "untracked"), nil, 0o644))
			must(t, os.WriteFile(marker, nil, 0o644))
			got := f.ci("wait", id)
			assert.OK(t, got.code == 1)
			assert.OK(t, strings.Contains(got.stderr, "is not a working tree that ci created"))
			_, err := os.Stat(filepath.Join(f.tree(), "untracked"))
			assert.OK(t, err == nil)
			_, err = os.Stat(filepath.Join(f.repo, "untracked"))
			assert.OK(t, err == nil)
			assert.OK(t, f.git("branch", "--show-current") == "main")
		})
	}
}

// start starts a shell script in a group. The script has to write a line when
// it is ready.
func (g processGroup) start(t *testing.T, script string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: g.ID}
	out, err := cmd.StdoutPipe()
	must(t, err)
	must(t, cmd.Start())
	_, err = bufio.NewReader(out).ReadString('\n')
	must(t, err)
	go cmd.Wait()
	t.Cleanup(func() { cmd.Process.Kill() })
	return cmd
}

func (g processGroup) mustInspect(t *testing.T) groupState {
	t.Helper()
	state, err := g.inspect()
	must(t, err)
	return state
}

func newGroup(t *testing.T) processGroup {
	t.Helper()
	g, err := startGroup(func(processGroup) error { return nil })
	must(t, err)
	t.Cleanup(func() { g.signal(syscall.SIGKILL) })
	return g
}

func alive(cmd *exec.Cmd) bool {
	time.Sleep(200 * time.Millisecond) // Let a signal arrive.
	return syscall.Kill(cmd.Process.Pid, 0) == nil
}

func TestProcessGroup(t *testing.T) {
	t.Parallel()
	g := newGroup(t)
	assert.OK(t, g.mustInspect(t) == groupIdle)
	first := g.start(t, "echo; exec sleep 60")
	second := g.start(t, "trap '' TERM; echo; while :; do sleep 0.1; done")
	assert.OK(t, g.mustInspect(t) == groupBusy)
	g.release() // Does nothing while there are other processes.
	g.signal(syscall.SIGTERM)
	assert.OK(t, gone(first.Process.Pid))
	assert.OK(t, g.mustInspect(t) == groupBusy)
	must(t, stopLeftovers([]processGroup{g}))
	assert.OK(t, gone(second.Process.Pid))
	assert.OK(t, g.mustInspect(t) == groupGone)

	idle := newGroup(t)
	idle.release()
	assert.OK(t, gone(idle.ID))
}

func TestProcessGroupThatIsNotStoredEnds(t *testing.T) {
	t.Parallel()
	var stored processGroup
	_, err := startGroup(func(g processGroup) error {
		stored = g
		return errors.New("disk full")
	})
	assert.OK(t, err != nil && err.Error() == "disk full")
	assert.OK(t, gone(stored.ID))
}

func TestDoesNotStopUnrelatedProcessGroup(t *testing.T) {
	t.Parallel()
	// The group has a recorded ID, but started later, even if only a little.
	g := newGroup(t)
	other := g.start(t, "echo; exec sleep 60")
	reused := g
	reused.Start = "earlier"
	reused.Session = g.Session + 1 // An unrelated group is in another session.
	assert.OK(t, reused.mustInspect(t) == groupGone)
	must(t, stopLeftovers([]processGroup{reused}))
	assert.OK(t, alive(other))

	// Without the guard, it could be the recorded group. ci stops nothing, but
	// does not claim that the group is gone either.
	must(t, syscall.Kill(g.ID, syscall.SIGKILL))
	assert.OK(t, gone(g.ID))
	assert.OK(t, g.mustInspect(t) == groupUnknown)
	g.signal(syscall.SIGKILL)
	err := stopLeftovers([]processGroup{g})
	assert.OK(t, err != nil && strings.Contains(err.Error(), fmt.Sprintf("process group %d may still have", g.ID)))
	assert.OK(t, alive(other))
}

func TestRunFailsWhileProcessesMayBeLeft(t *testing.T) {
	t.Parallel()
	f := newFixture(t, strayConfig)
	f.setenv("MODE", "foreground")
	first := f.enqueue("--no-signoff")
	f.waitReady()
	pid := f.pid()
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
	guard, err := syscall.Getpgid(pid)
	must(t, err)
	must(t, syscall.Kill(guard, syscall.SIGKILL))
	must(t, syscall.Kill(f.daemonPID(), syscall.SIGKILL))
	f.setenv("MODE", "check")
	second := f.enqueue("--no-signoff")
	want := fmt.Sprintf("process group %d may still have processes of a step", guard)
	waitLong := func(id string) outcome {
		eventually(func() bool { return f.record(id).State == finished })
		return f.ci("wait", id)
	}
	got := waitLong(first)
	assert.OK(t, got.code == 137 && strings.Contains(got.stderr, want))
	got = waitLong(second)
	assert.OK(t, got.code == 1 && strings.Contains(got.stderr, "cannot start after run 1: "+want))
	assert.OK(t, matches(`^  not run +Main `, got.stdout))
	assert.OK(t, syscall.Kill(pid, 0) == nil)

	// The queue works again once the process is gone.
	must(t, syscall.Kill(pid, syscall.SIGKILL))
	assert.OK(t, f.run("--no-signoff").code == 0)
	assert.OK(t, f.record(first).Groups == nil)
}

func TestReportsEnvironmentThatCannotBeDeleted(t *testing.T) {
	t.Parallel()
	s := &store{dir: t.TempDir()}
	must(t, os.Mkdir(filepath.Join(s.dir, "runs"), 0o700))
	r := &runRecord{State: queued}
	must(t, s.add(r, nil))
	path := filepath.Join(s.runDir(r.ID), envName)
	must(t, os.Remove(path))
	must(t, os.MkdirAll(filepath.Join(path, "file"), 0o700))
	must(t, s.end(r, 0))
	assert.OK(t, len(r.Problems) == 1 && strings.Contains(r.Problems[0], envName))
	assert.OK(t, r.State == finished)
}

// newSubmoduleFixture returns a repository with the submodule lib, which has the
// submodule nested. It also returns the repository of lib.
func newSubmoduleFixture(t *testing.T, script string) (f, lib *fixture) {
	t.Helper()
	nested := newFixture(t, "")
	nested.write(".gitignore", "cache\n")
	nested.write("file", "nested 1")
	nested.commit()
	f, lib = newFixture(t, oneStep("Step", "run: |\n  "+script)), newFixture(t, "")
	for _, x := range []*fixture{f, lib} {
		x.setenv("GIT_ALLOW_PROTOCOL", "file") // Off by default for submodules.
	}
	lib.write(".gitignore", "cache\n")
	lib.write("file", "lib 1")
	lib.git("submodule", "--quiet", "add", nested.repo, "nested")
	lib.commit()
	f.git("submodule", "--quiet", "add", lib.repo, "lib")
	f.git("submodule", "--quiet", "update", "--init", "--recursive")
	f.commit()
	return f, lib
}

func (f *fixture) readTree(name string) string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.tree(), name))
	must(f.t, err)
	return string(data)
}

func TestSubmodules(t *testing.T) {
	t.Parallel()
	// The step fails if it finds anything that an earlier run has left, except
	// ignored files.
	f, lib := newSubmoduleFixture(t, `cat lib/file lib/nested/file
  for dir in . lib lib/nested; do test -z "$(git -C $dir status --porcelain --ignore-submodules=none)"; done
  for dir in lib lib/nested; do
    echo run >> $dir/cache; echo changed > $dir/file; touch $dir/untracked; mkdir $dir/dir; touch $dir/dir/file
  done
  git -C lib -c user.name=T -c user.email=t@example.com commit -qam Moved`)
	for range 2 {
		got := f.run("--no-signoff")
		assert.OK(t, got.code == 0)
		assert.OK(t, strings.Contains(got.stdout, "lib 1nested 1"))
	}
	assert.OK(t, f.readTree("lib/cache") == "run\nrun\n")
	assert.OK(t, f.readTree("lib/nested/cache") == "run\nrun\n")

	// Another commit of the repository has another commit of the submodule.
	first := f.git("rev-parse", "HEAD")
	lib.write("file", "lib 2")
	lib.commit()
	f.git("-C", "lib", "pull", "-q", "origin", "main")
	got := f.run("--no-signoff")
	assert.OK(t, got.code == 0)
	assert.OK(t, strings.Contains(got.stdout, "lib 2nested 1"))
	f.git("checkout", "-q", "--detach", first)
	f.git("submodule", "--quiet", "update", "--recursive")
	assert.OK(t, strings.Contains(f.run("--no-signoff").stdout, "lib 1nested 1"))

	// The submodule disappears together with its files.
	f.git("rm", "-q", "lib")
	f.write("ci.yaml", oneStep("Step", "run: test ! -e lib"))
	assert.OK(t, f.run("--no-signoff").code == 0)
}

func TestSubmoduleChangesPreventSignoff(t *testing.T) {
	for script, want := range map[string]int{"touch lib/nested/new": 1, "touch lib/nested/cache": 0} {
		f, _ := newSubmoduleFixture(t, script)
		f.fakeGH(f.repo) // Every commit counts as pushed.
		got := f.run("--signoff")
		assert.OK(t, got.code == want)
		assert.OK(t, strings.Contains(got.stderr, "the steps left uncommitted or untracked changes") == (want == 1))
	}
}

func TestSubmoduleThatCannotBeUpdated(t *testing.T) {
	t.Parallel()
	f, lib := newSubmoduleFixture(t, "mkdir -p lib/cache; touch reached")
	assert.OK(t, f.run("--no-signoff").code == 0)

	// The commit exists only in the working tree of the user.
	good := f.git("rev-parse", "HEAD")
	f.git("-C", "lib", "commit", "-q", "--allow-empty", "-m", "Local")
	commit := f.git("-C", "lib", "rev-parse", "HEAD")
	got := f.run()
	assert.OK(t, got.code == 1)
	assert.OK(t, matches(`^  not run +Step +-$`, got.stdout))
	assert.OK(t, strings.Contains(got.stderr, ": cannot update the submodules: ") && strings.Contains(got.stderr, commit))
	assert.OK(t, !f.exists("reached"))

	// The failure has not deleted any caches, and a push is enough to go on.
	f.git("-C", "lib", "push", "-q", lib.repo, "HEAD:refs/heads/pushed")
	assert.OK(t, f.exists("lib/cache"))
	assert.OK(t, f.run("--no-signoff").code == 0)

	// A killed git leaves a lock.
	dir, err := output(filepath.Join(f.tree(), "lib"), "git", "rev-parse", "--absolute-git-dir")
	must(t, err)
	must(t, os.WriteFile(filepath.Join(dir, "index.lock"), nil, 0o644))
	f.git("checkout", "-q", "--detach", good)
	f.git("submodule", "--quiet", "update")
	assert.OK(t, f.run("--no-signoff").code == 0)
	assert.OK(t, f.exists("lib/cache"))
}

func TestStopsSubmoduleUpdate(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"cancel", "kill the daemon"} {
		t.Run(how, func(t *testing.T) {
			f, _ := newSubmoduleFixture(t, "echo reached")
			// A server that never answers.
			marker := filepath.Join(t.TempDir(), "started")
			f.setenv("GIT_SSH_COMMAND", "echo $$ > '"+marker+"'; sleep 60; :")
			f.setenv("GIT_ALLOW_PROTOCOL", "file:ssh")
			f.git("config", "-f", ".gitmodules", "submodule.lib.url", "ssh://host.invalid/lib")
			f.git("config", "submodule.lib.url", "ssh://host.invalid/lib")
			f.commit()
			id := f.enqueue()
			var pid int
			assert.Require(t, eventually(func() bool {
				data, _ := os.ReadFile(marker)
				n, err := strconv.Atoi(strings.TrimSpace(string(data)))
				pid = n
				return err == nil
			}))
			want := 143
			if how == "cancel" {
				assert.OK(t, f.ci("cancel", id).code == 0)
			} else {
				want = 137
				f.killDaemon()
			}
			got := f.ci("wait", id)
			assert.OK(t, got.code == want)
			assert.OK(t, gone(pid))
			assert.OK(t, f.ci("logs", id).stdout == "")
		})
	}
}

func TestStopsStepStartedJustBeforeDaemonIsKilled(t *testing.T) {
	t.Parallel()
	// Storing the state of so many steps takes longer than the step needs to
	// kill the daemon.
	var config strings.Builder
	config.WriteString(`checks:
  - name: First
    steps:
      - name: Kill
        run: |
          [ "$MODE" = check ] && { sleep 1; test ! -e stray; exit; }
          kill -9 $PPID
          echo $$ > "$PIDFILE"
          while :; do touch stray; sleep 0.05; done
      - {name: Exit, run: exit}
  - name: Many
    signoff: false
    steps:
`)
	for i := range 5000 {
		fmt.Fprintf(&config, "      - {name: %d %s, run: exit}\n", i, strings.Repeat("x", 200))
	}
	f := newFixture(t, config.String())
	pidFile := filepath.Join(t.TempDir(), "pid")
	f.setenv("PIDFILE", pidFile)
	first := f.enqueue("--no-signoff", "--check", "First", "--check", "Many")
	t.Cleanup(func() {
		if data, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
				syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	assert.OK(t, eventually(func() bool { return !f.daemonActive() }))
	f.setenv("MODE", "check")
	second := f.enqueue("--no-signoff", "--check", "First")
	assert.OK(t, f.ci("wait", first).code == 137)
	assert.OK(t, f.ci("wait", second).code == 0)
}

func TestSignalLeavesNoRunInQueue(t *testing.T) {
	t.Parallel()
	f, marker := newBlockedFixture(t)
	f.enqueue()
	f.waitReady()
	f.enqueue()
	must(t, syscall.Kill(f.daemonPID(), syscall.SIGTERM))
	must(t, os.WriteFile(marker, nil, 0o644))
	// No other command starts a runner.
	for id, code := range map[string]int{"1": 143, "2": 0} {
		assert.Require(t, eventually(func() bool { return f.record(id).State == finished }))
		assert.OK(t, *f.record(id).ExitCode == code)
	}
}

func TestDoesNotTouchWorktreeOfUserAtManagedPath(t *testing.T) {
	t.Parallel()
	for _, used := range []bool{false, true} {
		f := newFixture(t, oneStep("Step", "run: 'true'"))
		if used { // Then the user has replaced the one of ci.
			assert.OK(t, f.run("--no-signoff").code == 0)
			f.git("worktree", "remove", "--force", "--force", f.tree())
		}
		f.git("worktree", "add", "-q", "-b", "mine", f.tree())
		must(t, os.WriteFile(filepath.Join(f.tree(), "untracked"), nil, 0o644))
		got := f.run("--no-signoff")
		assert.OK(t, got.code == 1)
		assert.OK(t, strings.Contains(got.stderr, "is not a working tree that ci created"))
		assert.OK(t, f.exists("untracked"))
		assert.OK(t, f.git("-C", f.tree(), "branch", "--show-current") == "mine")
	}
}

func TestSubmoduleWithUpdateNone(t *testing.T) {
	t.Parallel()
	f, _ := newSubmoduleFixture(t, "cat lib/file")
	f.git("config", "-f", ".gitmodules", "submodule.lib.update", "none")
	f.git("config", "submodule.lib.update", "none")
	got := f.run("--no-signoff")
	assert.OK(t, got.code == 0)
	assert.OK(t, strings.Contains(got.stdout, "lib 1"))
}

func TestListShowsRunsThatFinishedLast(t *testing.T) {
	t.Parallel()
	f := newFixture(t, oneStep("Step", "run: 'true'"))
	f.enqueue()
	assert.OK(t, f.ci("wait", "1").code == 0)
	must(t, f.store.locked(func() error {
		for range listedRuns + 5 {
			r := *f.record("1")
			if err := f.addLocked(&r); err != nil {
				return err
			}
			if err := f.store.end(&r, 0); err != nil {
				return err
			}
		}
		return f.store.end(f.record("1"), 0) // This one has finished last.
	}))
	var ids []string
	for line := range strings.Lines(f.ci("list").stdout) {
		ids = append(ids, strings.Fields(line)[0])
	}
	assert.OK(t, len(ids) == 1+listedRuns)
	assert.OK(t, ids[1] == "1" && ids[2] == "8" && ids[len(ids)-1] == "26")
}

func TestKeepsRepositoriesInManagedWorktree(t *testing.T) {
	t.Parallel()
	const kept = "is a repository inside the managed working tree"
	for name, c := range map[string]struct {
		place func(f *fixture)
		want  string // In the error, or empty if the run passes.
	}{
		"working tree": {func(f *fixture) {
			f.git("worktree", "add", "-q", "-b", "mine", filepath.Join(f.tree(), "dir/other"))
		}, kept},
		"repository": {func(f *fixture) {
			f.git("init", "-q", filepath.Join(f.tree(), "dir/other"))
		}, kept},
		"bare repository": {func(f *fixture) {
			f.git("init", "-q", "--bare", filepath.Join(f.tree(), "dir/other"))
		}, kept},
		"working tree without its repository": {func(f *fixture) {
			f.git("worktree", "add", "-q", "-b", "mine", filepath.Join(f.tree(), "dir/other"))
			must(f.t, os.RemoveAll(filepath.Join(f.repo, ".git/worktrees/other")))
		}, kept},
		// Build tools keep repositories in their caches.
		"ignored": {func(f *fixture) {
			f.git("init", "-q", filepath.Join(f.tree(), "cache/dir/other"))
		}, ""},
		"ignored until now": {func(f *fixture) {
			f.git("init", "-q", filepath.Join(f.tree(), "cache/dir/other"))
			f.write(".gitignore", "")
		}, kept},
		"ignored, but in the way": {func(f *fixture) {
			f.git("init", "-q", filepath.Join(f.tree(), "cache/dir/other"))
			must(f.t, os.MkdirAll(filepath.Join(f.repo, "cache/dir/other"), 0o755))
			f.write("cache/dir/other/untracked", "from the commit")
			f.git("add", "-f", "cache")
		}, kept},
		"ignored in a broken working tree": {func(f *fixture) {
			f.git("init", "-q", filepath.Join(f.tree(), "cache/dir/other"))
			dir, err := output(f.tree(), "git", "rev-parse", "--absolute-git-dir")
			must(f.t, err)
			must(f.t, os.WriteFile(filepath.Join(dir, "index"), []byte("broken"), 0o644))
		}, kept},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, oneStep("Step", "run: 'true'"))
			f.write(".gitignore", "cache\n")
			assert.Require(t, f.run("--no-signoff").code == 0)
			c.place(f)
			file := "dir/other/untracked"
			if !f.exists("dir/other") {
				file = "cache/" + file
			}
			f.touch(file)
			for range 2 { // The first run must not prepare the ground for the next.
				got := f.run("--no-signoff")
				assert.OK(t, (got.code == 0) == (c.want == ""))
				assert.OK(t, strings.Contains(got.stderr, c.want))
				assert.OK(t, f.exists(file) && f.readTree(file) == "")
			}
		})
	}
}

func TestKeepsRepositoriesInSubmodules(t *testing.T) {
	t.Parallel()
	f, lib := newSubmoduleFixture(t, "'true'")
	f.setenv("GIT_ALLOW_PROTOCOL", "file")
	assert.Require(t, f.run("--no-signoff").code == 0)
	f.git("init", "-q", filepath.Join(f.tree(), "lib/nested/cache/other"))
	f.touch("lib/nested/cache/other/untracked")
	assert.OK(t, f.run("--no-signoff").code == 0)

	// The next commit does not have the submodule anymore.
	good := f.git("rev-parse", "HEAD")
	f.git("rm", "-q", "lib")
	got := f.run("--no-signoff")
	assert.OK(t, got.code == 1 && strings.Contains(got.stderr, "lib/nested/cache/other is a repository inside"))
	assert.OK(t, f.exists("lib/nested/cache/other/untracked"))

	f.git("checkout", "-q", "--detach", good)
	f.git("submodule", "--quiet", "update", "--init", "--recursive")
	assert.OK(t, f.run("--no-signoff").code == 0)

	// The next commit of the submodule does not ignore the repository.
	must(t, os.MkdirAll(filepath.Join(f.tree(), "lib/cache/other/.git"), 0o755))
	f.touch("lib/cache/other/untracked")
	lib.write(".gitignore", "")
	lib.commit()
	f.git("-C", "lib", "pull", "-q", "origin", "main")
	got = f.run("--no-signoff")
	assert.OK(t, got.code == 1 && strings.Contains(got.stderr, "lib/cache/other is a repository inside"))
	assert.OK(t, f.exists("lib/cache/other/untracked"))
}

func TestKeepsNeighborsOfBrokenWorktree(t *testing.T) {
	t.Parallel()
	f := newFixture(t, oneStep("Step", "run: 'true'"))
	assert.Require(t, f.run("--no-signoff").code == 0)
	f.git("worktree", "add", "-q", "-b", "mine", f.tree()+".old")
	must(t, os.WriteFile(f.tree()+".old/untracked", nil, 0o644))
	dir, err := output(f.tree(), "git", "rev-parse", "--absolute-git-dir")
	must(t, err)
	must(t, os.WriteFile(filepath.Join(dir, "index"), []byte("broken"), 0o644))
	assert.OK(t, f.run("--no-signoff").code == 0)
	_, err = os.Stat(f.tree() + ".old/untracked")
	assert.OK(t, err == nil)
	entries, err := os.ReadDir(filepath.Dir(f.tree()))
	must(t, err)
	assert.OK(t, len(entries) == 3) // Both working trees and the owner file.
}

func TestSignoffIgnoresGHRepo(t *testing.T) {
	f := newSignoffFixture(t, oneStep("Step", `run: test "$GH_REPO" = other/repo`))
	f.setenv("GH_REPO", "other/repo")
	got := f.run("--signoff")
	assert.OK(t, got.code == 0)
	assert.OK(t, slices.Contains(f.request(), "repos/octo/repo/statuses/"+f.git("rev-parse", "HEAD")))
}

func TestConfigKeepsFinalNewlines(t *testing.T) {
	t.Parallel()
	f := newFixture(t, `checks:
  - name: Main
    steps:
      - name: Count
        run:
          - sh
          - -c
          - 'printf %s "$1" | wc -c | tr -d " "'
          - x
          - |+
            a

`)
	assert.OK(t, strings.Contains(f.run("--no-signoff").stdout, "] Count\n3\n"))
}

func TestStopsRequestsOfKilledDaemon(t *testing.T) {
	// The new daemon finishes a signoff that has started to set statuses.
	for hook, want := range map[string]int{"GH_HOOK": 137, "GH_POST_HOOK": 0} {
		t.Run(hook, func(t *testing.T) {
			f := newSignoffFixture(t, oneStep("Step", `run: "[ -z \"$CHECK\" ] || { sleep 1; test ! -e stray; }"`))
			once := filepath.Join(t.TempDir(), "once")
			f.setenv(hook, "[ -e '"+once+"' ] || { touch '"+once+"'; echo $$ > pid; touch ready; while :; do touch stray; sleep 0.05; done; }")
			first := f.enqueue()
			f.waitReady()
			pid := f.pid()
			t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
			f.killDaemon()
			f.setenv("CHECK", "1")
			second := f.enqueue("--no-signoff")
			assert.OK(t, f.ci("wait", first).code == want)
			assert.OK(t, gone(pid))
			assert.OK(t, f.ci("wait", second).code == 0)
			assert.OK(t, (f.request() == nil) == (want == 137))
		})
	}
}

func TestEveryCommandRecovers(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{"wait", "1"}, {"logs", "1"}, {"list"}, {"cancel", "1"}, {"cancel", "9"}, {"--no-signoff"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, strayConfig)
			f.setenv("MODE", "foreground")
			f.enqueue("--no-signoff")
			f.waitReady()
			f.setenv("MODE", "check")
			f.enqueue("--no-signoff")
			pid := f.pid()
			t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
			f.killDaemon()
			f.ci(args...)
			// No other command runs from here on.
			for id := range 2 {
				assert.Require(t, eventually(func() bool { return f.record(strconv.Itoa(id+1)).State == finished }))
			}
			code := *f.record("1").ExitCode
			assert.OK(t, code == 137 || code == 143 && args[0] == "cancel")
			assert.OK(t, gone(pid))
			assert.OK(t, *f.record("2").ExitCode == 0)
		})
	}
}

func TestKeepsRunsWithReaders(t *testing.T) {
	t.Parallel()
	s := &store{dir: t.TempDir()}
	must(t, os.Mkdir(filepath.Join(s.dir, "runs"), 0o700))
	add := func() *runRecord {
		r := &runRecord{State: queued}
		must(t, s.add(r, nil))
		must(t, s.end(r, 0))
		return r
	}
	first := add()
	_, err := s.find(request{ID: first.ID})
	must(t, err)
	for range keepRuns + 5 {
		add()
	}
	_, err = s.load(first.ID)
	assert.OK(t, err == nil)
	s.release(first.ID)
	add()
	_, err = s.load(first.ID)
	assert.OK(t, err != nil)
}
