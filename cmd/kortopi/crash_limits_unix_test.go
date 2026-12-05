//go:build unix

package main

import (
	"fmt"
	"syscall"
)

// crashLimits says what decides whether a crash of the process writes a
// core file: the soft and the hard limit of a core file, and, on Linux,
// whether the process is dumpable.
func crashLimits() string {
	var core syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_CORE, &core); err != nil {
		return err.Error()
	}
	return fmt.Sprintf("core %d %d", core.Cur, core.Max) + dumpable()
}

// raiseCoreLimit raises the soft limit of a core file to the hard limit, as
// a process may.
func raiseCoreLimit() {
	var core syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_CORE, &core); err != nil {
		return
	}
	core.Cur = core.Max
	_ = syscall.Setrlimit(syscall.RLIMIT_CORE, &core)
}
