//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The person's store as DUE-9's jobs meet it: a repo's reads stay open, as a
// slow store's do, until the case lets them go or the reader gives up.
package sidecare2e

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
)

// The reads that stay open, by the repo they are of.
type due6Hold struct {
	// How long a case waits for a read to reach the store or to be given up.
	wait      time.Duration
	stateLock sync.Mutex
	repoReads map[string]*due6HeldRead
}

// The reads of one repo.
type due6HeldRead struct {
	wait        time.Duration
	askedOnce   sync.Once
	asked       chan struct{}
	releaseOnce sync.Once
	released    chan struct{}
	droppedOnce sync.Once
	dropped     chan struct{}
}

// Holds every request for repoId from now on.
func (self *due6Hold) repo(repoId sidecar.Id) *due6HeldRead {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	read := &due6HeldRead{wait: self.wait, asked: make(chan struct{}), released: make(chan struct{}), dropped: make(chan struct{})}
	// a repo's path names it by its hex alone
	self.repoReads["/evs/v1/repos/"+strings.ReplaceAll(repoId.String(), "-", "")+"/"] = read
	return read
}

// Serves next behind the held repos.
func (self *due6Hold) through(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if read := self.of(r.URL.Path); read != nil {
			read.askedOnce.Do(func() { close(read.asked) })
			select {
			case <-read.released:
			case <-r.Context().Done():
				read.droppedOnce.Do(func() { close(read.dropped) })
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// The held read that path is part of, nil for one that goes through.
func (self *due6Hold) of(path string) *due6HeldRead {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for prefix, read := range self.repoReads {
		if strings.HasPrefix(path, prefix) {
			return read
		}
	}
	return nil
}

// Lets every held read go, so the world can close.
func (self *due6Hold) releaseAll() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, read := range self.repoReads {
		read.release()
	}
}

func (self *due6HeldRead) release() { self.releaseOnce.Do(func() { close(self.released) }) }

// Waits until a read of the repo is open at the store.
func (self *due6HeldRead) awaitAsked(ctx context.Context, t testing.TB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, self.wait)
	defer cancel()
	select {
	case <-self.asked:
	case <-ctx.Done():
		t.Fatalf("no read reached the store: %v", ctx.Err())
	}
}

// Waits until the reader gave its read up.
func (self *due6HeldRead) awaitDropped(ctx context.Context, t testing.TB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, self.wait)
	defer cancel()
	select {
	case <-self.dropped:
	case <-ctx.Done():
		t.Fatalf("the read outlived the run: %v", ctx.Err())
	}
}
