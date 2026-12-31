// A small value the closes of contracts need from the database, read on a
// close's own transaction and then kept for a while by the process: thousands
// of closes a minute must not each read it, and none may take a second
// connection for it while it holds its own.
package model

import (
	"context"
	"sync"
	"time"

	"github.com/urnetwork/server"
)

type contractTxCacheSettings struct {
	// How long a process uses a value it read, and so how long the slowest
	// process takes to follow a change.
	RefreshInterval time.Duration
}

func defaultContractTxCacheSettings() *contractTxCacheSettings {
	return &contractTxCacheSettings{
		RefreshInterval: 30 * time.Second,
	}
}

// Safe for concurrent use. A value it returns is shared: callers never change
// it.
type contractTxCache[T any] struct {
	settings *contractTxCacheSettings
	read     func(ctx context.Context, query server.PgCanQuery) T
	now      func() time.Time

	stateLock sync.Mutex
	value     T
	// when the value was read, or a read of it began; zero before the first
	readTime time.Time
}

func newContractTxCache[T any](settings *contractTxCacheSettings, read func(ctx context.Context, query server.PgCanQuery) T) *contractTxCache[T] {
	return &contractTxCache[T]{settings: settings, read: read, now: time.Now}
}

// The value, read again on query when RefreshInterval has passed since the last read.
// One caller then reads and the others go on with the value before it. A read
// that fails raises in its caller alone, and is due again after an interval.
func (self *contractTxCache[T]) get(ctx context.Context, query server.PgCanQuery) T {
	now := self.now()
	value, due := func() (T, bool) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if !self.readTime.IsZero() && now.Sub(self.readTime) < self.settings.RefreshInterval {
			return self.value, false
		}
		if !self.readTime.IsZero() {
			// the others keep the value while this caller reads
			self.readTime = now
		}
		return self.value, true
	}()
	if !due {
		return value
	}
	value = self.read(ctx, query)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.value, self.readTime = value, now
	return value
}

// Forgets the value, for a test that changes the database.
func (self *contractTxCache[T]) forget() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	var none T
	self.value, self.readTime = none, time.Time{}
}
