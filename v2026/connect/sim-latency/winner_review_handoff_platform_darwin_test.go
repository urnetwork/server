//go:build darwin

// The native review driver's calls that differ by platform. The review
// reservation holds real blocks with Linux fallocate, and the native review
// that takes one runs only on Linux, where its memory census reads cgroup v2
// (readWinnerHandoffMemory). On darwin both block calls refuse, so a
// reservation is never a plain file that holds no blocks, and the storage
// tests skip (requireWinnerHandoffBlocks). The spool's file census compiles
// and reads darwin's stat times.
package main

import (
	"errors"
	"os"
	"syscall"
)

var errWinnerHandoffBlocksUnsupported = errors.New("review storage reservation needs Linux fallocate")

// Refuses: see the file comment.
func winnerHandoffAllocateBlocks(file *os.File, offset int64, length int64) error {
	return errWinnerHandoffBlocksUnsupported
}

// Refuses: see the file comment.
func winnerHandoffReleaseBlocks(file *os.File, offset int64, length int64) error {
	return errWinnerHandoffBlocksUnsupported
}

// The file's modification time in nanoseconds.
func winnerHandoffModified(stat *syscall.Stat_t) int64 {
	return stat.Mtimespec.Nano()
}

// The file's status change time in nanoseconds.
func winnerHandoffChanged(stat *syscall.Stat_t) int64 {
	return stat.Ctimespec.Nano()
}
