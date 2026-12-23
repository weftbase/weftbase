//go:build !windows && !linux

package local

import "syscall"

// groupAttr puts a build in a process group of its own (see ownGroup).
// Nothing tells the build that its node was killed (SIGKILL): it exits
// once it could not redial for client/worker.DefaultMaxDisconnected and
// holds no run.
func groupAttr() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setpgid: true} }
