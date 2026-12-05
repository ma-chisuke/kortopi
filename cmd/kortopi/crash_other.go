//go:build !unix

package main

// endCrashesWithSignal keeps the default of the runtime on Windows, where a
// crash that kortopi does not recover ends the process with status 2 either
// way: the way of the runtime to crash there raises an exception whose code
// is 2, and hands it to Windows Error Reporting, which can write a dump of
// the memory of the process (ADR-0068).
func endCrashesWithSignal() {}
