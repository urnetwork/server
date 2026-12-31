package model

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// A sign-in provider's identity token (Google, Apple, Microsoft, X) gives one
// thing: a session, an account, or a sign-in added to an account. It lives for
// up to an hour after that, and whoever read it on the way could show it too.
//
// The token is used up in the transaction that gives, so of two requests at once
// one gets something. A refusal that isn't about the token (a taken name, the
// session limit, a Team that signs in through its IdP alone) and the answer that
// the person has no account yet leave it as it was.
//
// The clients send a random secret with the token, the same with every request of
// one sign-in. The token's first request binds it, in presentSignInToken, before
// anything is done or told: from then on the token is taken only with that secret.
// A token that first came without one, from an older client, can't get one later.
// Where a client made the token's nonce from its secret (session.SignInNonce), the
// provider's signature binds it from the start.
//
// Three requests get an answer again with a token that was used up:
//   - the same request sent again, by its idempotency key: a sign-in;
//   - the first sign-in after the token made an account, with the token's secret:
//     a client whose sign-up lost its answer looks so whether the account was made;
//   - the same account adding the same sign-in again.
//
// Only hashes are kept, until the token has expired. A sign-in with a provider
// needs the table: without the database it is refused.

type signInTokenUseKind string

const (
	signInTokenUseLogin  signInTokenUseKind = "login"
	signInTokenUseCreate signInTokenUseKind = "create"
	signInTokenUseLink   signInTokenUseKind = "link"
)

// How long a row outlasts its token: the clocks of the servers that read `exp`
// differ by less.
const signInTokenUseExpireMargin = 5 * time.Minute

// A longer secret is no client's. It is refused before it is hashed.
const signInSecretMaxLength = 256

// The setting (settings.yml) that refuses a Google token without a nonce like any
// other token. While it is off such a token is taken again and counted
// (signInTokenAgainWithoutNonce): Google's library on Android may give the same
// token again after a sign-out, and clients that ask for no nonce are in use.
const signInGoogleWithoutNonceOnceSetting = "sign_in_google_without_nonce_once"

var signInGoogleWithoutNonceOnceOverride atomic.Pointer[bool]

var signInGoogleWithoutNonceOnceSet = sync.OnceValue(func() bool {
	once, _ := server.GetSettings()[signInGoogleWithoutNonceOnceSetting].(bool)
	return once
})

func signInGoogleWithoutNonceOnce() bool {
	if once := signInGoogleWithoutNonceOnceOverride.Load(); once != nil {
		return *once
	}
	return signInGoogleWithoutNonceOnceSet()
}

// What a request did with a token, as a metric label value: a closed set.
type signInTokenResult string

const (
	// used up by this request
	signInTokenUsed signInTokenResult = "used"
	// the same request again
	signInTokenRepeated signInTokenResult = "repeated"
	// the sign-in after the token made an account
	signInTokenChecked signInTokenResult = "checked"
	// used up before, and taken again because Google signed no nonce
	signInTokenAgainWithoutNonce signInTokenResult = "again_without_nonce"
	// refused: used up before
	signInTokenRefusedUsed signInTokenResult = "refused_used"
	// refused: without the secret it belongs to
	signInTokenRefusedSecret signInTokenResult = "refused_secret"
)

var signInTokenResults = []signInTokenResult{
	signInTokenUsed,
	signInTokenRepeated,
	signInTokenChecked,
	signInTokenAgainWithoutNonce,
	signInTokenRefusedUsed,
	signInTokenRefusedSecret,
}

var signInTokenUsesCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Name:      "sign_in_token_uses_total",
		Help:      "Identity tokens of the sign-in providers by provider and result: used, it gave a session, an account or a link; repeated, the same request again; checked, the sign-in after it made an account; again_without_nonce, a Google token without a nonce that was used up and was taken again (sign_in_google_without_nonce_once refuses it); refused_used, used up before; refused_secret, without the secret it first came with.",
	},
	[]string{"provider", "result"},
)

func init() {
	for _, provider := range []AuthType{AuthTypeGoogle, AuthTypeApple, AuthTypeMicrosoft, AuthTypeX} {
		for _, result := range signInTokenResults {
			signInTokenUsesCounter.WithLabelValues(string(provider), string(result))
		}
	}
	prometheus.MustRegister(signInTokenUsesCounter)
}

// A refusal of the token. The answer leads the person to a new sign-in.
type signInTokenRefusedError struct {
	result signInTokenResult
	// what the token was used for, "" for a token that wasn't used
	usedFor signInTokenUseKind
}

