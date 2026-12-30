package pgxpool_test

// The local checkout-ping change (../URNETWORK.md), on an in-memory PostgreSQL
// peer in a Go fake clock bubble: no database and no wall-clock waits. Run with
// `go test ./pgxpool/ -run '^TestUrnetwork'` in the module directory.

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"
)

// One synthetic server: it counts dials and pings, and a hook may hold a ping.
type urnetworkPingPeer struct {
	lock    sync.Mutex
	dials   int
	pings   int
	conns   []net.Conn
	workers sync.WaitGroup
	// called for each ping before its reply; returning false drops the connection
	onPing func(ping int) bool
}

func (self *urnetworkPingPeer) dial(context.Context, string, string) (net.Conn, error) {
	client, peer := net.Pipe()
	self.lock.Lock()
	self.dials++
	self.conns = append(self.conns, client, peer)
	self.lock.Unlock()
	self.workers.Add(1)
	go func() {
		defer self.workers.Done()
		defer peer.Close()
		backend := pgproto3.NewBackend(peer, peer)
		if _, err := backend.ReceiveStartupMessage(); err != nil {
			return
		}
		backend.Send(&pgproto3.AuthenticationOk{})
		backend.Send(&pgproto3.ParameterStatus{Name: "server_version", Value: "18.0"})
		backend.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
		backend.Send(&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"})
		backend.Send(&pgproto3.BackendKeyData{ProcessID: 1, SecretKey: []byte{0, 0, 0, 1}})
		backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		if backend.Flush() != nil {
			return
		}
		for {
			message, err := backend.Receive()
			if err != nil {
				return
			}
			query, ok := message.(*pgproto3.Query)
			if !ok {
				return
			}
			if query.String == "-- ping" {
				self.lock.Lock()
				self.pings++
				ping := self.pings
				self.lock.Unlock()
				if self.onPing != nil && !self.onPing(ping) {
					return
				}
				backend.Send(&pgproto3.EmptyQueryResponse{})
			} else {
				backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
			}
			backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
			if backend.Flush() != nil {
				return
			}
		}
	}()
	return client, nil
}

func (self *urnetworkPingPeer) counts() (int, int) {
	self.lock.Lock()
	defer self.lock.Unlock()
	return self.dials, self.pings
}

// A one-connection pool on the peer that pings a checkout when shouldPing says so.
func urnetworkPingPool(t *testing.T, peer *urnetworkPingPeer, pingTimeout time.Duration, shouldPing func() bool) *pgxpool.Pool {
	t.Helper()
	config, err := pgxpool.ParseConfig("host=synthetic-pg.example user=synthetic dbname=synthetic sslmode=disable connect_timeout=5")
	if err != nil {
		t.Fatal(err)
	}
	config.MinConns, config.MaxConns = 0, 1
	config.HealthCheckPeriod = time.Hour
	config.PingTimeout = pingTimeout
	config.ConnConfig.DialFunc = peer.dial
	config.ConnConfig.LookupFunc = func(context.Context, string) ([]string, error) {
		return []string{"192.0.2.1"}, nil
	}
	config.ShouldPing = func(context.Context, pgxpool.ShouldPingParams) bool { return shouldPing() }
	pool, err := pgxpool.NewWithConfig(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		peer.lock.Lock()
		conns := peer.conns
		peer.lock.Unlock()
		for _, conn := range conns {
			_ = conn.Close()
		}
		pool.Close()
		peer.workers.Wait()
	})
	return pool
}

