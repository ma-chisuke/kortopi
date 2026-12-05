//go:build unix && !linux

package main

// notDumpable reports true: on the other systems of Unix, such as macOS, the
// limit of a core file is all that decides whether the kernel writes one
// (ADR-0068).
func notDumpable() bool {
	return true
}
