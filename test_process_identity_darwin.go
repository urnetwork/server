// Names a test process so that another can tell whether it still runs, from
// Darwin's native process table: a Mac has no /proc.
package server

import (
	"io/fs"

	"golang.org/x/sys/unix"
)

// The running boot. A Mac has one PID namespace, named here so that a holder
// recorded in a Linux container on the same Mac is never judged by this table.
func readTestProcessBoot() (bootId string, pidNamespace string) {
	boot, err := unix.Sysctl("kern.bootsessionuuid")
	if err != nil {
		return "", ""
	}
	return boot, "darwin"
}

// The state ('Z' for a zombie, 'R' for any other) and the start time
// (microseconds since 1970) of a process; fs.ErrNotExist when it has ended.
func readTestProcessStat(pid int) (byte, uint64, error) {
	const zombieState = 5 // SZOMB in sys/proc.h
	process, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(process.Proc.P_pid) != pid {
		// The table answers a missing PID with an empty entry, which is read
		// as an I/O error. Only the kernel's own word for it counts as an end.
		if unix.Kill(pid, 0) == unix.ESRCH {
			return 0, 0, fs.ErrNotExist
		}
		if err == nil {
			err = unix.EIO
		}
		return 0, 0, err
	}
	state := byte('R')
	if process.Proc.P_stat == zombieState {
		state = 'Z'
	}
	started := process.Proc.P_starttime
	return state, uint64(started.Sec)*1_000_000 + uint64(started.Usec), nil
}
