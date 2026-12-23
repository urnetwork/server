package oauth

// An exact resend of a refresh is answered with its rotation's answer.
//
// A refresh rotates its token (RotateRefreshToken), and presenting the rotated
// token again revokes the whole grant: oauth 2.1's reuse detection for public
// clients. So when the answer to a refresh was lost in transport, the client's
// resend of the same request, which still held only the token it presented,
// revoked the grant, the token in the lost answer included, and the user had to
// approve the application again. Two refreshes a client sent at once with one
// token ended the same way: the second waited on the first's row lock, then
// found the token rotated.
//
// Within ReplayWindow of the rotation, a presentation of the rotated token
// that is an exact resend of the rotating request is answered with the
// rotation's own answer: the same successor refresh token, access token and id
// token, never a new one. An exact resend
//   - presents the same refresh token, the same client_id and the same
//     requested scope;
//   - comes from the network the rotating request came from: the /29 of an
//     ipv4 address, the /56 of an ipv6 one (server.ClientIpHashForAddr), so a
//     client's own address churn (CGNAT pools, ipv6 privacy addresses) still
//     matches and another network never does;
//   - finds the successor unused and unrevoked. Once the successor is rotated,
//     or the grant revoked (a disconnect, a credential rotation), the rotated
//     token is never answered again.
//
// Any other presentation of a rotated token revokes the grant, as before. A
// request whose address is unknown is never an exact resend.
//
// Why reuse detection still protects the grant. Reuse detection catches a
// stolen refresh token when the thief and the client both present one token:
// whoever comes second revokes the grant for both. The replay changes only the
// case where the second presentation repeats the first exactly, from the same
// network, while its answer is unused and the window is open; there the second
// presenter gets the tokens the first one already holds, never fresh ones, and
// the grant stays one chain: the next presentation of the shared successor
// after it is rotated (by the other holder, outside the window or from another
// network) revokes it as before. So a thief on another network is detected
// exactly as before; a thief on the client's own network gains, within the
// window, the tokens it could otherwise only have taken by being first; and a
// copy of the database or of Redis reads nothing, since the answer is kept
// sealed under a key derived from the presented refresh token, which is
// stored only as a hash, and is found by another one-way digest of it.
//
// The answer is kept in Redis for the window. When Redis is unavailable no
// answer is kept or found, and a resend revokes the grant, as before. A resend
// that meets the rotation still in flight (committed, answer not yet kept)
// waits for the answer up to PendingWaitTimeout, then revokes, as before. The
// rotation writes its successor and signs its tokens before it commits
// (Refresh), so once it commits only keeping the answer is left, which runs
// on a context the request's end does not cancel: a client that hangs up
// after the commit finds the answer when it resends, and one that hangs up
// before it finds its token still usable.

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// Tunables of the replay of a refresh token's rotation. See the file comment.
type RefreshReplaySettings struct {
	// How long after a rotation an exact resend of the rotating request is
	// answered with the rotation's answer. It outlasts a client's request
	// timeout, after which a lost answer is resent, and stays short against
	// the hour an access token lives. Non-positive turns the replay off: every
	// presentation of a rotated token revokes the grant.
	ReplayWindow time.Duration
	// How long a resend that finds its token rotated, and the rotation's
	// answer not kept yet, waits for the rotation in flight to keep it, which
	// it does once the rotation, with its successor and its signed tokens,
	// commits. Non-positive reads once.
	PendingWaitTimeout time.Duration
	// The first wait between a waiting resend's reads of the answer. It
	// doubles per read up to PendingPollMaxInterval.
	PendingPollInterval    time.Duration
	PendingPollMaxInterval time.Duration
	// Bounds each call to Redis.
	StoreTimeout time.Duration
}

// A new instance on every call.
func DefaultRefreshReplaySettings() *RefreshReplaySettings {
	return &RefreshReplaySettings{
		// past the 30 s request timeouts common in oauth clients, after which
		// a lost answer is resent, with margin; an hour is what an access
		// token lives
		ReplayWindow: 60 * time.Second,
		// the rotation's only work after its commit is keeping its answer,
		// one Redis write bounded by StoreTimeout
		PendingWaitTimeout:     5 * time.Second,
		PendingPollInterval:    10 * time.Millisecond,
		PendingPollMaxInterval: 200 * time.Millisecond,
		StoreTimeout:           1 * time.Second,
	}
}

type refreshReplayTestKey struct{}

// The settings and hooks a test gives the refreshes of one context.
type refreshReplayTestOptions struct {
	settings *RefreshReplaySettings
	// runs once when a resend finds its token rotated and the answer not kept
	// yet, before it waits
	onPending func()
	// runs after a rotation's tokens are issued, before its answer is kept
	beforeKeep func()
}

