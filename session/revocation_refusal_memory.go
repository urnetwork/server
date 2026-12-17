// A process's memory of the revocation refusals it was answered, read only by
// the revocation checks Redis then leaves unanswered (decision 3,
// revocation_check.go).
//
// Decision 3 accepts a credential whose revocation check Redis does not answer
// within its check budget. Without this memory that held even for a credential
// the same process had just been told was refused: a removed, rotated or
// revoked credential that kept retrying (an old client redialing a dead token,
// or a stolen token after its owner revoked it) was accepted at every check
// Redis left unanswered, one request, one admission or one held lease recheck
// each, at the process's unanswered rate. Retrying long enough always got
// through, and an admitted transport of a refused credential stayed open while
// its own rechecks went unanswered.
//
// Now a check Redis does not answer first asks this memory: a refusal that a
// check of the exact credential answered within RevocationRefusalMemoryTtl,
// from the record, the session marker or the SQL fallback behind a record
// miss, refuses again with the same error. Only an unanswered check reads the
// memory, so a check Redis answers decides exactly as before, and a refusal is
// served at most RevocationRefusalMemoryTtl after a check last answered it:
// serving does not extend it. That is the record's own tombstone lifetime, so
// a tombstone that a failed commit left behind is never served past the time
// the record itself would have refused it.
//
// What stays decision 3: a credential this process was not answered a refusal
// for, such as one revoked while Redis does not answer, is still accepted
// unchecked and counted. Only definitive refusals are remembered: a session
// revocation, no active row, and a rotation or deletion SQL confirmed. A
// record's network-wide refusal that SQL could not confirm is not remembered.
//
// Safe for concurrent use.
package session

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server"
)

// The refusal memory's bounds (QD-702).
type RevocationRefusalMemorySettings struct {
	// How long a refusal a check answered is served to the checks Redis
	// leaves unanswered: the lifetime of the record's own tombstones
	// (RevocationRecordSettings.TombstoneTtl), so the memory never refuses
	// longer than the record would. Each answered refusal of the same
	// credential starts it again.
	Ttl time.Duration
	// the bound of each of the two generations, so at most twice this many
	// refusals are held
	GenerationCount int
}

func DefaultRevocationRefusalMemorySettings() *RevocationRefusalMemorySettings {
	return &RevocationRefusalMemorySettings{
		Ttl:             DefaultRevocationRecordSettings().TombstoneTtl,
		GenerationCount: 32 * 1024,
	}
}

const (
	revocationRefusalClientPresent uint8 = 1 << iota
	revocationRefusalDevicePresent
	revocationRefusalParentPresent
	revocationRefusalSessionPresent
	revocationRefusalRootPresent
	// a session marker's refusal: the session is revoked for every credential
	// that carries it, so only the network and session are bound
	revocationRefusalSessionMarker
)

// Every claim a check binds, and the credential's issue time, which decides a
// rotation: a refusal is served only to the credential it was answered for.
// An absent optional claim is marked absent, never read as a zero id.
type revocationRefusalKey struct {
	networkId      server.Id
	userId         server.Id
	clientId       server.Id
	deviceId       server.Id
	parentClientId server.Id
	sessionId      server.Id
	rootClientId   server.Id
	createTime     int64
	present        uint8
}

func newRevocationRefusalKey(byJwt *ByJwt, parentClientId *server.Id) revocationRefusalKey {
	key := revocationRefusalKey{
		networkId:  byJwt.NetworkId,
		userId:     byJwt.UserId,
		createTime: byJwt.CreateTime.UnixMicro(),
	}
	if byJwt.ClientId != nil {
		key.clientId = *byJwt.ClientId
		key.present |= revocationRefusalClientPresent
	}
	if byJwt.DeviceId != nil {
		key.deviceId = *byJwt.DeviceId
		key.present |= revocationRefusalDevicePresent
	}
	if parentClientId != nil {
		key.parentClientId = *parentClientId
		key.present |= revocationRefusalParentPresent
	}
	if byJwt.SessionId != nil {
		key.sessionId = *byJwt.SessionId
		key.present |= revocationRefusalSessionPresent
	}
	if byJwt.RootClientId != nil {
		key.rootClientId = *byJwt.RootClientId
		key.present |= revocationRefusalRootPresent
	}
	return key
}

func newSessionMarkerRefusalKey(networkId server.Id, sessionId server.Id) revocationRefusalKey {
	return revocationRefusalKey{
		networkId: networkId,
		sessionId: sessionId,
		present:   revocationRefusalSessionMarker | revocationRefusalSessionPresent,
	}
}

// Whether err is a definitive refusal, which a later answer cannot overrule
// for the same credential: a revoked session, or no active row and a
// rotation (both ErrByJwtInactive). An unavailable dependency is not one.
func revocationRefusalDefinitive(err error) bool {
	if err == nil || errors.Is(err, ErrAuthUnavailable) || errors.Is(err, ErrSessionStoreUnavailable) {
		return false
	}
	return errors.Is(err, ErrSessionRevoked) || errors.Is(err, ErrByJwtInactive)
}

type revocationRefusal struct {
	expiry time.Time
	err    error
}

// Two bounded generations, as stateRefusalCache. A refusal enters the current
// generation; a full current generation becomes the previous one, and the old
// previous one is dropped whole. A refusal served from the previous generation
// moves back to the current one with its original expiry. An expired refusal
// is never served.
type revocationRefusalMemory struct {
	stateLock        sync.Mutex
	currentRefusals  map[revocationRefusalKey]revocationRefusal
	previousRefusals map[revocationRefusalKey]revocationRefusal
	generationCount  int
	ttl              time.Duration
}

