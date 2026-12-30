// Package routeidempotency is the api's table of idempotent routes: the
// routes that take idempotency keys (router/idempotency.go), each with its
// policy, and the facts of a route's credential and body that decide which
// policy fits it. The api puts each keyed route's record in front of its
// handler (api applyRouteIdempotency), and a hosted device's local api runs
// its in-process mints through the record of the same route (localclient), so
// both read the policy here. It is a package of its own because importing the
// api would link every api handler into the proxy.
package routeidempotency

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"time"

	"github.com/urnetwork/server/router"
)

// One route of the table: the policy of its keys, and the facts of its
// credential and body. The facts are the route's, keyed or not: the api's
// guard (api routeIdempotencyPolicyErrors) holds the policy to them, so a key
// added to a route that is listed for its facts alone takes the policy they
// call for.
type Entry struct {
	// A new instance of the route's policy on every call. Nil for a route that
	// takes no keys, listed for its facts alone.
	Policy func() *router.IdempotencyPolicy
	// The route is public, and its handler reads a credential when a request
	// carries one (router.WrapWithInputOptionalAuth and its kin,
	// model.AuthVerify). Its keys are scoped by
	// router.IdempotencyScopeCallerOrRoute, so a signed-out request and a
	// caller's never share a record, and a caller's answer never goes to a
	// request without its credential.
	OptionalCredential bool
	// The route is public, its request body holds a secret (a password, a
	// code, a seedphrase, a sign-in provider's token, an oauth client's secret
	// or grant), and its answer is a credential (a session token, a minted
	// client's token, an oauth token). Its keys fold the body into the record
	// key (FingerprintInRecordKey), so neither a 422 nor a replay tells
	// whoever holds a key whether a guessed body is the one that ran, without
	// the handler's own limits, and its answers are kept no longer than
	// router.DefaultCredentialIdempotencySettings keeps them.
	SecretBody bool
}

// Both deletions can cancel renewals and close a compute account. Keep the
// answer durably per person and membership. A fresh operation or an unkeyed
// request rechecks the live authority and remaining store obligations. After
// removal the sign-in no longer authenticates, so even a replay is refused.
func deletionPolicy() *router.IdempotencyPolicy {
	return &router.IdempotencyPolicy{
		Store:          router.PgIdempotencyStore(),
		Scope:          router.IdempotencyScopeCaller,
		BindMembership: true,
		Settings:       router.DefaultDurableIdempotencySettings(),
	}
}

// An act on the network's name. Its second run is refused, since the first ended
// the X sign-in or the claim that it names, so a repeat of a lost answer read as
// a failure. The answers are the person's own: an X sign-in's handle and proof
// are of the person who signed in, and only who claims a name reads the X
// account of the claim. So a key belongs to one member's sign-in, not to the
// network. Redis: a run again without the record changes nothing.
func networkNamePolicy() *router.IdempotencyPolicy {
	return &router.IdempotencyPolicy{
		Store:          router.RedisIdempotencyStore(),
		Scope:          router.IdempotencyScopeCaller,
		BindMembership: true,
		Settings:       router.DefaultIdempotencySettings(),
	}
}

