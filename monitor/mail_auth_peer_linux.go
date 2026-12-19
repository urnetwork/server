// Keep the test mailbox bridge local to its operator.
package monitor

import (
	"os"

	"golang.org/x/sys/unix"
)

// Rely on the kernel's connected peer credentials before any dispatch.
func mailAuthOperator(fd int) bool {
	peer, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
	return err == nil && peer != nil && peer.Uid == uint32(os.Geteuid())
}
