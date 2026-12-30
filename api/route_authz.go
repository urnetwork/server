package api

import (
	"context"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// Who may call each route, by credential (AUTHZ1.md).
//
// The network credential is the network's root token or an API key. A client
// token is the by_jwt of one client: an embed customer's backend hands one to
// each installation of its app, so whoever holds the app holds the token. A
// client token never administers the network or the account. The router
// refuses it on the admin routes before the handler runs, whatever wrapper the
// handler uses, and the model limits the routes it keeps to its own clients.

type routeAccess int

const (
	// no credential, or a credential of its own kind: an operator secret, a
	// webhook signature, a signed object, a competition or admin token, or the
	// OAuth protocol. A by_jwt grants nothing more.
	routeAccessPublic routeAccess = iota + 1
	// any credential, a client token included: the call acts for the caller's
	// own client, reads what every installation shows, or buys or credits
	// something the caller pays for
	routeAccessClient
	// a client token is accepted, and the model limits it to its own client and
	// the clients it created
	routeAccessOwnClient
	// the provider payout of the caller's own client: its subnet wallet
	// mapping, the mapping's consent, the wallet read and its fleet binding.
	// The provider apps call these with their client token, and the model
	// limits the writes to its own client. A client token of a network that hands its tokens to a third
	// party (the Embed plan) is refused: what the network's clients provide is
	// the network's to be paid for, not its users' (AUTHZ1.md, decision 3). So
	// is the token of a client an agent key opened, on any network.
	// Unlike the app admin routes, these stay open to an ordinary network's
	// client tokens. An adopted device's client token is refused on every
	// network (§14)
	routeAccessOwnClientPayout
	// network or account administration that the URnetwork apps call with
	// their client token today. A client token of a network that hands its
	// tokens to a third party (the Embed plan) is refused, and so are the token
	// of a client an agent key opened and an adopted device's client token, on
	// any network (§13, §14); for every other client token this waits on the
	// owner (AUTHZ1.md, decision 1). Account
	// deletion and the sign-in method routes left this class for network only
	// (decision 1, step 1)
	routeAccessAppAdmin
	// network or account administration: the network credential only. A client
	// token is refused with 403
	routeAccessNetwork
)

// routeAccessByRoute classifies every route Routes() serves, by "METHOD
// pattern". TestEveryRouteIsClassified fails for a route with no entry and for
// an entry with no route; an unclassified route refuses client tokens.
var routeAccessByRoute = map[string]routeAccess{
	"GET /network/sessions":                         routeAccessNetwork,
	"POST /network/revoke-session":                  routeAccessNetwork,
	"POST /network/revoke-other-sessions":           routeAccessNetwork,
	"GET /network/session-operations/([^/]+)":       routeAccessNetwork,
	"POST /provider-work/v1/owners":                 routeAccessPublic,
	"GET /provider-work/v1/owners":                  routeAccessPublic,
	"GET /provider-work/v1/requests":                routeAccessPublic,
	"POST /provider-work/v1/requests":               routeAccessPublic,
	"GET /provider-work/v1/requests/([^/]+)":        routeAccessPublic,
	"POST /provider-work/v1/cuts":                   routeAccessPublic,
	"GET /provider-work/v1/cuts/([^/]+)":            routeAccessPublic,
	"POST /provider-work/v1/authorities":            routeAccessPublic,
	"GET /provider-work/v1/windows":                 routeAccessPublic,
	"GET /privacy.txt":                              routeAccessPublic,
	"GET /terms.txt":                                routeAccessPublic,
	"GET /vdp.txt":                                  routeAccessPublic,
	"GET /robots.txt":                               routeAccessPublic, // keeps crawlers out of /lag/ (lag.dev/PLAN.md amendment 11)
	"GET /status":                                   routeAccessPublic,
	"GET /clock":                                    routeAccessPublic,
	"GET /health":                                   routeAccessPublic,
	"GET /blocker/update":                           routeAccessPublic, // a signed public file, the same for every caller
	"GET /competition/v2/rounds/([^/]+)/result":     routeAccessPublic,
	"GET /competition/v2/rounds/([^/]+)/decisions":  routeAccessPublic,
	"GET /stats/last-90":                            routeAccessPublic,
	"GET /stats/providers-map":                      routeAccessPublic,
	"GET /stats/providers":                          routeAccessNetwork, // the network's provider earnings (account read)
	"POST /stats/providers-last-n":                  routeAccessNetwork, // the network's provider earnings (account read)
	"POST /stats/provider-last-n":                   routeAccessNetwork, // the network's provider earnings (account read)
	"POST /stats/providers-overview-last-n":         routeAccessNetwork, // the network's provider earnings (account read)
	"GET /stats/providers-overview-last-90":         routeAccessNetwork, // the network's provider earnings (account read)
	"POST /stats/provider-last-90":                  routeAccessNetwork, // the network's provider earnings (account read)
	"POST /stats/leaderboard":                       routeAccessClient,
	"POST /stats/points-leaderboard":                routeAccessPublic,
	"POST /auth/login":                              routeAccessPublic,
	"POST /auth/wallet-nonce":                       routeAccessPublic,
	"POST /auth/login-with-password":                routeAccessPublic,
	"POST /auth/verify":                             routeAccessPublic, // optional bearer: a live network token of the verified network renews its own session; any other bearer is served signed out (model.AuthVerify)
	"POST /auth/wallet-challenge":                   routeAccessPublic, // a sign-in challenge reads no bearer; a payout wallet challenge (purpose connect) is issued to the bearer's network, and POST /sn/wallet gates the set itself
	"GET /auth/refresh":                             routeAccessClient,
	"POST /auth/network-refresh":                    routeAccessNetwork, // renews the network credential: a client token must never obtain one (3b48aa3d made /auth/refresh client only for that reason)
	"POST /auth/verify-send":                        routeAccessPublic,
	"POST /auth/password-reset":                     routeAccessPublic,
	"POST /auth/password-set":                       routeAccessPublic,
	"POST /auth/network-check":                      routeAccessPublic,
	"POST /auth/network-create":                     routeAccessPublic,
	"POST /auth/network-delete":                     routeAccessNetwork, // deletes the account: the sign-in only, never one device's token (AUTHZ1.md G6)
	"POST /auth/code-create":                        routeAccessNetwork, // auth code → /auth/code-login returns a NETWORK token (escalation, AUTHZ1.md G5)
	"POST /auth/code-login":                         routeAccessPublic,
	"POST /auth/apple/callback":                     routeAccessPublic,
	"GET /auth/apple/callback":                      routeAccessPublic,
	"GET /auth/google/callback":                     routeAccessPublic,
	"GET /auth/microsoft/start":                     routeAccessPublic,
	"GET /auth/microsoft/callback":                  routeAccessPublic,
	"GET /auth/x/start":                             routeAccessPublic,
	"GET /auth/x/callback":                          routeAccessPublic,
	"GET /auth/sign-in-methods":                     routeAccessPublic,
	"POST /auth/add-auth":                           routeAccessNetwork,   // adds a sign-in method (takeover, AUTHZ1.md G5)
	"POST /auth/remove-auth":                        routeAccessNetwork,   // removes a sign-in method (lockout, AUTHZ1.md G6)
	"GET /auth/email-change":                        routeAccessNetwork,   // the account's waiting email change
	"POST /auth/email-change":                       routeAccessNetwork,   // starts a verified email change (takeover)
	"POST /auth/email-change/confirm":               routeAccessNetwork,   // completes it with both codes (takeover)
	"POST /auth/email-change/cancel":                routeAccessNetwork,   // ends the waiting email change
	"POST /auth/regenerate-seedphrase":              routeAccessNetwork,   // returns a sign-in seedphrase (escalation, AUTHZ1.md G5)
	"POST /auth/generate-seedphrase":                routeAccessNetwork,   // returns a sign-in seedphrase (escalation, AUTHZ1.md G5)
	"POST /network/auth-client":                     routeAccessOwnClient, // mint/reissue client tokens
	"POST /network/register-client-v1":              routeAccessNetwork,   // top-level client registration
	"POST /network/remove-client":                   routeAccessOwnClient, // deactivate a client
	"POST /network/remove-clients":                  routeAccessNetwork,   // bulk deactivate up to 1M clients
	"POST /network/extender-activate":               routeAccessClient,
	"GET /network/extender-hint":                    routeAccessPublic,
	"POST /network/extender-latency":                routeAccessClient,
	"POST /network/extender-release":                routeAccessClient,
	"POST /network/extender-block-report":           routeAccessClient,
	"POST /network/extender-camouflage-report":      routeAccessClient,
	"POST /network/ping-report":                     routeAccessClient,
	"GET /network/extender-measurement-cert":        routeAccessClient, // the caller's own extender's certificate (lag.dev/PLAN.md A8)
	"GET /v1/seed\\.bin":                            routeAccessPublic, // the public seed bundle (connect/EXTENDER-UPDATE2.md §2.3)
	"POST /network/provider-egress-location":        routeAccessPublic,
	"GET /network/provider-egress-due":              routeAccessPublic,
	"GET /network/provider-blackhole-due":           routeAccessPublic,
	"POST /network/provider-blackhole-checks":       routeAccessPublic,
	"POST /network/provider-egress-attempt":         routeAccessPublic,
	"GET /network/provider-egress-destinations":     routeAccessPublic,
	"GET /network/prober-credential":                routeAccessPublic,
	"GET /network/geolocation-source-pins":          routeAccessPublic,
	"GET /network/provider-bandwidth-test":          routeAccessPublic,
	"POST /network/provider-bandwidth-result":       routeAccessPublic,
	"POST /network/provider-bandwidth-reserve":      routeAccessPublic,
	"POST /network/provider-egress-health":          routeAccessPublic,
	"POST /network/provider-verdict":                routeAccessClient,
	"GET /network/clients":                          routeAccessAppAdmin, // lists every client of the network
	"GET /network/proxies":                          routeAccessNetwork,  // lists the network's proxy clients
	"POST /network/proxy/rotate-exit":               routeAccessNetwork,  // moves a network's unique-exit proxy to a new exit
	"POST /network/proxy/wg-config":                 routeAccessNetwork,  // makes a proxy a new WireGuard config and shows it once
	"POST /network/proxy/openvpn-profile":           routeAccessNetwork,  // makes a proxy a new OpenVPN profile and shows it once
	"POST /network/proxy/openvpn-profile/revoke":    routeAccessNetwork,  // revokes a proxy's OpenVPN profiles
	"GET /network/client-exit":                      routeAccessClient,   // the caller's own device's unique exit; the model refuses a credential without a client
	"POST /network/client-exit":                     routeAccessClient,   // sets the caller's own device's unique exit (UR Pro)
	"POST /network/client-exit/rotate":              routeAccessClient,   // rotates the caller's own device's unique exit (UR Pro)
	"POST /network/client-exit/release":             routeAccessClient,   // ends the caller's own device's unique exit
	"GET /network/peers":                            routeAccessClient,
	"GET /network/provider-locations":               routeAccessPublic,
	"POST /network/find-provider-locations":         routeAccessPublic,
	"POST /network/find-provider-carriers":          routeAccessPublic, // aggregate only: carriers with at least 5 modern providers in a location
	"POST /network/find-providers2":                 routeAccessPublic,
	"GET /network/user":                             routeAccessAppAdmin, // account email/phone and sign-in methods
	"GET /network/provider-status":                  routeAccessClient,
	"POST /network/user/update":                     routeAccessNetwork, // renames the network
	"GET /network/ranking":                          routeAccessClient,
	"POST /network/ranking-visibility":              routeAccessAppAdmin, // network leaderboard visibility
	"POST /network/points-ranking-visibility":       routeAccessAppAdmin, // points leaderboard visibility
	"POST /network/emoji":                           routeAccessAppAdmin, // network emoji tag
	"POST /network/block-location":                  routeAccessAppAdmin, // network-wide location block
	"POST /network/unblock-location":                routeAccessAppAdmin, // network-wide location unblock
	"GET /network/blocked-locations":                routeAccessClient,
	"GET /network/reliability":                      routeAccessClient,
	"POST /network/client-data-cap":                 routeAccessNetwork,   // set a client's data cap
	"GET /network/client-data-cap":                  routeAccessOwnClient, // read a data cap
	"GET /network/client-data-caps":                 routeAccessNetwork,   // list every data cap
	"POST /network/client-acl-group":                routeAccessNetwork,   // set a client's ACL group
	"GET /network/client-acl-group":                 routeAccessOwnClient, // read an ACL group
	"GET /network/embed":                            routeAccessNetwork,   // the network's Embed state; the model refuses a client token too
	"POST /network/embed/request":                   routeAccessNetwork,   // ask for an Embed starter pack; the model takes the sign-in token only
	"POST /network/embed/accept":                    routeAccessNetwork,   // accept the offered Embed terms; the model takes the sign-in token only
	"GET /early-access":                             routeAccessNetwork,   // where the network stands with a program; the model takes the sign-in token only
	"POST /early-access/request":                    routeAccessNetwork,   // ask for a program; the model takes the sign-in token only
	"POST /early-access/leave":                      routeAccessNetwork,   // leave its waiting list; the model takes the sign-in token only
	"POST /services/contact-sales":                  routeAccessPublic,
	"POST /friends/apply":                           routeAccessPublic,
	"POST /preferences/set-preferences":             routeAccessAppAdmin, // account email preferences
	"POST /preferences/confirm-email":               routeAccessPublic,   // the product-updates email's confirmation link; the token is the proof
	"GET /preferences":                              routeAccessClient,
	"GET /preferences/epoch-earnings-email":         routeAccessClient,   // the earnings email setting, read as GET /preferences is
	"POST /preferences/set-epoch-earnings-email":    routeAccessAppAdmin, // account email preferences, as set-preferences
	"POST /feedback/send-feedback":                  routeAccessClient,
	"POST /pay/stripe":                              routeAccessPublic,
	"POST /pay/coinbase":                            routeAccessPublic,
	"POST /pay/circle":                              routeAccessPublic,
	"POST /pay/play":                                routeAccessPublic,
	"POST /pay/solana":                              routeAccessPublic,
	"POST /pay/alchemy":                             routeAccessPublic, // each delivery verified by its webhook's signing key
	"POST /solana/payment-intent":                   routeAccessClient,
	"POST /solana/payment-transaction":              routeAccessClient,
	"POST /stripe/payment-intent":                   routeAccessAppAdmin, // an ephemeral key of the network's Stripe customer
	"POST /stripe/customer-portal":                  routeAccessAppAdmin, // Stripe billing portal (cancel, payment methods, invoices)
	"POST /stripe/create-checkout-session":          routeAccessClient,
	"POST /pay/data/checkout":                       routeAccessPublic,
	"POST /pay/data/network-lookup":                 routeAccessPublic,
	"POST /pay/data/solana-intent":                  routeAccessPublic,
	"POST /pay/data/solana-status":                  routeAccessPublic,
	"GET /pay/crypto/assets":                        routeAccessPublic,
	"POST /pay/crypto/quote":                        routeAccessPublic, // optional bearer: the network's tier and welcome offer
	"POST /pay/crypto/intent":                       routeAccessClient,
	"POST /pay/data/crypto-intent":                  routeAccessPublic,
	"POST /pay/crypto/status":                       routeAccessPublic, // the invoice's status token is the credential
	"POST /pay/crypto/requote":                      routeAccessPublic, // the invoice's status token is the credential
	"GET /pay/gift/config":                          routeAccessPublic,
	"POST /pay/gift/checkout":                       routeAccessPublic,   // optional bearer: referral credit for the caller's network
	"POST /pay/gift/crypto-intent":                  routeAccessPublic,   // optional bearer: referral credit for the caller's network
	"POST /pay/gift/gamma-intent":                   routeAccessAppAdmin, // as POST /pay/gamma/intent: transferable codes paid from the network's deposit
	"POST /pay/gift/gamma-cancel":                   routeAccessPublic,   // the order's token, in the body; without one, the paying network's bearer, App admin as the gift Gamma intent (the controller refuses an Embed network's client token)
	"GET /pay/gift/gamma-orders":                    routeAccessAppAdmin, // as POST /pay/gift/gamma-intent: the orders paid from the network's deposit
	"POST /pay/gift/order":                          routeAccessPublic,   // the order's token, in the body, is the credential
	"POST /pay/gift/cards\\.pdf":                    routeAccessPublic,   // the order's token, in the body, is the credential
	"POST /pay/gift/check-code":                     routeAccessPublic,
	"GET /pay/gamma/services.json":                  routeAccessPublic,
	"GET /pay/gamma/terms":                          routeAccessPublic,
	"POST /pay/gamma/intent":                        routeAccessAppAdmin, // spends the network's Gamma deposit, a code delivery included
	"POST /pay/gamma/status":                        routeAccessPublic,   // the intent's status token is the credential
	"GET /pay/gamma/settings":                       routeAccessNetwork,  // the automatic charges' switches
	"POST /pay/gamma/settings":                      routeAccessNetwork,
	"POST /pay/gamma/claim/challenge":               routeAccessClient, // as POST /pay/gamma/intent: credits the caller's network
	"POST /pay/gamma/claim":                         routeAccessClient,
	"GET /wallet/balance":                           routeAccessNetwork, // Circle wallet balance
	"POST /wallet/validate-address":                 routeAccessClient,
	"POST /wallet/circle-init":                      routeAccessNetwork, // creates the Circle wallet
	"POST /wallet/circle-transfer-out":              routeAccessNetwork, // moves USDC out of the Circle wallet
	"GET /subscription/balance":                     routeAccessClient,
	"POST /test/balance-drain":                      routeAccessNetwork, // drains the balance (test)
	"POST /test/balance-restore":                    routeAccessNetwork, // restores the balance (test)
	"POST /onboarding/offer/issue":                  routeAccessClient,
	"POST /onboarding/click":                        routeAccessPublic,
	"GET /onboarding/feedback/([^/]+)":              routeAccessPublic,
	"POST /client/events":                           routeAccessClient,
	"POST /client/crash-reports":                    routeAccessClient,
	"POST /subscription/stripe/payment-sheet":       routeAccessAppAdmin, // an ephemeral key of the network's Stripe customer
	"POST /subscription/stripe/trial-answer":        routeAccessAppAdmin, // charges the card of the payment sheet or checkout
	"GET /subscription/stripe/prices":               routeAccessClient,
	"POST /subscription/stripe/plan-change/preview": routeAccessNetwork, // subscription and billing details
	"POST /subscription/stripe/plan-change":         routeAccessNetwork, // charges the subscription's card
	"GET /subscription/details":                     routeAccessNetwork, // subscription and billing details
	"POST /subscription/cancel":                     routeAccessNetwork, // cancels the subscription
	"POST /subscription/resume":                     routeAccessNetwork, // resumes the subscription
	"POST /subscription/check-balance-code":         routeAccessClient,
	"POST /subscription/redeem-balance-code":        routeAccessClient,
	"POST /subscription/create-payment-id":          routeAccessClient,
	"POST /subscription/verify-play-purchase":       routeAccessClient,
	"POST /subscription/verify-apple-transaction":   routeAccessClient,
	"POST /subscription/verify-stripe-checkout":     routeAccessClient,
	"GET /x402/skus":                                routeAccessPublic,
	"POST /x402/purchase":                           routeAccessClient,
	"POST /x402/agent/([^/]+)":                      routeAccessClient,  // an agent sku: 402 before sign-in, or bought signed in
	"GET /\\.well-known/x402":                       routeAccessPublic,  // the agents' sku routes, for discovery
	"POST /device/add":                              routeAccessNetwork, // device sharing/adoption into the network
	"POST /device/create-share-code":                routeAccessNetwork, // device sharing/adoption into the network
	"GET /device/share-code/([^/]+)/qr.png":         routeAccessNetwork, // device sharing/adoption into the network
	"POST /device/share-status":                     routeAccessNetwork, // device sharing/adoption into the network
	"POST /device/confirm-share":                    routeAccessNetwork, // device sharing/adoption into the network
	"POST /device/create-adopt-code":                routeAccessPublic,
	"GET /device/adopt-code/([^/]+)/qr.png":         routeAccessPublic,
	"POST /device/adopt-status":                     routeAccessPublic,
	"POST /device/confirm-adopt":                    routeAccessPublic,
	"POST /device/remove-adopt-code":                routeAccessPublic,
	"GET /device/associations":                      routeAccessNetwork,   // device sharing/adoption into the network
	"POST /device/remove-association":               routeAccessNetwork,   // device sharing/adoption into the network
	"POST /device/set-association-name":             routeAccessNetwork,   // device sharing/adoption into the network
	"POST /device/set-name":                         routeAccessOwnClient, // renames a device
	"POST /connect/control":                         routeAccessClient,
	"GET /key/([^/]+)":                              routeAccessPublic,
	"GET /key/([^/]+)/history":                      routeAccessPublic,
	"POST /sn/client-key/observation":               routeAccessClient,
	"POST /sn/client-key/observations":              routeAccessClient,
	"POST /verify":                                  routeAccessPublic,
	"GET /verify/keys":                              routeAccessPublic,
	"GET /verify/stats":                             routeAccessPublic,
	"GET /verify/proofs":                            routeAccessPublic,
	"POST /verify/original":                         routeAccessPublic,
	"POST /verify/original/close":                   routeAccessPublic,
	"POST /sn/wallet":                               routeAccessOwnClientPayout, // provider coldkey mapping
	"POST /sn/wallet/consent":                       routeAccessOwnClientPayout, // per-client wallet consent
	"POST /sn/wallet/consent/history":               routeAccessPublic,
	"POST /sn/wallet/network-consent":               routeAccessNetwork, // network-wide payout wallet consent
	"POST /sn/wallet/network-consent/history":       routeAccessPublic,
	"POST /sn/wallet/hotkey-consent":                routeAccessNetwork, // hotkey wallet consent
	"POST /sn/wallet/hotkey-consent/history":        routeAccessPublic,
	"POST /sn/wallet/hotkey-delegation":             routeAccessNetwork, // hotkey delegation
	"POST /sn/wallet/hotkey-delegation/history":     routeAccessPublic,
	"GET /sn/wallet":                                routeAccessOwnClientPayout, // wallet read
	"POST /sn/wallet/validate":                      routeAccessPublic,
	"POST /sn/wallet/disconnect-code":               routeAccessNetwork, // the network owner's payout wallet disconnect code (re-auth)
	"POST /sn/wallet/disconnect":                    routeAccessNetwork, // disconnects the network's payout wallet
	"GET /sn/head":                                  routeAccessClient,
	"GET /sn/top":                                   routeAccessPublic, // the public board; a token only adds the caller's own row
	"GET /sn/top/me":                                routeAccessClient,
	"POST /sn/head/binding":                         routeAccessOwnClientPayout, // binds the caller's head
	"GET /sn/fleet/device":                          routeAccessOwnClientPayout, // the caller's own pending binding
	"POST /sn/fleet/device/signature":               routeAccessOwnClientPayout, // its own signature on it
	"GET /sn/fleet/device/binding":                  routeAccessOwnClientPayout, // its own binding, to leave
	"POST /sn/fleet/device/leave":                   routeAccessOwnClientPayout, // leaves with its own key
	"GET /sn/fleet/claim":                           routeAccessNetwork,         // the network's claim, for its card
	"POST /sn/fleet/authorization":                  routeAccessNetwork,         // the coldkey's authorization of a hotkey
	"POST /sn/fleet/hotkey-signatures":              routeAccessNetwork,         // the hotkey's signatures, from the key holder
	"POST /sn/fleet/top-up":                         routeAccessNetwork,         // the network's one top-up
	"GET /sn/pool/claim":                            routeAccessClient,
	"GET /sn/epoch":                                 routeAccessPublic,
	"GET /sn/artifact":                              routeAccessPublic,
	"GET /sn/ledger/object":                         routeAccessPublic,
	"GET /sn/ledger/account":                        routeAccessPublic,
	"GET /sn/ctf":                                   routeAccessPublic,
	"GET /sn/ctf/here":                              routeAccessPublic,
	"GET /sn/ctf/client":                            routeAccessClient, // the bearer's own client's wins, or its network's clients
	"GET /sn/ctf/top":                               routeAccessPublic,
	"GET /sn/ctf/country/([^/]+)":                   routeAccessPublic,
	"GET /sn/ctf/epoch/([^/]+)":                     routeAccessPublic,
	"GET /sn/openapi\\.yml":                         routeAccessPublic,
	"GET /sn/claim-relay":                           routeAccessOwnClientPayout, // the network's own claim status
	"POST /sn/claim-relay/claim-now":                routeAccessOwnClientPayout, // queues a claim to the network's own coldkey
	"GET /sn/attempt-artifact":                      routeAccessPublic,
	"HEAD /sn/attempt-artifact":                     routeAccessPublic,
	"POST /sn/attempt-artifact":                     routeAccessClient,
	// the validator's client token; its hotkey signature is the authority
	"POST /sn/head-summary":                         routeAccessClient,
	"POST /sn/validator-class":                      routeAccessClient, // the validator's client token; its VPK class consent is the authority
	"GET /sn/artifacts":                             routeAccessPublic,
	"GET /sn/evidence":                              routeAccessPublic,
	"POST /sn/evidence":                             routeAccessPublic,
	"GET /sn/evidence/history":                      routeAccessPublic,
	"GET /hello":                                    routeAccessPublic,
	"POST /account/api-key":                         routeAccessNetwork,  // creates an API key = a full network credential (escalation)
	"POST /account/api-key/remove":                  routeAccessNetwork,  // revokes an API key
	"GET /account/api-keys":                         routeAccessNetwork,  // lists API keys
	"POST /account/api-key/revoke":                  routeAccessNetwork,  // one-switch revoke of an agent key, its clients removed
	"POST /account/api-key/policy":                  routeAccessNetwork,  // an agent key's caps (never from a key: the model refuses)
	"GET /account/usage":                            routeAccessNetwork,  // per-key day usage; a key sees its own
	"POST /account/payout-wallet":                   routeAccessAppAdmin, // redirects payouts
	"GET /account/payout-wallet":                    routeAccessAppAdmin, // payout wallet read
	"POST /account/circle-wallet":                   routeAccessPublic,
	"POST /account/wallet":                          routeAccessAppAdmin, // adds a payout wallet
	"GET /account/wallets":                          routeAccessAppAdmin, // account wallets
	"POST /account/wallets/remove":                  routeAccessAppAdmin, // removes a payout wallet
	"POST /account/wallets/verify-seeker":           routeAccessAppAdmin, // marks a wallet as a Seeker holder
	"GET /account/payments":                         routeAccessAppAdmin, // payout history
	"GET /account/referral-code":                    routeAccessClient,
	"GET /account/referral-network":                 routeAccessClient,
	"GET /account/unlink-referral-network":          routeAccessAppAdmin, // unlinks the referrer
	"POST /account/set-referral":                    routeAccessAppAdmin, // sets the referrer
	"POST /account/change-name":                     routeAccessAppAdmin, // renames the network
	"POST /account/claim-name":                      routeAccessAppAdmin, // claims a network name
	"GET /account/points":                           routeAccessClient,
	"GET /account/epochs":                           routeAccessClient,
	"GET /account/balance-codes":                    routeAccessAppAdmin, // purchase history (redeemed codes)
	"POST /referral-code/validate":                  routeAccessPublic,
	"GET /transfer/stats":                           routeAccessClient,
	"GET /connect":                                  routeAccessPublic,
	"POST /connect":                                 routeAccessPublic,
	"POST /apple/notification":                      routeAccessPublic,
	"GET /my-ip-info":                               routeAccessPublic,
	"POST /lag/session":                             routeAccessPublic, // creates a lag.dev guest network and its one client (lag.dev/PLAN.md A1)
	"GET /lag/extenders":                            routeAccessClient,
	"POST /lag/track":                               routeAccessClient,
	"POST /network/extender-lag-report":             routeAccessClient,
	"POST /lag/drift-test":                          routeAccessNetwork, // allocates a drift test; an Embed API (lag.dev/DRIFTTEST.md P1)
	"GET /lag/drift-test":                           routeAccessNetwork, // a drift test's runs and verdict; an Embed API
	"POST /lag/drift-test/start":                    routeAccessPublic,  // the drift test's token, in the body, is the credential
	"POST /lag/drift-test/finish":                   routeAccessPublic,  // the drift test's token, in the body, is the credential
	"POST /lag/drift-test/result":                   routeAccessPublic,  // the drift test's token, in the body, is the credential
	"POST /updates/brevo":                           routeAccessPublic,
	"GET /email/unsubscribe/([^/]+)":                routeAccessPublic, // a page; the signed link changes nothing on GET
	"POST /email/unsubscribe/([^/]+)":               routeAccessPublic, // the signed link names the stream and the recipient
	"POST /log/([^/]+)/upload":                      routeAccessClient,
	"GET /\\.well-known/oauth-authorization-server": routeAccessPublic,
	"GET /\\.well-known/openid-configuration":       routeAccessPublic,
	"GET /\\.well-known/jwks\\.json":                routeAccessPublic,
	"POST /oauth/token":                             routeAccessPublic,
	"POST /oauth/register":                          routeAccessPublic,
	"POST /oauth/revoke":                            routeAccessPublic,
	"GET /oauth/userinfo":                           routeAccessPublic,
	"POST /oauth/authorize":                         routeAccessNetwork, // grants a third-party OAuth client access to the account
	"POST /oauth/consent":                           routeAccessNetwork, // OAuth consent screen data
}

// The only routes a lag.dev guest's client token is accepted on
// (lag.dev/PLAN.md A1): the two the browser calls with it. Every other route
// refuses it with 403 before its handler runs, whatever its class, and the
// connect transport refuses it too, so a guest never administers, buys or
// connects (session/AUTH.md §1).
var lagGuestRoutes = map[string]bool{
	"GET /lag/extenders": true,
	"POST /lag/track":    true,
}

// The only routes an agent key authenticates on (session/agent_key_route.go).
// An agent key is an API key with a policy (model/agent_key_model.go) that
// the network hands to an agent: on every other route its authentication
// fails, 403, whatever the route's class or handler, and so on any route
// added later until it is listed here. A route is listed only when the key's
// caps bound what it does there, or it reads only the key's own state. None
// may mint, exchange or widen a credential: no sign-in code, session, key,
// key policy, billing portal or payout change.
var agentKeyRoutes = map[string]bool{
	// opens a client or a proxy within the key's caps and locations, recorded
	// so the key's revoke removes it (model/agent_key_client.go)
	"POST /network/auth-client": true,
	// removes a client the key opened, and no other (model.RemoveNetworkClient)
	"POST /network/remove-client": true,
	// the providers its clients may use, read only; its credential picks the
	// network's pool
	"POST /network/find-providers2": true,
	// x402 purchases within the key's payment cap and spend caps
	"POST /x402/purchase":      true,
	"POST /x402/agent/([^/]+)": true,
	// the key's own usage (model.GetApiKeyUsage)
	"GET /account/usage": true,
	// the key revokes itself, and no other key (model.RevokeApiKey)
	"POST /account/api-key/revoke": true,
}

// The routes whose authenticated requests are counted by kind of credential
// (session/account_call_credential.go): the calls that add a way to sign in or
// end one, delete the network, set where it is paid, or move or spend its money.
var countedAccountRoutes = map[string]bool{
	"POST /auth/add-auth":               true,
	"POST /auth/generate-seedphrase":    true,
	"POST /auth/regenerate-seedphrase":  true,
	"POST /auth/code-create":            true,
	"POST /auth/network-delete":         true,
	"POST /account/api-key":             true,
	"POST /network/revoke-session":      true,
	"POST /account/wallet":              true,
	"POST /account/payout-wallet":       true,
	"POST /sn/wallet":                   true,
	"POST /sn/wallet/network-consent":   true,
	"POST /sn/wallet/hotkey-consent":    true,
	"POST /sn/wallet/hotkey-delegation": true,
	"POST /pay/gamma/intent":            true,
	"POST /pay/gift/gamma-intent":       true,
	"POST /wallet/circle-transfer-out":  true,
	"POST /stripe/customer-portal":      true,
}

func routeAccessKey(route *router.Route) string {
	return route.Method() + " " + route.Pattern()
}

func routeAccessFor(route *router.Route) routeAccess {
	if access, ok := routeAccessByRoute[routeAccessKey(route)]; ok {
		return access
	}
	return routeAccessNetwork
}

// clientCredentialRefusesAdmin decides whether a client token is refused on
// the app admin and own client payout routes too. Tests replace it.
var clientCredentialRefusesAdmin = model.ClientCredentialRefusesAdmin

func refuseClientAdmin(ctx context.Context, byJwt *session.ByJwt) bool {
	return clientCredentialRefusesAdmin(ctx, byJwt)
}

// applyRouteAccess marks the agent key routes as routes an agent key
// authenticates on, puts the client token gate in front of every admin route
// and every own client payout route, the lag.dev guest gate in front of every
// route but the guest's own, and the intended network gate in front of every
// route that takes a URnetwork credential: every class but public, whose
// routes do not act for the bearer's network (AUTHZ1.md §10). The intended
// network gate runs first, so a request meant for another network is refused
// before any other gate or the handler looks at it.
func applyRouteAccess(routes []*router.Route) []*router.Route {
	applied := make([]*router.Route, 0, len(routes))
	for _, route := range routes {
		if agentKeyRoutes[routeAccessKey(route)] {
			route = router.AllowAgentKeys(route)
		}
		if countedAccountRoutes[routeAccessKey(route)] {
			route = router.CountCredentials(route)
		}
		access := routeAccessFor(route)
		switch access {
		case routeAccessNetwork:
			route = router.RefuseClientCredentials(route, router.RefuseEveryClientCredential)
		case routeAccessAppAdmin, routeAccessOwnClientPayout:
			route = router.RefuseClientCredentials(route, refuseClientAdmin)
		}
		if !lagGuestRoutes[routeAccessKey(route)] {
			route = router.RefuseLagGuestCredentials(route)
		}
		if access != routeAccessPublic {
			route = router.RefuseIntendedNetworkMismatch(route)
		}
		applied = append(applied, route)
	}
	return applied
}
