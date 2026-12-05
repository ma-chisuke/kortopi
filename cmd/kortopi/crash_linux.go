package main

import "syscall"

// notDumpable makes the process not dumpable, as prctl(PR_SET_DUMPABLE, 0)
// does, and reports whether it is: the kernel then writes no core file of
// it and pipes none to a program, and only a privileged process may trace
// it (ADR-0068).
func notDumpable() bool {
	_, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, syscall.PR_SET_DUMPABLE, 0, 0)
	return errno == 0
}