// The table, by "METHOD pattern" (Key). A keyed request to a route with a
// policy runs at most once per caller and key, and its repeats get its first
// answer; a request without a key runs as before. The api's
// TestEveryIdempotentRouteIsServed fails for an entry with no route, and for
// a policy that does not fit its route or its facts.
//
// The store follows the route's stakes: Redis, which a request runs without
// when it is unavailable, for a message, a code or a mint; Postgres, which
// refuses with 503 when it is unavailable, for money. The scope follows the
// route's credential (api routeAccessFor): a route that reads no credential is
// scoped by the route alone, and a repeat must then present the same request
// content; a public route whose credential is optional (OptionalCredential)
// is scoped by the route without one and by the caller with one; every other
// route by its caller. A route whose body holds a secret and whose answer is
// a credential (SecretBody) folds the body into its record key and keeps its
// answers briefly.
var byRoute = map[string]Entry{
	"POST /auth/network-delete": {Policy: deletionPolicy},
	"POST /network/team-delete": {Policy: deletionPolicy},

	// mails or texts a verification code: the address's live code again, or a
	// new one that voids the code sent before it (model auth_code_resend.go).
	// A second operation mails the code again while it is live, which leaves
	// the first message's code working, and spends a second of the address's
	// daily code sends.
	"POST /auth/verify-send": {
		Policy: func() *router.IdempotencyPolicy {
			return &router.IdempotencyPolicy{
				Store:    router.RedisIdempotencyStore(),
				Scope:    router.IdempotencyScopeRoute,
				Settings: router.DefaultIdempotencySettings(),
			}
		},
	},
	// mints a client and its token; may settle an x402 payment first. A
	// hosted device's local mints run through this route's record too
	// (localclient Authority.idempotentAuthNetworkClient).
	"POST /network/auth-client": {
		Policy: func() *router.IdempotencyPolicy {
			return &router.IdempotencyPolicy{
				Store:              router.RedisIdempotencyStore(),
				Scope:              router.IdempotencyScopeCaller,
				FingerprintHeaders: router.X402FingerprintHeaders(),
				Settings:           router.DefaultIdempotencySettings(),
			}
		},
	},
	// credits a balance code's data or Pro year to the caller's network
	"POST /subscription/redeem-balance-code": {
		Policy: func() *router.IdempotencyPolicy {
			return &router.IdempotencyPolicy{
				Store:    router.PgIdempotencyStore(),
				Scope:    router.IdempotencyScopeCaller,
				Settings: router.DefaultDurableIdempotencySettings(),
			}
		},
	},

	// group A: messages and codes (api route_idempotency_messages_db_test.go).
	// Every run of these sends an email, a text or a Slack post, or mints a
	// code, and none of those providers takes an idempotency key: the record
	// is the only guard against a second send. A send that fails or times out
	// still ends in a 200 answer (a send_failed code, or the addresses a
	// disconnect code did reach), which the record keeps, so a repeat does not
	// send again. The exception is password-reset asked without result_errors,
	// as verify-send: it answers 502, which gives the key back, and its repeat
	// sends again, as before the key. A Slack post follows the answer, so its
	// outcome never reaches the record. Each entry says what a second
	// operation does, under a new key or none; the model keeps its invariants
	// then too.

	// mails or texts a password reset code: the address's live code again, or
	// a new one that voids the code sent before it (model auth_code_resend.go).
	// A second operation mails the code again while it is live, which leaves
	// the first message's code working, and spends a second of the address's
	// daily code sends.
	"POST /auth/password-reset": {
		Policy: func() *router.IdempotencyPolicy {
			return &router.IdempotencyPolicy{
				Store:    router.RedisIdempotencyStore(),
				Scope:    router.IdempotencyScopeRoute,
				Settings: router.DefaultIdempotencySettings(),
			}
		},
	},
	// a verified account: a new session and its token. An unverified one: a
	// verification code mailed or texted, the address's live code again or a
	// new one that voids the code before it. The body holds the password and
	// the answer a session token, so the body is folded into the record key and
	// the answer kept briefly (SecretBody). A second operation starts a second
	// session, under the network's session cap, or mails the live code again.
	"POST /auth/login-with-password": {
		SecretBody: true,
		Policy: func() *router.IdempotencyPolicy {
			return &router.IdempotencyPolicy{
				Store:                  router.RedisIdempotencyStore(),
				Scope:                  router.IdempotencyScopeRoute,
				FingerprintInRecordKey: true,
				Settings:               router.DefaultCredentialIdempotencySettings(),
			}
		},
	},
	// mails a code to the current and the new email, voids the codes of the
	// change before it, owes a security notice, and spends one of the
	// account's three changes a day. A second operation is a second change: it
	// replaces the first, whose codes stop working, owes a second notice and
	// spends a second change.
	"POST /auth/email-change": {
		Policy: func() *router.IdempotencyPolicy {
			return &router.IdempotencyPolicy{
				Store:    router.RedisIdempotencyStore(),
				Scope:    router.IdempotencyScopeCaller,
				Settings: router.DefaultIdempotencySettings(),
			}
		},
	},
	// mails the payout wallet disconnect code to every sign-in email, voids
	// the code before it, and spends one of five codes a day. A second
	// operation mails a second code, which voids the first, and spends a
	// second code.
	"POST /sn/wallet/disconnect-code": {
		Policy: func() *router.IdempotencyPolicy {
			settings := router.DefaultIdempotencySettings()
			// one send after another to as many as 8 sign-in emails
			// (model securityNoticeMaxRecipients), each bounded by the default 15
			// s send timeout (controller DefaultAccountMessageSendTimeout): two
			// minutes when every send times out, which the claim outlasts
			settings.ClaimTimeout = 3 * time.Minute
			return &router.IdempotencyPolicy{
				Store:    router.RedisIdempotencyStore(),
				Scope:    router.IdempotencyScopeCaller,
				Settings: settings,
			}
		},
	},
	// mints a bearer auth code; an answer lost leaves a live code nobody
	// holds, counted against the network's 500 active codes. A second
	// operation mints a second code, within the 500. The answer is a
	// credential, so it is kept as briefly as the credential settings keep
	// one (owner decision, 2026-12-11).
	"POST /auth/code-create": {
		Policy: func() *router.IdempotencyPolicy {
			return &router.IdempotencyPolicy{
				Store:    router.RedisIdempotencyStore(),
				Scope:    router.IdempotencyScopeCaller,
				Settings: router.DefaultCredentialIdempotencySettings(),
			}
		},
	},
	// stores a sales lead and posts it to the sales Slack channel. A second
	// operation is a second lead, stored and posted.
	"POST /services/contact-sales": {
		Policy: func() *router.IdempotencyPolicy {
			return &router.IdempotencyPolicy{
				Store:    router.RedisIdempotencyStore(),
				Scope:    router.IdempotencyScopeRoute,
				Settings: router.DefaultIdempotencySettings(),
			}
		},
	},
	// posts a Friends of the Network application to the sales Slack channel.
	// A second operation is a second application, posted again.
	"POST /friends/apply": {
		Policy: func() *router.IdempotencyPolicy {
			return &router.IdempotencyPolicy{
				Store:    router.RedisIdempotencyStore(),
				Scope:    router.IdempotencyScopeRoute,
				Settings: router.DefaultIdempotencySettings(),
			}
		},
	},
	// stores a feedback, whose id names the log upload that follows it. A
	// second operation is a second feedback, with an id of its own.
	"POST /feedback/send-feedback": {
		Policy: func() *router.IdempotencyPolicy {
			return &router.IdempotencyPolicy{
				Store:    router.RedisIdempotencyStore(),
				Scope:    router.IdempotencyScopeCaller,
				Settings: router.DefaultIdempotencySettings(),
			}
		},
	},
	// end of group A

	// group B: mints and secrets. Each mints a credential, a secret, a code or
	// a session, or spends a quota a repeat must not spend again. Before the
	// key a resend ran again: it minted another, moved again, or was refused,
	// and the first answer, which nothing shows again, was lost. Redis, scoped
	// to the caller where the route reads a credential and to the route where
	// it reads none; Postgres for a mint whose run again destroys the secret
	// the first answer handed out (owner decision, 2026-12-11). A
	// route-scoped answer that holds a credential, and an answer in Postgres,
	// is kept as briefly as DefaultCredentialIdempotencySettings keeps one.
	// Each entry names its second effect: what a second operation of the same
	// request, under another key or none, does. Each leaves the model's
	// invariants intact (api route_idempotency_group_b_model_db_test.go).

	// a network API key, of which only the digest is stored: a lost answer
	// left a live key nobody holds. A second operation mints a second key;
	// both are live until removed.
	"POST /account/api-key": {
		Policy: func() *router.IdempotencyPolicy {
			return &router.IdempotencyPolicy{
				Store:    router.RedisIdempotencyStore(),
				Scope:    router.IdempotencyScopeCaller,
				Settings: router.DefaultIdempotencySettings(),
			}
		},
	},
	// the user's first seedphrase, shown once. A second operation is answered
	// that a seedphrase exists, and makes none.
	"POST /auth/generate-seedphrase": {
		Policy: func() *router.IdempotencyPolicy {
			return &router.IdempotencyPolicy{
				Store:    router.RedisIdempotencyStore(),
				Scope:    router.IdempotencyScopeCaller,
				Settings: router.DefaultIdempotencySettings(),
			}
		},
	},
	// a new seedphrase, shown once. A second operation replaces it again, so
	// the phrase in the first answer stops signing in, and spends another of
	// the day's five; one phrase is live at a time. In Postgres: a record
	// Redis lost in a failover, or a Redis outage, let a repeat of the key run
	// again and destroy the phrase its first answer handed out.
	"POST /auth/regenerate-seedphrase": {
		Policy: func() *router.IdempotencyPolicy {
			return &router.IdempotencyPolicy{
				Store:    router.PgIdempotencyStore(),
				Scope:    router.IdempotencyScopeCaller,
				Settings: router.DefaultDurableCredentialIdempotencySettings(),
			}
		},
	},
	// a proxy's new WireGuard key pair, address and shared secret, shown once.
	// A second operation is refused by the minute's limit, or past it makes
	// another config and demotes the first; one config is current at a time.
	// In Postgres, as regenerate-seedphrase: a repeat that ran again lost the
	// config the first answer handed out.
	"POST /network/proxy/wg-config": {
		Policy: func() *router.IdempotencyPolicy {
			return &router.IdempotencyPolicy{
				Store:    router.PgIdempotencyStore(),
				Scope:    router.IdempotencyScopeCaller,
				Settings: router.DefaultDurableCredentialIdempotencySettings(),
			}
		},
	},
	// a proxy's new OpenVPN profile: its key pair, certificate and tls-crypt-v2
	// key, shown once. A second operation is refused by the minute's limit,
	// or past it makes another profile, and with revoke_previous revokes the
	// one the first answer handed out. The sealed download commits with the
	// rotation so a lost response can be retrieved with its key.
	"POST /network/proxy/openvpn-profile": {
		Policy: func() *router.IdempotencyPolicy {
			return &router.IdempotencyPolicy{
				Store:                router.PgIdempotencyStore(),
				Scope:                router.IdempotencyScopeCaller,
				RecordsInTransaction: true,
				Settings:             router.DefaultDurableCredentialIdempotencySettings(),
			}
		},
	},
	// a proxy's new unique exit. A second operation is refused by the
	// minute's limit, or past it moves the proxy again and spends another of
	// the day's rotations; the proxy holds one exit, whose egress no other
	// unique-exit proxy of the network holds.
	"POST /network/proxy/rotate-exit": {
		Policy: func() *router.IdempotencyPolicy {
			return &router.IdempotencyPolicy{
				Store:    router.RedisIdempotencyStore(),
				Scope:    router.IdempotencyScopeCaller,
				Settings: router.DefaultIdempotencySettings(),
			}
		},
	},
	// the calling device's new unique exit, with the proxy's limits and second
	// effect
	"POST /network/client-exit/rotate": {
		Policy: func() *router.IdempotencyPolicy {
			return &router.IdempotencyPolicy{
				Store:    router.RedisIdempotencyStore(),
				Scope:    router.IdempotencyScopeCaller,
				Settings: router.DefaultIdempotencySettings(),
			}
		},
	},
	// a share code for one of the network's devices. A second operation mints
	// a second code; both are live until a network adds one.
	"POST /device/create-share-code": {
		Policy: func() *router.IdempotencyPolicy {
			return &router.IdempotencyPolicy{
				Store:    router.RedisIdempotencyStore(),
				Scope:    router.IdempotencyScopeCaller,
				Settings: router.DefaultIdempotencySettings(),
			}
		},
	},
	// an adopt code and its secret, for anyone, within the budget of the
	// caller's client network and of all callers (model
	// device_adopt_code_limit.go). A second operation mints a second code and
	// secret, both live for their 15 minutes, and spends a second of the
	// budgets, or is refused 429, which the record does not keep.
	"POST /device/create-adopt-code": {
		Policy: func() *router.IdempotencyPolicy {
			return &router.IdempotencyPolicy{
				Store:    router.RedisIdempotencyStore(),
				Scope:    router.IdempotencyScopeRoute,
				Settings: router.DefaultCredentialIdempotencySettings(),
			}
		},
	},
	// mints the adopted device's client and token once for the code and
	// secret in the body: a resend was answered "Invalid code.", and the
	// minted client's token was lost. A second operation is answered
	// "Invalid code." and mints nothing.
	"POST /device/confirm-adopt": {
		SecretBody: true,
		Policy: func() *router.IdempotencyPolicy {
			return &router.IdempotencyPolicy{
				Store:                  router.RedisIdempotencyStore(),
				Scope:                  router.IdempotencyScopeRoute,
				FingerprintInRecordKey: true,
				Settings:               router.DefaultCredentialIdempotencySettings(),
			}
		},
	},
	// a lag.dev guest network, client and token, against the caller's /24
	// (/48) limit. A second operation makes a second guest, or is refused by
	// the limit.
	"POST /lag/session": {
		Policy: func() *router.IdempotencyPolicy {
			return &router.IdempotencyPolicy{
				Store:    router.RedisIdempotencyStore(),
				Scope:    router.IdempotencyScopeRoute,
				Settings: router.DefaultCredentialIdempotencySettings(),
			}
		},
	},
	// a track and its signed tickets, against the client's and the caller's
	// /24 (/48) limits. A second operation makes a second track, or is
	// refused by a limit; a reissue of one track is refused once its dots
	// reconnected.
	"POST /lag/track": {
		Policy: func() *router.IdempotencyPolicy {
			return &router.IdempotencyPolicy{
				Store:    router.RedisIdempotencyStore(),
				Scope:    router.IdempotencyScopeCaller,
				Settings: router.DefaultIdempotencySettings(),
			}
		},
	},
	// a drift test and its token, against the network's limit. A second
	// operation allocates a second test, or is refused by the limit.
	"POST /lag/drift-test": {
		Policy: func() *router.IdempotencyPolicy {
			return &router.IdempotencyPolicy{
				Store:    router.RedisIdempotencyStore(),
				Scope:    router.IdempotencyScopeCaller,
				Settings: router.DefaultIdempotencySettings(),
			}
		},
	},
	// a drift test's next run and its tickets, for the token in the body,
	// against its runs and the caller's /24 (/48) limits. A second operation
	// is answered busy while the run is under way, and starts the next run
	// after it. The body holds the drift test's token, and the answer the
	// run's signed tickets (SecretBody).
	"POST /lag/drift-test/start": {
		SecretBody: true,
		Policy: func() *router.IdempotencyPolicy {
			return &router.IdempotencyPolicy{
				Store:                  router.RedisIdempotencyStore(),
				Scope:                  router.IdempotencyScopeRoute,
				FingerprintInRecordKey: true,
				Settings:               router.DefaultCredentialIdempotencySettings(),
			}
		},
	},
	// an SSO, wallet or seedphrase sign-in mints a session per request
	// against the network's session cap. A second operation mints a second
	// session within the cap; a wallet's is refused, its challenge spent.
	"POST /auth/login": {
		SecretBody: true,
		Policy: func() *router.IdempotencyPolicy {
			return &router.IdempotencyPolicy{
				Store:                  router.RedisIdempotencyStore(),
				Scope:                  router.IdempotencyScopeRoute,
				FingerprintInRecordKey: true,
				Settings:               router.DefaultCredentialIdempotencySettings(),
			}
		},
	},
	// probes the caller back and spends the client's, the address's and the
	// account's activation budgets; its handler runs as long as its probe
	// (extender_activate.go). A second operation probes again and spends each
	// budget once more, or is refused by one, and stores the same extender and
	// address again.
	"POST /network/extender-activate": {
		Policy: func() *router.IdempotencyPolicy {
			return &router.IdempotencyPolicy{
				Store:    router.RedisIdempotencyStore(),
				Scope:    router.IdempotencyScopeCaller,
				Settings: extenderActivateIdempotencySettings(),
			}
		},
	},
	// end of group B

	// group C: money (moneyIdempotencyPolicy). Each names what it makes, and
	// what a second operation makes: the user trying again after an outcome it
	// never learned, with a new key, or copies sent without a key. The model
	// keeps every invariant either way (controller/money_idempotency_route_db_test.go).

	// a Gamma purchase, which the biller charges to the account's deposit.
	// Second operation: a plan or data pack for the account is handed its open
	// purchase again (one per item, gamma_payment_intent_reusable); a code is
	// a second purchase, charged only when the deposit also covers it. The
	// answer commits with the purchase (gammaPurchaseStart.issue): a copy that
	// ends after its commit leaves its answer, and one that ended before it
	// committed nothing, so a repeat takes its claim over once it ends
	"POST /pay/gamma/intent": {
		Policy: func() *router.IdempotencyPolicy {
			policy := moneyIdempotencyPolicy(router.IdempotencyScopeCaller)()
			policy.RecordsInTransaction = true
			return policy
		},
	},
	// claims a payer hotkey's direct payments, as data or a plan period.
	// Second operation: one signed challenge claims once for each plan, and
	// the claim it made answers it again; a new challenge claims what is left
	"POST /pay/gamma/claim": {Policy: moneyIdempotencyPolicy(router.IdempotencyScopeCaller)},
	// a gift order paid from the account's Gamma deposit. Second operation: a
	// second order, which voids the first order's purchase while it is open,
	// so the deposit pays one; while the first's spend is in flight, or once it
	// is paid, it is a second purchase, charged after it when the deposit covers
	// it. The answer, the order
	// and its purchase, commits with the purchase (gammaPurchaseStart.issue),
	// as /pay/gamma/intent's: a copy that ends after its commit leaves the
	// order for its repeats, and one that ended before it committed no
	// purchase, so a repeat takes its claim over once it ends. An app that
	// never got the answer re-checks with GET /pay/gift/gamma-orders, a read,
	// before it gives again
	"POST /pay/gift/gamma-intent": {
		Policy: func() *router.IdempotencyPolicy {
			policy := moneyIdempotencyPolicy(router.IdempotencyScopeCaller)()
			policy.RecordsInTransaction = true
			return policy
		},
	},
	// two Stripe subscriptions, each with its first invoice's payment intent,
	// and an ephemeral key. Second operation: another incomplete pair; the
	// app confirms the one it shows, and Stripe expires the rest unpaid
	"POST /stripe/payment-intent": {Policy: moneyIdempotencyPolicy(router.IdempotencyScopeCaller)},
	// a payable Stripe Checkout Session. Second operation: another open
	// session; one paid session is one purchase, and an unpaid one expires
	"POST /stripe/create-checkout-session": {Policy: moneyIdempotencyPolicy(router.IdempotencyScopeCaller)},
	// a Stripe subscription for the payment sheet. Second operation: a new
	// subscription, and the first, still pending, is canceled: one sheet to pay
	"POST /subscription/stripe/payment-sheet": {Policy: moneyIdempotencyPolicy(router.IdempotencyScopeCaller)},
	// a monthly card plan's change to yearly, charged to its card. Second
	// operation: the same confirmed amount finds its change done, and charges
	// nothing more
	"POST /subscription/stripe/plan-change": {Policy: moneyIdempotencyPolicy(router.IdempotencyScopeCaller)},
	// a data pack's Checkout Session; reads no credential. Second operation:
	// another open session; each paid session is one code
	"POST /pay/data/checkout": {Policy: moneyIdempotencyPolicy(router.IdempotencyScopeRoute)},
	// a gift order and its Checkout Session; an optional bearer names the
	// referring network. Second operation: a second order and session; each
	// paid session is one order
	"POST /pay/gift/checkout": {
		OptionalCredential: true,
		Policy:             moneyIdempotencyPolicy(router.IdempotencyScopeCallerOrRoute),
	},
	// a Circle user token and the challenge that sets up the user's wallet.
	// Second operation: another token and challenge for the same Circle user,
	// whose one wallet the challenge the app completes sets up
	"POST /wallet/circle-init": {Policy: moneyIdempotencyPolicy(router.IdempotencyScopeCaller)},
	// a crypto invoice for the caller's network. Second operation: the open
	// invoice of the purchase handed out again (crypto_payment_intent_reusable)
	"POST /pay/crypto/intent": {Policy: refundCodeIdempotencyPolicy(router.IdempotencyScopeCaller)},
	// a crypto invoice for a named network or a code; reads no credential.
	// Second operation: a second invoice and pool address, for a named
	// network as for a code (a name is no credential, so no open invoice is
	// handed out again), and an unpaid one expires
	"POST /pay/data/crypto-intent": {Policy: refundCodeIdempotencyPolicy(router.IdempotencyScopeRoute)},
	// a gift order and its crypto invoice; an optional bearer names the
	// referring network. Second operation: a second order and invoice; each
	// paid invoice is one order
	"POST /pay/gift/crypto-intent": {
		OptionalCredential: true,
		Policy:             refundCodeIdempotencyPolicy(router.IdempotencyScopeCallerOrRoute),
	},
	// re-prices an invoice, named by its status token; reads no credential.
	// Second operation: the same invoice re-priced again
	"POST /pay/crypto/requote": {Policy: refundCodeIdempotencyPolicy(router.IdempotencyScopeRoute)},
	// a Solana Pay intent and its unique amount. Second operation: the
	// client's reference is the intent's key, so the same reference is
	// refused and makes nothing
	"POST /solana/payment-intent": {Policy: refundCodeIdempotencyPolicy(router.IdempotencyScopeCaller)},
	// the same for a data pack, without signing in; reads no credential
	"POST /pay/data/solana-intent": {Policy: refundCodeIdempotencyPolicy(router.IdempotencyScopeRoute)},
	// a payment id. Second operation: another payment id, within the
	// network's five an hour
	"POST /subscription/create-payment-id": {Policy: moneyIdempotencyPolicy(router.IdempotencyScopeCaller)},
	// verify a store or card purchase and credit it. Second operation: the
	// purchase token, transaction or invoice credits once, and a repeat is
	// answered already_credited
	"POST /subscription/verify-play-purchase":     {Policy: moneyIdempotencyPolicy(router.IdempotencyScopeCaller)},
	"POST /subscription/verify-apple-transaction": {Policy: moneyIdempotencyPolicy(router.IdempotencyScopeCaller)},
	"POST /subscription/verify-stripe-checkout":   {Policy: moneyIdempotencyPolicy(router.IdempotencyScopeCaller)},
	// settles an x402 payment and grants it; the payment headers are part of
	// the request. Second operation: a signed authorization settles once, so
	// the same payment grants nothing more
	"POST /x402/purchase": {
		Policy: func() *router.IdempotencyPolicy {
			policy := moneyIdempotencyPolicy(router.IdempotencyScopeCaller)()
			policy.FingerprintHeaders = router.X402FingerprintHeaders()
			return policy
		},
	},
	// queues the network's one TAO transfer to its fleet deployment. Second
	// operation: refused, and queues nothing
	"POST /sn/fleet/top-up": {Policy: moneyIdempotencyPolicy(router.IdempotencyScopeCaller)},
	// queues a claim of the coldkey's relay payout now. Second operation:
	// answered as requested, and queues nothing
	"POST /sn/claim-relay/claim-now": {Policy: moneyIdempotencyPolicy(router.IdempotencyScopeCaller)},
	// end of group C

	// ----- group D: analytics and reports -----
	// Group D keys one route, POST /network/remove-clients, below. The rest of
	// group D is idempotent through a natural key, kept by the model, and takes
	// no key here. Each route's second operation (a new id, or none) is
	// declared with it:
	//   - POST /client/events: each event by the event_id it carries, within
	//     the caller's network and client: it is stored under an id derived
	//     from the three (controller.clientEventStoredId; ON CONFLICT
	//     (event_id) DO NOTHING). A second event is stored; a network has one
	//     connect.first and one welcome offer decision per surface however many
	//     batches carry them (model.AddOnboardingEventsOnce).
	//   - POST /onboarding/click: each event of a click by the click_id it
	//     carries. A second click writes its events again; the welcome offer's
	//     App Store code is drawn once per network.
	//   - POST /updates/brevo: a delivery event by Brevo's message id, event,
	//     link and time (BrevoWebhookArgs.eventIdFor). A redelivery stores and
	//     counts nothing again; the suppressions and exits it sets are set again
	//     to the same state.
	//   - POST /log/{id}/upload: by its feedback. An upload that finished is
	//     answered as done; a cut-off one uploads again under the network's one
	//     row of the 5-minute bucket; another feedback's upload in that bucket is
	//     refused, as before.
	//   - POST /account/change-name, /account/claim-name, /network/user/update
	//     (one rename, model.NetworkUpdate): a rename to the name held is
	//     answered as done and spends no attempt; renames take turns on the
	//     network's row, so the day's budget holds.
	//   - POST /client/crash-reports: by report_id, once per stored day and the
	//     day before it (model.StoreCrashReport); a copy that crosses midnight
	//     at the same time as its first send can be stored under both days.
	//   - POST /device/add: by its code. An add of a code the caller's network
	//     holds already is answered as the add that took it, and spends none of
	//     the network's attempts (model.DeviceAdd); another network's add of
	//     it is refused, and spends one, as before.

	// reserves its clients' count of the deployment's hourly bulk removal
	// budget, again for a resend of clients it already removed. A body as
	// large as the route takes is keyed too. A second removal, under another
	// key or none, removes nothing more and reserves again; reservations take
	// turns (model.ReserveBulkClientRemovalSlot), so the hourly budget holds.
	"POST /network/remove-clients": {
		Policy: func() *router.IdempotencyPolicy {
			settings := router.DefaultIdempotencySettings()
			settings.MaxRequestBodyByteCount = router.JsonRequestMaxByteCount()
			return &router.IdempotencyPolicy{
				Store:    router.RedisIdempotencyStore(),
				Scope:    router.IdempotencyScopeCaller,
				Settings: settings,
			}
		},
	},
	// ----- end group D -----

	// routes no group covered (owner decision 12, 2026-12-11; api
	// route_idempotency_uncovered_db_test.go). A resend ran again, and its
	// answer told the caller something false: a confirmation or a disconnect
	// that had completed was answered "start again", a seedphrase sign-up made
	// a second network whose phrase only the resend's answer held, and a
	// product-updates address whose confirmation had just gone out was
	// answered rate_limited. Redis, where a run again destroys no secret and
	// spends no money; network-create records in Postgres. Scoped by the
	// caller, but network-create, which reads no credential, by the route
	// alone. Each entry says what a second operation does, under a new key or
	// none; the model keeps its invariants then too.

	// confirms the waiting email change with one or both of its codes; with
	// both, makes the change, which ends it, and signs out the account's other
	// sessions. A second operation confirms a right code again and spends
	// another try with a wrong one; once the change is made it is answered
	// no_change. The change is made once, and its sign-out runs once, under
	// the change's own operation id (model.EmailChangeSignOutOperationId).
	"POST /auth/email-change/confirm": {
		Policy: func() *router.IdempotencyPolicy {
			return &router.IdempotencyPolicy{
				Store:    router.RedisIdempotencyStore(),
				Scope:    router.IdempotencyScopeCaller,
				Settings: router.DefaultIdempotencySettings(),
			}
		},
	},
	// uses up the emailed code and removes the payout wallets connected
	// without a consent, owing the payout wallet notice. A second operation
	// is answered code_expired: the code is used up in the change's
	// transaction (model.DisconnectStWallets), so it disconnects once.
	"POST /sn/wallet/disconnect": {
		Policy: func() *router.IdempotencyPolicy {
			return &router.IdempotencyPolicy{
				Store:    router.RedisIdempotencyStore(),
				Scope:    router.IdempotencyScopeCaller,
				Settings: router.DefaultIdempotencySettings(),
			}
		},
	},
	// a network and its admin for the sign-in the body names, with the new
	// network's token, and for a seedphrase sign-up its phrase, shown once.
	// Reads no credential. The body holds a password, a sign-in provider's
	// token or a wallet's signature, and the answer is a credential, so the
	// body is part of the record key and the answer is kept briefly
	// (SecretBody). In Postgres (owner decision, 2026-12-12): a record Redis
	// lost in a failover, or a Redis outage, let a repeat of the key run
	// again, and a seedphrase sign-up's second network left the first, with
	// its phrase and any balance code it redeemed, to nobody. A second
	// operation of a seedphrase sign-up makes a second network and phrase
	// within its source's daily budget, which copies sent together cannot pass
	// (server.CheckNetworkCreateIpRateLimit); of an email, sign-in provider or
	// wallet sign-up it is refused: the name or the account is taken, or the
	// wallet's challenge spent.
	"POST /auth/network-create": {
		SecretBody: true,
		Policy: func() *router.IdempotencyPolicy {
			return &router.IdempotencyPolicy{
				Store:                  router.PgIdempotencyStore(),
				Scope:                  router.IdempotencyScopeRoute,
				FingerprintInRecordKey: true,
				Settings:               router.DefaultDurableCredentialIdempotencySettings(),
			}
		},
	},
	// sets the product updates tick; with an address, records its consent
	// and has its confirmation mailed. A second operation with the address
	// still waiting has the confirmation mailed again, or within a minute of
	// it, or past the day's limit, is answered rate_limited; one consent of
	// the address is recorded, as copies sent together take turns
	// (model.LockNetworkProductUpdatesEmailInTx).
	"POST /preferences/set-preferences": {
		Policy: func() *router.IdempotencyPolicy {
			return &router.IdempotencyPolicy{
				Store:    router.RedisIdempotencyStore(),
				Scope:    router.IdempotencyScopeCaller,
				Settings: router.DefaultIdempotencySettings(),
			}
		},
	},
	// end of the routes no group covered

	// the acts on the network's name (networkNamePolicy). Each names what a
	// second operation is answered.

	// ends the sign-in at X and makes its proof. Second operation: expired
	"POST /network/name/x-finish": {Policy: networkNamePolicy},
	// takes or claims the name, and spends the proof. Second operation: expired
	"POST /network/name/claim": {Policy: networkNamePolicy},
	// ends the network's own claim. Second operation: settled
	"POST /network/name/claim-cancel": {Policy: networkNamePolicy},
	// renames the network and lets the claimed name go. Second operation:
	// refused, the claim has ended; with check_only it only reads
	"POST /network/name/hand-over": {Policy: networkNamePolicy},
	// objects, and opens a person's case. Second operation: settled, and opens
	// no other case
	"POST /network/name/object": {Policy: networkNamePolicy},
	// end of the acts on the network's name

	// The routes that take no keys, listed for their facts: a key added to
	// one of them takes the policy they call for.

	// a live network token of the verified network renews its own session;
	// any other bearer is served signed out (model.AuthVerify). The body holds
	// the code, and the answer the network's token.
	"POST /auth/verify": {OptionalCredential: true, SecretBody: true},
	// the caller's network's tier and welcome offer
	"POST /pay/crypto/quote": {OptionalCredential: true},
	// voids a Gamma gift order's purchase, named by the order's token or,
	// without one, by the bearer of the network that pays it; a repeat finds
	// it voided and answers the same (naturally idempotent)
	"POST /pay/gift/gamma-cancel": {OptionalCredential: true},
	// the caller's own row
	"POST /stats/points-leaderboard": {OptionalCredential: true},
	// the network's name: a claim by right, a report and a case know their
	// caller's network where a credential is sent. An act_id in each body
	// makes a repeat count once.
	"POST /names/claim":    {OptionalCredential: true},
	"POST /names/report":   {OptionalCredential: true},
	"POST /names/case":     {OptionalCredential: true},
	"POST /names/case-act": {OptionalCredential: true},
	// a request with exit_class is answered for its caller, and the Quality
	// pool follows the plan of the network the credential names
	"POST /network/find-providers2": {OptionalCredential: true},
	// the body holds the reset code and the new password
	"POST /auth/password-set": {SecretBody: true},
	// the body holds an auth code, and the answer the network's token
	"POST /auth/code-login": {SecretBody: true},
	// the body holds an oauth client's secret or grant, and the answer an
	// oauth token
	"POST /oauth/token": {SecretBody: true},
}

