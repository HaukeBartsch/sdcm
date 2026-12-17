//go:build !unix

package main

// openFileLimit returns 0, there is no small per-process limit of open files on Windows.
func openFileLimit() int {
	return 0
}
