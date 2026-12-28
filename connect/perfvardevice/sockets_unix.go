//go:build unix

package perfvardevice

import (
	"errors"
	"net"
	"os"

	"golang.org/x/sys/unix"
)

// Gives the process at the other end of the unix socket this one too.
func SendSocket(connection net.Conn, socket *net.TCPConn) error {
	raw, err := socket.SyscallConn()
	if err != nil {
		return err
	}
	var sendErr error
	err = raw.Control(func(fd uintptr) {
		_, _, sendErr = connection.(*net.UnixConn).WriteMsgUnix([]byte{0}, unix.UnixRights(int(fd)), nil)
	})
	return errors.Join(err, sendErr)
}

// The socket that SendSocket gives.
func ReceiveSocket(connection net.Conn) (net.Conn, error) {
	var b [1]byte
	rights := make([]byte, unix.CmsgSpace(4))
	_, rightsByteCount, _, _, err := connection.(*net.UnixConn).ReadMsgUnix(b[:], rights)
	if err != nil {
		return nil, err
	}
	messages, err := unix.ParseSocketControlMessage(rights[:rightsByteCount])
	if err != nil {
		return nil, err
	}
	if len(messages) != 1 {
		return nil, errors.New("the test's process gave no socket")
	}
	descriptors, err := unix.ParseUnixRights(&messages[0])
	if err != nil {
		return nil, err
	}
	// the connection has a descriptor of its own
	file := os.NewFile(uintptr(descriptors[0]), "dial")
	defer file.Close()
	return net.FileConn(file)
}
