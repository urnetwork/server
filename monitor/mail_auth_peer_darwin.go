// Keep the test mailbox bridge local to its operator.
package monitor

import (
	"os"

	"golang.org/x/sys/unix"
)

// Rely on the kernel's connected peer credentials before any dispatch.
func mailAuthOperator(fd int) bool {
	peer, err := unix.GetsockoptXucred(fd, unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	return err == nil && peer != nil && peer.Uid == uint32(os.Geteuid())
}