func (self *signInTokenRefusedError) Error() string {
	return "sign-in token " + string(self.result)
}

// The words of a refusal that sends the person back to the provider.
func signInAgainMessage(provider AuthType) string {
	switch provider {
	case AuthTypeGoogle:
		return "Your sign-in with Google has expired. Please sign in with Google again."
	case AuthTypeMicrosoft:
		return "Your sign-in with Microsoft has expired. Please sign in with Microsoft again."
	case AuthTypeX:
		return "Your sign-in with X has expired. Please sign in with X again."
	}
	return appleSignInExpiredMessage
}

// One request's use of a verified token. A nil one, of an identity that didn't
// come as a provider's token, holds nothing and refuses nothing.
type signInTokenUse struct {
	token    session.SignInToken
	provider AuthType
	kind     signInTokenUseKind
	secret   string
	// who may use the token again as this request does: a sign-in's idempotency
	// key, or the account that adds the sign-in. "" for nobody.
	by string
	// what became of the token in the last transaction
	result signInTokenResult
}

func newSignInTokenUse(kind signInTokenUseKind, authJwt *AuthJwt, secret *string, by string) *signInTokenUse {
	if authJwt.SignInToken == nil {
		return nil
	}
	use := &signInTokenUse{
		token:    *authJwt.SignInToken,
		provider: authJwt.AuthType,
		kind:     kind,
		by:       by,
	}
	if secret != nil {
		use.secret = *secret
	}
	return use
}

// The idempotency key of a request, "" for none. The router has checked it where
// it answers for the route (router/idempotency.go).
func signInRequestKey(clientSession *session.ClientSession) string {
	header := http.Header(clientSession.Header)
	for _, name := range []string{"X-UR-Idempotency-Key", "Idempotency-Key"} {
		if key := strings.Trim(strings.TrimSpace(header.Get(name)), `"`); key != "" {
			return key
		}
	}
	return ""
}

// The hash of a value that belongs to the token, nil for "". It is of no use with
// another token.
func (self *signInTokenUse) hash(name string, value string) []byte {
	if value == "" {
		return nil
	}
	sum := sha256.Sum256([]byte("urnetwork sign-in " + name + " v1\x00" + string(self.token.Hash[:]) + value))
	return sum[:]
}

// Whether the provider can give the token to the person's client again: it says
// so itself, by the nonce it signed, so nobody can claim it for another token.
func (self *signInTokenUse) mayComeAgain() bool {
	return self.provider == AuthTypeGoogle && self.token.Nonce == "" && !signInGoogleWithoutNonceOnce()
}

// The token's row.
type signInTokenRow struct {
	secretHash  []byte
	usedFor     signInTokenUseKind
	usedByHash  []byte
	checked     bool
	checkByHash []byte
}

func signInTokenHashesMatch(kept []byte, sent []byte) bool {
	return kept != nil && sent != nil && subtle.ConstantTimeCompare(kept, sent) == 1
}

// Whether the request's secret can be the one of the token's sign-in, by the token
// alone.
func (self *signInTokenUse) secretFitsToken() bool {
	if signInSecretMaxLength < len(self.secret) {
		return false
	}
	return !self.token.NonceNamesSecret() ||
		subtle.ConstantTimeCompare([]byte(self.token.Nonce), []byte(session.SignInNonce(self.secret))) == 1
}

// Whether the request holds the secret of the token's sign-in.
func (self *signInTokenUse) holdsSecret(row *signInTokenRow) bool {
	return self.secretFitsToken() &&
		(row.secretHash == nil || signInTokenHashesMatch(row.secretHash, self.hash("secret", self.secret)))
}

// What the request may do with the token as its row stands, or the refusal.
func (self *signInTokenUse) decide(row *signInTokenRow) (signInTokenResult, error) {
	mayComeAgain := self.mayComeAgain()
	if !mayComeAgain && !self.holdsSecret(row) {
		return signInTokenRefusedSecret, &signInTokenRefusedError{result: signInTokenRefusedSecret, usedFor: row.usedFor}
	}
	if row.usedFor == "" {
		return signInTokenUsed, nil
	}
	by := self.hash("request", self.by)
	switch {
	case row.usedFor == self.kind && signInTokenHashesMatch(row.usedByHash, by):
		return signInTokenRepeated, nil
	case self.kind == signInTokenUseLogin && row.usedFor == signInTokenUseCreate && !mayComeAgain && (row.secretHash != nil || self.token.NonceNamesSecret()):
		// holdsSecret matched it
		if !row.checked {
			return signInTokenChecked, nil
		}
		if signInTokenHashesMatch(row.checkByHash, by) {
			return signInTokenRepeated, nil
		}
	}
	if mayComeAgain {
		return signInTokenAgainWithoutNonce, nil
	}
	return signInTokenRefusedUsed, &signInTokenRefusedError{result: signInTokenRefusedUsed, usedFor: row.usedFor}
}

