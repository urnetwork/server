//go:build linux

// What the review handoff's storage and spool take from the system: a stat's times, whose fields' names
// differ by system, and real block reservations, which only Linux gives. The darwin file holds the same
// three, so the package's tests compile on both.
package main

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// A local entry's modification and change times in nanoseconds.
func winnerHandoffStatTimes(stat *syscall.Stat_t) (modified int64, changed int64) {
	return stat.Mtim.Nano(), stat.Ctim.Nano()
}

// Allocates real blocks for byteCount bytes of fd's file at offset.
func winnerHandoffAllocateBlocks(fd int, offset int64, byteCount int64) error {
	return unix.Fallocate(fd, 0, offset, byteCount)
}

// Frees the blocks of byteCount bytes of fd's file at offset; its size stays.
func winnerHandoffPunchBlocks(fd int, offset int64, byteCount int64) error {
	return unix.Fallocate(fd, unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, offset, byteCount)
}
