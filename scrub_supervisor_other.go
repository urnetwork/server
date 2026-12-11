//go:build !linux

package server

import "os"

// The image this process runs, by its path, for the scrubbing parent's child:
// off linux, nothing names it by its inode.
func scrubChildExecutable() (string, error) {
	return os.Executable()
}

// Never known off linux: there is no /proc to compare the parent's image with,
// so a process that started with scrubChildEnv set and does not believe it
// scrubs in the process, and says so (scrubChildDistrustedNotice).
func scrubParentRunsThisImage() (runsThisImage bool, known bool) {
	return false, false
}
