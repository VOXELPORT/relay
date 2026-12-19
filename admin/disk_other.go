//go:build !linux

package main

// diskUsage is only implemented on Linux, where the relay is deployed.
func diskUsage() (total, free uint64) { return 0, 0 }
