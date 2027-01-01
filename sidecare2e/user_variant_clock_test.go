//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_native_s5

package sidecare2e

import (
	"context"
	"os/exec"
	"runtime"
	"testing"
	"time"
	"unsafe"

	"github.com/urnetwork/sidecar"
	"golang.org/x/sys/unix"
)

// Starts command in a process the kernel answers EPERM for adjtimex and clock_adjtime, as systemd's ProtectClock has it.
// Its children keep the filter.
func startUserVariantClockGuarded(command *exec.Cmd) error {
	started := make(chan error, 1)
	go func() {
		// the filter is this thread's for good, so the thread ends with the goroutine that never unlocks it
		runtime.LockOSThread()
		started <- func() error {
			if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
				return err
			}
			filter := []unix.SockFilter{
				// the call's number, the first word the kernel gives
				{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS},
				{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: unix.SYS_ADJTIMEX, Jt: 2},
				{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: unix.SYS_CLOCK_ADJTIME, Jt: 1},
				{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW},
				{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)},
			}
			program := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
			if _, _, errno := unix.Syscall(unix.SYS_PRCTL, unix.PR_SET_SECCOMP, unix.SECCOMP_MODE_FILTER, uintptr(unsafe.Pointer(&program))); errno != 0 {
				return errno
			}
			return command.Start()
		}()
	}()
	return <-started
}

// The machine's clock as a ClockGuarded device's daemon judges it, by the same step check and the shipped settings: the
// wall clock against the one that runs through sleep. The machine that runs the containers sets their wall clock twice a
// minute, and when it is busy that moves it by tens of milliseconds. Past 50 the store such a device holds deletes
// nothing for an hour (§11.13.1's work row).
type userVariantClockWatch struct {
	check *sidecar.StorageClockCheck
}

// This OS's clocks without the kernel's word on their synchronization, which a guarded daemon may not ask for.
type userVariantGuardedClock struct {
	sidecar.StorageOsClock
}

// See sidecar.StorageOsClock.
func (self userVariantGuardedClock) Read() sidecar.StorageOsClockReading {
	reading := self.StorageOsClock.Read()
	reading.SyncKnown = false
	return reading
}

// Watches the clock from now to the test's end, and says at a failed one's whether it stepped. Begun just before a daemon
// starts, it sees each step the daemon does.
func watchUserVariantClock(t testing.TB) *userVariantClockWatch {
	t.Helper()
	return watchUserVariantOsClock(t, sidecar.NewStorageOsClock())
}

// The same watch of another clock, for a test of what follows a step.
func watchUserVariantOsClock(t testing.TB, osClock sidecar.StorageOsClock) *userVariantClockWatch {
	t.Helper()
	began := time.Now()
	// the test's own context ends before its cleanups run
	check := sidecar.NewStorageClockCheck(context.WithoutCancel(t.Context()), nil, userVariantGuardedClock{osClock}, nil)
	watch := &userVariantClockWatch{check: check}
	t.Cleanup(func() {
		defer check.Close()
		if t.Failed() {
			step, stepped := watch.stepped()
			t.Logf("the machine's clock stepped since %s, as a guarded daemon started: %t (%s)", began.Format("15:04:05.000"), stepped, step)
		}
	})
	return watch
}

// Whether the clock stepped since the watch began, so that a daemon started then deletes nothing now, and the newest
// step's size.
func (self *userVariantClockWatch) stepped() (time.Duration, bool) {
	deletion := self.check.DeletionCheck()
	if deletion.Sure() {
		return 0, false
	}
	// unknown until the watch has read the clock twice
	return deletion.Offset()
}

// Waits until a daemon's check has read the clock once more, as this one has by then, or until a step shows. Returns at
// once while this one is unsure, as it is until its own second reading.
func (self *userVariantClockWatch) awaitReading(ctx context.Context) {
	readCtx, cancel := context.WithTimeout(ctx, 2*sidecar.DefaultStorageClockSettings().SampleInterval)
	defer cancel()
	select {
	case <-self.check.DeletionCheck().UnsureChannel():
	case <-readCtx.Done():
	}
}
