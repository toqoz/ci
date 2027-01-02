package main

import (
	"encoding/json"
	"errors"
	"net"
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

// otherVersion returns a fixture for the same repository and state whose ci is
// another program file.
func (f *fixture) otherVersion() *fixture {
	f.t.Helper()
	exe, err := os.Executable()
	must(f.t, err)
	data, err := os.ReadFile(exe)
	must(f.t, err)
	other := *f
	other.exe = filepath.Join(f.t.TempDir(), "ci")
	must(f.t, os.WriteFile(other.exe, data, 0o755))
	return &other
}

// daemonExe returns the program file of the daemon.
func (f *fixture) daemonExe() string {
	f.t.Helper()
	command, err := output("/", "ps", "-ww", "-o", "command=", "-p", strconv.Itoa(f.daemonPID()))
	must(f.t, err)
	exe, _, _ := strings.Cut(command, " ")
	return exe
}

func TestDaemonStartsOnDemandAndStays(t *testing.T) {
	t.Parallel()
	f := newFixture(t, oneStep("Step", "run: 'true'"))
	f.setenv("SECRET", "hidden")
	assert.OK(t, f.ci("list").code == 0)
	pid := f.daemonPID()
	assert.OK(t, f.daemonActive())
	assert.OK(t, f.run("--no-signoff").code == 0)
	assert.OK(t, f.daemonPID() == pid)

	// The environment of the shell that started it does not stay in it.
	environment, err := output("/", "ps", "eww", "-p", strconv.Itoa(pid))
	must(t, err)
	assert.OK(t, !strings.Contains(environment, "SECRET"))

	// It exits on a signal, and the next command starts another one.
	must(t, syscall.Kill(pid, syscall.SIGTERM))
	assert.OK(t, eventually(func() bool { return !f.daemonActive() }))
	assert.OK(t, f.run("--no-signoff").code == 0)
	assert.OK(t, f.daemonPID() != pid)
	log, err := os.ReadFile(filepath.Join(f.store.dir, daemonLog))
	must(t, err)
	assert.OK(t, string(log) == "")
}

func TestDaemonExitsWithoutStateDirectory(t *testing.T) {
	t.Parallel()
	f := newFixture(t, oneStep("Step", "run: 'true'"))
	assert.OK(t, f.ci("list").code == 0)
	pid := f.daemonPID()
	must(t, os.RemoveAll(f.store.dir))
	assert.OK(t, gone(pid))
	assert.OK(t, f.run("--no-signoff").code == 0)
}

func TestClientsSurviveKilledDaemon(t *testing.T) {
	t.Parallel()
	f, marker := newBlockedFixture(t)
	config, err := os.ReadFile(filepath.Join(f.repo, "ci.yaml"))
	must(t, err)
	f.write("ci.yaml", strings.Replace(string(config), "echo waiting", "echo waiting; echo $ID", 1))
	f.commit()
	f.setenv("ID", "first")
	first := f.enqueue("--no-signoff")
	f.waitReady()
	f.setenv("ID", "second")
	second := f.enqueue("--no-signoff")
	wait, _, _ := f.command(".", "wait", second)
	must(t, wait.Start())
	logs, stdout, stderr := f.command(".", "logs", "-f", first)
	must(t, logs.Start())
	time.Sleep(500 * time.Millisecond) // Let the clients connect and print.
	f.killDaemon()
	must(t, os.WriteFile(marker, nil, 0o644))

	// The output continues where it stopped, without a repetition.
	logs.Wait()
	assert.OK(t, logs.ProcessState.ExitCode() == 0)
	assert.OK(t, stdout.String() == "==> [1/1] Wait\nwaiting\nfirst\n")
	assert.OK(t, stderr.String() == "")
	wait.Wait()
	assert.OK(t, wait.ProcessState.ExitCode() == 0)
	assert.OK(t, *f.record(first).ExitCode == 137)
}

func TestNewVersionReplacesIdleDaemon(t *testing.T) {
	f := newFixture(t, oneStep("Step", "run: 'true'"))
	assert.OK(t, f.run("--no-signoff").code == 0)
	pid := f.daemonPID()
	other := f.otherVersion()
	got := other.ci("list")
	assert.OK(t, got.code == 0 && got.stderr == "" && strings.Count(got.stdout, "\n") == 2)
	assert.OK(t, gone(pid))
	exe, err := filepath.EvalSymlinks(other.exe)
	must(t, err)
	assert.OK(t, other.daemonExe() == exe)

	// The first request can be the one that queues a run. It happens once.
	assert.OK(t, f.enqueue("--no-signoff") == "2")
	assert.OK(t, f.ci("wait", "2").code == 0)
	assert.OK(t, f.daemonExe() != exe)
	runs, err := f.store.all()
	must(t, err)
	assert.OK(t, len(runs) == 2)
}

func TestNewVersionWaitsForCurrentRun(t *testing.T) {
	f, marker := newBlockedFixture(t)
	first := f.enqueue("--no-signoff")
	f.waitReady()
	old, oldExe := f.daemonPID(), f.daemonExe()
	other := f.otherVersion()

	// The old daemon answers, and the run goes on.
	second := other.enqueue("--no-signoff")
	assert.OK(t, other.ci("logs", first).stdout == "==> [1/1] Wait\nwaiting\n")
	assert.OK(t, f.daemonPID() == old && f.record(first).State == running)
	wait, _, _ := other.command(".", "wait", second)
	must(t, wait.Start())

	must(t, os.WriteFile(marker, nil, 0o644))
	wait.Wait()
	assert.OK(t, wait.ProcessState.ExitCode() == 0)
	assert.OK(t, *f.record(first).ExitCode == 0)
	assert.OK(t, gone(old))
	assert.OK(t, other.daemonExe() != oldExe)
}

func TestDaemonStaysIfReplacementCannotStart(t *testing.T) {
	f, marker := newBlockedFixture(t)
	first := f.enqueue("--no-signoff")
	f.waitReady()
	pid := f.daemonPID()
	other := f.otherVersion()
	second := other.enqueue("--no-signoff")
	must(t, os.Remove(other.exe))
	must(t, os.WriteFile(marker, nil, 0o644))
	assert.OK(t, f.ci("wait", first).code == 0)
	assert.OK(t, f.ci("wait", second).code == 0)
	assert.OK(t, f.daemonPID() == pid)
}

// answer sends a request to the running daemon and returns the whole answer.
func (f *fixture) answer(req request) []response {
	f.t.Helper()
	conn, err := f.store.dial()
	must(f.t, err)
	defer conn.Close()
	must(f.t, json.NewEncoder(conn).Encode(req))
	var parts []response
	for decoder := json.NewDecoder(conn); ; {
		var part response
		must(f.t, decoder.Decode(&part))
		parts = append(parts, part)
		if part.Exit != nil || part.Retry {
			return parts
		}
	}
}

// ask returns the first part of the answer.
func (f *fixture) ask(req request) response {
	f.t.Helper()
	return f.answer(req)[0]
}

// replaceableRequest returns a request from a program at another path that can
// replace the daemon.
func (f *fixture) replaceableRequest(protocol int, command string) request {
	f.t.Helper()
	exe := f.otherVersion().exe
	return request{Protocol: protocol, Exe: exe, Version: fileVersion(exe), Command: command}
}

func TestDaemonRejectsOtherProtocolUntilRunsFinish(t *testing.T) {
	for name, number := range map[string]int{"older": protocol - 1, "newer": protocol + 1} {
		t.Run(name, func(t *testing.T) {
			f, marker := newBlockedFixture(t)
			first := f.enqueue("--no-signoff")
			f.waitReady()
			pid := f.daemonPID()
			list := f.replaceableRequest(number, "list")
			restart := list
			restart.Command, restart.Restart, restart.Force = "stop", true, true
			rejected := func() {
				t.Helper()
				for _, req := range []request{list, restart} {
					for _, retried := range []bool{false, true} {
						req.Retried = retried
						answer := f.answer(req)
						last := answer[len(answer)-1]
						assert.OK(t, last.Exit != nil && *last.Exit == exitFailed)
						assert.OK(t, string(answer[0].Stderr) == "ci: "+errQueueNotEmpty.Error()+"\n")
					}
				}
			}
			rejected() // One run is active.
			second := f.enqueue("--no-signoff")
			rejected() // Another one is in the queue.
			must(t, os.WriteFile(marker, nil, 0o644))
			assert.OK(t, f.ci("wait", first).code == 0)
			assert.OK(t, f.ci("wait", second).code == 0)
			assert.OK(t, f.daemonPID() == pid)

			assert.OK(t, f.ask(list).Retry)
			assert.OK(t, gone(pid))
		})
	}
}

// The daemon of an older version lets any program replace it after the current
// run, so the client must not ask for that.
func TestClientLeavesOlderDaemonAloneUntilRunsFinish(t *testing.T) {
	t.Parallel()
	f := newFixture(t, oneStep("Step", "run: 'true'"))
	must(t, os.MkdirAll(f.store.runDir(1), 0o700))
	// The path of a socket can only be short.
	dir, err := os.MkdirTemp("/tmp", "ci-test-")
	must(t, err)
	defer os.RemoveAll(dir)
	listener, err := net.Listen("unix", filepath.Join(dir, "s"))
	must(t, err)
	defer listener.Close()
	must(t, os.Rename(filepath.Join(dir, "s"), filepath.Join(f.store.dir, socketName)))
	var mu sync.Mutex
	var commands []string
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			var req request
			json.NewDecoder(conn).Decode(&req)
			mu.Lock()
			commands = append(commands, req.Command)
			mu.Unlock()
			code := exitOK
			if req.Exe == "" {
				code = exitFailed // It does not know hello.
			}
			json.NewEncoder(conn).Encode(response{Exit: &code})
			conn.Close()
		}
	}()
	for _, state := range []runState{queued, running} {
		must(t, f.store.save(&runRecord{ID: 1, State: state}))
		for _, args := range [][]string{{"list"}, {"--no-signoff"}, {"daemon", "restart", "--force"}} {
			got := f.ci(args...)
			assert.OK(t, got == outcome{code: 1, stderr: "ci: " + errQueueNotEmpty.Error() + "\n"})
		}
	}
	must(t, f.store.save(&runRecord{ID: 1, State: finished}))
	assert.OK(t, f.ci("list").code == 0)
	mu.Lock()
	defer mu.Unlock()
	assert.OK(t, slices.Equal(slices.Compact(commands), []string{"hello", "list"}))
}

