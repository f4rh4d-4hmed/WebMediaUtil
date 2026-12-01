//go:build !linux && !windows

package main

import (
	"errors"
	"os/exec"
	"strconv"
	"strings"
)

// processTreeRSS (macOS / BSD) sums resident memory of root and its descendants
// using ps. RSS double counts shared pages, so treat it as an upper bound.
func processTreeRSS(root int) (uint64, error) {
	out, err := exec.Command("ps", "-A", "-o", "pid=,ppid=,rss=").Output()
	if err != nil {
		return 0, err
	}
	children := map[int][]int{}
	rss := map[int]uint64{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		pid, e1 := strconv.Atoi(f[0])
		ppid, e2 := strconv.Atoi(f[1])
		kb, e3 := strconv.ParseUint(f[2], 10, 64)
		if e1 != nil || e2 != nil || e3 != nil {
			continue
		}
		children[ppid] = append(children[ppid], pid)
		rss[pid] = kb * 1024
	}
	if _, ok := rss[root]; !ok {
		return 0, errors.New("process not found")
	}
	var total uint64
	seen := map[int]bool{}
	queue := []int{root}
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		if seen[pid] {
			continue
		}
		seen[pid] = true
		total += rss[pid]
		queue = append(queue, children[pid]...)
	}
	return total, nil
}
