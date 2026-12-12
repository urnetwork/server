package pool

// URNETWORK (third_party/go-redis/URNETWORK.md): a read whose deadline passes
// before the first byte of any reply the last write owes marks every one of
// them late, and none once a byte has come; a connection that owes late
// replies takes no further write or read; and with PoolTimeoutFromContext a
// Get waits for a turn until its ctx's deadline, which counts as a pool
// timeout, while PoolTimeout still bounds a Get without one. Every socket is a
// net.Pipe inside a synctest bubble, so each deadline passes at an exact
// virtual time.

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/redis/go-redis/v9/internal/proto"
)

// A connection over a pipe whose node end reads everything written to it and
// answers with reply, if any, once it has read a command.
func urnetworkLateReplyConn(t *testing.T, reply string) *Conn {
	t.Helper()
	client, node := net.Pipe()
	t.Cleanup(func() {
		client.Close()
		node.Close()
	})
	go func() {
		buf := make([]byte, 1024)
		if _, err := node.Read(buf); err != nil {
			return
		}
		if reply != "" {
			if _, err := io.WriteString(node, reply); err != nil {
				return
			}
		}
		_, _ = io.Copy(io.Discard, node)
	}()
	return NewConn(client)
}

// Writes two commands, which owe two replies, and reads under a 100ms
// deadline.
func urnetworkLateReplyRoundTrip(t *testing.T, cn *Conn) error {
	t.Helper()
	err := cn.WithWriter(context.Background(), time.Second, func(wr *proto.Writer) error {
		if err := wr.WriteArgs([]interface{}{"get", "a"}); err != nil {
			return err
		}
		return wr.WriteArgs([]interface{}{"get", "b"})
	})
	if err != nil {
		t.Fatal(err)
	}
	cn.SetOwedReplies(2)
	return cn.WithReader(context.Background(), 100*time.Millisecond, func(rd *proto.Reader) error {
		_, err := rd.ReadReply()
		return err
	})
}

func TestUrnetworkLateRepliesAreMarkedWhenNoByteCame(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cn := urnetworkLateReplyConn(t, "")
		if err := urnetworkLateReplyRoundTrip(t, cn); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("read: %v, want the deadline", err)
		}
		if owed := cn.TakeLateReplies(); owed != 2 {
			t.Fatalf("late replies %d, want the 2 owed", owed)
		}
		if owed := cn.TakeLateReplies(); owed != 0 {
			t.Fatalf("late replies taken twice: %d", owed)
		}
	})
}

func TestUrnetworkLateRepliesAreNotMarkedOnceAByteCame(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// the first byte of a bulk reply, and no more
		cn := urnetworkLateReplyConn(t, "$")
		if err := urnetworkLateReplyRoundTrip(t, cn); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("read: %v, want the deadline", err)
		}
		if owed := cn.TakeLateReplies(); owed != 0 {
			t.Fatalf("late replies %d after a reply began, want none", owed)
		}
	})
}

func TestUrnetworkLateRepliesAreNotMarkedWithoutOwedReplies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cn := urnetworkLateReplyConn(t, "")
		if err := cn.WithReader(context.Background(), 100*time.Millisecond, func(rd *proto.Reader) error {
			_, err := rd.ReadReply()
			return err
		}); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("read: %v, want the deadline", err)
		}
		if owed := cn.TakeLateReplies(); owed != 0 {
			t.Fatalf("late replies %d with none owed", owed)
		}
	})
}

func TestUrnetworkConnOwingLateRepliesTakesNoCommand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cn := urnetworkLateReplyConn(t, "")
		if err := urnetworkLateReplyRoundTrip(t, cn); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("read: %v, want the deadline", err)
		}
		if err := cn.WithReader(context.Background(), time.Second, func(*proto.Reader) error {
			t.Fatal("a read ran on a connection that owes late replies")
			return nil
		}); !errors.Is(err, errLateRepliesOwed) {
			t.Fatalf("read: %v, want refused", err)
		}
		if err := cn.WithWriter(context.Background(), time.Second, func(*proto.Writer) error {
			t.Fatal("a write ran on a connection that owes late replies")
			return nil
		}); !errors.Is(err, errLateRepliesOwed) {
			t.Fatalf("write: %v, want refused", err)
		}
		if cn.CloseOnPutReason() == "" {
			t.Fatal("the connection would go back into the pool")
		}
	})
}