// The policy of a money route: records in Postgres, refused with 503 when
// Postgres is unavailable, and kept a day, as long as Stripe keeps the
// provider keys a handler derives from its request's
// (router.IdempotencyProviderKey). The scope follows the route's credential:
// a route that reads none is scoped by the route, a route whose credential is
// optional by the caller or the route.
func moneyIdempotencyPolicy(scope router.IdempotencyScope) func() *router.IdempotencyPolicy {
	return func() *router.IdempotencyPolicy {
		return &router.IdempotencyPolicy{
			Store:    router.PgIdempotencyStore(),
			Scope:    scope,
			Settings: router.DefaultDurableIdempotencySettings(),
		}
	}
}

// refundCodeIdempotencyPolicy is moneyIdempotencyPolicy for a route whose
// answer may carry a payment's refund code (refund_code): the record keeps
// the answer without it (withoutRefundCode), so the code is never kept a day
// beside the caller its record is scoped by, which would tie the payment to
// the account again. The first request gets the code; a repeat of a lost
// answer gets the rest, and the client reads the code from the invoice's
// status, which shows it while the invoice is open (the sdk's invoice does).
func refundCodeIdempotencyPolicy(scope router.IdempotencyScope) func() *router.IdempotencyPolicy {
	return func() *router.IdempotencyPolicy {
		policy := moneyIdempotencyPolicy(scope)()
		policy.RecordedBody = withoutRefundCode
		return policy
	}
}