// The token's row, made with the request's secret when the token is shown for the
// first time. lock holds it until the transaction ends.
func (self *signInTokenUse) rowInTx(ctx context.Context, tx server.PgTx, lock bool) *signInTokenRow {
	var secretHash []byte
	if self.secretFitsToken() {
		secretHash = self.hash("secret", self.secret)
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO sign_in_token_use (token_hash, secret_hash, expire_time)
			VALUES ($1, $2, $3)
			ON CONFLICT (token_hash) DO NOTHING
		`,
		self.token.Hash[:],
		secretHash,
		self.token.ExpireTime.UTC().Add(signInTokenUseExpireMargin),
	))
	lockSql := ""
	if lock {
		lockSql = "FOR UPDATE"
	}
	row := &signInTokenRow{}
	var usedFor *string
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT secret_hash, use_kind, use_by_hash, checked, check_by_hash
			FROM sign_in_token_use
			WHERE token_hash = $1
		`+lockSql,
		self.token.Hash[:],
	).Scan(&row.secretHash, &usedFor, &row.usedByHash, &row.checked, &row.checkByHash))
	if usedFor != nil {
		row.usedFor = signInTokenUseKind(*usedFor)
	}
	return row
}

// Shows the token before the request does or tells anything: binds its secret, and
// refuses what useInTx would refuse. It uses nothing up.
func presentSignInToken(ctx context.Context, use *signInTokenUse) error {
	if use == nil {
		return nil
	}
	var refusal error
	server.Tx(ctx, func(tx server.PgTx) {
		use.result, refusal = use.decide(use.rowInTx(ctx, tx, false))
	}, server.TxReadCommitted)
	if refusal != nil {
		use.count()
	}
	return refusal
}

// Takes the token for what the transaction gives, and holds it until the
// transaction ends: a second request waits here, and then finds it used up. The
// caller calls useInTx once the transaction gives, and count once it committed.
func (self *signInTokenUse) takeInTx(ctx context.Context, tx server.PgTx) (err error) {
	if self == nil {
		return nil
	}
	self.result, err = self.decide(self.rowInTx(ctx, tx, true))
	return
}

// Refuses a repeat whose first request's effect is gone, unless the token may come
// again.
func (self *signInTokenUse) refuseRepeated() error {
	if self.mayComeAgain() {
		self.result = signInTokenAgainWithoutNonce
		return nil
	}
	self.result = signInTokenRefusedUsed
	return &signInTokenRefusedError{result: self.result, usedFor: self.kind}
}

// Uses up the token that takeInTx took.
func (self *signInTokenUse) useInTx(ctx context.Context, tx server.PgTx) {
	if self == nil {
		return
	}
	by := self.hash("request", self.by)
	switch self.result {
	case signInTokenUsed:
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE sign_in_token_use SET use_kind = $2, use_by_hash = $3 WHERE token_hash = $1`,
			self.token.Hash[:],
			string(self.kind),
			by,
		))
	case signInTokenChecked:
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE sign_in_token_use SET checked = true, check_by_hash = $2 WHERE token_hash = $1`,
			self.token.Hash[:],
			by,
		))
	}
}

// Whether the last transaction refused the token.
func (self *signInTokenUse) refused() bool {
	return self != nil && (self.result == signInTokenRefusedUsed || self.result == signInTokenRefusedSecret)
}

func (self *signInTokenUse) count() {
	if self == nil {
		return
	}
	signInTokenUsesCounter.WithLabelValues(string(self.provider), string(self.result)).Inc()
	if self.result == signInTokenAgainWithoutNonce {
		glog.Infof("[auth]a google sign-in token without a nonce was used up and came again (%s)\n", self.kind)
	}
}

// Removes the rows whose tokens have expired.
func RemoveExpiredSignInTokenUses(ctx context.Context, now time.Time) (removedCount int64) {
	server.MaintenanceTx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`DELETE FROM sign_in_token_use WHERE expire_time < $1`,
			now.UTC(),
		))
		removedCount = tag.RowsAffected()
	})
	return
}
