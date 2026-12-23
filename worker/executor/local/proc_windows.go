package local

import (
	"os/exec"
	"syscall"
)

// ownGroup puts the build in a process group of its own: the console's
// Ctrl-C reaches the node alone.
func ownGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
}

// killGroup kills the build. Windows has no group to signal: what the
// build started lives on.
func killGroup(cmd *exec.Cmd) { _ = cmd.Process.Kill() }
