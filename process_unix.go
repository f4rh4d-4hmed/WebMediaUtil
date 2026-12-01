//go:build !windows

package main

import (
	"os/exec"
	"syscall"
)

func isParentDead(ppid int) bool {
	err := syscall.Kill(ppid, 0)
	return err != nil
}

// configureProcess puts the browser in its own process group so the whole tree
// (renderers, GPU, utility processes) can be killed together.
func configureProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killProcessTree kills the process group led by pid, plus pid itself.
func killProcessTree(pid int) {
	if pid <= 1 {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	_ = syscall.Kill(pid, syscall.SIGKILL)
}
