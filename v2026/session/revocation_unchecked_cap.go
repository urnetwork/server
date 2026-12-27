// The cap on decision 3 (revocation_check.go): how long a process keeps
// accepting a credential whose revocation checks Redis leaves unanswered.
//
// Decision 3 accepts a credential whose revocation check Redis does not answer
// within its check budget, and a lease recheck that goes unanswered holds the
// transport. Without a cap, a credential revoked while one host's Redis client
// does not answer (a broken pool, a partitioned master) keeps working on that
// host for as long as the failure lasts, up to its own horizon: one request or
// admission per check, and a transport held indefinitely.
//
// The cap: a credential's run of unanswered checks in this process starts at
// its first unanswered check after its last answered one. Once the run is
// RevocationUncheckedCap old, a check Redis leaves unanswered no longer
// accepts the credential: it answers ErrRevocationCheckStale, joined with
// ErrAuthUnavailable, so callers answer 503 (retryable), never a credential
// rejection; and a lease recheck that gets it closes the transport with
// AuthorizationUnavailableCloseCode (4002), so its client reconnects, to a
// host whose Redis may answer. Any answered check of the credential ends the
// run. A gap of RevocationUncheckedCap or more between two unanswered checks
// starts a new run, since nothing was accepted in the gap.
//
// The cost: while one Redis master does not answer for longer than the cap,
// the credentials whose revocation keys it holds, about one in 48 per master,
// get 503 at the api and at connect admission, and their admitted transports
// close and cannot be readmitted, until it answers again. A host holding 16
// or 32 of the masters takes a third or two thirds of the credentials with it.
//
// Only a revocation check Redis leaves unanswered counts. A lease recheck that
// gets no answer for another reason, such as an unavailable SQL state query,
// still holds its transport (owner decision 2026-10-11).
//
// Safe for concurrent use.
package session

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026"
)

// How long a run of unanswered revocation checks of one credential is
// accepted in a process before its checks answer 503. In the week to
// 2026-12-15 no admitted transport went more than ten minutes without a
// verified recheck: the longest, in the 2026-12-13 Redis pool regression, were
// in the five-to-ten minute bucket (urnetwork_session_lease_unverified_seconds),
// and on 2026-12-15 none went more than five. Fifteen minutes is above all of
// them, and bounds how long a credential revoked during a failure keeps
// working on the host that cannot reach its keys.
const RevocationUncheckedCap = 15 * time.Minute

// The answer of an unanswered check of a credential whose run of unanswered
// checks has reached RevocationUncheckedCap. Always joined with
// ErrAuthUnavailable and ErrSessionStoreUnavailable: a retryable 503, never a
// credential rejection.
var ErrRevocationCheckStale = errors.New("revocation check unanswered for too long")

func revocationCheckStaleError() error {
	return errors.Join(ErrAuthUnavailable, ErrSessionStoreUnavailable, ErrRevocationCheckStale)
}

// the bound of each of the two generations of runs
const uncheckedRunGenerationCount = 256 * 1024

// The clock of the runs, a test's stand-in for time.
var uncheckedRunNow = time.Now

type uncheckedRun struct {
	start time.Time
	last  time.Time
}

// Two bounded generations, as stateRefusalCache. A run dropped with its
// generation starts again at the credential's next unanswered check, which
// only lengthens its acceptance. count spares the answered checks the lock
// while no run is held.
type uncheckedRuns struct {
	stateLock       sync.Mutex
	currentRuns     map[revocationRefusalKey]uncheckedRun
	previousRuns    map[revocationRefusalKey]uncheckedRun
	generationCount int
	count           atomic.Int64
}

func newUncheckedRuns(generationCount int) *uncheckedRuns {
	return &uncheckedRuns{
		currentRuns:     map[revocationRefusalKey]uncheckedRun{},
		previousRuns:    map[revocationRefusalKey]uncheckedRun{},
		generationCount: max(1, generationCount),
	}
}

// Notes an unanswered check of key at now and reports whether its run has
// reached limit.
func (self *uncheckedRuns) unanswered(key revocationRefusalKey, now time.Time, limit time.Duration) (stale bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	run, ok := self.currentRuns[key]
	if !ok {
		if run, ok = self.previousRuns[key]; ok {
			delete(self.previousRuns, key)
		}
	}
	if !ok || limit <= now.Sub(run.last) {
		run.start = now
	}
	run.last = now
	self.putWithLock(key, run)
	return limit <= now.Sub(run.start)
}

// Ends key's run: a check of it was answered.
func (self *uncheckedRuns) answered(key revocationRefusalKey) {
	if self.count.Load() == 0 {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.currentRuns, key)
	delete(self.previousRuns, key)
	self.countWithLock()
}

func (self *uncheckedRuns) putWithLock(key revocationRefusalKey, run uncheckedRun) {
	if _, ok := self.currentRuns[key]; !ok && self.generationCount <= len(self.currentRuns) {
		self.previousRuns = self.currentRuns
		self.currentRuns = map[revocationRefusalKey]uncheckedRun{}
	}
	self.currentRuns[key] = run
	self.countWithLock()
}

func (self *uncheckedRuns) countWithLock() {
	self.count.Store(int64(len(self.currentRuns) + len(self.previousRuns)))
}

func (self *uncheckedRuns) forget() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.currentRuns = map[revocationRefusalKey]uncheckedRun{}
	self.previousRuns = map[revocationRefusalKey]uncheckedRun{}
	self.countWithLock()
}

var revocationUncheckedRuns = newUncheckedRuns(uncheckedRunGenerationCount)

// The service label comes from the stats push grouping, as for
// urnetwork_session_check_unavailable_total.
var sessionCheckUnavailableCappedCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_session_check_unavailable_capped_total",
	Help: "Revocation checks Redis did not answer that answered 503 rather than accept the credential, because the credential's checks in this process had gone unanswered for RevocationUncheckedCap with none answered (revocation_unchecked_cap.go), by auth path and credential (session or client).",
}, []string{"path", "credential"})

func init() {
	prometheus.MustRegister(sessionCheckUnavailableCappedCounter)
	for _, path := range revocationCheckPaths {
		for _, credential := range []string{revocationCheckCredentialSession, revocationCheckCredentialClient} {
			sessionCheckUnavailableCappedCounter.WithLabelValues(path, credential)
		}
	}
	server.OnReset(revocationUncheckedRuns.forget)
}

// Notes an unanswered revocation check of byJwt under key. The answer is nil
// while the credential's run is under the cap, and the stale 503 once it has
// reached it, counted on the caller's path.
func capUncheckedRevocation(ctx context.Context, byJwt *ByJwt, key revocationRefusalKey) error {
	if !revocationUncheckedRuns.unanswered(key, uncheckedRunNow(), RevocationUncheckedCap) {
		return nil
	}
	sessionCheckUnavailableCappedCounter.WithLabelValues(revocationCheckPathFromContext(ctx), revocationCheckCredential(byJwt)).Inc()
	return revocationCheckStaleError()
}