// withoutRefundCode is the answer as its record keeps it: byte for byte the
// answer, but for the value of each refund_code holding a code, at any depth
// (the invoice's, and its embedded status's while the invoice is open), which
// becomes "" in place. A repeat is answered with the first answer's bytes
// whenever the answer held no code (every invoice made without
// shows_refund_code, so every older client's), and otherwise with those bytes
// less the codes: the record never re-encodes the answer, whose key order
// and empty fields a client may compare. Any other body, or one that does not
// parse, as it is.
func withoutRefundCode(body []byte) []byte {
	codes := refundCodeValueSpans(body)
	if len(codes) == 0 {
		return body
	}
	recorded := make([]byte, 0, len(body))
	at := 0
	for _, code := range codes {
		recorded = append(recorded, body[at:code[0]]...)
		recorded = append(recorded, `""`...)
		at = code[1]
	}
	return append(recorded, body[at:]...)
}

// The byte spans of the non-empty string values of every refund_code key in a
// JSON document, in order; none when it does not parse. Every document
// json.Valid accepts parses, whatever its numbers.
func refundCodeValueSpans(body []byte) (spans [][2]int) {
	type container struct {
		object  bool
		wantKey bool
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	// a number stays its text (json.Number): read as a float64, one outside
	// its range (1e400) would end the scan, and the answer would be recorded
	// with its codes
	decoder.UseNumber()
	stack := []*container{}
	refundCodeKey := false
	keyEnd := 0
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			return spans
		}
		if err != nil {
			return nil
		}
		var top *container
		if 0 < len(stack) {
			top = stack[len(stack)-1]
		}
		if delim, ok := token.(json.Delim); ok {
			switch delim {
			case '{', '[':
				stack = append(stack, &container{object: delim == '{', wantKey: delim == '{'})
			case '}', ']':
				stack = stack[:len(stack)-1]
				if 0 < len(stack) && stack[len(stack)-1].object {
					stack[len(stack)-1].wantKey = true
				}
			}
			refundCodeKey = false
			continue
		}
		if top != nil && top.object && top.wantKey {
			key, _ := token.(string)
			refundCodeKey = key == "refund_code"
			keyEnd = int(decoder.InputOffset())
			top.wantKey = false
			continue
		}
		if code, ok := token.(string); ok && refundCodeKey && code != "" {
			// the value starts after the key's colon and any space
			start := keyEnd
			for start < len(body) && body[start] != '"' {
				start++
			}
			end := int(decoder.InputOffset())
			if end <= start || len(body) < end {
				return nil
			}
			spans = append(spans, [2]int{start, end})
		}
		refundCodeKey = false
		if top != nil && top.object {
			top.wantKey = true
		}
	}
}

// A route's entry name in the table: "METHOD pattern".
func Key(route *router.Route) string {
	return route.Method() + " " + route.Pattern()
}

// A new instance of the route's policy; nil when the route takes no keys.
func Policy(route *router.Route) *router.IdempotencyPolicy {
	if entry := byRoute[Key(route)]; entry.Policy != nil {
		return entry.Policy()
	}
	return nil
}

// A copy of the table, by "METHOD pattern" (Key): the routes that take keys,
// and those listed for their facts alone.
func Entries() map[string]Entry {
	return maps.Clone(byRoute)
}
