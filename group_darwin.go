package main

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// groupMembers returns the processes in a group.
func groupMembers(id int) ([]groupMember, error) {
	processes, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", id)
	if err != nil {
		return nil, err
	}
	const zombie = 5 // SZOMB in sys/proc.h.
	var members []groupMember
	for _, p := range processes {
		start := p.Proc.P_starttime
		members = append(members, groupMember{
			pid:    int(p.Proc.P_pid),
			start:  fmt.Sprintf("%d.%06d", start.Sec, start.Usec),
			zombie: p.Proc.P_stat == zombie,
		})
	}
	return members, nil
}