// With a PingTimeout, a caller that stops while its checkout ping is held
// returns at once; the ping finishes on its own and the same connection goes
// back to the pool.
func TestUrnetworkCheckoutPingOutlivesCallerStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		held, reply := make(chan struct{}), make(chan struct{})
		var replyOnce sync.Once
		release := func() { replyOnce.Do(func() { close(reply) }) }
		peer := &urnetworkPingPeer{onPing: func(ping int) bool {
			if ping == 1 {
				close(held)
				<-reply
			}
			return true
		}}
		var ping atomic.Bool
		pool := urnetworkPingPool(t, peer, 5*time.Second, ping.Load)
		// after the pool's cleanup is registered, so it runs first and frees a
		// held ping before the pool waits for the peer
		t.Cleanup(release)
		conn, err := pool.Acquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		first := conn.Conn().PgConn()
		conn.Release()

		ping.Store(true)
		caller, stop := context.WithCancel(t.Context())
		defer stop()
		result := make(chan error, 1)
		go func() {
			conn, err := pool.Acquire(caller)
			if conn != nil {
				conn.Release()
			}
			result <- err
		}()
		<-held
		stop()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatal("the stopped caller did not return with its own stop", err)
		}
		if first.IsClosed() {
			t.Fatal("the caller's stop broke the connection in the middle of its ping")
		}
		release()
		synctest.Wait()
		ping.Store(false)
		conn, err = pool.Acquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		same := conn.Conn().PgConn() == first
		conn.Release()
		if dials, pings := peer.counts(); !same || dials != 1 || pings != 1 {
			t.Fatal("the healthy connection was replaced", same, dials, pings)
		}
	})
}

// A caller already stopped when its checkout decides to ping sends no ping and
// leaves the connection in the pool.
func TestUrnetworkCheckoutPingSkippedForStoppedCaller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		peer := &urnetworkPingPeer{}
		caller, stop := context.WithCancel(t.Context())
		defer stop()
		var stopAtCheck atomic.Bool
		pool := urnetworkPingPool(t, peer, 5*time.Second, func() bool {
			if !stopAtCheck.Load() {
				return false
			}
			stop()
			return true
		})
		conn, err := pool.Acquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		first := conn.Conn().PgConn()
		conn.Release()

		stopAtCheck.Store(true)
		conn, err = pool.Acquire(caller)
		if conn != nil {
			conn.Release()
		}
		stopAtCheck.Store(false)
		if !errors.Is(err, context.Canceled) {
			t.Fatal("the stopped caller did not return with its own stop", err)
		}
		synctest.Wait()
		conn, err = pool.Acquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		same := conn.Conn().PgConn() == first
		conn.Release()
		if dials, pings := peer.counts(); !same || first.IsClosed() || dials != 1 || pings != 0 {
			t.Fatal("a caller stopped before its ping cost the healthy connection", same, first.IsClosed(), dials, pings)
		}
	})
}

// Without a PingTimeout the ping keeps upstream's behavior: it runs on the
// caller's context, so the caller's stop ends it and the connection with it.
func TestUrnetworkCheckoutPingWithoutTimeoutFollowsCaller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		held, reply := make(chan struct{}), make(chan struct{})
		var replyOnce sync.Once
		release := func() { replyOnce.Do(func() { close(reply) }) }
		peer := &urnetworkPingPeer{onPing: func(ping int) bool {
			if ping == 1 {
				close(held)
				<-reply
			}
			return true
		}}
		var ping atomic.Bool
		pool := urnetworkPingPool(t, peer, 0, ping.Load)
		// after the pool's cleanup is registered, so it runs first and frees a
		// held ping before the pool waits for the peer
		t.Cleanup(release)
		conn, err := pool.Acquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		first := conn.Conn().PgConn()
		conn.Release()

		ping.Store(true)
		caller, stop := context.WithCancel(t.Context())
		defer stop()
		result := make(chan error, 1)
		go func() {
			conn, err := pool.Acquire(caller)
			if conn != nil {
				conn.Release()
			}
			result <- err
		}()
		<-held
		stop()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatal("the stopped caller did not return with its own stop", err)
		}
		if !first.IsClosed() {
			t.Fatal("an unbounded ping outlived its caller")
		}
		release()
		synctest.Wait()
	})
}
