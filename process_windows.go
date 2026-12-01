//go:build windows

package main

import (
	"os/exec"
	"strconv"
	"syscall"
)

func isParentDead(ppid int) bool {
	handle, err := syscall.OpenProcess(0x0400, false, uint32(ppid))
	if err != nil {
		return true
	}
	defer syscall.CloseHandle(handle)
	var exitCode uint32
	if err := syscall.GetExitCodeProcess(handle, &exitCode); err != nil {
		return true
	}
	return exitCode != 259
}

func configureProcess(cmd *exec.Cmd) {}

// killProcessTree kills pid and every descendant.
func killProcessTree(pid int) {
	if pid <= 4 {
		return
	}
	_ = exec.Command("taskkill", "/PID", strconv.Itoa(pid), "/T", "/F").Run()
}
