package main

import (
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

	must(t, writeJSON(path, 4, syncQuickly))
	assert.OK(t, read(path) == "4")
}
