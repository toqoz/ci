package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	// connectTimeout is the time for a daemon to start or to be replaced.
	connectTimeout = 15 * time.Second
	// maxFailures is the number of times in a row that a daemon can go away
	// without an answer before the client gives up.
	maxFailures = 20
)

// request is what a client asks the daemon for. A connection has one request.
type request struct {
	// Protocol, Version, Exe, and Retried must keep their meaning in every
	// version, because a client can meet a daemon of another version.
	Protocol int    `json:"protocol"`
	Version  string `json:"version"`
	// Exe is the program of the client. It can replace the daemon.
	Exe string `json:"exe"`
	// Retried is true if a daemon has gone away or asked to try again.
	Retried bool `json:"retried,omitempty"`

	// Command is run, wait, logs, list, cancel, hello, or stop. A daemon of any
	// version understands stop, Force, and Restart. hello asks for the protocol of
	// the daemon. One that does not know it answers with an error.
	Command string `json:"command"`
	// Force stops the daemon even if there are runs in the queue.
	Force bool `json:"force,omitempty"`
	// Restart is true if the client starts another daemon afterwards.
	Restart bool   `json:"restart,omitempty"`
	ID      int    `json:"id,omitempty"`
	Check   string `json:"check,omitempty"`
	Follow  bool   `json:"follow,omitempty"`
	Home    string `json:"home,omitempty"`

	// Run is the run to queue, with the environment Env.
	Run *runRecord `json:"run,omitempty"`
	Env []string   `json:"env,omitempty"`
}

// response is a part of the answer. The last one has Exit or Retry.
type response struct {
	Stdout []byte `json:"stdout,omitempty"`
	Stderr []byte `json:"stderr,omitempty"`
	Exit   *int   `json:"exit,omitempty"`
	// Retry asks the client to connect again, because another daemon takes over.
	Retry bool `json:"retry,omitempty"`
	// Protocol is the answer to hello.
	Protocol int `json:"protocol,omitempty"`
}

// programVersion identifies the program file. A new build has another size or
// modification time, or another path.
func programVersion() (exe, version string) {
	exe, err := os.Executable()
	if err != nil {
		return "", ""
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	if version = fileVersion(exe); version == "" {
		return "", "" // Someone has deleted it since it started.
	}
	return exe, version
}

// fileVersion returns the version of the program file at a path, or an empty
// string if there is none.
func fileVersion(exe string) string {
	info, err := os.Stat(exe)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%s %d %d", exe, info.Size(), info.ModTime().UnixNano())
}

// ask sends a request to the daemon, prints the answer, and returns the exit
// code. If the daemon goes away, it asks the next one. The daemon therefore has
// to give the same answer again.
func (s *store) ask(req request) (int, error) {
	req.Protocol = protocol
	req.Exe, req.Version = programVersion()
	var output printer
	// Only the output of logs can be long, and only that can continue where it
	// has stopped.
	output.streams = req.Command == "logs"
	failures := 0
	for {
		conn, err := s.connect(req.Exe, req.Version)
		if err != nil {
			return exitFailed, err
		}
		started := time.Now()
		var last response
		other, err := greet(conn)
		conn.Close()
		if err == nil {
			if err := s.checkQueue(other); err != nil {
				return exitFailed, err
			}
			if conn, err = s.connect(req.Exe, req.Version); err != nil {
				return exitFailed, err
			}
			last, err = output.exchange(conn, &req)
			conn.Close()
		}
		if output.err != nil {
			return writeFailed(output.err), nil
		}
		if err == nil && last.Exit != nil {
			return *last.Exit, nil
		}
		req.Retried = true
		if err == nil {
			// Another daemon takes over.
		} else if time.Since(started) > time.Second {
			failures = 0
		} else if failures++; failures > maxFailures {
			return exitFailed, fmt.Errorf("the daemon stops again and again (see %s)", filepath.Join(s.dir, daemonLog))
		}
		time.Sleep(pollInterval)
	}
}

// greet returns the protocol of the daemon, or 0 if it does not know the command
// hello. The daemon does not change anything. An error means that it went away.
func greet(conn net.Conn) (int, error) {
	// Without Exe, the daemon cannot start this program as its successor.
	if err := json.NewEncoder(conn).Encode(request{Protocol: protocol, Command: "hello"}); err != nil {
		return 0, err
	}
	for decoder := json.NewDecoder(conn); ; {
		var part response
		if err := decoder.Decode(&part); err != nil {
			return 0, err
		}
		if part.Exit != nil {
			return part.Protocol, nil
		}
	}
}

// printer prints the parts of an answer once, even if it arrives repeatedly.
type printer struct {
	streams bool
	// printed is the number of bytes of stdout that are already printed.
	printed int
	err     error
}

// exchange sends a request and prints the answer. It returns the last part. An
// error means that the daemon went away.
func (p *printer) exchange(conn net.Conn, req *request) (response, error) {
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return response{}, err
	}
	var stdout, stderr bytes.Buffer
	received := 0
	write := func(data []byte) {
		if p.err == nil {
			_, p.err = os.Stdout.Write(data)
		}
	}
	for decoder := json.NewDecoder(conn); ; {
		var part response
		if err := decoder.Decode(&part); err != nil {
			return response{}, err
		}
		stderr.Write(part.Stderr)
		if !p.streams {
			stdout.Write(part.Stdout)
		} else if received += len(part.Stdout); received > p.printed {
			write(part.Stdout[len(part.Stdout)-(received-p.printed):])
			p.printed = received
		}
		if part.Exit != nil && stdout.Len() > 0 {
			write(stdout.Bytes())
		}
		if part.Exit != nil && p.err == nil {
			os.Stderr.Write(stderr.Bytes())
		}
		if part.Exit != nil || part.Retry || p.err != nil {
			return part, nil
		}
	}
}

