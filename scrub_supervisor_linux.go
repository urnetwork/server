//go:build linux

package server

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// The image this process runs, by its inode, for the scrubbing parent's
// child: a path, os.Executable's among them, can name another file by the
// time the child starts, as when a supervisor ran this process from an inode
// it verified (/proc/self/fd/3, competition_preparation_adapter.go).
func scrubChildExecutable() (string, error) {
	return "/proc/self/exe", nil
}

// Whether this process's parent runs the image this process runs, by the
// device and inode behind /proc/<ppid>/exe and /proc/self/exe. Not known when
// either cannot be read.
func scrubParentRunsThisImage() (runsThisImage bool, known bool) {
	var self, parent unix.Stat_t
	if err := unix.Stat("/proc/self/exe", &self); err != nil {
		return false, false
	}
	if err := unix.Stat(fmt.Sprintf("/proc/%d/exe", os.Getppid()), &parent); err != nil {
		return false, false
	}
	return self.Dev == parent.Dev && self.Ino == parent.Ino, true
}
