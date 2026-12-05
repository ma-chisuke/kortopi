//go:build !unix

package main

// crashLimits says nothing: kortopi leaves the crashes to the runtime on
// Windows (ADR-0068).
func crashLimits() string {
	return ""
}

// raiseCoreLimit does nothing: Windows has no limit of a core file.
func raiseCoreLimit() {}
