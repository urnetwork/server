//go:build !linux

package connect

// The system's own answer is the only one here.
func readConnectH1SocketUse(fd uintptr) (use connectH1SocketUse, ok bool) {
	return use, false
}
