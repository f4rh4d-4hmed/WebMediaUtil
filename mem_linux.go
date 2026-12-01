//go:build linux

package main

import (
	"bytes"
	"errors"
	"os"
	"strconv"
	"strings"
)

// processTreeRSS returns the memory in use by root and all its descendants, in
// bytes. It prefers PSS (shared pages split fairly between processes, so Chrome's
// many helper processes are not double counted) and falls back to RSS.
func processTreeRSS(root int) (uint64, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0, err
	}
	children := map[int][]int{}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		stat, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		// "pid (comm) state ppid ..." -- comm may contain spaces/parens.
		i := bytes.LastIndexByte(stat, ')')
		if i < 0 {
			continue
		}
		fields := strings.Fields(string(stat[i+1:]))
		if len(fields) < 2 {
			continue
		}
		ppid, err := strconv.Atoi(fields[1])
		if err != nil {
			continue
		}
		children[ppid] = append(children[ppid], pid)
	}

	var total uint64
	seen := map[int]bool{}
	queue := []int{root}
	found := false
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		if seen[pid] {
			continue
		}
		seen[pid] = true
		if b, ok := procMemBytes(pid); ok {
			total += b
			found = true
		}
		queue = append(queue, children[pid]...)
	}
	if !found {
		return 0, errors.New("process not found")
	}
	return total, nil
}

func procMemBytes(pid int) (uint64, bool) {
	base := "/proc/" + strconv.Itoa(pid)
	if data, err := os.ReadFile(base + "/smaps_rollup"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "Pss:") {
				f := strings.Fields(line)
				if len(f) >= 2 {
					if kb, err := strconv.ParseUint(f[1], 10, 64); err == nil {
						return kb * 1024, true
					}
				}
			}
		}
	}
	data, err := os.ReadFile(base + "/statm")
	if err != nil {
		return 0, false
	}
	f := strings.Fields(string(data))
	if len(f) < 2 {
		return 0, false
	}
	pages, err := strconv.ParseUint(f[1], 10, 64)
	if err != nil {
		return 0, false
	}
	return pages * uint64(os.Getpagesize()), true
}
