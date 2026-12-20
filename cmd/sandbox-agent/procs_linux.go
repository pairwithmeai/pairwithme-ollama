//go:build linux

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

const prSetChildSubreaper = 36 // PR_SET_CHILD_SUBREAPER

// setSubreaper marks the supervisor as a child subreaper, so orphaned
// descendants (pi's detached tool processes) are reparented to it rather than
// to init. As PID 1 this is implied.
func setSubreaper(on bool) error {
	v := uintptr(0)
	if on {
		v = 1
	}
	_, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, prSetChildSubreaper, v, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

// descendantPIDs lists every live process descended from root, read from
// /proc. Zombies are left out; they are already dead.
func descendantPIDs(root int) []int {
	matches, _ := filepath.Glob("/proc/[0-9]*/stat")
	children := map[int][]int{}
	for _, m := range matches {
		b, err := os.ReadFile(m)
		if err != nil {
			continue
		}
		pid, ppid, state, ok := parseStat(b)
		if !ok || state == 'Z' || state == 'X' {
			continue
		}
		children[ppid] = append(children[ppid], pid)
	}
	var out []int
	queue := []int{root}
	seen := map[int]bool{root: true}
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		for _, c := range children[p] {
			if !seen[c] {
				seen[c] = true
				out = append(out, c)
				queue = append(queue, c)
			}
		}
	}
	return out
}

// parseStat reads pid, state and ppid from /proc/<pid>/stat. The command name
// is in parentheses and may contain spaces or parentheses, so fields are read
// after the last ')'.
func parseStat(b []byte) (pid, ppid int, state byte, ok bool) {
	open := bytes.IndexByte(b, '(')
	end := bytes.LastIndexByte(b, ')')
	if open < 1 || end < open {
		return 0, 0, 0, false
	}
	pid, err := strconv.Atoi(string(bytes.TrimSpace(b[:open])))
	if err != nil {
		return 0, 0, 0, false
	}
	f := bytes.Fields(b[end+1:])
	if len(f) < 2 || len(f[0]) != 1 {
		return 0, 0, 0, false
	}
	ppid, err = strconv.Atoi(string(f[1]))
	if err != nil {
		return 0, 0, 0, false
	}
	return pid, ppid, f[0][0], true
}
