package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/toqoz/gopwt/v3/assert"
)

// neighbor returns a fixture for another repository with the same state.
func (f *fixture) neighbor(config string) *fixture {
	f.t.Helper()
	other := newFixture(f.t, config)
	other.useState(filepath.Dir(f.store.dir))
	return other
}

func (f *fixture) record(id string) *runRecord {
	f.t.Helper()
	n, err := strconv.Atoi(id)
	must(f.t, err)
	r, err := f.store.load(n)
	must(f.t, err)
	return r
}

// blocked is a config whose only step waits for the file in $GO.
var blocked = oneStep("Wait", "run: |\n  "+waitFor+"echo waiting; echo $PPID > runner; echo $$ > pid; touch ready; wait_for \"$GO\"")

// newBlockedFixture returns a repository with that config and the path to $GO.
func newBlockedFixture(t *testing.T) (*fixture, string) {
	t.Helper()
	f := newFixture(t, blocked)
	marker := filepath.Join(t.TempDir(), "go")
	f.setenv("GO", marker)
	return f, marker
}

func (f *fixture) waitReady() {
	f.t.Helper()
	assert.Require(f.t, eventually(func() bool { return f.exists("ready") }))
}

func TestRunsAreSerialAndInOrder(t *testing.T) {
	t.Parallel()
	// Every step fails if another one is running.
	log := filepath.Join(t.TempDir(), "log")
	config := oneStep("Exclusive", `run: mkdir "$LOG.lock"; echo "$NAME" >> "$LOG"; sleep 0.05; echo "$PPID" >> "$LOG.pids"; rmdir "$LOG.lock"`)
	a := newFixture(t, config)
	b := a.neighbor(config)
	var want []string
	for i := range 8 {
		f := []*fixture{a, b}[i%2]
		name := fmt.Sprintf("run %d", i)
		f.setenv("LOG", log)
		f.setenv("NAME", name) // Each run has the environment of its own shell.
		id := f.enqueue("--no-signoff")
		assert.OK(t, id == strconv.Itoa(i+1))
		want = append(want, name)
	}
	for i := range 8 {
		assert.OK(t, a.ci("wait", strconv.Itoa(i+1)).code == 0)
	}
	data, err := os.ReadFile(log)
	must(t, err)
	assert.OK(t, strings.TrimSpace(string(data)) == strings.Join(want, "\n"))
	assert.OK(t, a.tree() != b.tree())
}

func TestNoRunIsStranded(t *testing.T) {
	t.Parallel()
	// A signal often stops the daemon while clients queue runs. Nothing calls
	// wait, which would start a missing daemon.
	f := newFixture(t, oneStep("Step", "run: exit"))
	const workers, each = 4, 12
	var group sync.WaitGroup
	for w := range workers {
		group.Go(func() {
			for i := range each {
				if got := f.ci("--no-signoff"); got.code != 0 {
					t.Errorf("ci: %+v", got)
				}
				time.Sleep(time.Duration(w*i*7) * time.Millisecond)
			}
		})
	}
	stop := make(chan struct{})
	var killer sync.WaitGroup
	killer.Go(func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(150 * time.Millisecond):
				if pid := f.daemonPID(); pid > 1 && f.daemonActive() {
					syscall.Kill(pid, syscall.SIGTERM)
				}
			}
		}
	})
	group.Wait()
	close(stop)
	killer.Wait()
	var runs []*runRecord
	done := func() bool {
		var err error
		runs, err = f.store.all()
		must(t, err)
		return !slices.ContainsFunc(runs, func(r *runRecord) bool { return r.State != finished })
	}
	for range 6 {
		if eventually(done) {
			break
		}
	}
	assert.Require(t, done())
	assert.OK(t, len(runs) == workers*each)
	for _, r := range runs {
		assert.OK(t, *r.ExitCode == 0 || *r.ExitCode == 143, fmt.Sprint(r.ID, r.Problems, r.Checks))
	}
}

