package oauth

// An exact resend of a code exchange is answered with the exchange's answer,
// and any other second use of the code revokes what the code issued.
//
// An authorization code is single use: rfc 6749 4.1.2 and oauth 2.1 refuse a
// second redemption, since a code presented twice may have leaked. So when the
// answer to an exchange was lost in transport, the client's resend of the
// same request was refused with invalid_grant. The user had to approve the
// application again, and the tokens in the lost answer stayed live with
// nobody holding them, its refresh token for 90 days. Two exchanges a client
// sent at once with one code ended the same way: the second waited on the
// first's row lock, then found the code redeemed.
//
// Within ReplayWindow of the redemption, a presentation of the redeemed code
// that is an exact resend of the redeeming request is answered with the
// redemption's own answer: the same access token, id token and refresh token,
// never new ones. An exact resend
//   - presents the same code, client_id, redirect_uri and resource, with the
//     same client authentication;
//   - proves the same pkce verifier: its verifier matches the code's
//     challenge, as the redeeming request's did. A code minted without a
//     challenge, which only a confidential client gets, has no verifier to
//     bind its answer to, and is never answered again;
//   - comes from the network the redeeming request came from: the /29 of an
//     ipv4 address, the /56 of an ipv6 one (server.ClientIpHashForAddr), as
//     for a refresh's resend (refresh_replay.go);
//   - finds the grant as the answer left it: the account's credentials not
//     rotated since the approval, and the answer's refresh token, when it has
//     one, unused and unrevoked. Once the client uses or revokes that token,
//     the code is never answered again.
//
// A request whose address is unknown is never an exact resend.
//
// A second use of the code revokes the refresh family the redeeming exchange
// issued, as rfc 6749 4.1.2 and oauth 2.1 ask of a code used twice. A second
// use is a presentation of the redeemed code that proves what the redeeming
// request proved (the same client, redirect uri and resource, the code's pkce
// verifier or, for a code minted without a challenge, its confidential
// client's secret, under the account's current credentials) and is not
// answered as an exact resend: from another network, after the window, after
// the refresh token was used, or naming the resource otherwise. It is refused
// with invalid_grant. The replay is asked first, so an exact resend is never
// revoked. A presentation that does not prove as much (another client,
// redirect uri or resource, a wrong verifier, no client authentication) is
// refused, as before, and revokes nothing: a code taken without its verifier
// cannot end the client's grant. A code whose exchange issued no refresh token
// has nothing to revoke; its access token expires within the hour.
//
// The store decides only when it can be read. A presentation that proves as
// much while the store cannot be read (a Redis error or timeout when its wait
// for the answer ends) is refused and revokes nothing (owner, 2026-12-12):
// whether it is the client's exact resend is unknown, and a store outage would
// otherwise turn every client's resend into a second use of its code. One that
// is not an exact resend whatever the store holds (no verifier or address,
// past the window, a code without a challenge) still revokes. So does a copy
// that finds the store readable and the answer still not kept when its wait
// ends, as when its first copy could not keep the answer.
//
// A replay and a revocation of one code can run at once. The replay checks
// that the answer's refresh token is live after it opens the answer, so it
// either finds the family revoked and is refused, or answers first and the
// revocation then revokes the token it answered. Either way the family ends
// revoked, and nothing issued from the code stays live.
//
// Why the single use rule still protects the code. The checks a redemption
// makes (the client, the redirect uri, the resource, the pkce verifier) are
// made of a redeemed code's presentation too, before a replay or a
// revocation is considered, so a code taken from the front channel (a
// redirect, a log, a referrer) without its verifier is refused exactly as
// before. A presenter that holds the verifier as well, which is the client
// itself or whatever has compromised it, gets a replay only from the client's
// own network, within the window, while the client has not used the refresh
// token, and then gets the tokens the client already holds, never new ones:
// it could have had them by being first. Both then hold one grant, whose
// refresh token rotates under reuse detection (RotateRefreshToken) as any
// copied refresh token does. From anywhere else its presentation revokes the
// grant, the client's copy included.
//
// The answer is kept in Redis for the window, at a place named by a one-way
// digest of the code, sealed under a key derived from the code and the
// verifier. The seal binds the redeeming request's client, client
// authentication, redirect uri, resource and network, so a presentation that
// differs in any of them cannot open the answer, and nothing about the
// request is stored beside it. A copy of the database or of Redis reads
// nothing without both the code, which the database keeps only as a hash, and
// the verifier, which nothing keeps. When Redis is unavailable no answer is
// kept or found, and a resend is refused, as before, revoking nothing. A
// resend that meets the exchange still in flight (committed, answer not kept
// yet) waits for the answer up to PendingWaitTimeout, then is refused.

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

