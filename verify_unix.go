//go:build !windows

package main

import (
	"os/exec"
	"syscall"
)

func configureVerifyCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func attachVerifyProcessTree(cmd *exec.Cmd) (kill func(), release func()) {
	if cmd == nil || cmd.Process == nil {
		return func() {}, func() {}
	}
	kill = func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Process.Kill()
	}
	return kill, func() {}
}
