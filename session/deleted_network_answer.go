package session

// The answer to a device whose account or Team was deleted (sidecar's DESIGN-SECOND-PASS; owner decisions 1170, 1172,
// 1181): 401 with the code network_deleted, so the device can say so, instead of the plain 401 of any other refusal.
// The device erases nothing by it; it only shows it.
//
// Nobody can ask with it whether some network exists. It goes only to a request that a refusal already stands for, whose
// bearer the server itself signed as a sign-in token for that very network, with every claim a token is minted with in
// order. Its exp may have passed by DeletedNetworkAnswerSettings.ExpiredFor at most, since a device that was off for a
// while comes back with an expired token. Everybody else gets the refusal they got before: a forged token, one with
// another audience, an API key, an OAuth client's or admin token, and the token of a network that is suspended, that
// removed the client, or that still stands for any other reason.
//
// What it can't tell apart: a session or a membership that ended before the network was deleted. Its rows went with the
// network, so its token gets this answer too, which is true of its network.
//
// The network's row is gone and deleted_network names it (model/deleted_network_model.go), or the refusal stands as it
// is. So it does where the database doesn't answer: a refusal never waits long for its reason, and never turns into
// anything else.

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/server"
)

// The code of a refusal whose network was deleted.
const networkDeletedCode = "network_deleted"

// The answer's bounds.
type DeletedNetworkAnswerSettings struct {
	// How long past its exp a token still names the network it was signed for: 180 days, beyond which a device hears
	// the plain refusal and asks its person to sign in.
	ExpiredFor time.Duration
	// How long a refusal waits for its reason: 2 s.
	QueryTimeout time.Duration
	// How long a process remembers that a refused token's network stood, so that a dead token that keeps retrying costs
	// one query in that time: 1 min. It is kept for the token alone: another device of the network, asking right after
	// the deletion, must not hear what was true for an old one a moment before.
	StandsTtl time.Duration
	// The most tokens remembered so, and the most deleted networks, which are remembered for as long as there is room,
	// since no id is used again. A full memory starts over.
	MemoryCount int
}

func DefaultDeletedNetworkAnswerSettings() *DeletedNetworkAnswerSettings {
	return &DeletedNetworkAnswerSettings{
		ExpiredFor:   180 * 24 * time.Hour,
		QueryTimeout: 2 * time.Second,
		StandsTtl:    time.Minute,
		MemoryCount:  16 * 1024,
	}
}

// A refusal whose network was deleted. It is still the refusal it wraps, for a lease, a proxy or a memory that asks
// which one it is.
type networkDeletedError struct {
	refusal error
}

func (self *networkDeletedError) Error() string { return networkDeletedCode }
func (self *networkDeletedError) Unwrap() error { return self.refusal }

// Whether err refuses a credential whose network was deleted.
func IsNetworkDeletedRefusal(err error) bool {
	var deleted *networkDeletedError
	return errors.As(err, &deleted)
}

// The coded answer to an authentication refusal, or nil for one that has none.
func AuthenticationRefusal(err error) *SessionError {
	switch {
	case IsNetworkDeletedRefusal(err):
		return &SessionError{Code: networkDeletedCode, Status: http.StatusUnauthorized}
	case errors.Is(err, ErrSessionRevoked):
		return &SessionError{Code: "session_revoked", Status: http.StatusUnauthorized}
	}
	return nil
}

// What this process was answered of the networks of refused tokens. Safe for concurrent use.
type deletedNetworkMemory struct {
	stateLock sync.Mutex
	// until when the network of the token with that id is taken to stand
	standsUntil map[string]time.Time
	deleted     map[server.Id]bool
	count       int
}

func newDeletedNetworkMemory(count int) *deletedNetworkMemory {
	return &deletedNetworkMemory{standsUntil: map[string]time.Time{}, deleted: map[server.Id]bool{}, count: max(1, count)}
}

// known false where it has to be asked.
func (self *deletedNetworkMemory) lookup(byJwt *ByJwt, now time.Time) (deleted bool, known bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.deleted[byJwt.NetworkId] {
		return true, true
	}
	until, ok := self.standsUntil[byJwt.ID]
	return false, ok && now.Before(until)
}

func (self *deletedNetworkMemory) rememberDeleted(networkId server.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.count <= len(self.deleted) {
		self.deleted = map[server.Id]bool{}
	}
	self.deleted[networkId] = true
}

func (self *deletedNetworkMemory) rememberStands(byJwt *ByJwt, until time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.count <= len(self.standsUntil) {
		self.standsUntil = map[string]time.Time{}
	}
	self.standsUntil[byJwt.ID] = until
}

func (self *deletedNetworkMemory) forget() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.standsUntil, self.deleted = map[string]time.Time{}, map[server.Id]bool{}
}