func TestOnlyOneDaemon(t *testing.T) {
	t.Parallel()
	// Many clients find no daemon at the same time, and all of them start one.
	f, marker := newBlockedFixture(t)
	var group sync.WaitGroup
	for range 12 {
		group.Go(func() {
			if got := f.ci(); got.code != 0 {
				t.Errorf("ci: %+v", got)
			}
		})
	}
	group.Wait()
	f.waitReady()
	pid := f.daemonPID()
	runs, err := f.store.all()
	must(t, err)
	assert.OK(t, len(runs) == 12)
	assert.OK(t, runs[0].State == running && runs[1].State == queued)

	// Another daemon gives up at once and takes nothing.
	got := f.ci(daemonCommand, f.store.dir, "exe", "version")
	assert.OK(t, got == outcome{})
	assert.OK(t, f.daemonPID() == pid)
	must(t, os.WriteFile(marker, nil, 0o644))
	assert.OK(t, f.ci("wait", "12").code == 0)
	assert.OK(t, f.daemonPID() == pid) // It stays when the queue is empty.
	assert.OK(t, f.ci("list").code == 0 && f.daemonPID() == pid)
}

func TestDaemonHasOwnSession(t *testing.T) {
	t.Parallel()
	f, _ := newBlockedFixture(t)
	f.enqueue()
	f.waitReady()
	daemon := f.daemonPID()
	group, err := syscall.Getpgid(daemon)
	must(t, err)
	assert.OK(t, group == daemon)
}

func TestRefusesUncommittedChanges(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*fixture){
		"untracked": func(f *fixture) { f.write("new.txt", "") },
		"modified":  func(f *fixture) { f.write("ci.yaml", oneStep("Other", "run: ls")) },
		"staged": func(f *fixture) {
			f.write("new.txt", "")
			f.git("add", "new.txt")
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, oneStep("A", "run: ls"))
			change(f)
			got := f.ci()
			assert.OK(t, got.code == 2)
			assert.OK(t, got.stdout == "")
			assert.OK(t, strings.HasPrefix(got.stderr, "ci: the working tree has uncommitted or untracked changes"))
			_, err := os.Stat(f.store.dir)
			assert.OK(t, os.IsNotExist(err))
		})
	}

	f := newFixture(t, oneStep("A", "run: ls"))
	f.write(".gitignore", "ignored\n")
	f.commit()
	f.write("ignored", "")
	assert.OK(t, f.run().code == 0)
}

func TestReportsInvalidRequestWhenQueueing(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "checks: []\n")
	got := f.ci()
	assert.OK(t, got.code == 2)
	assert.OK(t, got.stdout == "" && got.stderr == "ci: ci.yaml: at least one check is required\n")

	// The config has to be part of the commit.
	f.write(".gitignore", "local.yaml\n")
	f.commit()
	f.write("local.yaml", oneStep("A", "run: ls"))
	got = f.ci("--config", "local.yaml")
	assert.OK(t, got.code == 2)
	assert.OK(t, strings.Contains(got.stderr, "cannot load local.yaml from the commit"))

	empty := newFixture(t, "")
	empty.git("switch", "-q", "--orphan", "empty")
	empty.write("ci.yaml", oneStep("A", "run: ls"))
	got = empty.ci()
	assert.OK(t, got.code == 2)
	assert.OK(t, strings.Contains(got.stderr, "has no commit to run"))
}

