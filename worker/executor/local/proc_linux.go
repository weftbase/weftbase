package local

import "syscall"

// groupAttr puts a build in a process group of its own (see ownGroup).
// When the node dies without stopping it (SIGKILL), the kernel sends the
// build SIGTERM: it drains and exits.
func groupAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGTERM}
}
