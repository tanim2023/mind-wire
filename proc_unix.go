//go:build !windows

package main

import (
	"os/exec"
	"syscall"
)

// killTree makes a cancelled or timed-out command take its child processes with it: the command gets its own
// process group, and the whole group is killed.
func killTree(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}