func TestDaemonRejectsClientWithoutItsProgram(t *testing.T) {
	f := newFixture(t, oneStep("Step", "run: 'true'"))
	assert.Require(t, f.run("--no-signoff").code == 0)
	pid := f.daemonPID()
	own, _, _ := strings.Cut(f.daemonExe(), " ")
	replaced := f.replaceableRequest(1, "wait")
	replaced.Version += " before"
	deleted := f.replaceableRequest(1, "wait")
	must(t, os.Remove(deleted.Exe))
	for name, req := range map[string]request{
		"replaced by this version":    {Exe: own, Version: fileVersion(own) + " before"},
		"replaced before it asked":    {Exe: own, Version: fileVersion(own)},
		"replaced by another version": replaced,
		"deleted":                     deleted,
		"deleted before it asked":     {},
	} {
		t.Run(name, func(t *testing.T) {
			req.Protocol, req.Command, req.ID = 1, "wait", 1
			for _, retried := range []bool{false, true} {
				req.Retried = retried
				answer := f.answer(req)
				last := answer[len(answer)-1]
				assert.OK(t, last.Exit != nil && *last.Exit == exitFailed && !last.Retry)
				assert.OK(t, strings.Contains(string(answer[0].Stderr), "its program file has changed or is gone"))
			}
			// A client that the daemon understands gets its answer.
			req.Protocol, req.Retried = protocol, false
			answer := f.answer(req)
			last := answer[len(answer)-1]
			assert.OK(t, last.Exit != nil && *last.Exit == exitOK)
			assert.OK(t, f.daemonPID() == pid)
		})
	}
}

