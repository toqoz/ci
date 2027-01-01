package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"syscall"
	"time"
)

// protocol is the version of what clients and the daemon expect of each other.
// Increase it with every change of that behavior, including the text that the
// daemon prints and the fields that it needs, and not only if the format of the
// messages changes. Otherwise, a daemon of an older version answers a new client
// in the old way until it is replaced.
const protocol = 3

// daemonCommand is the argument with which ci starts itself as the daemon.
const daemonCommand = "__daemon"

// The names of the files of the daemon in the state directory.
const (
	socketName = "daemon.sock"
	// lockName has the process ID of the daemon, which holds the lock until it
	// exits.
	lockName  = "daemon.lock"
	daemonLog = "daemon.log"
	// startLockName is locked while a daemon starts. See store.reserve.
	startLockName = "start.lock"
)

// daemon runs the queue and answers the clients. There is at most one for each
// state directory. The files there are the only state: another daemon can go on
// with them at any time.
type daemon struct {
	*store
	exe, version string
	lock         *os.File
	listener     net.Listener
	// quit receives the signals to the daemon.
	quit chan os.Signal
	// wake receives a value when the main loop has to look at the queue or at
	// successor.
	wake chan struct{}

	// The lock of the store protects the fields below.

	// busy is false while the main loop waits for something to do.
	busy bool
	// successor is the program that replaces this daemon after the current run.
	successor, successorVersion string
	successorProtocol           int
	// failures has the reasons why programs could not start as a successor, by
	// their version.
	failures map[string]error
	// stopping is true once ci daemon stop or restart has stopped this daemon.
	// The queue stays as it is.
	stopping, restarting bool
	// waiting is the number of requests that are not answered yet.
	waiting int

	// clients ends when ci daemon stop has stopped this daemon.
	clients     context.Context
	stopClients context.CancelCauseFunc
}

// errStopped is the answer to clients that wait when ci daemon stop takes effect.
var errStopped = errors.New("the daemon was stopped before the run finished; any ci command starts it again")

// errProgramChanged is the reason if the program of a client is not there anymore.
var errProgramChanged = errors.New("its program file has changed or is gone since it started")

// errQueueNotEmpty is the answer to a client with another protocol while there
// are runs that have not finished.
var errQueueNotEmpty = errors.New("the daemon has another version of ci, which has to finish its runs first; use that version, or run the command again when no run is active or in the queue")

// exitTimeout is the time in which a daemon has to exit after the run that it
// has to stop.
const exitTimeout = time.Minute

// runDaemon is the main function of the daemon. It returns at once if there is
// another one, unless it is the successor of that one.
func runDaemon(args []string) error {
	if len(args) < 3 {
		return errors.New("ci starts this command itself")
	}
	d := &daemon{
		store:    &store{dir: args[0]},
		exe:      args[1],
		version:  args[2],
		quit:     make(chan os.Signal, 2),
		wake:     make(chan struct{}, 1),
		busy:     true,
		failures: map[string]error{},
	}
	signal.Notify(d.quit, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	if err := os.Chdir(d.dir); err != nil {
		return err
	}
	d.clients, d.stopClients = context.WithCancelCause(context.Background())
	successor := len(args) > 3
	var starting *os.File
	var err error
	if successor {
		starting = os.NewFile(3, startLockName)
		syscall.CloseOnExec(3)
	} else if starting, err = lockFile(filepath.Join(d.dir, startLockName)); err != nil || starting == nil {
		return err
	}
	for deadline := time.Now().Add(exitTimeout); ; time.Sleep(10 * time.Millisecond) {
		if d.lock, err = lockFile(filepath.Join(d.dir, lockName)); err != nil {
			return err
		}
		if d.lock != nil {
			break
		}
		if !successor || time.Now().After(deadline) {
			return nil
		}
	}
	starting.Close()
	if d.launcher, err = installLauncher(d.exe, d.dir); err != nil {
		return fmt.Errorf("cannot install %s: %w", launcherName, err)
	}
	if err := d.lock.Truncate(0); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(d.lock, os.Getpid()); err != nil {
		return err
	}
	// Only the owner of the lock uses the socket, so this one is an old one.
	if err := os.Remove(socketName); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if d.listener, err = net.Listen("unix", socketName); err != nil {
		return err
	}
	go d.accept()
	go d.watchDirectory()
	if err := d.recover(); err != nil {
		return err
	}
	return d.loop()
}

// lockFile opens and locks a file. It returns nil if another process has the
// lock. The lock ends when the file is closed or the process exits. Programs
// that ci starts do not inherit it.
func lockFile(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		switch err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err {
		case nil:
			return file, nil
		case syscall.EINTR:
		case syscall.EWOULDBLOCK:
			file.Close()
			return nil, nil
		default:
			file.Close()
			return nil, fmt.Errorf("cannot lock %s: %w", path, err)
		}
	}
}