// Testing_WithRefreshReplay returns ctx whose refreshes use settings in place
// of the defaults (when non-nil), run onPending (when non-nil) once a resend
// finds its token rotated and the rotation's answer not kept yet, before it
// waits, and run beforeKeep (when non-nil) after a rotation's tokens are
// issued and before its answer is kept.
func Testing_WithRefreshReplay(ctx context.Context, settings *RefreshReplaySettings, onPending func(), beforeKeep func()) context.Context {
	return context.WithValue(ctx, refreshReplayTestKey{}, &refreshReplayTestOptions{
		settings:   settings,
		onPending:  onPending,
		beforeKeep: beforeKeep,
	})
}

// A presentation of a rotated refresh token answered with the rotation's
// answer (RotateRefreshToken's replay).
var errRefreshTokenReplayed = errors.New("refresh token rotation replayed")

var refreshReplayCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork", Subsystem: "oauth", Name: "refresh_replays_total",
	Help: "The replay of refresh token rotations to exact resends (oauth/refresh_replay.go), by outcome: kept and keep_failed, a rotation's answer kept for its resends or not; replayed, a rotated token its own client presented again that was an exact resend and was answered with its rotation's answer; refused, one that was not, which revoked the grant.",
}, []string{"outcome"})

func init() {
	for _, outcome := range []string{"kept", "keep_failed", "replayed", "refused"} {
		refreshReplayCounter.WithLabelValues(outcome)
	}
	prometheus.MustRegister(refreshReplayCounter)
}

// What a rotation answered, kept sealed for an exact resend of its request.
type refreshReplayAnswer struct {
	Response *TokenResponse `json:"response"`
	// when the access token in the response expires, so a replay answers the
	// time it has left
	AccessExpireTime time.Time `json:"access_expire_time"`
	FamilyId         server.Id `json:"family_id"`
	ClientId         string    `json:"client_id"`
	// the scope the request asked for, as FormatScope writes it; empty when
	// it asked for none
	Scope string `json:"scope"`
	// server.ClientIpHashForAddr of the rotating request's address
	ClientNetwork []byte `json:"client_network"`
}

// One refresh request's use of the replay. Owned by that request.
type refreshReplay struct {
	settings   *RefreshReplaySettings
	onPending  func()
	beforeKeep func()

	args *RefreshArgs
	// the request's network, nil when its address is unknown
	clientNetwork []byte
	// where the answer of a rotation of the presented token is kept; names
	// neither the token nor the client
	recordKey [32]byte
	// seals that answer; derived from the presented token
	sealKey [32]byte

	// the answer found for a rotated token
	replayed *refreshReplayAnswer
}

func newRefreshReplay(ctx context.Context, args *RefreshArgs) *refreshReplay {
	self := &refreshReplay{
		settings: DefaultRefreshReplaySettings(),
		args:     args,
	}
	if options, ok := ctx.Value(refreshReplayTestKey{}).(*refreshReplayTestOptions); ok {
		if options.settings != nil {
			self.settings = options.settings
		}
		self.onPending = options.onPending
		self.beforeKeep = options.beforeKeep
	}
	if host, _, err := net.SplitHostPort(args.ClientAddress); err == nil {
		if addr, err := netip.ParseAddr(host); err == nil {
			clientNetwork := server.ClientIpHashForAddr(addr.Unmap())
			self.clientNetwork = clientNetwork[:]
		}
	}
	self.recordKey = sha256.Sum256([]byte("urnetwork oauth refresh replay record v1\x00" + args.RefreshToken))
	mac := hmac.New(sha256.New, []byte(args.RefreshToken))
	mac.Write([]byte("urnetwork oauth refresh replay seal v1"))
	copy(self.sealKey[:], mac.Sum(nil))
	return self
}

func (self *refreshReplay) on() bool {
	return 0 < self.settings.ReplayWindow && self.clientNetwork != nil
}

func (self *refreshReplay) redisKey() string {
	return "oauth_refresh_replay:{" + hex.EncodeToString(self.recordKey[:]) + "}"
}