func TestDaemonRejectsClientWhoseProgramCannotStart(t *testing.T) {
	for name, damage := range map[string]func(exe string) error{
		"not executable": func(exe string) error { return os.Chmod(exe, 0o600) },
		"not a program": func(exe string) error {
			return errors.Join(os.Remove(exe), os.WriteFile(exe, []byte("text"), 0o755))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, oneStep("Step", "run: 'true'"))
			assert.Require(t, f.run("--no-signoff").code == 0)
			pid := f.daemonPID()
			req := f.replaceableRequest(1, "wait")
			must(t, damage(req.Exe))
			req.ID, req.Version = 1, fileVersion(req.Exe)

			// The daemon has to try before it knows.
			assert.OK(t, f.ask(req).Retry)
			req.Retried = true
			var got response
			assert.OK(t, eventually(func() bool {
				got = f.ask(req)
				return !got.Retry
			}))
			assert.OK(t, strings.HasPrefix(string(got.Stderr), "ci: the daemon has another version") && strings.Contains(string(got.Stderr), req.Exe))
			log := func() string {
				data, err := os.ReadFile(filepath.Join(f.store.dir, daemonLog))
				must(t, err)
				return string(data)
			}
			tried := log()
			for range 3 {
				assert.OK(t, !f.ask(req).Retry)
			}
			assert.OK(t, log() == tried && f.daemonPID() == pid)

			// A new command makes the daemon try again.
			req.Retried = false
			assert.OK(t, f.ask(req).Retry)
			fixed := f.otherVersion()
			must(t, os.Rename(fixed.exe, req.Exe))
			req.Version, req.Retried = fileVersion(req.Exe), false
			assert.OK(t, f.ask(req).Retry)
			assert.OK(t, gone(pid))
		})
	}
}

