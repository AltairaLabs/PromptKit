package direct

import "syscall"

// On Windows only the command itself is stopped, and not what it started.
var (
	ownGroup  *syscall.SysProcAttr
	stopGroup func(pid int) error
)
