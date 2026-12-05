//go:build unix && !linux

package main

// dumpable says nothing: only Linux has the attribute.
func dumpable() string {
	return ""
}
