//go:build windows

package main

import (
	"errors"
	"syscall"
	"unsafe"
)

var (
	modPsapi                 = syscall.NewLazyDLL("psapi.dll")
	procGetProcessMemoryInfo = modPsapi.NewProc("GetProcessMemoryInfo")
)

type processMemoryCounters struct {
	cb                         uint32
	PageFaultCount             uint32
	PeakWorkingSetSize         uintptr
	WorkingSetSize             uintptr
	QuotaPeakPagedPoolUsage    uintptr
	QuotaPagedPoolUsage        uintptr
	QuotaPeakNonPagedPoolUsage uintptr
	QuotaNonPagedPoolUsage     uintptr
	PagefileUsage              uintptr
	PeakPagefileUsage          uintptr
}

// processTreeRSS sums the working set of root and all its descendants. Working
// set double counts shared pages, so treat it as an upper bound.
func processTreeRSS(root int) (uint64, error) {
	snap, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return 0, err
	}
	defer syscall.CloseHandle(snap)

	var pe syscall.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	children := map[uint32][]uint32{}
	exists := false
	for err = syscall.Process32First(snap, &pe); err == nil; err = syscall.Process32Next(snap, &pe) {
		children[pe.ParentProcessID] = append(children[pe.ParentProcessID], pe.ProcessID)
		if pe.ProcessID == uint32(root) {
			exists = true
		}
	}
	if !exists {
		return 0, errors.New("process not found")
	}

	var total uint64
	seen := map[uint32]bool{}
	queue := []uint32{uint32(root)}
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		if seen[pid] {
			continue
		}
		seen[pid] = true
		total += workingSet(pid)
		queue = append(queue, children[pid]...)
	}
	return total, nil
}

func workingSet(pid uint32) uint64 {
	const queryInformation, vmRead = 0x0400, 0x0010
	h, err := syscall.OpenProcess(queryInformation|vmRead, false, pid)
	if err != nil {
		return 0
	}
	defer syscall.CloseHandle(h)
	var c processMemoryCounters
	c.cb = uint32(unsafe.Sizeof(c))
	r, _, _ := procGetProcessMemoryInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&c)), uintptr(c.cb))
	if r == 0 {
		return 0
	}
	return uint64(c.WorkingSetSize)
}