func TestDaemonChecksReplacementAgain(t *testing.T) {
	f, marker := newBlockedFixture(t)
	id := f.enqueue("--no-signoff")
	f.waitReady()
	pid := f.daemonPID()
	req := f.replaceableRequest(protocol, "list")
	assert.OK(t, !f.ask(req).Retry) // It is the successor after the run.
	must(t, os.Chtimes(req.Exe, time.Time{}, time.Now().Add(time.Hour)))
	must(t, os.WriteFile(marker, nil, 0o644))
	assert.OK(t, f.ci("wait", id).code == 0)
	// The same daemon goes on, and with the next run as well.
	assert.OK(t, f.run("--no-signoff").code == 0)
	assert.OK(t, f.daemonPID() == pid)
}

func TestExitingDaemonQueuesNothing(t *testing.T) {
	s := &store{dir: t.TempDir(), closed: true}
	must(t, os.Mkdir(filepath.Join(s.dir, "runs"), 0o700))
	assert.OK(t, s.add(&runRecord{State: queued}, nil) == errClosed)
	ids, err := s.ids()
	must(t, err)
	assert.OK(t, len(ids) == 0)
}

func TestQueuesOnceIfAskedAgain(t *testing.T) {
	t.Parallel()
	s := &store{dir: t.TempDir()}
	must(t, os.Mkdir(filepath.Join(s.dir, "runs"), 0o700))
	for range 2 {
		r := &runRecord{Key: "key", State: queued}
		must(t, s.add(r, nil))
		assert.OK(t, r.ID == 1)
	}
}

func TestDaemonStart(t *testing.T) {
	t.Parallel()
	f := newFixture(t, oneStep("Step", "run: 'true'"))
	got := f.ci("daemon", "start")
	pid := f.daemonPID()
	assert.OK(t, got == outcome{stdout: "Started the daemon (process " + strconv.Itoa(pid) + ")\n"})
	got = f.ci("daemon", "start")
	assert.OK(t, got == outcome{stdout: "The daemon is already running (process " + strconv.Itoa(pid) + ")\n"})
	assert.OK(t, f.daemonPID() == pid)
}