func newRevocationRefusalMemory(generationCount int, ttl time.Duration) *revocationRefusalMemory {
	return &revocationRefusalMemory{
		currentRefusals:  map[revocationRefusalKey]revocationRefusal{},
		previousRefusals: map[revocationRefusalKey]revocationRefusal{},
		generationCount:  max(1, generationCount),
		ttl:              ttl,
	}
}

// Records a definitive refusal a check answered at now; anything else is
// ignored.
func (self *revocationRefusalMemory) remember(key revocationRefusalKey, err error, now time.Time) {
	if !revocationRefusalDefinitive(err) {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.previousRefusals, key)
	self.putWithLock(key, revocationRefusal{expiry: now.Add(self.ttl), err: err})
}

// The refusal answered for key less than the ttl before now, or nil.
func (self *revocationRefusalMemory) refusal(key revocationRefusalKey, now time.Time) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if refusal, ok := self.currentRefusals[key]; ok {
		if now.Before(refusal.expiry) {
			return refusal.err
		}
		delete(self.currentRefusals, key)
		return nil
	}
	refusal, ok := self.previousRefusals[key]
	if !ok {
		return nil
	}
	delete(self.previousRefusals, key)
	if !now.Before(refusal.expiry) {
		return nil
	}
	self.putWithLock(key, refusal)
	return refusal.err
}

func (self *revocationRefusalMemory) putWithLock(key revocationRefusalKey, refusal revocationRefusal) {
	if _, ok := self.currentRefusals[key]; !ok && self.generationCount <= len(self.currentRefusals) {
		self.previousRefusals = self.currentRefusals
		self.currentRefusals = map[revocationRefusalKey]revocationRefusal{}
	}
	self.currentRefusals[key] = refusal
}

// Drops every remembered refusal.
func (self *revocationRefusalMemory) forget() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.currentRefusals = map[revocationRefusalKey]revocationRefusal{}
	self.previousRefusals = map[revocationRefusalKey]revocationRefusal{}
}

var revocationRefusals = newRevocationRefusalMemory(DefaultRevocationRefusalMemorySettings().GenerationCount, DefaultRevocationRefusalMemorySettings().Ttl)

// The service label comes from the stats push grouping, as for
// urnetwork_session_check_unavailable_total.
var sessionCheckUnavailableRefusedCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_session_check_unavailable_refused_total",
	Help: "Revocation checks Redis did not answer within the check budget that refused the credential anyway, because a check of the same credential answered a refusal within the last ten minutes (revocation_refusal_memory.go), by auth path and credential (session or client). Each would otherwise have been accepted unchecked (decision 3).",
}, []string{"path", "credential"})

func init() {
	prometheus.MustRegister(sessionCheckUnavailableRefusedCounter)
	for _, path := range revocationCheckPaths {
		for _, credential := range []string{revocationCheckCredentialSession, revocationCheckCredentialClient} {
			sessionCheckUnavailableRefusedCounter.WithLabelValues(path, credential)
		}
	}
	// a test environment starts from a fresh database, where remembered ids
	// mean nothing
	server.OnReset(revocationRefusals.forget)
}

// Remembers a definitive refusal a check answered for byJwt at now: a revoked
// session for every credential of the session, any other refusal for this
// credential alone. Anything but a definitive refusal is ignored.
func rememberAnsweredRevocationRefusal(byJwt *ByJwt, parentClientId *server.Id, err error) {
	if errors.Is(err, ErrSessionRevoked) && byJwt.SessionId != nil {
		revocationRefusals.remember(newSessionMarkerRefusalKey(byJwt.NetworkId, *byJwt.SessionId), err, time.Now())
		return
	}
	revocationRefusals.remember(newRevocationRefusalKey(byJwt, parentClientId), err, time.Now())
}

// The refusal a check answered for byJwt within the memory's ttl, its own or
// its session's, counted on the caller's path, or nil. Read only after Redis
// left a check unanswered.
func rememberedRevocationRefusal(ctx context.Context, byJwt *ByJwt, parentClientId *server.Id) error {
	now := time.Now()
	err := revocationRefusals.refusal(newRevocationRefusalKey(byJwt, parentClientId), now)
	if err == nil && byJwt.SessionId != nil {
		err = revocationRefusals.refusal(newSessionMarkerRefusalKey(byJwt.NetworkId, *byJwt.SessionId), now)
	}
	if err != nil {
		sessionCheckUnavailableRefusedCounter.WithLabelValues(revocationCheckPathFromContext(ctx), revocationCheckCredential(byJwt)).Inc()
	}
	return err
}

// The revocation of byJwt's session a check answered within the memory's ttl,
// counted on the caller's path, or nil: what an unanswered session marker
// read falls back to. The marker binds the session alone.
func rememberedSessionRevocation(ctx context.Context, byJwt *ByJwt) error {
	err := revocationRefusals.refusal(newSessionMarkerRefusalKey(byJwt.NetworkId, *byJwt.SessionId), time.Now())
	if err != nil {
		sessionCheckUnavailableRefusedCounter.WithLabelValues(revocationCheckPathFromContext(ctx), revocationCheckCredential(byJwt)).Inc()
	}
	return err
}