func TestReusesWorktree(t *testing.T) {
	t.Parallel()
	f := newFixture(t, oneStep("Build", "run: ls -A; echo built >> cache/log; touch leftover; echo changed > file; rm -f gone"))
	f.write(".gitignore", "cache/\n")
	f.write("file", "one")
	f.write("gone", "")
	must(t, os.Mkdir(filepath.Join(f.repo, "cache"), 0o755))
	f.write("cache/own", "")
	f.commit()
	must(t, os.MkdirAll(f.tree(), 0o755)) // An empty directory is no obstacle.
	got := f.run("--no-signoff")
	assert.OK(t, got.code == 1) // Nothing from the working tree of the user is there.

	must(t, os.Mkdir(filepath.Join(f.tree(), "cache"), 0o755))
	for range 2 {
		got = f.run("--no-signoff")
		assert.OK(t, got.code == 0)
		assert.OK(t, strings.Contains(got.stdout, "] Build\n.git\n.gitignore\ncache\nci.yaml\nfile\ngone\n<== passed"))
	}
	data, err := os.ReadFile(filepath.Join(f.tree(), "cache", "log"))
	must(t, err)
	assert.OK(t, string(data) == "built\nbuilt\n")

	// The working tree of the user is as it was.
	assert.OK(t, f.git("status", "--porcelain") == "")
	assert.OK(t, f.git("branch", "--show-current") == "main")

	// Other working trees of the repository share the managed one.
	f.git("worktree", "add", "-q", "../linked")
	got = f.ciIn("../linked", "--no-signoff")
	assert.OK(t, got.code == 0)
	assert.OK(t, f.ci("wait", f.queuedID(got)).code == 0)
	assert.OK(t, strings.Count(f.git("worktree", "list"), "\n") == 2)
}

func TestRepairsWorktree(t *testing.T) {
	t.Parallel()
	for name, damage := range map[string]func(*fixture){
		"locked index": func(f *fixture) {
			dir, err := output(f.tree(), "git", "rev-parse", "--absolute-git-dir")
			must(f.t, err)
			must(f.t, os.WriteFile(filepath.Join(dir, "index.lock"), nil, 0o644))
		},
		"deleted": func(f *fixture) { must(f.t, os.RemoveAll(f.tree())) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, oneStep("A", "run: test -e ci.yaml"))
			assert.Require(t, f.run().code == 0)
			damage(f)
			assert.OK(t, f.run().code == 0)
		})
	}
}

func TestRunsWithoutHooksAndHookEnvironment(t *testing.T) {
	f := newFixture(t, oneStep("A", `run: test -z "$GIT_DIR"; git rev-parse --show-toplevel`))
	must(t, os.MkdirAll(filepath.Join(f.repo, ".git", "hooks"), 0o755))
	must(t, os.WriteFile(filepath.Join(f.repo, ".git", "hooks", "post-checkout"), []byte("#!/bin/sh\ntouch hooked\n"), 0o755))
	f.setenv("GIT_DIR", filepath.Join(f.repo, ".git"))
	got := f.run("--no-signoff")
	assert.OK(t, got.code == 0)
	assert.OK(t, strings.Contains(got.stdout, filepath.Base(f.tree())+"\n"))
	assert.OK(t, !f.exists("hooked"))
}

func TestCancelQueuedRun(t *testing.T) {
	t.Parallel()
	f, marker := newBlockedFixture(t)
	first := f.enqueue()
	f.waitReady()
	second, third := f.enqueue(), f.enqueue()

	got := f.ci("cancel", second)
	assert.OK(t, got == outcome{stdout: "Canceled run 2\n"})
	got = f.ci("wait", second)
	assert.OK(t, got.code == 143)
	assert.OK(t, matches(`\ASummary\n  not run +Main +-\n  not run +Wait +-\n0/1 checks passed in 0.00s\n\z`, got.stdout))
	assert.OK(t, got.stderr == "ci: the run was canceled before it started\n")
	got = f.ci("cancel", second)
	assert.OK(t, got == outcome{code: 1, stderr: "ci: run 2 has already finished\n"})

	must(t, os.WriteFile(marker, nil, 0o644))
	assert.OK(t, f.ci("wait", first).code == 0)
	assert.OK(t, f.ci("wait", third).code == 0)
	_, err := os.Stat(filepath.Join(f.store.runDir(2), "Main.log"))
	assert.OK(t, os.IsNotExist(err))
}

