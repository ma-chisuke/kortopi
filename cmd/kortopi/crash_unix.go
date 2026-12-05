//go:build unix

package main

import (
	"runtime/debug"
	"syscall"
)

// endCrashesWithSignal makes a crash that kortopi does not recover, such as
// a fatal error of the runtime or a panic in a goroutine of a library, end
// the process with SIGABRT, which a shell reports as status 134, and not
// with status 2, which a plan with --exit-code gives to a plan that is not
// empty (ADR-0068). The runtime still prints the error and the stacks of
// the goroutines first, those of the runtime among them.
//
// SIGABRT would write a core file, which holds the memory of the process:
// the password and the rows that kortopi read. So kortopi first sets the
// limit of a core file to 0, and, on Linux, makes the process not dumpable,
// which also keeps the kernel from piping a core to a program, as the
// setting core_pattern of the system can ask it to whatever the limit says.
// When the system refuses either, as a filter of system calls can, the
// runtime keeps its default, status 2, and writes no core file; kortopi
// prints nothing about it, since such a system refuses them on every run.
//
// The level crash is above every other level of GOTRACEBACK on Unix, so it
// raises a level that the environment sets, such as none: the report of the
// runtime then holds every stack.
func endCrashesWithSignal() {
	if err := syscall.Setrlimit(syscall.RLIMIT_CORE, &syscall.Rlimit{}); err != nil {
		return
	}
	if !notDumpable() {
		return
	}
	debug.SetTraceback("crash")
}
