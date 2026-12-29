//go:build amd64 || arm64

package perfvardevice

import (
	"fmt"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Refuses the process every socket of the network, whatever would open one: a
// carrier in any mode, a resolver, a connection to a peer. "Permission denied" is
// what such a caller reads. The unix sockets to the test's process stay. The rule
// is the system's, holds for every thread and lasts as long as the process. It
// refuses only the making of sockets: one that the test's process hands over
// (ReceiveSocket) could still be connected elsewhere, which nothing in the program does.
func refuseNetworkSockets(string) error {
	// where a call's number and the low half of its first argument are
	// (struct seccomp_data)
	const number, firstArgument = 0, 16
	filter := []unix.SockFilter{
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: number},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: unix.SYS_SOCKET, Jf: 4},
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: firstArgument},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: unix.AF_INET, Jt: 1},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: unix.AF_INET6, Jf: 1},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ERRNO | uint32(unix.EACCES)},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW},
	}
	program := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	// the first call is for the thread that makes the second
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("refuse the network's sockets: %w", err)
	}
	thread, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, unix.SECCOMP_FILTER_FLAG_TSYNC, uintptr(unsafe.Pointer(&program)))
	if errno != 0 {
		return fmt.Errorf("refuse the network's sockets: %w", errno)
	}
	if thread != 0 {
		return fmt.Errorf("refuse the network's sockets: thread %d keeps them", thread)
	}
	return nil
}
