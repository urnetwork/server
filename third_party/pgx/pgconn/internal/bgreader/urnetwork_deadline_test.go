package bgreader_test

// urnetwork: a deadline that ends a background read is not kept for a later
// Read (../../../URNETWORK.md, "The background reader at a deadline"), on an
// in-memory socket in a fake clock bubble.

import (
	"errors"
	"net"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/pgconn/internal/bgreader"
)

// A background read is still open when a deadline ends it. A Read under the
// deadline fails with it; once it is cleared, a Read takes the next bytes,
// also where none was made under the deadline to take a kept error away.
func TestUrnetworkBackgroundDeadlineIsNotKept(t *testing.T) {
	for _, readUnder := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			client, peer := net.Pipe()
			defer client.Close()
			defer peer.Close()
			reader := bgreader.New(client)
			reader.Start()
			synctest.Wait()
			reader.Stop()

			if err := client.SetDeadline(time.Now()); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if status := reader.Status(); status != bgreader.StatusStopped {
				t.Fatalf("the deadline left the background reader in status %d", status)
			}
			buffer := make([]byte, 8)
			if readUnder {
				if n, err := reader.Read(buffer); n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatalf("a read under the deadline = %d, %v", n, err)
				}
			}

			if err := client.SetDeadline(time.Time{}); err != nil {
				t.Fatal(err)
			}
			go peer.Write([]byte("reply"))
			if n, err := reader.Read(buffer); err != nil || string(buffer[:n]) != "reply" {
				t.Fatalf("a read after the deadline was cleared, with one under it %t = %q, %v", readUnder, buffer[:n], err)
			}
		})
	}
}

// A Read already waiting on the background reader ends with the deadline too.
func TestUrnetworkBackgroundDeadlineEndsAWaitingRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, peer := net.Pipe()
		defer client.Close()
		defer peer.Close()
		reader := bgreader.New(client)
		reader.Start()
		synctest.Wait()
		result := make(chan error, 1)
		go func() {
			_, err := reader.Read(make([]byte, 8))
			result <- err
		}()
		synctest.Wait()
		if err := client.SetDeadline(time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := <-result; !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("a waiting read ended with %v, not the deadline", err)
		}
	})
}
