//go:build linux

// The native review driver's calls that differ by platform. On Linux the
// review reservation holds real blocks with fallocate: it allocates them up
// front and punches whole blocks out as the allowance is spent, keeping the
// file's size, so the filesystem's free space falls by exactly what is
// reserved.
package main

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// Allocates real blocks under [offset, offset+length).
func winnerHandoffAllocateBlocks(file *os.File, offset int64, length int64) error {
	return unix.Fallocate(int(file.Fd()), 0, offset, length)
}

// Frees the blocks under [offset, offset+length), keeping the file's size.
func winnerHandoffReleaseBlocks(file *os.File, offset int64, length int64) error {
	return unix.Fallocate(int(file.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, offset, length)
}

// The file's modification time in nanoseconds.
func winnerHandoffModified(stat *syscall.Stat_t) int64 {
	return stat.Mtim.Nano()
}

// The file's status change time in nanoseconds.
func winnerHandoffChanged(stat *syscall.Stat_t) int64 {
	return stat.Ctim.Nano()
}