// Tunables of the replay of a code exchange. See the file comment.
type CodeReplaySettings struct {
	// How long after a code's redemption an exact resend of the redeeming
	// request is answered with its answer, and how long Redis keeps the
	// answer. It outlasts a client's request timeout, after which a lost
	// answer is resent. Non-positive turns the replay off: every presentation
	// of a redeemed code is refused, and no answer is kept.
	ReplayWindow time.Duration
	// How long a resend that finds the code redeemed, and the exchange's
	// answer not kept yet, waits for the exchange in flight to keep it, which
	// it does once its redemption commits. Non-positive reads once.
	PendingWaitTimeout time.Duration
	// The first wait between a waiting resend's reads of the answer. It
	// doubles per read up to PendingPollMaxInterval.
	PendingPollInterval    time.Duration
	PendingPollMaxInterval time.Duration
	// Bounds each call to Redis.
	StoreTimeout time.Duration
	// Bounds the revocation a second use of a code makes, which runs to its
	// end even when the request that made it ends. Non-positive runs it on
	// the request's own context instead.
	RevokeTimeout time.Duration
}

// A new instance on every call.
func DefaultCodeReplaySettings() *CodeReplaySettings {
	return &CodeReplaySettings{
		// the window a refresh's resend gets: past the 30 s request timeouts
		// common in oauth clients, with margin, and short against the hour an
		// access token lives
		ReplayWindow: 60 * time.Second,
		// the exchange's only work after its commit is keeping its answer,
		// one Redis write bounded by StoreTimeout
		PendingWaitTimeout:     5 * time.Second,
		PendingPollInterval:    10 * time.Millisecond,
		PendingPollMaxInterval: 200 * time.Millisecond,
		StoreTimeout:           1 * time.Second,
		// one update of the family's rows, found by an indexed column
		RevokeTimeout: 10 * time.Second,
	}
}

type codeReplayTestKey struct{}

// The settings and hooks a test gives the exchanges of one context.
type codeReplayTestOptions struct {
	settings *CodeReplaySettings
	// runs once when a resend finds the code redeemed and the answer not kept
	// yet, before it waits
	onPending func()
	// runs after an exchange's redemption commits, before its answer is kept
	beforeKeep func()
}

// Returns ctx whose code exchanges use settings in place of the defaults
// (when non-nil), run onPending (when non-nil) once a resend finds the code
// redeemed and the exchange's answer not kept yet, before it waits, and run
// beforeKeep (when non-nil) after an exchange's redemption commits and before
// its answer is kept.
func Testing_WithCodeReplay(ctx context.Context, settings *CodeReplaySettings, onPending func(), beforeKeep func()) context.Context {
	return context.WithValue(ctx, codeReplayTestKey{}, &codeReplayTestOptions{
		settings:   settings,
		onPending:  onPending,
		beforeKeep: beforeKeep,
	})
}

type codeReplayLiveCheckTestKey struct{}

// Returns ctx whose resends of a code exchange run beforeLiveCheck once they
// have opened the exchange's answer, before they check that its refresh token
// is live.
func Testing_WithCodeReplayLiveCheck(ctx context.Context, beforeLiveCheck func()) context.Context {
	return context.WithValue(ctx, codeReplayLiveCheckTestKey{}, beforeLiveCheck)
}

var codeReplayCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork", Subsystem: "oauth", Name: "code_replays_total",
	Help: "The replay of authorization code exchanges to exact resends, and the revocation of a code used twice (oauth/code_replay.go), by outcome: kept and keep_failed, an exchange's answer kept for its resends or not; replayed, a redeemed code presented again by an exact resend of the redeeming request, answered with its answer; revoked, a presentation that proved what the redeeming request proved but was not an exact resend, refused with invalid_grant, which revoked the refresh family the code issued; refused, one such presentation of a code that issued no refresh family, refused with invalid_grant and revoking nothing; read_failed, one such presentation while the store of answers could not be read, refused with invalid_grant and revoking nothing.",
}, []string{"outcome"})

func init() {
	for _, outcome := range []string{"kept", "keep_failed", "replayed", "revoked", "refused", "read_failed"} {
		codeReplayCounter.WithLabelValues(outcome)
	}
	prometheus.MustRegister(codeReplayCounter)
}

// What an exchange answered, kept sealed for an exact resend of its request.
type codeReplayAnswer struct {
	Response *TokenResponse `json:"response"`
	// when the access token in the response expires, so a replay answers the
	// time it has left
	AccessExpireTime time.Time `json:"access_expire_time"`
}

// What the seal binds an answer to: everything an exact resend presents again
// apart from the code and the verifier, which the seal key is derived from.
// Never stored.
type codeReplayBinding struct {
	RecordKey           []byte `json:"record_key"`
	ClientId            string `json:"client_id"`
	ClientAuthenticated bool   `json:"client_authenticated"`
	RedirectUri         string `json:"redirect_uri"`
	// as presented, so a resend that names the resource differently, or
	// names none, is another request
	Resource string `json:"resource"`
	// server.ClientIpHashForAddr of the request's address
	ClientNetwork []byte `json:"client_network"`
}

// One exchange request's use of the replay. Owned by that request.
type codeReplay struct {
	settings        *CodeReplaySettings
	onPending       func()
	beforeKeep      func()
	beforeLiveCheck func()

	// where the answer of the presented code's redemption is kept; names
	// neither the code nor the client
	recordKey [32]byte
	// seals that answer; derived from the presented code and verifier
	sealKey [32]byte
	// the request's codeReplayBinding, nil when the request has no verifier
	// or its address is unknown, which answers no resend and keeps nothing
	binding []byte

	// the answer found for a redeemed code
	replayed *codeReplayAnswer
}

// The replay of the exchange args presents, with the settings and hooks a
// test gave ctx (Testing_WithCodeReplay, Testing_WithCodeReplayLiveCheck).
func newCodeReplay(ctx context.Context, args *ExchangeCodeArgs) *codeReplay {
	self := &codeReplay{
		settings: DefaultCodeReplaySettings(),
	}
	if options, ok := ctx.Value(codeReplayTestKey{}).(*codeReplayTestOptions); ok {
		if options.settings != nil {
			self.settings = options.settings
		}
		self.onPending = options.onPending
		self.beforeKeep = options.beforeKeep
	}
	if beforeLiveCheck, ok := ctx.Value(codeReplayLiveCheckTestKey{}).(func()); ok {
		self.beforeLiveCheck = beforeLiveCheck
	}
	self.recordKey = sha256.Sum256([]byte("urnetwork oauth code replay record v1\x00" + args.Code))
	mac := hmac.New(sha256.New, []byte(args.Code))
	mac.Write([]byte("urnetwork oauth code replay seal v1\x00"))
	mac.Write([]byte(args.CodeVerifier))
	copy(self.sealKey[:], mac.Sum(nil))

	var clientNetwork []byte
	if host, _, err := net.SplitHostPort(args.ClientAddress); err == nil {
		if addr, err := netip.ParseAddr(host); err == nil {
			network := server.ClientIpHashForAddr(addr.Unmap())
			clientNetwork = network[:]
		}
	}
	if args.CodeVerifier != "" && clientNetwork != nil {
		binding, err := json.Marshal(&codeReplayBinding{
			RecordKey:           self.recordKey[:],
			ClientId:            args.ClientId,
			ClientAuthenticated: args.ClientAuthenticated,
			RedirectUri:         args.RedirectUri,
			Resource:            args.Resource,
			ClientNetwork:       clientNetwork,
		})
		if err != nil {
			panic(err)
		}
		self.binding = binding
	}
	return self
}