func TestCancelRunningRun(t *testing.T) {
	f := newSignoffFixture(t, `
checks:
  - {name: Done, steps: [{name: s, run: 'true'}]}
  - name: Slow
    steps:
      - name: Slow
        run: |
          trap 'echo cleaned up; exit 1' TERM
          sleep 60 &
          echo $! > pid
          touch ready
          while :; do sleep 0.1; done
      - {name: Later, run: echo reached}
  - {name: Stubborn, steps: [{name: s, run: "trap '' TERM; touch deaf; sleep 60"}]}
`)
	id := f.enqueue("--signoff")
	next := f.enqueue("--check", "Done")
	f.waitReady()
	assert.OK(t, eventually(func() bool { return f.exists("deaf") }))
	pid := f.pid()
	canceled := time.Now()
	assert.OK(t, f.ci("cancel", id) == outcome{stdout: "Stopping run 1\n"})
	got := f.ci("wait", id)
	took := time.Since(canceled)
	assert.OK(t, took >= stopGrace && took < 3*stopGrace)
	assert.OK(t, got.code == 143)
	assert.OK(t, matches(`^  passed +Done .*\n  passed +s .*\n  interrupted +Slow .*\n  interrupted +Slow .*\n  not run +Later +-\n  interrupted +Stubborn `, got.stdout))
	out := f.ci("logs", id, "--check", "slow").stdout
	assert.OK(t, strings.Contains(out, "\ncleaned up\n<== interrupted in ") && !strings.Contains(out, "reached"))
	assert.OK(t, gone(pid))

	// Only the next run signs off.
	assert.OK(t, f.ci("wait", next).code == 0)
	assert.OK(t, slices.Equal(f.contexts(), []string{"signoff/Done"}))
	assert.OK(t, f.record(id).Statuses == nil)
}

func TestCancelDuringSignoff(t *testing.T) {
	f := newSignoffFixture(t, signoffSteps)
	f.setenv("GH_HOOK", "touch ready; sleep 60") // ci stops this request.
	id := f.enqueue("--signoff")
	f.waitReady()
	canceled := time.Now()
	assert.OK(t, f.ci("cancel", id).code == 0)
	got := f.ci("wait", id)
	assert.OK(t, time.Since(canceled) < 30*time.Second)
	assert.OK(t, got.code == 143)
	assert.OK(t, got.stderr == `ci: no signoff for "Main": the run was canceled or interrupted`+"\n")
	assert.OK(t, f.request() == nil)
}

func TestSignalToDaemon(t *testing.T) {
	t.Parallel()
	f, marker := newBlockedFixture(t)
	first := f.enqueue()
	f.waitReady()
	second := f.enqueue()
	must(t, syscall.Kill(f.daemonPID(), syscall.SIGINT))
	assert.OK(t, eventually(func() bool { return f.record(first).State == finished }))
	assert.OK(t, *f.record(first).ExitCode == 130)

	// Another daemon takes the rest of the queue.
	must(t, os.WriteFile(marker, nil, 0o644))
	assert.OK(t, eventually(func() bool { return f.record(second).State == finished }))
}

func TestReplacesKilledDaemon(t *testing.T) {
	t.Parallel()
	f, marker := newBlockedFixture(t)
	first := f.enqueue()
	f.waitReady()
	second := f.enqueue()
	cmd, stdout, stderr := f.command(".", "wait", first)
	must(t, cmd.Start())
	step := f.pid()
	must(t, syscall.Kill(f.daemonPID(), syscall.SIGKILL))
	must(t, os.WriteFile(marker, nil, 0o644))
	cmd.Wait()
	assert.OK(t, cmd.ProcessState.ExitCode() == 137)
	assert.OK(t, matches(`^  interrupted +Main .*\n  interrupted +Wait `, stdout.String()))
	assert.OK(t, strings.HasPrefix(stderr.String(), "ci: the daemon was killed"))
	assert.OK(t, f.ci("wait", second).code == 0)
	assert.OK(t, gone(step))
}

