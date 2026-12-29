package connect

import (
	"unsafe"

	"golang.org/x/sys/unix"
)

// False when the system doesn't tell.
func readConnectH1SocketUse(fd uintptr) (use connectH1SocketUse, ok bool) {
	unsentByteCount, err := unix.IoctlGetInt(int(fd), unix.SIOCOUTQNSD)
	if err != nil {
		return use, false
	}
	var fields [unix.SK_MEMINFO_VARS]uint32
	size := uint32(unsafe.Sizeof(fields))
	if _, _, errno := unix.Syscall6(
		unix.SYS_GETSOCKOPT,
		fd,
		unix.SOL_SOCKET,
		unix.SO_MEMINFO,
		uintptr(unsafe.Pointer(&fields)),
		uintptr(unsafe.Pointer(&size)),
		0,
	); errno != 0 || size < uint32(unsafe.Sizeof(fields[0]))*(unix.SK_MEMINFO_WMEM_QUEUED+1) {
		return use, false
	}
	return connectH1SocketUse{
		unsent:     ByteCount(unsentByteCount),
		queued:     ByteCount(fields[unix.SK_MEMINFO_WMEM_QUEUED]),
		sendBuffer: ByteCount(fields[unix.SK_MEMINFO_SNDBUF]),
	}, true
}