// Whether the request's answer may be kept, and its resend answered.
func (self *codeReplay) on() bool {
	return 0 < self.settings.ReplayWindow && self.binding != nil
}

// One key per code, in its own cluster slot.
func (self *codeReplay) redisKey() string {
	return "oauth_code_replay:{" + hex.EncodeToString(self.recordKey[:]) + "}"
}

// AES-256-GCM under the seal key.
func (self *codeReplay) aead() cipher.AEAD {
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

// Keeps the answer of the exchange that redeemed code, for an exact resend of
// its request, for the window. Called after the redemption commits; the write
// runs on a context the request's end does not cancel, so a client that hangs
// up after the commit still finds the answer when it resends. A failure keeps
// nothing: a resend is then refused, as before.
func (self *codeReplay) keep(ctx context.Context, code *AuthorizationCode, response *TokenResponse) {
	if self.beforeKeep != nil {
		self.beforeKeep()
	}
	// a code minted without a challenge has no verifier to bind its answer to
	if !self.on() || code.CodeChallenge == "" {
		return
	}
	plaintext, err := json.Marshal(&codeReplayAnswer{
		Response:         response,
		AccessExpireTime: server.NowUtc().Add(time.Duration(response.ExpiresIn) * time.Second),
	})
	if err != nil {
		return
	}
	aead := self.aead()
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		panic(err)
	}
	sealed := aead.Seal(nonce, nonce, plaintext, self.binding)
	storeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), self.settings.StoreTimeout)
	defer cancel()
	err = server.RedisWithDeadline(storeCtx, func(r server.RedisClient) error {
		return r.Set(storeCtx, self.redisKey(), sealed, self.settings.ReplayWindow).Err()
	}, server.OptRedisKeepLateReplies())
	if err != nil {
		codeReplayCounter.WithLabelValues("keep_failed").Inc()
		glog.Infof("[oauth]code replay not kept = %s\n", err)
		return
	}
	codeReplayCounter.WithLabelValues("kept").Inc()
}

// The kept answer of the presented code's redemption, nil when none is kept
// or the request cannot open it. `kept` reports that an answer is kept under
// the code, opened or not: one the request cannot open was the answer to a
// request that differs from it. `storeErr` reports that the store could not be
// read (a Redis error or timeout), when nothing is known about the answer.
func (self *codeReplay) read(ctx context.Context) (answer *codeReplayAnswer, kept bool, storeErr error) {
	var sealed []byte
	storeCtx, cancel := context.WithTimeout(ctx, self.settings.StoreTimeout)
	defer cancel()
	storeErr = server.RedisWithDeadline(storeCtx, func(r server.RedisClient) error {
		var err error
		sealed, err = r.Get(storeCtx, self.redisKey()).Bytes()
		if errors.Is(err, redis.Nil) {
			sealed = nil
			return nil
		}
		return err
	}, server.OptRedisKeepLateReplies())
	if storeErr != nil {
		return nil, false, storeErr
	}
	if sealed == nil {
		return nil, false, nil
	}
	aead := self.aead()
	if len(sealed) < aead.NonceSize() {
		return nil, true, nil
	}
	plaintext, err := aead.Open(nil, sealed[:aead.NonceSize()], sealed[aead.NonceSize():], self.binding)
	if err != nil {
		return nil, true, nil
	}
	answer = &codeReplayAnswer{}
	if err := json.Unmarshal(plaintext, answer); err != nil || answer.Response == nil {
		return nil, true, nil
	}
	return answer, true, nil
}

// What find makes of a presentation of a redeemed code that would have
// redeemed it.
type codeReplayFinding int

