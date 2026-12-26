//go:build windows

package main

import (
	"os/exec"
	"syscall"
	"unsafe"
)

var (
	verifyKernel32                 = syscall.NewLazyDLL("kernel32.dll")
	procCreateJobObjectW           = verifyKernel32.NewProc("CreateJobObjectW")
	procAssignProcessToJobObject   = verifyKernel32.NewProc("AssignProcessToJobObject")
	procTerminateJobObject         = verifyKernel32.NewProc("TerminateJobObject")
)

const (
	winProcessSetQuota  = 0x0100
	winProcessTerminate = 0x0001
)

func configureVerifyCmd(cmd *exec.Cmd) {}

func attachVerifyProcessTree(cmd *exec.Cmd) (kill func(), release func()) {
	if cmd == nil || cmd.Process == nil {
		return func() {}, func() {}
	}
	pid := uint32(cmd.Process.Pid)
	var job syscall.Handle

	if h, _, _ := procCreateJobObjectW.Call(0, 0); h != 0 {
		if procH, err := syscall.OpenProcess(winProcessSetQuota|winProcessTerminate, false, pid); err == nil {
			r, _, _ := procAssignProcessToJobObject.Call(h, uintptr(procH))
			_ = syscall.CloseHandle(procH)
			if r != 0 {
				job = syscall.Handle(h)
			} else {
				_ = syscall.CloseHandle(syscall.Handle(h))
			}
		} else {
			_ = syscall.CloseHandle(syscall.Handle(h))
		}
	}

	kill = func() {
		if job != 0 {
			_, _, _ = procTerminateJobObject.Call(uintptr(job), 1)
		}
		// Also walk process snapshot to catch any child spawned before job assignment
		// or in restricted environments where job assignment was refused.
		terminateProcessTreeSnapshot(pid)
		_ = cmd.Process.Kill()
	}
	release = func() {
		if job != 0 {
			_ = syscall.CloseHandle(job)
			job = 0
		}
	}
	return kill, release
}

func terminateProcessTreeSnapshot(rootPID uint32) {
	snap, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return
	}
	defer syscall.CloseHandle(snap)

	children := map[uint32][]uint32{}
	var pe syscall.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	if err := syscall.Process32First(snap, &pe); err != nil {
		return
	}
	for {
		children[pe.ParentProcessID] = append(children[pe.ParentProcessID], pe.ProcessID)
		if err := syscall.Process32Next(snap, &pe); err != nil {
			break
		}
	}

	// Collect descendants in BFS order, then terminate leaves before parents.
	order := []uint32{rootPID}
	for i := 0; i < len(order); i++ {
		for _, child := range children[order[i]] {
			order = append(order, child)
		}
	}
	for i := len(order) - 1; i >= 0; i-- {
		if h, err := syscall.OpenProcess(winProcessTerminate, false, order[i]); err == nil {
			_ = syscall.TerminateProcess(h, 1)
			_ = syscall.CloseHandle(h)
		}
	}
}
