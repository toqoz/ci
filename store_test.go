package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/toqoz/gopwt/v3/assert"
)

func TestWriteJSONSyncsBeforeAndAfterRename(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "file.json")
	read := func(path string) string {
		data, _ := os.ReadFile(path)
		return strings.TrimSpace(string(data))
	}
	must(t, writeJSON(path, 1, syncFully))

	// Each entry has the name of the synced file and the content of the target.
	var synced []string
	record := func(file *os.File) error {
		synced = append(synced, filepath.Base(file.Name())+" "+read(path))
		if strings.HasSuffix(file.Name(), ".new") {
			assert.OK(t, read(file.Name()) == "2") // It is complete.
		}
		return nil
	}
	must(t, writeJSON(path, 2, record))
	assert.OK(t, slices.Equal(synced, []string{"file.json.new 1", filepath.Base(dir) + " 2"}))

	// If the content is not on the disk, the old file stays.
	failure := errors.New("disk failure")
	err := writeJSON(path, 3, func(*os.File) error { return failure })
	assert.OK(t, errors.Is(err, failure))
	assert.OK(t, read(path) == "2")

	// Once the file is replaced, a failure comes too late to be an error.
	must(t, writeJSON(path, 3, func(file *os.File) error {
		if file.Name() == dir {
			return failure
		}
		return nil
	}))
	assert.OK(t, read(path) == "3")

	must(t, writeJSON(path, 4, syncQuickly))
	assert.OK(t, read(path) == "4")
}

func TestQueuesRunAlthoughDirectoryCannotBeSynced(t *testing.T) {
	t.Parallel()
	s := &store{dir: t.TempDir(), sync: func(*os.File) error { return errors.New("disk failure") }}
	must(t, os.Mkdir(filepath.Join(s.dir, "runs"), 0o700))
	d := &daemon{store: s, wake: make(chan struct{}, 1)}
	for range 2 { // A client that asks again gets the same run.
		var answer bytes.Buffer
		out := reply{encoder: json.NewEncoder(&answer)}
		code, err := d.answer(context.Background(), request{Command: "run", Run: &runRecord{Key: "key", State: queued}}, out)
		assert.OK(t, code == exitOK && err == nil)
		var stdout, stderr string
		for decoder := json.NewDecoder(&answer); decoder.More(); {
			var part response
			must(t, decoder.Decode(&part))
			stdout += string(part.Stdout)
			stderr += string(part.Stderr)
		}
		assert.OK(t, stdout == "run 1 queued\n")
		assert.OK(t, stderr == "ci: run 1 is in the queue, but it could be lost in a power failure: disk failure\n" || stderr == "")
	}
	assert.OK(t, len(d.wake) == 1)
	runs, err := s.all()
	must(t, err)
	assert.OK(t, len(runs) == 1 && runs[0].State == queued)
}
