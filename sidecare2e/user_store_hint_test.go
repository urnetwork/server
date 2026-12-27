//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// STORE-1's bound on the hint: when evs answered each push, and when an app heard of it.

package sidecare2e

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// When evs answered each push of one repo and when an app's listener heard of it: what STORE-1's bound on the hint is held
// to over every push, not one alone. It is the listener.
type userStoreHintLog struct {
	path string

	stateLock sync.Mutex
	// in the order evs answered
	pushes  []*userStoreHintPush
	notices []*userStoreHintNotice
	// raised at each notice
	heard chan struct{}
}

// A push evs took, by the ref it moved and the version it made of it.
type userStoreHintPush struct {
	refId   string
	version int64
	at      time.Time
}

// What the app was told: the ref stands at version, with gap where which pushes came between is not known.
type userStoreHintNotice struct {
	refId   string
	version int64
	gap     bool
	at      time.Time
}

// The log of repoId's pushes, which origin fills from now on.
func newUserStoreHintLog(origin *userStoreEvsOrigin, repoId sidecar.Id) *userStoreHintLog {
	log := &userStoreHintLog{path: userStorePushPath(repoId), heard: make(chan struct{}, 1)}
	origin.hints.Store(log)
	return log
}

// Forwards one push and keeps the moment evs took it. A repeat of a push already answered keeps the first moment.
func (self *userStoreHintLog) serve(next http.Handler, writer http.ResponseWriter, request *http.Request) {
	body, err := io.ReadAll(request.Body)
	if err != nil {
		http.Error(writer, "the push did not arrive whole", http.StatusBadGateway)
		return
	}
	request.Body = io.NopCloser(bytes.NewReader(body))
	recorder := httptest.NewRecorder()
	next.ServeHTTP(recorder, request)
	at := time.Now()
	reply := &protocol.EvsPushReply{}
	if refId := userStorePushRefOf(body); recorder.Code == http.StatusOK && refId != "" &&
		proto.Unmarshal(recorder.Body.Bytes(), reply) == nil && 0 < reply.GetVersion() {
		self.stateLock.Lock()
		if !slices.ContainsFunc(self.pushes, func(push *userStoreHintPush) bool {
			return push.refId == refId && push.version == int64(reply.GetVersion())
		}) {
			self.pushes = append(self.pushes, &userStoreHintPush{refId: refId, version: int64(reply.GetVersion()), at: at})
		}
		self.stateLock.Unlock()
	}
	for name, values := range recorder.Header() {
		writer.Header()[name] = values
	}
	writer.WriteHeader(recorder.Code)
	writer.Write(recorder.Body.Bytes())
}

// The ref a push's signed statement moves, empty for a body that is no push.
func userStorePushRefOf(body []byte) string {
	request := &protocol.EvsPushRequest{}
	if proto.Unmarshal(body, request) != nil {
		return ""
	}
	statement, err := sidecar.ParseEvsStatementFormat2(request.GetStatement())
	if err != nil {
		if statement, err = sidecar.ParseEvsStatement(request.GetStatement()); err != nil {
			return ""
		}
	}
	refId, err := sidecar.IdFromBytes(statement.Push.GetRefId())
	if err != nil {
		return ""
	}
	return refId.String()
}

// See sdk.SidecarRepoChangeListener.
func (self *userStoreHintLog) RepoChanged(change *sdk.SidecarRepoChange) {
	at := time.Now()
	if change.RefId == nil {
		return
	}
	self.stateLock.Lock()
	self.notices = append(self.notices, &userStoreHintNotice{refId: change.RefId.String(), version: change.Version, gap: change.Gap, at: at})
	self.stateLock.Unlock()
	select {
	case self.heard <- struct{}{}:
	default:
	}
}

// How long after each push evs took the app first knew its ref stood at that version or a later one, how many it does
// not know of, and how many notices were gaps.
func (self *userStoreHintLog) latencies() (latencies []time.Duration, missing int, gaps int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, push := range self.pushes {
		index := slices.IndexFunc(self.notices, func(notice *userStoreHintNotice) bool {
			return notice.refId == push.refId && push.version <= notice.version
		})
		if index < 0 {
			missing += 1
			continue
		}
		latencies = append(latencies, self.notices[index].at.Sub(push.at))
	}
	for _, notice := range self.notices {
		if notice.gap {
			gaps += 1
		}
	}
	slices.Sort(latencies)
	return latencies, missing, gaps
}

// Holds the pushes so far, least of them at least, to limit at their 99th percentile.
func (self *userStoreHintLog) check(ctx context.Context, t testing.TB, least int, limit time.Duration) {
	t.Helper()
	// one still on its way has until the limit, and a little for this process
	waitCtx, cancel := context.WithTimeout(ctx, limit+time.Second)
	defer cancel()
	latencies, missing, gaps := self.latencies()
	for missing != 0 && waitCtx.Err() == nil {
		select {
		case <-self.heard:
		case <-waitCtx.Done():
		}
		latencies, missing, gaps = self.latencies()
	}
	if missing != 0 || len(latencies) < least {
		t.Errorf("the app heard of %d pushes and not of %d, with %d gaps, want %d or more and none missing", len(latencies), missing, gaps, least)
		return
	}
	at := latencies[(len(latencies)*99+99)/100-1]
	t.Logf("the app heard of %d pushes, with %d gaps, half of them within %v and the 99th percentile within %v",
		len(latencies), gaps, latencies[len(latencies)/2], at)
	if limit < at {
		t.Errorf("the 99th percentile of %d pushes reached the app after %v, want %v at most: %v", len(latencies), at, limit, latencies)
	}
}
