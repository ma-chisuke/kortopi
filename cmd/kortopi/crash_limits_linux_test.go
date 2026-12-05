package main

import (
	"fmt"
	"syscall"
)

// dumpable says whether the process is dumpable, as prctl(PR_GET_DUMPABLE)
// says it.
func dumpable() string {
	n, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, syscall.PR_GET_DUMPABLE, 0, 0)
	if errno != 0 {
		return " dumpable " + errno.Error()
	}
	return fmt.Sprintf(" dumpable %d", n)
}