func TestWait(t *testing.T) {
	t.Parallel()
	f := newFixture(t, oneStep("A", `run: exit "$CODE"`))
	f.setenv("CODE", "0")
	f.enqueue()
	f.setenv("CODE", "3")
	f.enqueue()
	got := f.ci("wait", "2")
	assert.OK(t, got.code == 1)
	assert.OK(t, strings.Contains(got.stdout, "  exit 3\nFailed: Main / A\n0/1 checks passed in "))
	assert.OK(t, f.ci("wait", "1").code == 0)
	assert.OK(t, f.ciIn("..", "wait", "2").code == 1) // The directory does not matter.

	for _, args := range [][]string{
		{"wait", "x"}, {"wait", "0"}, {"wait", "1", "2"}, {"wait", "-f"}, {"wait", "9"}, {"wait", "--check", "A"},
		{"list", "1"}, {"cancel", "9"}, {"logs", "9"}, {"logs", "1", "--check", "x"},
	} {
		got := f.ci(args...)
		assert.OK(t, got.code == 2)
		assert.OK(t, got.stdout == "" && strings.HasPrefix(got.stderr, "ci: "))
	}
}

func TestCommandsNeedID(t *testing.T) {
	t.Parallel()
	// There is a run that ci could guess. It could be that of someone else.
	f := newFixture(t, oneStep("A", "run: 'true'"))
	f.ci("wait", f.enqueue())
	for name, usage := range map[string]string{
		"wait":   "ci wait ID",
		"logs":   "ci logs ID [--check NAME] [-f]",
		"cancel": "ci cancel ID",
	} {
		want := outcome{code: 2, stderr: "ci: " + name + " needs the ID of a run (see ci --help)\nUsage: " + usage + "\n"}
		assert.OK(t, f.ci(name) == want)
		assert.OK(t, f.ciIn("..", name) == want)
	}
	assert.OK(t, strings.HasSuffix(f.ci("logs", "-f", "--check", "Main").stderr, "Usage: ci logs ID [--check NAME] [-f]\n"))
	// An empty ID comes from a script in which ci failed.
	assert.OK(t, f.ci("wait", "").code == 2)
}

func TestReportsRunThatCannotStart(t *testing.T) {
	t.Parallel()
	f, marker := newBlockedFixture(t)
	f.enqueue()
	f.waitReady()
	f.commit()
	commit := f.git("rev-parse", "HEAD")
	id := f.enqueue()
	f.git("reset", "-q", "--hard", "HEAD~")
	must(t, os.Remove(filepath.Join(f.repo, ".git", "objects", commit[:2], commit[2:])))
	must(t, os.WriteFile(marker, nil, 0o644))
	got := f.ci("wait", id)
	assert.OK(t, got.code == 1)
	assert.OK(t, strings.Contains(got.stderr, "ci: cannot check out "+commit[:12]))
	assert.OK(t, f.run().code == 0)
}

func TestLogsFollow(t *testing.T) {
	t.Parallel()
	f, marker := newBlockedFixture(t)
	config, err := os.ReadFile(filepath.Join(f.repo, "ci.yaml"))
	must(t, err)
	f.write("ci.yaml", string(config)+"  - {name: Quick, steps: [{name: s, run: echo quick}]}\n")
	f.commit()
	first := f.enqueue()
	f.waitReady()
	second := f.enqueue()

	got := f.ci("logs", second)
	assert.OK(t, got.code == 0 && got.stdout == "" && got.stderr != "")
	got = f.ci("logs", first, "--check", "main")
	assert.OK(t, got == outcome{stdout: "==> [1/1] Wait\nwaiting\n"})

	// These start before, during, and while waiting for the run.
	var stdouts []func() string
	var commands []*exec.Cmd
	for _, args := range [][]string{{"-f", first}, {first, "-f", "--check", "Main"}, {second, "-f"}} {
		cmd, stdout, _ := f.command(".", append([]string{"logs"}, args...)...)
		must(t, cmd.Start())
		commands = append(commands, cmd)
		stdouts = append(stdouts, stdout.String)
	}
	// This one ends although the run does not.
	assert.OK(t, strings.Contains(f.ci("logs", "-f", first, "--check", "Quick").stdout, "\nquick\n<== passed in "))
	assert.OK(t, f.record(first).State == running)
	must(t, os.WriteFile(marker, nil, 0o644))
	const main = `==> \[1/1\] Wait\nwaiting\n<== passed in .*\n\n`
	const both = `\A=== Main\n` + main + `=== Quick\n==> \[1/1\] s\nquick\n<== passed in .*\n\n\z`
	for i, want := range []string{both, `\A` + main + `\z`, both} {
		commands[i].Wait()
		assert.OK(t, commands[i].ProcessState.ExitCode() == 0)
		assert.OK(t, matches(want, stdouts[i]()))
	}
}

