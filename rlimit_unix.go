//go:build unix

package main

import "syscall"

// openFileLimit returns the soft limit of open files of this process, 0 if it is unknown.
// Go raises the soft limit to the hard limit at startup.
func openFileLimit() int {
	var r syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &r); err != nil {
		return 0
	}
	if uint64(r.Cur) > 1<<20 { // unlimited
		return 1 << 20
	}
	return int(r.Cur)
}
