package pool

import (
	"os"
)

// URNETWORK (third_party/go-redis/URNETWORK.md): the error of a command whose
// write deadline had already passed when its connection came to write it.
// Conn.WithWriter returns it without writing a byte, so the connection's
// request and reply streams are exactly as the previous command left them,
// and the client keeps the connection (isBadConn). Before, the write met the
// passed deadline, failed as an i/o timeout with nothing sent, and the client
// closed a healthy connection: in a process that stalled (a garbage
// collection's mark assists), each such close made the next caller dial and
// handshake again.
//
// It is a timeout to every caller: a net.Error whose Timeout is true, and
// errors.Is(err, os.ErrDeadlineExceeded) holds, as for the write it replaces.
var ErrDeadlineBeforeWrite error = deadlineBeforeWriteError{}

type deadlineBeforeWriteError struct{}

func (deadlineBeforeWriteError) Error() string {
	return "redis: i/o timeout: the command's deadline passed before it was written"
}

func (deadlineBeforeWriteError) Timeout() bool { return true }

func (deadlineBeforeWriteError) Temporary() bool { return true }

func (deadlineBeforeWriteError) Is(target error) bool {
	return target == os.ErrDeadlineExceeded
}
