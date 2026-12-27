package mailcheck

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/monitor"
)

var (
	errSocketTaken = errors.New("another program listens on the socket in mail_auth.yml: stop that one first")
	errSocketMade  = errors.New("the socket in mail_auth.yml can't be made")
)

// Serves the monitor's daily check on settings' socket until ctx ends.
func Serve(ctx context.Context, settings *Settings) error {
	journal, err := OpenJournal(settings.StateFolder)
	if err != nil {
		return err
	}
	defer journal.Close()
	listener, err := listenPrivate(settings.Bridge.MailAuth.Socket)
	if err != nil {
		return err
	}
	return serve(ctx, settings, listener, NewChecker(settings, journal))
}

// Answers one connection at a time on listener, which it closes, while checker works. Ends once both have.
func serve(ctx context.Context, settings *Settings, listener *net.UnixListener, checker *Checker) error {
	ctx, cancel := context.WithCancel(ctx)
	worked := make(chan struct{})
	go func() {
		defer close(worked)
		checker.Run(ctx)
	}()
	// a send under way comes to its end and is written down before the journal closes
	defer func() {
		cancel()
		<-worked
	}()
	defer listener.Close()
	stop := context.AfterFunc(ctx, func() { listener.Close() })
	defer stop()
	for {
		conn, err := listener.AcceptUnix()
		if ctx.Err() != nil {
			if err == nil {
				conn.Close()
			}
			return nil
		}
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return errSocketMade
			}
			// out of files, or a peer that is gone already
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
			continue
		}
		if err := monitor.ServeMailAuth(ctx, conn, server.NowUtc(), settings.Bridge, checker); err != nil && ctx.Err() == nil {
			glog.Infof("[mailcheck]a question on the socket got no answer: it wasn't this user's monitor, it broke off, or it asked for another day\n")
		}
	}
}

// Listens on path, in a folder that is this user's alone. A socket that an earlier run left is replaced once a dial shows
// that nobody listens on it, and nothing else ever is.
func listenPrivate(path string) (*net.UnixListener, error) {
	if err := privateFolder(filepath.Dir(path)); err != nil {
		return nil, err
	}
	address := &net.UnixAddr{Name: path, Net: "unix"}
	listener, err := net.ListenUnix("unix", address)
	if errors.Is(err, syscall.EADDRINUSE) {
		info, statErr := os.Lstat(path)
		if statErr != nil || info.Mode().Type() != os.ModeSocket {
			return nil, errSocketTaken
		}
		conn, dialErr := net.DialTimeout("unix", path, time.Second)
		if dialErr == nil {
			conn.Close()
			return nil, errSocketTaken
		}
		if !errors.Is(dialErr, syscall.ECONNREFUSED) || os.Remove(path) != nil {
			return nil, errSocketTaken
		}
		listener, err = net.ListenUnix("unix", address)
	}
	if err != nil {
		return nil, errSocketMade
	}
	if os.Chmod(path, 0o600) != nil {
		listener.Close()
		return nil, errSocketMade
	}
	return listener, nil
}
