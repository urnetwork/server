//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The hosted store as PAR-3 and PAR-5 need it: a test holds the store's answer to one file's next read, as a slow
// link holds a reply that has left the store, and every other request passes. The store itself is the real one, which
// has answered in full before the hold begins.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// The front the desk's devices reach the store through. Safe for concurrent use.
type userParStore struct {
	desk *userParDesk

	stateLock sync.Mutex
	// While a file's name on the wire is being learned: the reads of its repo so far.
	learning *userParStoreName
	holds    []*userParHold
}

// A file as a read names it to the store, which never learns its path: the repo's route and the path's tokens.
type userParStoreName struct {
	route      string
	tokenPaths [][][]byte
}

// The next read of one file, answered by the store and kept from the device that asked.
type userParHold struct {
	path string
	name *userParStoreName
	// closed once the read waits
	held chan struct{}
	// closed by release
	released chan struct{}
	release  func()
}

// The store the desk writes to, which holds nothing back yet.
func newUserParStore(desk *userParDesk) *userParStore {
	return &userParStore{desk: desk}
}

// The store's handler with the holds in front of it.
func (self *userParStore) wrap(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hold := self.take(r)
		if hold == nil {
			handler.ServeHTTP(w, r)
			return
		}
		answer := httptest.NewRecorder()
		handler.ServeHTTP(answer, r)
		close(hold.held)
		select {
		case <-hold.released:
		case <-r.Context().Done():
			return
		}
		for key, values := range answer.Header() {
			w.Header()[key] = values
		}
		w.WriteHeader(answer.Code)
		w.Write(answer.Body.Bytes())
	})
}

// The hold this request meets, taken off the list, or nil.
func (self *userParStore) take(r *http.Request) *userParHold {
	if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/read") || !self.watching() {
		return nil
	}
	body, err := io.ReadAll(r.Body)
	r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(body))
	request := &protocol.EvsReadRequest{}
	if err != nil || proto.Unmarshal(body, request) != nil {
		return nil
	}
	tokenPaths := [][][]byte{}
	for _, path := range request.GetPaths() {
		for _, source := range path.GetTokenPaths() {
			if len(source.GetTokenPath()) != 0 {
				tokenPaths = append(tokenPaths, source.GetTokenPath())
			}
		}
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.learning != nil && self.learning.route == r.URL.Path {
		self.learning.tokenPaths = append(self.learning.tokenPaths, tokenPaths...)
	}
	index := slices.IndexFunc(self.holds, func(hold *userParHold) bool {
		return hold.name.route == r.URL.Path && slices.ContainsFunc(tokenPaths, hold.name.names)
	})
	if index < 0 {
		return nil
	}
	hold := self.holds[index]
	self.holds = slices.Delete(self.holds, index, index+1)
	return hold
}

// Whether any read matters now, so the others pass with their bodies unread.
func (self *userParStore) watching() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.learning != nil || len(self.holds) != 0
}

// Whether tokenPath is this file's.
func (self *userParStoreName) names(tokenPath [][]byte) bool {
	return slices.ContainsFunc(self.tokenPaths, func(held [][]byte) bool { return slices.EqualFunc(held, tokenPath, bytes.Equal) })
}

// Holds the store's answer to the next read of each path, whichever of the person's devices asks. The witness reads
// each path once first, which shows how the store is asked for it.
func (self *userParStore) hold(ctx context.Context, t testing.TB, repoId sidecar.Id, paths ...string) []*userParHold {
	t.Helper()
	holds := []*userParHold{}
	for _, path := range paths {
		name := &userParStoreName{route: "/evs/v1/repos/" + hex.EncodeToString(repoId[:]) + "/read"}
		learn := func(name *userParStoreName) {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.learning = name
		}
		learn(name)
		self.desk.read(ctx, t, repoId, path)
		learn(nil)
		if len(name.tokenPaths) == 0 {
			t.Fatalf("the store was not asked for %s", path)
		}
		hold := &userParHold{path: path, name: name, held: make(chan struct{}), released: make(chan struct{})}
		hold.release = sync.OnceFunc(func() { close(hold.released) })
		holds = append(holds, hold)
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.holds = append(self.holds, holds...)
	return holds
}

// Waits until the device's read of the file waits on its answer.
func (self *userParHold) await(ctx context.Context, t testing.TB) {
	t.Helper()
	select {
	case <-self.held:
	case <-ctx.Done():
		t.Fatalf("wait for the read of %s to reach the store: %v", self.path, ctx.Err())
	}
}