func TestDaemonStop(t *testing.T) {
	t.Parallel()
	f, _ := newBlockedFixture(t)
	got := f.ci("daemon", "stop")
	assert.OK(t, got == outcome{stdout: "The daemon is not running\n"})
	assert.OK(t, !f.daemonActive())
	f.ci("daemon", "start")
	pid := strconv.Itoa(f.daemonPID())
	got = f.ci("daemon", "stop")
	assert.OK(t, got == outcome{stdout: "Stopped the daemon (process " + pid + ")\n"})
	assert.OK(t, !f.daemonActive())

	first := f.enqueue("--no-signoff")
	f.waitReady()
	second := f.enqueue("--no-signoff")
	step := f.pid()
	for _, name := range []string{"stop", "restart"} {
		got = f.ci("daemon", name)
		assert.OK(t, got == outcome{code: 1, stderr: "ci: run 1 is running; wait for it, cancel it, or use --force to stop it\n"})
	}
	assert.OK(t, f.record(first).State == running)

	// The clients end instead of starting another daemon.
	wait := func(id string) (*exec.Cmd, func() string) {
		cmd, _, stderr := f.command(".", "wait", id)
		must(t, cmd.Start())
		return cmd, stderr.String
	}
	waitFirst, _ := wait(first)
	waitSecond, message := wait(second)
	time.Sleep(500 * time.Millisecond) // Let them connect.
	assert.OK(t, f.ci("daemon", "stop", "--force").code == 0)
	assert.OK(t, gone(step))
	waitFirst.Wait()
	waitSecond.Wait()
	assert.OK(t, waitFirst.ProcessState.ExitCode() == 143)
	assert.OK(t, waitSecond.ProcessState.ExitCode() == 1)
	assert.OK(t, message() == "ci: the daemon was stopped before the run finished; any ci command starts it again\n")
	assert.OK(t, !f.daemonActive())
	assert.OK(t, f.record(first).State == finished && f.record(second).State == queued)

	// The queue goes on with the next daemon.
	must(t, os.Remove(filepath.Join(f.tree(), "ready")))
	assert.OK(t, f.ci("daemon", "start").code == 0)
	f.waitReady()
	assert.OK(t, f.record(second).State == running)
}

func TestDaemonRestart(t *testing.T) {
	t.Parallel()
	f := newFixture(t, oneStep("Step", `run: if [ -n "$SLOW" ]; then touch ready; sleep 60; fi; ulimit -H -c`))
	// Without a daemon, it is a start.
	got := f.inShell("ulimit -c 0", "daemon", "restart")
	old := f.daemonPID()
	assert.OK(t, got == outcome{stdout: "Started the daemon (process " + strconv.Itoa(old) + ")\n"})

	f.setenv("SLOW", "1")
	f.enqueue("--no-signoff")
	f.waitReady()
	f.setenv("SLOW", "")
	id := f.enqueue("--no-signoff")
	// These clients also try to start a daemon when they lose the old one. Only
	// the daemon of ci daemon restart may have its environment.
	var waiting []*exec.Cmd
	for range 8 {
		cmd, _, _ := f.command(".", "wait", id)
		must(t, cmd.Start())
		waiting = append(waiting, cmd)
	}
	time.Sleep(500 * time.Millisecond)
	got = f.inShell("ulimit -c 7", "daemon", "restart", "--force")
	hard, err := exec.Command("/bin/sh", "-c", "ulimit -H -c").Output()
	must(t, err)
	assert.OK(t, got.code == 0 && f.daemonPID() != old)
	for _, cmd := range waiting {
		cmd.Wait()
		assert.OK(t, cmd.ProcessState.ExitCode() == 0)
	}
	if strings.TrimSpace(string(hard)) != "0" {
		assert.OK(t, strings.Contains(f.ci("logs", id).stdout, "] Step\n7\n"))
	}
	assert.OK(t, *f.record("1").ExitCode == 143)
}

func TestDaemonRestartUsesNewProgram(t *testing.T) {
	f := newFixture(t, oneStep("Step", "run: 'true'"))
	f.ci("daemon", "start")
	other := f.otherVersion()
	assert.OK(t, strings.HasPrefix(other.ci("daemon", "start").stdout, "The daemon is already running"))
	assert.OK(t, other.ci("daemon", "restart").code == 0)
	exe, err := filepath.EvalSymlinks(other.exe)
	must(t, err)
	assert.OK(t, other.daemonExe() == exe)
}

func TestInvalidDaemonCommand(t *testing.T) {
	t.Parallel()
	f := newFixture(t, oneStep("Step", "run: 'true'"))
	for _, args := range [][]string{{}, {"x"}, {"start", "--force"}, {"stop", "1"}, {"restart", "--x"}} {
		got := f.ci(append([]string{"daemon"}, args...)...)
		assert.OK(t, got.code == 2 && got.stdout == "" && strings.HasSuffix(got.stderr, "(see ci --help)\n"))
	}
	assert.OK(t, f.ci("daemon", "--help").code == 0 && !f.daemonActive())
}
