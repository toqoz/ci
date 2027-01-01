package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// groupMembers returns the processes in a group.
func groupMembers(id int) ([]groupMember, error) {
	// Start times count from the start of the machine.
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var members []groupMember
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		data, err := os.ReadFile("/proc/" + entry.Name() + "/stat")
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			continue // It has exited just now.
		}
		if err != nil {
			return nil, err
		}
		// The name of the program is in parentheses and can contain anything.
		// The fields after it start with the third one, the state.
		stat := string(data)
		fields := strings.Fields(stat[strings.LastIndex(stat, ")")+1:])
		if len(fields) < 20 {
			return nil, fmt.Errorf("unexpected content of /proc/%d/stat: %q", pid, stat)
		}
		if fields[2] != strconv.Itoa(id) {
			continue
		}
		members = append(members, groupMember{
			pid:    pid,
			start:  strings.TrimSpace(string(boot)) + " " + fields[19],
			zombie: fields[0] == "Z" || fields[0] == "X",
		})
	}
	return members, nil
}