// A pool of one turn, held, whose Get waits as PoolTimeoutFromContext has it.
func urnetworkHeldPool(t *testing.T, poolTimeout time.Duration) (*ConnPool, *Conn) {
	t.Helper()
	p := NewConnPool(&Options{
		Dialer: func(context.Context) (net.Conn, error) {
			client, node := net.Pipe()
			t.Cleanup(func() { node.Close() })
			return client, nil
		},
		PoolSize:               1,
		MaxConcurrentDials:     1,
		PoolTimeout:            poolTimeout,
		DialTimeout:            time.Second,
		DialerRetries:          1,
		PoolTimeoutFromContext: true,
	})
	t.Cleanup(func() { p.Close() })
	held, err := p.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return p, held
}

// The waits with a deadline take no timer from semTimers, a process-wide
// pool: a timer made inside a synctest bubble must not leave it.
func TestUrnetworkPoolTimeoutFromContextWaitsUntilTheDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, held := urnetworkHeldPool(t, 100*time.Millisecond)
		const budget = 300 * time.Millisecond
		for wait := range 2 {
			ctx, cancel := context.WithTimeout(context.Background(), budget)
			start := time.Now()
			_, err := p.Get(ctx)
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != budget {
				t.Fatalf("wait %d: %v after %s, want the deadline at %s", wait, err, time.Since(start), budget)
			}
			if timeouts := p.Stats().Timeouts; timeouts != uint32(wait+1) {
				t.Fatalf("wait %d: timeouts %d, want each wait its deadline ended", wait, timeouts)
			}
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := p.Get(ctx); !errors.Is(err, context.Canceled) || p.Stats().Timeouts != 2 {
			t.Fatalf("canceled Get: %v, timeouts %d, want canceled and no timeout", err, p.Stats().Timeouts)
		}
		p.Remove(context.Background(), held, nil)
	})
}

// PoolTimeout still bounds a Get whose ctx has no deadline.
func TestUrnetworkPoolTimeoutFromContextKeepsPoolTimeoutWithoutADeadline(t *testing.T) {
	const poolTimeout = 50 * time.Millisecond
	p, held := urnetworkHeldPool(t, poolTimeout)
	start := time.Now()
	if _, err := p.Get(context.Background()); !errors.Is(err, ErrPoolTimeout) || time.Since(start) < poolTimeout || 2*time.Second < time.Since(start) {
		t.Fatalf("Get without a deadline: %v after %s, want the pool timeout at %s", err, time.Since(start), poolTimeout)
	}
	if timeouts := p.Stats().Timeouts; timeouts != 1 {
		t.Fatalf("timeouts %d, want 1", timeouts)
	}
	p.Remove(context.Background(), held, nil)
}

// A lazy floor dials nothing as the pool is created, and fills once a Get has
// asked the pool for a connection.
func TestUrnetworkLazyMinIdleConnsWaitForTheFirstGet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var dials atomic.Int64
		p := NewConnPool(&Options{
			Dialer: func(context.Context) (net.Conn, error) {
				dials.Add(1)
				client, node := net.Pipe()
				t.Cleanup(func() { node.Close() })
				return client, nil
			},
			PoolSize:           4,
			MaxConcurrentDials: 4,
			MinIdleConns:       2,
			PoolTimeout:        time.Second,
			DialTimeout:        time.Second,
			DialerRetries:      1,
			LazyMinIdleConns:   true,
		})
		defer p.Close()
		synctest.Wait()
		if dials.Load() != 0 || p.Len() != 0 {
			t.Fatalf("a lazy floor dialed %d connections as the pool was created", dials.Load())
		}
		cn, err := p.Get(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		p.Put(context.Background(), cn)
		synctest.Wait()
		// the floor, and the Get's own connection
		if dials.Load() != 3 || p.IdleLen() != 3 {
			t.Fatalf("after a Get: %d dials and %d idle connections, want the floor of 2 and the Get's own", dials.Load(), p.IdleLen())
		}
	})
}
