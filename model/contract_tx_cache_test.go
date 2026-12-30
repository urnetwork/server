package model

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// The value is read once a refresh interval, by one caller while the others keep the
// one before; a failed read raises in that caller and keeps the value.
func TestContractTxCacheReadsOnceAnInterval(t *testing.T) {
	clock := time.Unix(1_800_000_000, 0)
	reads := 0
	var during func()
	cache := newContractTxCache(&contractTxCacheSettings{RefreshInterval: 30 * time.Second}, func(context.Context, server.PgCanQuery) int {
		reads++
		if during != nil {
			during()
		}
		return reads
	})
	cache.now = func() time.Time { return clock }
	want := func(value int, readCount int) {
		t.Helper()
		if got := cache.get(t.Context(), nil); got != value || reads != readCount {
			t.Fatalf("%d after %d reads, want %d after %d", got, reads, value, readCount)
		}
	}
	want(1, 1)
	clock = clock.Add(30*time.Second - 1)
	want(1, 1)
	clock = clock.Add(1)
	// a caller that comes while another reads
	during = func() {
		during = nil
		want(1, 2)
	}
	want(2, 2)
	want(2, 2)

	clock = clock.Add(30 * time.Second)
	during = func() { panic(errors.New("the database is away")) }
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("a failed read raised nothing")
			}
		}()
		cache.get(t.Context(), nil)
	}()
	during = nil
	want(2, 3)
	clock = clock.Add(30 * time.Second)
	want(4, 4)
	cache.forget()
	want(5, 5)
}