const (
	// an exact resend of the redeeming request, answered with its answer
	codeReplayExact codeReplayFinding = iota
	// not an exact resend, which a second use of the code revokes: the store
	// answered without the request's answer, or the presentation could never
	// be one (no verifier or address, past the window, a code without a
	// challenge)
	codeReplayNotExact
	// unknown: the store could not be read when the wait for the answer
	// ended, so it is refused and revokes nothing
	codeReplayStoreUnread
)

// What the presentation of a code redeemed as redemption describes, which
// would have redeemed the code, is (see the file comment). Called outside the
// redemption's transaction. codeReplayExact keeps the answer for
// replayedResponse.
func (self *codeReplay) find(ctx context.Context, redemption *codeRedemption) codeReplayFinding {
	if !self.on() || !redemption.Challenged || self.settings.ReplayWindow <= server.NowUtc().Sub(redemption.RedeemTime) {
		return codeReplayNotExact
	}
	waitEnd := time.Now().Add(self.settings.PendingWaitTimeout)
	pollInterval := self.settings.PendingPollInterval
	var answer *codeReplayAnswer
	for {
		var (
			kept     bool
			storeErr error
		)
		answer, kept, storeErr = self.read(ctx)
		if answer != nil {
			break
		}
		if kept {
			// the answer to a request that differs from this one
			return codeReplayNotExact
		}
		if self.onPending != nil {
			self.onPending()
			self.onPending = nil
		}
		// the last read decides: an answer kept before it would have been
		// found, and one it could not read may be there
		notFound := codeReplayNotExact
		if storeErr != nil {
			notFound = codeReplayStoreUnread
		}
		remaining := time.Until(waitEnd)
		if remaining <= 0 {
			return notFound
		}
		wait := remaining
		if 0 < pollInterval {
			wait = min(pollInterval, remaining)
			pollInterval = min(2*pollInterval, max(pollInterval, self.settings.PendingPollMaxInterval))
		}
		select {
		case <-ctx.Done():
			return notFound
		case <-time.After(wait):
		}
	}
	if self.beforeLiveCheck != nil {
		self.beforeLiveCheck()
	}
	// the answer's refresh token must still be the grant's live token: once
	// the client has used or revoked it, the client has the answer, and its
	// code is never answered again. Read after the answer is opened, so a
	// revocation that commits before this read is never answered over.
	if answer.Response.RefreshToken != "" {
		live := false
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
				SELECT 1
				FROM oauth_refresh_token
				WHERE
					token_hash = $1 AND
					rotate_time IS NULL AND
					revoke_time IS NULL AND
					$2 < expire_time
				`,
				tokenHash(answer.Response.RefreshToken),
				server.NowUtc(),
			)
			server.WithPgResult(result, err, func() {
				live = result.Next()
			})
		})
		if !live {
			return codeReplayNotExact
		}
	}
	self.replayed = answer
	codeReplayCounter.WithLabelValues("replayed").Inc()
	return codeReplayExact
}

// Ends the presentation of a code redeemed as redemption describes, which
// would have redeemed the code but is not answered as an exact resend: the
// code was used twice, so the refresh family its redemption issued is revoked
// (rfc 6749 4.1.2), on a context the request's end does not cancel. A code
// whose exchange issued no refresh token has nothing to revoke.
func (self *codeReplay) revoke(ctx context.Context, redemption *codeRedemption) {
	if redemption.RefreshFamilyId == nil {
		codeReplayCounter.WithLabelValues("refused").Inc()
		return
	}
	revokeCtx := ctx
	if 0 < self.settings.RevokeTimeout {
		var cancel context.CancelFunc
		revokeCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), self.settings.RevokeTimeout)
		defer cancel()
	}
	RevokeRefreshTokenFamily(revokeCtx, *redemption.RefreshFamilyId)
	codeReplayCounter.WithLabelValues("revoked").Inc()
}

// The answer find found, with the time its access token has left.
func (self *codeReplay) replayedResponse() *TokenResponse {
	response := *self.replayed.Response
	response.ExpiresIn = max(0, int(time.Until(self.replayed.AccessExpireTime).Seconds()))
	return &response
}
