//go:build !windows

package direct

import "syscall"

// ownGroup has a command start in a process group of its own.
var ownGroup = &syscall.SysProcAttr{Setpgid: true}

// stopGroup stops a command started with ownGroup and the processes it started,
// those left after the command itself has exited included.
var stopGroup = func(pid int) error { return syscall.Kill(-pid, syscall.SIGKILL) }