var deletedNetworks = newDeletedNetworkMemory(DefaultDeletedNetworkAnswerSettings().MemoryCount)

func init() {
	// a test environment starts from a fresh database
	server.OnReset(deletedNetworks.forget)
}

// refusal, or the network_deleted one over it.
func answerDeletedNetwork(ctx context.Context, req *http.Request, refusal error) error {
	return answerDeletedNetworkFor(ctx, defaultByJwtKeyring, req, refusal, DefaultDeletedNetworkAnswerSettings())
}

// The network_deleted refusal of a request that a gate in front of its authentication refuses, or nil: such a gate has read
// the bearer's claims alone, and a deleted network's rows, which it asks for next, are gone. The request stays refused.
func DeletedNetworkRefusal(req *http.Request) error {
	if refusal := answerDeletedNetwork(req.Context(), req, ErrByJwtInactive); IsNetworkDeletedRefusal(refusal) {
		return refusal
	}
	return nil
}

// answerDeletedNetwork, verifying with keyring.
func answerDeletedNetworkFor(ctx context.Context, keyring *byJwtKeyring, req *http.Request, refusal error, settings *DeletedNetworkAnswerSettings) error {
	if !deletedNetworkRefusal(refusal) {
		return refusal
	}
	jwtSigned, ok := strings.CutPrefix(req.Header.Get("Authorization"), authBearerPrefix)
	if !ok || IsOauthClientToken(jwtSigned) || strings.HasPrefix(jwtSigned, apiKeyTokenPrefix) {
		return refusal
	}
	byJwt, err := parseByJwtSigned(keyring, jwtSigned)
	if err != nil || !namesItsNetwork(keyring, byJwt, server.NowUtc(), settings.ExpiredFor) {
		return refusal
	}
	deleted, known := deletedNetworks.lookup(byJwt, time.Now())
	if !known {
		if deleted, err = networkDeleted(ctx, byJwt.NetworkId, settings.QueryTimeout); err != nil {
			return refusal
		}
		if deleted {
			deletedNetworks.rememberDeleted(byJwt.NetworkId)
		} else {
			deletedNetworks.rememberStands(byJwt, time.Now().Add(settings.StandsTtl))
		}
	}
	if !deleted {
		return refusal
	}
	return &networkDeletedError{refusal: refusal}
}

// Whether a deletion can be why refusal was given: no live row, a session that was ended, or a token that has expired.
// A signature or a claim that didn't hold is none, so it is never read twice.
func deletedNetworkRefusal(refusal error) bool {
	if refusal == nil || authDependencyUnavailable(refusal) {
		return false
	}
	var rejection *byJwtRejection
	return errors.Is(refusal, ErrByJwtInactive) || errors.Is(refusal, ErrSessionRevoked) ||
		errors.As(refusal, &rejection) && rejection.cause == AuthRejectionExpired
}

// Whether a token whose signature held was minted here as a sign-in to the network it names, not longer than expiredFor
// past its exp. No gate of auth.yml softens it: a token from before a claim was minted has no such answer.
func namesItsNetwork(keyring *byJwtKeyring, byJwt *ByJwt, now time.Time, expiredFor time.Duration) bool {
	leeway := DefaultByJwtSettings().ClockLeeway
	return byJwt.NetworkId != (server.Id{}) && byJwt.UserId != (server.Id{}) &&
		byJwt.Issuer == ByJwtIssuer && slices.Contains(byJwt.Audience, ByJwtAudienceApi) && byJwt.Subject == byJwt.UserId.String() &&
		byJwt.ID != "" && !byJwt.CreateTime.IsZero() &&
		byJwt.NotBefore != nil && !now.Before(byJwt.NotBefore.Time.Add(-leeway)) &&
		byJwt.IssuedAt != nil && !now.Before(byJwt.IssuedAt.Time.Add(-leeway)) &&
		byJwt.ExpiresAt != nil && now.Before(byJwt.ExpiresAt.Time.Add(expiredFor)) &&
		!keyring.refusesClassical(byJwt, keyring.settings.now())
}

// Whether the network's account or Team was deleted: its row is gone, and the record of its deletion stands. A guest
// that expired unpaid was no account.
func networkDeleted(ctx context.Context, networkId server.Id, timeout time.Duration) (deleted bool, returnErr error) {
	queryCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if r := server.HandleError(func() {
		server.Db(queryCtx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(queryCtx, `
				SELECT
					EXISTS (SELECT 1 FROM deleted_network WHERE network_id = $1 AND source <> 'lag_guest') AND
					NOT EXISTS (SELECT 1 FROM network WHERE network_id = $1)
			`, networkId).Scan(&deleted))
		}, server.OptReadOnly())
	}); r != nil {
		return false, ErrAuthUnavailable
	}
	return deleted, nil
}
