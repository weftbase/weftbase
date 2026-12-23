//go:build !windows

package local

import (
	"os/exec"
	"syscall"
)

// ownGroup puts the build in a process group of its own, so that a
// signal to the node's group (the terminal's Ctrl-C) reaches the node
// alone: the node decides when its builds stop.
func ownGroup(cmd *exec.Cmd) { cmd.SysProcAttr = groupAttr() }

// killGroup kills the build and what it started.
func killGroup(cmd *exec.Cmd) { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