// loop runs what is in the queue until the daemon has to exit.
func (d *daemon) loop() error {
	for {
		if d.replace() {
			return nil
		}
		select {
		case <-d.quit:
			return d.leave()
		default:
		}
		r, err := d.next()
		if err != nil {
			return err
		}
		if r == nil {
			select {
			case <-d.wake:
			case <-d.quit:
				return d.leave()
			}
			continue
		}
		stopped, err := d.execute(r, d.quit)
		if err != nil {
			return err
		}
		if stopped {
			return d.leave()
		}
	}
}

// next marks the first queued run as running and returns it, or nil if there is
// none.
func (d *daemon) next() (first *runRecord, err error) {
	err = d.locked(func() error {
		if d.stopping {
			return nil // The main loop is about to receive a signal.
		}
		runs, err := d.all()
		if err != nil {
			return err
		}
		i := slices.IndexFunc(runs, func(r *runRecord) bool { return r.State == queued })
		if d.busy = i >= 0; !d.busy {
			return nil
		}
		first = runs[i]
		now := time.Now()
		first.State, first.Started = running, &now
		return d.save(first)
	})
	return first, err
}

func (d *daemon) wakeUp() {
	select {
	case d.wake <- struct{}{}:
	default: // The main loop has not handled the last one yet.
	}
}

// leave exits after a signal. If there are runs in the queue, another daemon
// goes on with them, unless ci daemon stop or restart was the reason.
func (d *daemon) leave() error {
	d.mu.Lock()
	stopping, restarting := d.stopping, d.restarting
	d.mu.Unlock()
	if stopping {
		if !restarting {
			d.dismissClients()
		}
		// After a restart, the clients ask the next daemon.
		d.close()
		return nil
	}
	err := d.locked(func() error {
		runs, err := d.all()
		if err != nil {
			return err
		}
		d.closed = !slices.ContainsFunc(runs, func(r *runRecord) bool { return r.State == queued })
		return nil
	})
	if err != nil {
		return err
	}
	if d.closed || d.handOver(d.exe, d.version) != nil {
		d.close()
	}
	return nil
}

// dismissClients ends the requests that wait for a run. Otherwise, the clients
// would start another daemon. It does not wait long for a client that does not
// read its answer.
func (d *daemon) dismissClients() {
	d.stopClients(errStopped)
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		d.mu.Lock()
		waiting := d.waiting
		d.mu.Unlock()
		if waiting == 0 {
			return
		}
	}
}

// close lets another daemon start. Requests that this one still handles cannot
// change anything afterwards.
func (d *daemon) close() {
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()
	d.listener.Close() // Deletes the socket.
	d.lock.Close()
}

// replace hands over to the program that a client has asked for, if any. That can
// have been long ago, so it looks at the file again. It returns false if this
// daemon has to go on.
func (d *daemon) replace() bool {
	d.mu.Lock()
	exe, version := d.successor, d.successorVersion
	d.successor = ""
	if exe == "" || fileVersion(exe) != version || d.checkQueue(d.successorProtocol) != nil {
		d.mu.Unlock()
		return false
	}
	// No run may enter the queue after the check.
	d.closed = true
	d.mu.Unlock()
	err := d.handOver(exe, version)
	if err != nil {
		d.mu.Lock()
		d.closed = false
		d.failures[version] = err
		d.mu.Unlock()
	}
	return err == nil
}

