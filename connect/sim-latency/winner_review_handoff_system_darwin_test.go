//go:build darwin

// See winner_review_handoff_system_linux_test.go. Darwin gives no block reservation a process can punch
// back, so both calls refuse and no reservation is ever held here.
package main

import (
	"errors"
	"syscall"
)

// A local entry's modification and change times in nanoseconds.
func winnerHandoffStatTimes(stat *syscall.Stat_t) (modified int64, changed int64) {
	return stat.Mtimespec.Nano(), stat.Ctimespec.Nano()
}

// Refuses: see the file's comment.
func winnerHandoffAllocateBlocks(fd int, offset int64, byteCount int64) error {
	return errors.ErrUnsupported
}

// Refuses: see the file's comment.
func winnerHandoffPunchBlocks(fd int, offset int64, byteCount int64) error {
	return errors.ErrUnsupported
}
