// Tells on macOS, which has no /proc, whether a lease holder's process still
// runs. Without it a test process that go test's time limit or a signal ended
// kept its Redis database for the rest of the lease, up to 15 minutes, and a
// few of them left the other test processes none to lease.
package server

import (
	"fmt"
	"io/fs"

	"golang.org/x/sys/unix"
)

// The running boot, "" where the kernel does not name it, and the one PID
// namespace that macOS has.
func testProcessBoot() (bootId string, pidNamespace string) {
	bootId, _ = unix.Sysctl("kern.bootsessionuuid")
	return bootId, "darwin"
}

// The state ('Z' for a zombie, else 'R') and the start time (microseconds since
// the epoch) of a process, from the kernel's process table.
func readTestProcessStat(pid int) (byte, uint64, error) {
	// SZOMB of sys/proc.h
	const zombieState = 5
	processes, err := unix.SysctlKinfoProcSlice("kern.proc.pid", pid)
	if err != nil {
		return 0, 0, err
	}
	if len(processes) == 0 {
		return 0, 0, fmt.Errorf("process %d: %w", pid, fs.ErrNotExist)
	}
	process := processes[0].Proc
	state := byte('R')
	if process.P_stat == zombieState {
		state = 'Z'
	}
	return state, uint64(process.P_starttime.Sec)*1_000_000 + uint64(process.P_starttime.Usec), nil
}
