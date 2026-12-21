//go:build !windows

package priority

import "syscall"

// Boost attempts to slightly raise scheduling priority (best-effort; ignores EACCES/EPERM).
func Boost() {
	_ = syscall.Setpriority(syscall.PRIO_PROCESS, 0, -5)
}
