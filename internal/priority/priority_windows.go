//go:build windows

package priority

import "syscall"

const aboveNormalPriorityClass = 0x00008000

var (
	modKernel32           = syscall.NewLazyDLL("kernel32.dll")
	procGetCurrentProcess = modKernel32.NewProc("GetCurrentProcess")
	procSetPriorityClass  = modKernel32.NewProc("SetPriorityClass")
)

// Boost raises the current process to ABOVE_NORMAL_PRIORITY_CLASS so heavy
// compiler/editor workloads cannot starve KVM input processing.
func Boost() {
	h, _, _ := procGetCurrentProcess.Call()
	if h == 0 {
		return
	}
	_, _, _ = procSetPriorityClass.Call(h, aboveNormalPriorityClass)
}
