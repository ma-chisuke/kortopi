//go:build !unix

package main

// endCrashesWithSignal keeps the default of the runtime on Windows, where a
// crash that kortopi does not recover ends the process with status 2. The
// level crash of GOTRACEBACK would not free that status: there the runtime
// raises the exception of the crash, whose code is 2 for a panic and a
// fatal error, and the code of the exception of the system only for a crash
// that one caused. The runtime keeps Windows Error Reporting off under that
// level, as its source and its documentation say; this was read, not run on
// Windows, and kortopi does not change how a process ends where no test can
// observe it (ADR-0068).
func endCrashesWithSignal() {}
