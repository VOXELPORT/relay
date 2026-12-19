//go:build linux

package main

import "syscall"

func diskUsage() (total, free uint64) {
	var disk syscall.Statfs_t
	if syscall.Statfs("/", &disk) == nil {
		total = disk.Blocks * uint64(disk.Bsize)
		free = disk.Bavail * uint64(disk.Bsize)
	}
	return total, free
}