// connect connects to the daemon. It starts one if there is none.
func (s *store) connect(exe, version string) (net.Conn, error) {
	var started time.Time
	for deadline := time.Now().Add(connectTimeout); ; {
		conn, err := s.dial()
		if err == nil {
			return conn, nil
		}
		if !errors.Is(err, syscall.ENOENT) && !errors.Is(err, syscall.ECONNREFUSED) {
			return nil, fmt.Errorf("cannot connect to the daemon: %w", err)
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("the daemon does not start (see %s)", filepath.Join(s.dir, daemonLog))
		}
		// If another client does the same, only one daemon stays. An old daemon
		// can also be about to exit, so try again after a while.
		if time.Since(started) > 200*time.Millisecond {
			if err := s.startDaemon(exe, version, nil); err != nil {
				return nil, err
			}
			started = time.Now()
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// dial connects to the socket. The path of a socket can only be about 100 bytes
// long, so it goes to the state directory meanwhile and uses the name alone.
func (s *store) dial() (net.Conn, error) {
	here, err := os.Open(".")
	if err != nil {
		return nil, err
	}
	defer here.Close()
	if err := os.Chdir(s.dir); err != nil {
		return nil, err
	}
	defer here.Chdir()
	return net.Dial("unix", socketName)
}

// reserve takes the lock that a daemon needs to start. Whoever has it decides
// which daemon is the next one. It returns nil if that takes too long.
func (s *store) reserve() (*os.File, error) {
	for deadline := time.Now().Add(connectTimeout); ; time.Sleep(10 * time.Millisecond) {
		lock, err := lockFile(filepath.Join(s.dir, startLockName))
		if lock != nil || err != nil || time.Now().After(deadline) {
			return lock, err
		}
	}
}

// startCommand starts a daemon unless there is one.
func (s *store) startCommand() (message string, err error) {
	if conn, err := s.dial(); err == nil {
		conn.Close()
		return fmt.Sprintf("The daemon is already running (process %s)", s.daemonPID()), nil
	}
	conn, err := s.connect(programVersion())
	if err != nil {
		return "", err
	}
	conn.Close()
	return fmt.Sprintf("Started the daemon (process %s)", s.daemonPID()), nil
}

// stopCommand stops the daemon and starts another one if restart is true. The new
// one is a child of this process, so it has the environment of this shell even if
// other clients also try to start one.
func (s *store) stopCommand(restart, force bool) (message string, err error) {
	exe, version := programVersion()
	var reserved *os.File
	if restart {
		if conn, err := s.dial(); err == nil {
			other, err := greet(conn)
			conn.Close()
			if err != nil {
				return "", fmt.Errorf("the daemon does not answer: %w", err)
			}
			if err := s.checkQueue(other); err != nil {
				return "", err
			}
		}
		if reserved, err = s.reserve(); err != nil {
			return "", err
		}
		if reserved == nil {
			return "", errors.New("another daemon is starting; try again")
		}
		defer reserved.Close()
	}
	start := func() error {
		if !restart {
			return nil
		}
		err := s.startDaemon(exe, version, reserved)
		reserved.Close() // The daemon has it now.
		return err
	}
	pid, started, err := s.stopDaemon(request{
		Protocol: protocol, Version: version, Exe: exe, Command: "stop", Restart: restart, Force: force,
	}, start)
	if err != nil {
		return "", err
	}
	if !restart {
		if pid == "" {
			return "The daemon is not running", nil
		}
		return fmt.Sprintf("Stopped the daemon (process %s)", pid), nil
	}
	if !started {
		if err := start(); err != nil {
			return "", err
		}
	}
	conn, err := s.connect(exe, version)
	if err != nil {
		return "", err
	}
	conn.Close()
	return fmt.Sprintf("Started the daemon (process %s)", s.daemonPID()), nil
}

// stopDaemon asks the daemon to stop and waits until it has exited. It calls
// accepted when the daemon has agreed. pid is empty if there was no daemon.
func (s *store) stopDaemon(req request, accepted func() error) (pid string, called bool, err error) {
	for deadline := time.Now().Add(connectTimeout); time.Now().Before(deadline); time.Sleep(pollInterval) {
		conn, err := s.dial()
		if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED) {
			return "", false, nil
		}
		if err != nil {
			return "", false, fmt.Errorf("cannot connect to the daemon: %w", err)
		}
		defer conn.Close()
		pid := s.daemonPID()
		if err := json.NewEncoder(conn).Encode(req); err != nil {
			continue // It has exited meanwhile.
		}
		decoder := json.NewDecoder(conn)
		var refusal []byte
		for {
			var part response
			if err := decoder.Decode(&part); err != nil {
				break
			}
			refusal = append(refusal, part.Stderr...)
			if part.Exit == nil {
				continue
			}
			if *part.Exit != exitOK {
				return pid, false, errors.New(strings.TrimPrefix(strings.TrimSpace(string(refusal)), "ci: "))
			}
			if err := accepted(); err != nil {
				return pid, true, err
			}
			io.Copy(io.Discard, conn) // The connection ends when it exits.
			return pid, true, nil
		}
	}
	return "", false, errors.New("the daemon does not answer")
}

// daemonPID returns the process ID of the daemon as text.
func (s *store) daemonPID() string {
	data, _ := os.ReadFile(filepath.Join(s.dir, lockName))
	return strings.TrimSpace(string(data))
}

// startDaemon starts exe as a daemon that outlives the terminal. With the lock
// from reserve, it is a successor: it waits until the current daemon has exited,
// and no other daemon can start before it.
func (s *store) startDaemon(exe, version string, reserved *os.File) error {
	if exe == "" {
		return errors.New("cannot start the daemon: the program file of ci is gone")
	}
	// The daemon writes here only if it cannot store a problem in a run.
	log, err := os.OpenFile(filepath.Join(s.dir, daemonLog), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("cannot start the daemon: %w", err)
	}
	defer log.Close()
	cmd := exec.Command(exe, daemonCommand, s.dir, exe, version)
	if reserved != nil {
		cmd.Args = append(cmd.Args, "successor")
		cmd.ExtraFiles = []*os.File{reserved} // It stays locked in the daemon.
	}
	cmd.Dir = s.dir
	// Each run brings its own environment. The daemon must not keep that of the
	// shell that happened to start it.
	cmd.Env = []string{}
	cmd.Stdout = log
	cmd.Stderr = log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("cannot start the daemon: %w", err)
	}
	go cmd.Wait() // Do not leave a zombie if it exits first.
	return nil
}