func (self *refreshReplay) aead() cipher.AEAD {
	block, err := aes.NewCipher(self.sealKey[:])
	if err != nil {
		panic(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}
	return aead
}

// Keeps the rotation's answer for an exact resend of its request, for the
// window. A failure keeps nothing: a resend then revokes the grant, as
// before.
func (self *refreshReplay) keep(ctx context.Context, familyId server.Id, response *TokenResponse) {
	if self.beforeKeep != nil {
		self.beforeKeep()
	}
	if !self.on() {
		return
	}
	plaintext, err := json.Marshal(&refreshReplayAnswer{
		Response:         response,
		AccessExpireTime: server.NowUtc().Add(time.Duration(response.ExpiresIn) * time.Second),
		FamilyId:         familyId,
		ClientId:         self.args.ClientId,
		Scope:            FormatScope(self.args.Scopes),
		ClientNetwork:    self.clientNetwork,
	})
	if err != nil {
		return
	}
	aead := self.aead()
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		panic(err)
	}
	sealed := aead.Seal(nonce, nonce, plaintext, self.recordKey[:])
	storeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), self.settings.StoreTimeout)
	defer cancel()
	err = server.RedisWithDeadline(storeCtx, func(r server.RedisClient) error {
		return r.Set(storeCtx, self.redisKey(), sealed, self.settings.ReplayWindow).Err()
	}, server.OptRedisKeepLateReplies())
	if err != nil {
		refreshReplayCounter.WithLabelValues("keep_failed").Inc()
		glog.Infof("[oauth]refresh replay not kept = %s\n", err)
		return
	}
	refreshReplayCounter.WithLabelValues("kept").Inc()
}

// The kept answer of the presented token's rotation, nil when none is kept
// or it cannot be read.
func (self *refreshReplay) read(ctx context.Context) *refreshReplayAnswer {
	var sealed []byte
	storeCtx, cancel := context.WithTimeout(ctx, self.settings.StoreTimeout)
	defer cancel()
	err := server.RedisWithDeadline(storeCtx, func(r server.RedisClient) error {
		var err error
		sealed, err = r.Get(storeCtx, self.redisKey()).Bytes()
		if errors.Is(err, redis.Nil) {
			sealed = nil
			return nil
		}
		return err
	}, server.OptRedisKeepLateReplies())
	if err != nil || sealed == nil {
		return nil
	}
	aead := self.aead()
	if len(sealed) < aead.NonceSize() {
		return nil
	}
	plaintext, err := aead.Open(nil, sealed[:aead.NonceSize()], sealed[aead.NonceSize():], self.recordKey[:])
	if err != nil {
		return nil
	}
	answer := &refreshReplayAnswer{}
	if err := json.Unmarshal(plaintext, answer); err != nil || answer.Response == nil {
		return nil
	}
	return answer
}

// Whether the presentation of a token of familyId rotated at rotateTime, by
// its own client, is an exact resend of the rotating request whose answer can
// be given again (see the file comment). Called outside the rotation's
// transaction. True keeps the answer for replayedResponse.
func (self *refreshReplay) find(ctx context.Context, familyId server.Id, rotateTime time.Time) (replayed bool) {
	defer func() {
		if replayed {
			refreshReplayCounter.WithLabelValues("replayed").Inc()
		} else {
			refreshReplayCounter.WithLabelValues("refused").Inc()
		}
	}()
	if !self.on() || self.settings.ReplayWindow <= server.NowUtc().Sub(rotateTime) {
		return false
	}
	waitEnd := time.Now().Add(self.settings.PendingWaitTimeout)
	pollInterval := self.settings.PendingPollInterval
	var answer *refreshReplayAnswer
	for {
		answer = self.read(ctx)
		if answer != nil {
			break
		}
		if self.onPending != nil {
			self.onPending()
			self.onPending = nil
		}
		remaining := time.Until(waitEnd)
		if remaining <= 0 {
			return false
		}
		wait := remaining
		if 0 < pollInterval {
			wait = min(pollInterval, remaining)
			pollInterval = min(2*pollInterval, max(pollInterval, self.settings.PendingPollMaxInterval))
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(wait):
		}
	}
	if answer.FamilyId != familyId ||
		answer.ClientId != self.args.ClientId ||
		answer.Scope != FormatScope(self.args.Scopes) ||
		!hmac.Equal(answer.ClientNetwork, self.clientNetwork) ||
		answer.Response.RefreshToken == "" {
		return false
	}
	// the successor must still be the grant's live token
	live := false
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT 1
			FROM oauth_refresh_token
			WHERE
				token_hash = $1 AND
				family_id = $2 AND
				rotate_time IS NULL AND
				revoke_time IS NULL AND
				$3 < expire_time
			`,
			tokenHash(answer.Response.RefreshToken),
			familyId,
			server.NowUtc(),
		)
		server.WithPgResult(result, err, func() {
			live = result.Next()
		})
	})
	if !live {
		return false
	}
	self.replayed = answer
	return true
}

// The answer find found, with the time its access token has left.
func (self *refreshReplay) replayedResponse() *TokenResponse {
	response := *self.replayed.Response
	response.ExpiresIn = max(0, int(time.Until(self.replayed.AccessExpireTime).Seconds()))
	return &response
}