// checkQueue returns an error if a program with another protocol cannot replace
// a daemon because there are runs that have not finished. It might not be able to
// read their config files. The daemon calls it with the lock. Clients call it as
// well, because a daemon of an older version does not.
func (s *store) checkQueue(other int) error {
	if other == protocol {
		return nil
	}
	runs, err := s.all()
	if err == nil && slices.ContainsFunc(runs, func(r *runRecord) bool { return r.State != finished }) {
		err = errQueueNotEmpty
	}
	return err
}

// handOver starts another daemon and lets it take the lock and the socket. It
// returns an error if that is not possible. Clients that lose their connection ask
// the other daemon again.
func (d *daemon) handOver(exe, version string) error {
	reserved, err := d.reserve()
	if err == nil && reserved == nil {
		err = errors.New("another daemon is starting")
	}
	if err == nil {
		err = d.startDaemon(exe, version, reserved)
		reserved.Close()
	}
	if err != nil {
		complain("%v", err)
		return err
	}
	d.close()
	return nil
}

// watchDirectory stops the daemon if someone deletes the state directory.
// Clients would start another daemon and never find this one again.
func (d *daemon) watchDirectory() {
	own, err := d.lock.Stat()
	for ; err == nil; time.Sleep(time.Second) {
		if now, err := os.Stat(filepath.Join(d.dir, lockName)); err != nil || !os.SameFile(own, now) {
			d.quit <- syscall.SIGTERM
			return
		}
	}
}

// accept answers each client in its own goroutine.
func (d *daemon) accept() {
	for {
		conn, err := d.listener.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			complain("cannot accept a connection: %v", err)
			time.Sleep(time.Second)
			continue
		}
		go func() {
			defer conn.Close()
			d.serve(conn)
		}()
	}
}

// reply sends the answer to a client.
type reply struct {
	encoder *json.Encoder
	stderr  bool
}

func (r reply) Write(data []byte) (int, error) {
	part := response{Stdout: data}
	if r.stderr {
		part = response{Stderr: data}
	}
	if err := r.encoder.Encode(part); err != nil {
		return 0, err
	}
	return len(data), nil
}

func (r reply) complain(format string, args ...any) {
	r.stderr = true
	fmt.Fprintf(r, "ci: "+format+"\n", args...)
}

func (d *daemon) serve(conn net.Conn) {
	var req request
	if err := json.NewDecoder(conn).Decode(&req); err != nil {
		return
	}
	out := reply{encoder: json.NewEncoder(conn)}
	if req.Command == "stop" {
		code := exitOK
		if err := d.stop(req); err != nil {
			code = exitFailed
			out.complain("%v", err)
		}
		out.encoder.Encode(response{Exit: &code})
		if code == exitOK {
			io.Copy(io.Discard, conn) // Keep the connection until the daemon exits.
		}
		return
	}
	if req.Command == "hello" {
		code := exitOK
		out.encoder.Encode(response{Protocol: protocol, Exit: &code})
		return
	}
	d.countWaiting(1)
	defer d.countWaiting(-1)
	retry, err := d.considerReplacement(req)
	if err != nil {
		code := exitFailed
		out.complain("%v", err)
		out.encoder.Encode(response{Exit: &code})
		return
	}
	if retry {
		out.encoder.Encode(response{Retry: true})
		return
	}
	// The client sends nothing else, so reading ends when it exits.
	ctx, cancel := context.WithCancel(d.clients)
	go func() {
		io.Copy(io.Discard, conn)
		cancel()
	}()
	code, err := d.answer(ctx, req, out)
	if ctx.Err() != nil && context.Cause(ctx) != errStopped {
		return
	}
	if errors.Is(err, errClosed) {
		out.encoder.Encode(response{Retry: true})
		return
	}
	if err != nil {
		out.complain("%v", err)
	}
	out.encoder.Encode(response{Exit: &code})
}

