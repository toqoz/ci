package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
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

	// Command is run, wait, logs, list, or cancel.
	Command string `json:"command"`
	ID      int    `json:"id,omitempty"`
	// GitDir is the current repository. It replaces a missing ID.
	GitDir string `json:"git_dir,omitempty"`
	Check  string `json:"check,omitempty"`
	Follow bool   `json:"follow,omitempty"`
	Home   string `json:"home,omitempty"`

	// Run is the run to queue, with the environment Env.
	Run *runRecord `json:"run,omitempty"`
	Env []string   `json:"env,omitempty"`
}

// response is a part of the answer. The last one has Exit or Retry.
type response struct {
	// ID is the run that the daemon chose for the request.
	ID     int    `json:"id,omitempty"`
	Stdout []byte `json:"stdout,omitempty"`
	Stderr []byte `json:"stderr,omitempty"`
	Exit   *int   `json:"exit,omitempty"`
	// Retry asks the client to connect again, because another daemon takes over.
	Retry bool `json:"retry,omitempty"`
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
	info, err := os.Stat(exe)
	if err != nil {
		return "", "" // Someone has deleted it since it started.
	}
	return exe, fmt.Sprintf("%s %d %d", exe, info.Size(), info.ModTime().UnixNano())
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
	var waiting time.Time // Since when the daemon asks to try again.
	told := false
	for {
		conn, err := s.connect(req.Exe, req.Version)
		if err != nil {
			return exitFailed, err
		}
		started := time.Now()
		last, err := output.exchange(conn, &req)
		conn.Close()
		if output.err != nil {
			return writeFailed(output.err), nil
		}
		if err == nil && last.Exit != nil {
			return *last.Exit, nil
		}
		req.Retried = true
		if err == nil {
			// The daemon has another version. If it is busy with a run and does
			// not understand this client, this can take a while.
			if waiting.IsZero() {
				waiting = time.Now()
			} else if !told && time.Since(waiting) > 2*time.Second {
				told = true
				complain("waiting for the current run, because the daemon has another version")
			}
		} else if time.Since(started) > time.Second {
			failures = 0
		} else if failures++; failures > maxFailures {
			return exitFailed, fmt.Errorf("the daemon stops again and again (see %s)", filepath.Join(s.dir, daemonLog))
		}
		time.Sleep(pollInterval)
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
		if part.ID != 0 {
			req.ID = part.ID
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
			if err := s.startDaemon(exe, version, false); err != nil {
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

// startDaemon starts exe as a daemon that outlives the terminal. A successor
// waits until the current daemon has exited.
func (s *store) startDaemon(exe, version string, successor bool) error {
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
	if successor {
		cmd.Args = append(cmd.Args, "successor")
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
