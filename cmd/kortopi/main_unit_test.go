//go:build !integration

package main

import (
	"os"
	"testing"
)

// TestMain runs the test binary as kortopi for a test of a crash
// (runCrashProcess), and the tests otherwise. The integration tests have a
// TestMain of their own.
func TestMain(m *testing.M) {
	runCrashProcess(nil)
	os.Exit(m.Run())
}