func (d *daemon) countWaiting(change int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.waiting += change
}

// stop makes the daemon exit. Without force, it refuses if there are runs that
// have not finished. With force, it stops the current run and leaves the others
// in the queue.
func (d *daemon) stop(req request) error {
	return d.locked(func() error {
		runs, err := d.all()
		if err != nil {
			return err
		}
		i := slices.IndexFunc(runs, func(r *runRecord) bool { return r.State != finished })
		if i >= 0 && !req.Force {
			return fmt.Errorf("run %d is %s; wait for it, cancel it, or use --force to stop it", runs[i].ID, runs[i].State)
		}
		if req.Restart {
			if err := d.checkQueue(req.Protocol); err != nil {
				return err
			}
		}
		d.stopping, d.restarting, d.closing = true, req.Restart, true
		select {
		case d.quit <- syscall.SIGTERM:
		default: // There is a signal already.
		}
		return nil
	})
}

// considerReplacement lets the program of a client replace the daemon if it is
// another version. It returns true if the client has to try again, because the
// replacement takes place now. Otherwise the current run finishes first, and this
// daemon answers meanwhile.
//
// A program with another protocol can replace the daemon only if all runs have
// finished. Until then, the client gets an error.
//
// A client asks for a replacement only once. Otherwise, two clients that wait
// with different versions would replace the daemon of each other forever.
//
// If this daemon does not understand a client and its program cannot replace the
// daemon, trying again is useless, so the client gets an error.
func (d *daemon) considerReplacement(req request) (retry bool, err error) {
	understood := req.Protocol == protocol
	d.mu.Lock()
	defer d.mu.Unlock()
	if !req.Retried {
		delete(d.failures, req.Version) // The reason can be gone by now.
	}
	reason := d.failures[req.Version]
	if req.Exe == "" || req.Version == d.version || fileVersion(req.Exe) != req.Version {
		reason = errProgramChanged
	}
	if understood && (reason != nil || req.Retried) {
		return false, nil
	}
	if reason != nil {
		return false, fmt.Errorf("the daemon has another version, and this command cannot replace it: %w; run the command again with the current ci", reason)
	}
	if err := d.checkQueue(req.Protocol); err != nil {
		return false, err
	}
	d.successor, d.successorVersion, d.successorProtocol = req.Exe, req.Version, req.Protocol
	if d.busy {
		return !understood, nil
	}
	d.busy = true // The main loop exits, so it is too late for anything else.
	d.wakeUp()
	return true, nil
}

func (d *daemon) answer(ctx context.Context, req request, out reply) (int, error) {
	if req.Command == "run" {
		err := d.add(req.Run, req.Env)
		if notSynced := (notSyncedError{}); errors.As(err, &notSynced) {
			// The run will execute, so a failure would make people queue it again.
			out.complain("run %d is in the queue, but %v", req.Run.ID, notSynced)
		} else if err != nil {
			return exitFailed, fmt.Errorf("cannot queue the run: %w", err)
		}
		d.wakeUp()
		// Scripts read the ID from the second word, so this line must not change.
		fmt.Fprintf(out, "run %d queued\n", req.Run.ID)
		return exitOK, nil
	}
	if req.Command == "list" {
		return d.list(req.Home, out)
	}
	if req.Command == "cancel" {
		return d.cancel(req.ID, req.Retried, out)
	}
	r, err := d.find(req.ID)
	if err != nil {
		return exitUsage, err
	}
	defer d.release(r.ID)
	switch req.Command {
	case "wait":
		return d.wait(ctx, r, out)
	case "logs":
		return d.logs(ctx, r, req.Check, req.Follow, out)
	}
	return exitUsage, fmt.Errorf("unknown command %q", req.Command)
}