func TestList(t *testing.T) {
	t.Parallel()
	f, marker := newBlockedFixture(t)
	f.setenv("HOME", filepath.Dir(f.git("rev-parse", "--show-toplevel")))
	f.enqueue("--check", "main")
	f.waitReady()
	f.enqueue()
	f.enqueue()
	f.ci("cancel", "3")
	commit := f.git("rev-parse", "HEAD")[:7]
	line := func(id int, state string) string {
		return fmt.Sprintf(`%d +%s +%s +\d+s  ~/repo\n`, id, state, commit)
	}
	const header = `\AID +STATE +COMMIT +AGE  REPOSITORY\n`
	got := f.ci("list")
	assert.OK(t, got.code == 0)
	assert.OK(t, matches(header+line(1, "running")+line(2, "queued")+line(3, "interrupted")+`\z`, got.stdout))
	must(t, os.WriteFile(marker, nil, 0o644))
	f.ci("wait", "2")
	got = f.ci("list")
	assert.OK(t, matches(header+line(1, "passed")+line(2, "passed")+line(3, "interrupted")+`\z`, got.stdout))
}

func TestRecord(t *testing.T) {
	t.Parallel()
	f := newFixture(t, parallelConfig(2, "A/b", "exit 3", "a:B", "true", `"..é"`, "true"))
	f.setenv("SECRET", "hidden")
	f.ci("wait", f.enqueue())
	data, err := os.ReadFile(filepath.Join(f.store.runDir(1), "run.json"))
	must(t, err)
	var got map[string]any
	must(t, json.Unmarshal(data, &got))
	assert.OK(t, got["state"] == "finished" && got["exit_code"] == 1.0)
	assert.OK(t, got["commit"] == f.git("rev-parse", "HEAD"))
	check := got["checks"].([]any)[0].(map[string]any)
	assert.OK(t, check["name"] == "A/b" && check["status"] == "failed" && check["seconds"].(float64) > 0)
	assert.OK(t, check["steps"].([]any)[0].(map[string]any)["detail"] == "exit 3")

	// The names are safe and differ even if the file system ignores case. The
	// environment is gone.
	entries, err := os.ReadDir(f.store.runDir(1))
	must(t, err)
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	assert.OK(t, slices.Equal(names, []string{"-.-.log", "A-b.log", "a-B-2.log", "run.json"}))
}

func TestPrunesOldRuns(t *testing.T) {
	t.Parallel()
	s := &store{dir: t.TempDir()}
	must(t, os.Mkdir(filepath.Join(s.dir, "runs"), 0o700))
	for i := range keepRuns + 5 {
		r := &runRecord{State: queued}
		must(t, s.add(r, nil))
		assert.OK(t, r.ID == i+1)
		if i > 0 { // The first one stays in the queue.
			must(t, s.end(r, 0))
		}
	}
	ids, err := s.ids()
	must(t, err)
	assert.OK(t, len(ids) == keepRuns+1)
	assert.OK(t, ids[0] == 1 && ids[1] == 6)
}

func TestRepairsIncompleteWorktree(t *testing.T) {
	t.Parallel()
	f := newFixture(t, oneStep("A", "run: test -e ci.yaml"))
	must(t, os.MkdirAll(f.tree(), 0o755))
	admin := filepath.Join(f.repo, ".git", "worktrees", filepath.Base(f.tree()))
	must(t, os.WriteFile(filepath.Join(f.tree(), ".git"), []byte("gitdir: "+admin+"\n"), 0o644))
	assert.OK(t, f.run().code == 0)
}
