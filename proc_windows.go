//go:build windows

package main

import (
	"os/exec"
	"strconv"
)

// killTree makes a cancelled or timed-out command take its child processes with it. On Windows a plain kill
// ends only the shell and leaves what it started (python, a browser) running, so the whole tree is ended by id.
func killTree(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
		return cmd.Process.Kill()
	}
}
