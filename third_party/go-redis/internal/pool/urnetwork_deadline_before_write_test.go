package pool

// URNETWORK (third_party/go-redis/URNETWORK.md): a command whose write deadline
// has already passed when WithWriter comes to write it is not written, and its
// error is ErrDeadlineBeforeWrite, a timeout. The connection's request stream
// is untouched, so the next command on it is the first thing its peer reads.
// Over a real loopback TCP socket; no Redis server.

import (
	"bufio"
	"context"
	"errors"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9/internal/proto"
)

func TestUrnetworkWithWriterSendsNothingPastItsDeadline(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			accepted <- conn
		}
		close(accepted)
	}()
	client, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server, ok := <-accepted
	if !ok {
		t.Fatal("no connection accepted")
	}
	defer server.Close()

	cn := NewConn(client)
	write := func(key string) func(wr *proto.Writer) error {
		return func(wr *proto.Writer) error {
			return wr.WriteArgs([]interface{}{"get", key})
		}
	}

	// the caller's deadline passed while the command waited to be written
	passed, cancel := context.WithDeadline(context.Background(), time.Unix(1, 0))
	defer cancel()
	err = cn.WithWriter(passed, time.Second, write("stale"))
	if !errors.Is(err, ErrDeadlineBeforeWrite) {
		t.Fatalf("a write past its deadline returned %v, want ErrDeadlineBeforeWrite", err)
	}
	// still a timeout to every caller, like the write it replaces
	var netErr net.Error
	if !errors.Is(err, os.ErrDeadlineExceeded) || !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Fatalf("ErrDeadlineBeforeWrite is not a timeout: %v", err)
	}

	if err := cn.WithWriter(context.Background(), time.Second, write("fresh")); err != nil {
		t.Fatal(err)
	}
	if err := server.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(server)
	lines := []string{}
	for range 5 {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, strings.TrimRight(line, "\r\n"))
	}
	if got := strings.Join(lines, " "); got != "*2 $3 get $5 fresh" {
		t.Fatalf("the peer read %q first, want only the command written before its deadline", got)
	}
}
