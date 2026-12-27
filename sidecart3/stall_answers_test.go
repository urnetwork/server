package sidecart3

// The barrier driver takes no baton from an actor that waits for an answer from Postgres or Redis, as it takes none from
// one that waits for MinIO's (sidecartest's barrier_stall.go): it knows the wait by the client's function on the waiting
// goroutine's stack. sidecartest imports neither client, so the names it knows are held here, on the versions server
// runs: a client that renames its function fails this rather than letting a loaded store fail a schedule. T2 and T3
// alike: the stores here are listeners that never answer.

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/sidecar/sidecartest"
)

// A store that takes connections and never answers. closeStore drops them all, which ends every request.
func newSilentStore(t *testing.T) (address string, closeStore func()) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	accepted := make(chan struct{})
	conns := []net.Conn{}
	go func() {
		defer close(accepted)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			conns = append(conns, conn)
		}
	}()
	closeStore = sync.OnceFunc(func() {
		listener.Close()
		<-accepted
		for _, conn := range conns {
			conn.Close()
		}
	})
	t.Cleanup(closeStore)
	return listener.Addr().String(), closeStore
}

// An actor that waits on a goroutine it did not start, as a T3 row's client waits on the exchange, while that one waits
// for the store: the actor keeps the baton, and the wait behind it fails at its own bound and names the answer.
func TestAnActorWaitingOnAStoresAnswerKeepsTheBaton(t *testing.T) {
	for _, store := range []struct {
		name string
		ask  func(ctx context.Context, address string) error
	}{
		{name: "Postgres", ask: func(ctx context.Context, address string) error {
			conn, err := pgconn.Connect(ctx, fmt.Sprintf("postgres://stall:stall@%s/stall?sslmode=disable", address))
			if err == nil {
				conn.Close(ctx)
			}
			return err
		}},
		{name: "Redis", ask: func(ctx context.Context, address string) error {
			// its own dialer, to this test's listener alone: every Redis client names one, so that none dials past the guard
			client := redis.NewClient(&redis.Options{Addr: address, MaxRetries: -1, ReadTimeout: -1,
				Dialer: (&net.Dialer{Timeout: time.Hour}).DialContext})
			defer client.Close()
			return client.Get(ctx, "stall").Err()
		}},
	} {
		func() {
			settings := sidecartest.DefaultBarrierDriverSettings()
			settings.StallTimeout = 20 * time.Millisecond
			settings.StallSampleInterval = 20 * time.Millisecond
			settings.AwaitTimeout = sidecartest.Scaled(1 * time.Second)
			driver := sidecartest.NewBarrierDriver(settings)
			defer driver.Close()
			actors := sidecartest.NewActorTable(sidecartest.NewFakeClock(sidecartest.DefaultClockStart()), driver)

			address, closeStore := newSilentStore(t)
			answered := make(chan error, 1)
			go func() {
				answered <- store.ask(t.Context(), address)
			}()
			client := driver.Start(actors.Actor(t.Context(), "client"), func() error {
				return <-answered
			})
			err := driver.Settle(t.Context())
			if err == nil || !strings.Contains(err.Error(), "with client holding the baton") || !strings.Contains(err.Error(), "waits for an answer from "+store.name) {
				t.Errorf("%s: %v", store.name, err)
			}
			for _, event := range driver.Trace() {
				if event.Kind == sidecartest.BarrierStalled {
					t.Errorf("%s: %s lost the baton while the store was at work", store.name, event.Actor)
				}
			}
			closeStore()
			select {
			case <-client.Ended():
			case <-time.After(sidecartest.Scaled(10 * time.Second)):
				t.Fatalf("%s: the client did not end with its store", store.name)
			}
			if client.Err() == nil {
				t.Errorf("%s: the silent store answered", store.name)
			}
		}()
	}
}
