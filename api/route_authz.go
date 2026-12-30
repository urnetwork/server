package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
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
//
// The P0 auth fix (§7.4's stage 1, D-TEAM-14) adds two refusals. A child or
// admin_refused client's token is refused on the app admin and own client
// payout routes, and a strict_exp token, a sidecar's, reaches only the routes
// strictExpRoutes lists, with a proof of its ClientKey where it renews or mints;
// a forward_only one, a sidecar's forwarding client's, only the shorter list
// forwardOnlyRoutes keeps of them (owner decision 197).
// Each refusal is counted in urnetwork_auth_child_admin_calls_total. M0 ran them
// log-only behind sidecar.yml's p0_enforce for stage 1's 14 days; from M1 they
// refuse in code, whatever that file says or whether it is there at all, so a
// missing or mistaken config push cannot reopen the P0 gap (D-TEAM-1).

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
	// a read of what the caller's network has, which a person's app asks by its
	// device's client too: Windows' and Linux's apps hold no other sign-in after
	// a restart, and their clients are minted admin_refused. It administers
	// nothing. A client token of an Embed network is refused, and so are those
	// of a client an agent key opened, an adopted device's and a child client's:
	// none of them is a device of the network's own people
	routeAccessOwnDevice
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
	"GET /skills/pack":                              routeAccessPublic, // the skill library's signed statement, the same for every caller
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
	"POST /services/contact-sales":                  routeAccessPublic,
	"POST /friends/apply":                           routeAccessPublic,
	"POST /bash/missing-commands":                   routeAccessPublic,   // names on a public list and counts, from nobody we could name
	"POST /preferences/set-preferences":             routeAccessAppAdmin, // account email preferences
	"POST /team-launch/notice":                      routeAccessNetwork,  // the account administrator alone, checked again at commit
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
	"POST /onboarding/answer":                       routeAccessPublic, // the launch email's token is the credential
	"POST /onboarding/answer/call":                  routeAccessPublic, // the launch email's token is the credential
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
	"GET /sidecar/availability":                     routeAccessOwnDevice,       // the signed-in network's rollout (AN-2). The handler refuses API keys.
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
	"POST /account/api-key/revoke":                  routeAccessNetwork, // one-switch revoke of an agent key, its clients removed
	"POST /account/api-key/policy":                  routeAccessNetwork, // an agent key's caps (never from a key: the model refuses)
	"GET /account/usage":                            routeAccessNetwork, // per-key day usage; a key sees its own
	"POST /account/api-key":                         routeAccessNetwork, // creates an API key = a full network credential (escalation)
	"POST /account/api-key/remove":                  routeAccessNetwork, // revokes an API key
	"GET /account/api-keys":                         routeAccessNetwork, // lists API keys
	"GET /network/auth-keys":                        routeAccessNetwork, // lists auth keys (Network until TEAM-M6-03's roles)
	"POST /network/auth-keys":                       routeAccessNetwork, // creates an auth key, which enrolls devices (escalation)
	"POST /network/auth-key-revoke":                 routeAccessNetwork, // revokes an auth key
	"POST /network/auth-key-name":                   routeAccessNetwork, // names an auth key, in bytes only the network's devices read
	"POST /network/enroll":                          routeAccessPublic,  // an auth key in the body is its credential (§7.8)
	"POST /network/team-create":                     routeAccessNetwork, // makes a team network, its caller the first Owner (§7.5)
	"GET /network/members":                          routeAccessNetwork, // a team's members (§7.5), Owners and Admins by the role gate
	"POST /network/member-remove":                   routeAccessNetwork, // denies a team's member at once (§7.10), Owners and Admins by the role gate
	"POST /network/member-suspend":                  routeAccessNetwork, // ends a member's access at once and keeps the membership (§7.10), by the removal's callers
	"POST /network/member-restore":                  routeAccessNetwork, // gives a suspended member's access back, by the same
	"POST /network/member-leave":                    routeAccessNetwork, // ends the caller's own membership of a team (§7.5's Leaving), and never another's
	"GET /network/scim-changes":                     routeAccessNetwork, // a team's queued SCIM changes (§7.6), Owners and Admins by the role gate
	"POST /network/scim-token":                      routeAccessNetwork, // issues a team's SCIM bearer, a credential, or removes it (§7.6), the Owner's by its role gate
	"GET /network/oauth-clients":                    routeAccessNetwork, // a team's CI credentials (§7.8), Owners and Admins by the role gate
	"POST /network/oauth-clients":                   routeAccessNetwork, // a new CI credential, which mints keys (escalation), Owners and Admins by the role gate
	"POST /network/oauth-client-revoke":             routeAccessNetwork, // ends a CI credential (§7.8), Owners and Admins by the role gate
	"POST /oauth/device_authorization":              routeAccessPublic,  // RFC 8628 for ur-cli: the OAuth protocol
	"POST /oauth/device_consent":                    routeAccessNetwork, // the consent page's read of a device authorization, as POST /oauth/consent
	"POST /oauth/device_approve":                    routeAccessNetwork, // the consent page's answer to a device authorization, as POST /oauth/authorize
	"GET /scim/v2/([^/]+)/ServiceProviderConfig":    routeAccessPublic,  // §7.6's SCIM for a team's IdP: the team's SCIM bearer, a credential of its own kind
	"GET /scim/v2/([^/]+)/ResourceTypes":            routeAccessPublic,  // §7.6's SCIM for a team's IdP: the team's SCIM bearer, a credential of its own kind
	"GET /scim/v2/([^/]+)/Schemas":                  routeAccessPublic,  // §7.6's SCIM for a team's IdP: the team's SCIM bearer, a credential of its own kind
	"GET /scim/v2/([^/]+)/Users":                    routeAccessPublic,  // §7.6's SCIM for a team's IdP: the team's SCIM bearer, a credential of its own kind
	"POST /scim/v2/([^/]+)/Users":                   routeAccessPublic,  // §7.6's SCIM for a team's IdP: the team's SCIM bearer, a credential of its own kind
	"GET /scim/v2/([^/]+)/Users/([^/]+)":            routeAccessPublic,  // §7.6's SCIM for a team's IdP: the team's SCIM bearer, a credential of its own kind
	"PUT /scim/v2/([^/]+)/Users/([^/]+)":            routeAccessPublic,  // §7.6's SCIM for a team's IdP: the team's SCIM bearer, a credential of its own kind
	"PATCH /scim/v2/([^/]+)/Users/([^/]+)":          routeAccessPublic,  // §7.6's SCIM for a team's IdP: the team's SCIM bearer, a credential of its own kind
	"DELETE /scim/v2/([^/]+)/Users/([^/]+)":         routeAccessPublic,  // §7.6's SCIM for a team's IdP: the team's SCIM bearer, a credential of its own kind
	"GET /scim/v2/([^/]+)/Groups":                   routeAccessPublic,  // §7.6's SCIM for a team's IdP: the team's SCIM bearer, a credential of its own kind
	"POST /scim/v2/([^/]+)/Groups":                  routeAccessPublic,  // §7.6's SCIM for a team's IdP: the team's SCIM bearer, a credential of its own kind
	"GET /scim/v2/([^/]+)/Groups/([^/]+)":           routeAccessPublic,  // §7.6's SCIM for a team's IdP: the team's SCIM bearer, a credential of its own kind
	"PUT /scim/v2/([^/]+)/Groups/([^/]+)":           routeAccessPublic,  // §7.6's SCIM for a team's IdP: the team's SCIM bearer, a credential of its own kind
	"PATCH /scim/v2/([^/]+)/Groups/([^/]+)":         routeAccessPublic,  // §7.6's SCIM for a team's IdP: the team's SCIM bearer, a credential of its own kind
	"DELETE /scim/v2/([^/]+)/Groups/([^/]+)":        routeAccessPublic,  // §7.6's SCIM for a team's IdP: the team's SCIM bearer, a credential of its own kind
	"POST /network/member-invite":                   routeAccessNetwork, // invites a person to a team (§7.5), Owners and Admins by the role gate
	"GET /network/member-invites":                   routeAccessNetwork, // a team's open invites, for the roles the caller may invite as, by the model (§7.5)
	"POST /network/member-invite-revoke":            routeAccessNetwork, // takes an open invite back, by whoever may make such a one, by the model (§7.5)
	"POST /network/member-invite-read":              routeAccessPublic,  // which team an invite is for (§7.5): the invite's bearer in the body is its credential
	"POST /network/member-invite-accept":            routeAccessNetwork, // a person joins a team from an invite with its own sign-in (§7.5)
	"POST /network/member-invite-join":              routeAccessClient,  // the caller's own device's proof of its invite, for its own bound sidecar (§7.5)
	"GET /network/member-invite-joins":              routeAccessClient,  // the proofs of the devices that ask to join a team, unverified (§7.5): the model asks for an Owner or Admin, and gives a device those of its own member's invites alone
	"POST /auth/network-switch":                     routeAccessNetwork, // a person's credential for another network it signs in to (§7.5)
	"POST /auth/terminal-sign-in":                   routeAccessNetwork, // the person's sign-in for a terminal of theirs: `ur`'s one-command admin token alone (escalation, oauth/urcli_sign_in.go)
	"GET /account/removal-teams":                    routeAccessNetwork, // what the person's Teams still need of them before their account is deleted, the deletion's own sign-in only
	"GET /account/networks":                         routeAccessNetwork, // the networks a person signs in to, for its switcher (AN-12), its own sign-in only
	"GET /network/team-settings":                    routeAccessNetwork, // a team's IdP, SCIM, domains and seats (AN-12), Owners and Admins by the role gate
	"GET /network/team-charges":                     routeAccessNetwork, // whether the team pays at other networks' sites (owner decision 1145), every member
	"POST /network/team-charges":                    routeAccessNetwork, // and its change, by the roles the model asks
	"POST /network/team-checkout":                   routeAccessNetwork, // buys a team network its tier (§20.5), the Owner's or a Billing admin's by the role gate
	"GET /network/team-billing":                     routeAccessNetwork, // what bills a team, its seats and who waits (§20.9), the Owner's or a Billing admin's by the role gate
	"POST /network/team-seats-quote":                routeAccessNetwork, // what a change of a team's seats costs (§20.9), the Owner's or a Billing admin's by the role gate
	"POST /network/team-seats":                      routeAccessNetwork, // adds seats, which charges, or removes them (§20.9), the Owner's or a Billing admin's by the role gate
	"POST /network/idp":                             routeAccessNetwork, // adds a team's OIDC IdP (§7.6), the Owner's by its role gate
	"POST /network/idp-secret":                      routeAccessNetwork, // a new secret for a team's IdP, the Owner's by its role gate
	"POST /network/idp-key":                         routeAccessNetwork, // makes the key a team signs in to its IdP with, the Owner's by its role gate
	"POST /network/idp-key-use":                     routeAccessNetwork, // the team's next key takes over, the Owner's by its role gate
	"POST /network/idp-remove":                      routeAccessNetwork, // removes a team's IdP, the Owner's by its role gate
	"POST /network/sso-required":                    routeAccessNetwork, // whether a team takes its IdP's sign-ins alone, the Owner's by its role gate
	"POST /network/member-readmit":                  routeAccessNetwork, // lets members in again whose IdP is gone, Owners and Admins by the role gate
	"POST /auth/team-repair":                        routeAccessPublic,  // reads the repair in its body and no credential (model/network_team_repair_model.go)
	"GET /auth/sso/callback":                        routeAccessPublic,  // the state names its flow, taken once; answers the app a code, no credential (§7.6)
	"GET /auth/sso/keys/([^/]+)":                    routeAccessPublic,  // a team's public sign-in keys for its IdP; 404 alike for no team and one without keys (§7.6)
	"GET /network/domains":                          routeAccessNetwork, // the network's own domains with their records, the Owner's by its role gate
	"POST /network/domain-add":                      routeAccessNetwork, // adds a team's domain to verify (§7.6), the Owner's by its role gate
	"POST /network/domain-verify":                   routeAccessNetwork, // looks a domain's TXT record up, which routes its sign-ins once found
	"POST /network/domain-remove":                   routeAccessNetwork, // removes a team's domain
	"POST /auth/sso-discover":                       routeAccessPublic,  // an address's domain to its team's IdP; says nothing of other addresses (§7.6)
	"POST /auth/sso-sign-in":                        routeAccessPublic,  // the callback's code, redeemed once by the app that holds its verifier (§7.6)
	"GET /network/dns":                              routeAccessNetwork, // the network's label, alias, records and quota (§12.8), the read roles by the role gate
	"POST /network/dns/connect":                     routeAccessNetwork,
	"POST /network/dns/dmarc-manage":                routeAccessNetwork,
	"GET /mail/records":                             routeAccessClient,
	"POST /mail/records/check":                      routeAccessClient,
	"POST /mail/records/repair":                     routeAccessClient,
	"POST /network/team-delete":                     routeAccessNetwork,  // an Owner's signed-in, confirmed deletion of that Team
	"POST /network/dns/records":                     routeAccessNetwork,  // writes the network's own records (§12.8), the DNS permission by the role gate
	"POST /network/dns/label-reclaim":               routeAccessNetwork,  // re-binds a name after a restore (§12.8), the DNS permission by the role gate
	"POST /network/dns/alias-claim":                 routeAccessNetwork,  // claims the network's name as its alias (§12.5), the DNS permission by the role gate
	"POST /network/dns/alias-release":               routeAccessNetwork,  // retires the network's alias (§12.5), the DNS permission by the role gate
	"POST /network/dns/custom-host-add":             routeAccessNetwork,  // maps a verified domain's host (§12.8), Team only, the DNS permission by the role gate
	"POST /network/dns/custom-host-remove":          routeAccessNetwork,  // withdraws a custom host (§12.8), the DNS permission by the role gate
	"GET /network/admin-events":                     routeAccessNetwork,  // a team's admin events (§7.11), Auditors and above by the role gate
	"GET /network/usage":                            routeAccessNetwork,  // the network's usage and limits (§20.14), the read roles by the role gate
	"POST /network/audit-webhook":                   routeAccessNetwork,  // sends a team's admin events to a SIEM (§7.11), the Owner's by its role gate
	"POST /sidecar/cloud-invite":                    routeAccessClient,   // a proved device of the same member (QD-2030)
	"POST /sidecar/enclave-invite":                  routeAccessClient,   // an Owner's or Admin's proved device, for the indexer enclave it started (DESIGN-COMPUTE 11.10)
	"POST /sidecar/bind":                            routeAccessClient,   // appends the bearer's own client generation (§5.15)
	"POST /sidecar/let-in":                          routeAccessClient,   // what the bearer's own device signed of who is let in (§7.10)
	"POST /sidecar/storage-holder":                  routeAccessClient,   // which device has the network's own storage, signed by an Owner's (§7.9)
	"GET /sidecar/identity/([^/]+)":                 routeAccessClient,   // a sidecar of the caller's network (§5.15)
	"GET /sidecar/identity":                         routeAccessClient,   // ?client_id=: the sidecar a client of the caller's network binds
	"GET /sidecar/signing-key/([^/]+)":              routeAccessClient,   // a signing key the caller's network names, by its hash (§5.15)
	"GET /sidecar/sync/poll":                        routeAccessClient,   // the bearer's own client's hints (§6.8)
	"GET /sidecar/sync/versions":                    routeAccessClient,   // the bearer's own client's versions (§6.8)
	"GET /sidecar/sync/([^/]+)":                     routeAccessClient,   // core: the bearer's own client's state (§6.8)
	"GET /sidecar/limits":                           routeAccessClient,   // the caller's network's limits (§20.7)
	"GET /sidecar/label":                            routeAccessClient,   // the bearer's own network's label, allocated on first need, and alias (§12.5; QD-935)
	"GET /sidecar/directory-groups":                 routeAccessClient,   // the groups at the team's sign-in provider, to its Owners' and Admins' devices and the scim_signer, by the model (§7.6)
	"GET /sidecar/scim-changes":                     routeAccessClient,   // SCIM's removals outside the AdminSet, to the indexer scim_signer names alone, by the model (§7.6; QD-829)
	"GET /internal/gate/limits/([^/]+)":             routeAccessPublic,   // a host's internal bearer, verified by hash, is its credential (QD-055)
	"GET /internal/gate/over-limit":                 routeAccessPublic,   // a host's internal bearer (QD-055)
	"GET /internal/gate/draw-order/([^/]+)":         routeAccessPublic,   // a host's internal bearer (QD-055)
	"POST /internal/gate/spent/([^/]+)":             routeAccessPublic,   // a host's internal bearer (QD-055)
	"POST /internal/gate/usage-batch":               routeAccessPublic,   // a host's internal bearer; the batch's producer is its own (QD-055)
	"POST /sidecar/push-token":                      routeAccessClient,   // the bearer's own client's wake token (§18.7)
	"POST /sidecar/wake":                            routeAccessClient,   // another admitted device of the bearer's member, by the controller (§6.16)
	"GET /sidecar/waiting":                          routeAccessClient,   // the bearer's own member's devices that wait to be let in, by the controller
	"POST /sidecar/waiting-refuse":                  routeAccessClient,   // takes a device the network never let in off its list: the bearer's member's, one they invited, or an admin's any, by the controller (D-UI-69)
	"POST /sidecar/removal-preview":                 routeAccessClient,   // whether the removal of a device that the bearer's sidecar may remove signs its app out too, by the model (decision 1592)
	"POST /sidecar/hint":                            routeAccessClient,   // a sidecar's client hints sidecars of its own network, each checked by the controller (§6.8; D-PROTO-24)
	"POST /sidecar/close":                           routeAccessPublic,   // an ephemeral client's close capability, its own credential (§18.8)
	"POST /mail/enable":                             routeAccessClient,   // turns mail on for the bearer's network (§15.15)
	"POST /mail/disable":                            routeAccessNetwork,  // the owner or a Team admin turns the network's mail off (§15.15), a person's act by the model
	"POST /mail/enable-again":                       routeAccessNetwork,  // the owner or a Team admin turns it on again after that (§15.15), a person's act by the model
	"POST /mail/burned":                             routeAccessClient,   // refuses mail in DNS at labels the bearer's own device burned (§15.9)
	"GET /mail/status":                              routeAccessClient,   // the bearer's network's mail status (§15.15)
	"POST /mail/direct-mx":                          routeAccessNetwork,  // a Team admin names its direct MX (§15.15), the Admin role by the model
	"DELETE /mail/direct-mx":                        routeAccessNetwork,  // a Team admin takes its direct MX back (§15.15)
	"POST /smtp/dkim-keys":                          routeAccessClient,   // the bearer's own sidecar's DKIM selectors, with mail_send (§14.14)
	"GET /smtp/status":                              routeAccessClient,   // the bearer's network's smtp limits and halts (§14.14)
	"GET /smtp/reports":                             routeAccessClient,   // the bearer's network's reports, to a sidecar with §8 read on the mail key's repo (§14.14)
	"POST /smtp/appeal":                             routeAccessNetwork,  // an Owner's or Admin's recheck of the network's halts, never a client token (§14.8, AUTHZ1), the admin permission by the role gate
	"POST /abuse/report":                            routeAccessPublic,   // §21.8's form: no credential, counted by the caller's keyed address hash (§21.16)
	"POST /abuse/mail-report":                       routeAccessClient,   // the headers of mail its person reported as spam, whose reporter nothing keeps (§21.8), sidecar-classified
	"GET /abuse/cases":                              routeAccessNetwork,  // the network's own cases (§21.16), the read permission by the role gate
	"POST /abuse/appeal":                            routeAccessNetwork,  // an Owner's or Admin's appeal, never a client token (§21.16), the admin permission by the role gate
	"GET /abuse/status":                             routeAccessClient,   // the bearer's own network's standing (§21.16), sidecar-classified
	"POST /abuse/action":                            routeAccessPublic,   // the abuse role's one route, off the public API: a staff bearer verified by hash, its own credential (§21.16, QD-126)
	"POST /acl/ack":                                 routeAccessClient,   // the bearer's own client's applied projection version (§8.9)
	"POST /acl/invite":                              routeAccessClient,   // a sidecar of the inviting network files a code's hash and its sealed targets (§8.11)
	"POST /acl/accept-invite":                       routeAccessClient,   // a sidecar of the invited network looks, claims or completes (§8.11)
	"POST /approval/cancel":                         routeAccessClient,   // an approver's signed cancel of its own decision's uses (§16.6)
	"GET /network/bridge/share/([^/]+)":             routeAccessClient,   // a sidecar of either network of the share (§17.16)
	"PUT /network/bridge/share/([^/]+)":             routeAccessClient,   // the invited network's sealed table (§17.16)
	"DELETE /network/bridge/share/([^/]+)":          routeAccessClient,   // a device of an Owner or Admin of either network ends the share (§17.16)
	"PUT /network/bridge/share/([^/]+)/statement":   routeAccessClient,   // what a device of an Owner or Admin of either network signed of the share (§17.16)
	"GET /network/bridge/shares":                    routeAccessClient,   // a sidecar's own network's shares (§17.16)
	"POST /network/config/delta":                    routeAccessClient,   // a signed statement, verified at the tip (§7.9)
	"POST /network/config/projection":               routeAccessClient,   // a config writer's signed base (§7.9)
	"GET /network/config/projection":                routeAccessClient,   // the network's log, which the caller verifies (§7.9)
	"POST /network/config/reseed":                   routeAccessClient,   // a member device's upload of the log it keeps after a site loss (§7.9)
	"POST /network/config/adopt":                    routeAccessClient,   // a local store's log handed over at an upgrade or a renewal (§7.9)
	"POST /network/storage/move":                    routeAccessClient,   // a bound device's own progress (owner decision 1322)
	"GET /network/storage/move":                     routeAccessClient,   // a sign-in's or a bound device's: every device's progress
	"POST /network/config/release":                  routeAccessClient,   // the hosted log stopped for the store that takes it over (§7.9)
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
	"GET /oauth/authorize":                          routeAccessPublic,  // §7.8's edge login: forwards to the advertised consent page
	"GET /\\.well-known/ur/id-jwks\\.json":          routeAccessPublic,  // the id- set's keys, edge login's ID tokens (§7.8)
	"POST /oauth/consent":                           routeAccessNetwork, // OAuth consent screen data
	"GET /oauth/charge-grants":                      routeAccessNetwork, // Account › Connected apps: the caller's own edge sign-ins and charge grants
	"POST /oauth/charge-grant-revoke":               routeAccessNetwork, // stops the caller's own charge grant at the edge, or forgets a site
	"GET /oauth/applications":                       routeAccessNetwork, // Account › Connected apps: the applications the caller approved, a team's for its Owners and Admins
	"POST /oauth/application-revoke":                routeAccessNetwork, // ends an application's access to the caller's network
	"POST /oauth/endpoint-charges-end":              routeAccessNetwork, // a BR5 Off cutover: stops every visitor's charge at one of the network's endpoints (QD-1868)

	// the authorization log for the gate hosts that read it through api (ACL-M4-05): a gate host's internal bearer,
	// verified by hash; api carries the log, and the gate checks its chain and holds the rows to their hash (QD-680)
	"GET /internal/gate/listen-facts/([^/]+)": routeAccessPublic, // sockets service bearer is verified in the handler
	"GET /internal/gate/projection/([^/]+)":   routeAccessPublic,
	"GET /internal/gate/rows/([^/]+)/([^/]+)": routeAccessPublic,
	// an edge block's urnetwork-edge client jwts (TLS-M5-11; QD-812): the edge class's internal bearer, verified by
	// hash, is its credential, and api admits only the clients config/<env>/edge.yml names
	"POST /internal/gate/edge-client": routeAccessPublic,
	// a Team direct MX's probe outcome from mxedge's prober (QD-1103, owner decision 639): the edge class's internal
	// bearer, verified by hash, is its credential, and api records the outcome only for a direct-MX row that stands
	"POST /internal/gate/mail-direct-mx-probe": routeAccessPublic,
	// a role mail's notice from the platform listener (QD-1070, owner decision 612): the platform listener's internal
	// bearer, verified by hash, is its credential, never a client's or staff member's token, and the body is header
	// facts alone
	"POST /internal/gate/abuse-notice": routeAccessPublic,
	// the network mail key the platform listener's intake seals reports to (plan-SMTP-report-seal-key, QD-075): the
	// platform listener's internal bearer, verified by hash, is its credential, and the answer is a public key alone
	"GET /internal/gate/report-key/([^/]+)": routeAccessPublic,
	// §5.15's sidecar_id to client lookup for §6.8's hints (plan-KEYS-hint-addressing, QD-146): gkm's or mxedge's
	// internal bearer, verified by hash, is its credential, never a client's token, and it logs no per-target record
	"POST /internal/gate/sidecar-identity-clients": routeAccessPublic,

	// §13.15's certificate routes (TLS-M5-16). The two order routes take a service token, aud certs, as their
	// credential, and the subject is the token's. GET /tls/certs serves the bearer's network's certificates and
	// attestations, for the CT watch (D-TLS-8). On POST /tls/cert-revoke a client token marks its own certificate
	// and a network admin's credential, or an API key whose scopes reach devices, any of its network's (the
	// controller, which the handler passes the key's scopes; QD-847).
	"POST /tls/cert-order":        routeAccessPublic,
	"GET /tls/cert-order/([^/]+)": routeAccessPublic,
	"POST /tls/cert-revoke":       routeAccessOwnClient,
	// GET /tls/certs takes a client token, which its handler requires, or with work=1 an ordering desktop's certs
	// service token, which the controller verifies; the custom-domain routes take that token alone (TLS-M6-05,
	// DESIGN-DETAILS 17.2.5)
	"GET /tls/certs":                    routeAccessPublic,
	"POST /tls/cert-register":           routeAccessPublic,
	"POST /tls/custom-claim":            routeAccessPublic,
	"POST /tls/custom-progress":         routeAccessPublic,
	"POST /tls/custom-account":          routeAccessPublic,
	"POST /tls/custom-challenge":        routeAccessPublic,
	"GET /tls/custom-challenge/([^/]+)": routeAccessPublic,

	// DESIGN-COMPUTE §14.3's model routes (CSRV-M11-01; CO-49): a local model file's chunk index and chunks, public
	// files every platform's downloader takes with no token, each request limited by its address; read with no
	// credential at all (credentialUnreadRoutes)
	"GET /compute/models/([^/]+)/index":           routeAccessPublic,
	"HEAD /compute/models/([^/]+)/index":          routeAccessPublic,
	"GET /compute/models/([^/]+)/chunks/([^/]+)":  routeAccessPublic,
	"HEAD /compute/models/([^/]+)/chunks/([^/]+)": routeAccessPublic,

	// DESIGN-COMPUTE §14.3's api/compute routes (CSRV-M12-04): a sidecar's token, for the sidecar its client is bound
	// to, or the network's own credential, which the mount resolves into the caller and the frame narrows by §9.10's
	// rights, as /smtp/reports' handler narrows a client token (sidecar_handler_mount.go); on the strict_exp
	// allowlist, so a sidecar reaches them, and off the forwarding one, so a forwarding client's token is refused. On
	// Community (D-CACL-9), where api holds no projection, the purchases, the charges and the spend view take the
	// network credential, the owner's sign-in, counting to the owner, and a sidecar's token reads the balance alone
	"GET /compute/balance":         routeAccessClient,
	"POST /compute/checkout":       routeAccessClient,
	"POST /compute/credits/x402":   routeAccessClient,
	"POST /compute/credits/crypto": routeAccessClient,
	"GET /compute/tiers":           routeAccessClient,
	"POST /compute/request":        routeAccessClient,
	"GET /compute/paygo":           routeAccessClient,
	"POST /compute/paygo":          routeAccessNetwork,
	"GET /compute/charges":         routeAccessClient,
	"GET /compute/statement":       routeAccessClient,
	"GET /compute/spend":           routeAccessClient,
	"POST /compute/refund":         routeAccessClient,
	"POST /compute/promo/redeem":   routeAccessClient,
	"GET /compute/terms":           routeAccessClient,
	"POST /compute/terms":          routeAccessClient,
	"GET /compute/reserve":         routeAccessClient,
	"POST /compute/reserve":        routeAccessClient,
	"GET /compute/overruns":        routeAccessClient,
	"POST /compute/overruns":       routeAccessClient,

	// the network's name (DESIGN-NAMES.md): the acts are an Owner's or Admin's by the role gate
	"GET /network/name":               routeAccessNetwork, // the name, its claims and its cases; who may act is in the answer
	"POST /network/name/x-start":      routeAccessNetwork, // proves an X account for this network's name
	"POST /network/name/x-finish":     routeAccessNetwork, // the same flow's end, for the person who began it
	"POST /network/name/claim":        routeAccessNetwork, // claims or takes the name that was offered
	"POST /network/name/claim-cancel": routeAccessNetwork, // ends the network's own claim
	"POST /network/name/hand-over":    routeAccessNetwork, // lets the claimed name go now, for another one
	"POST /network/name/object":       routeAccessNetwork, // objects to a claim, which a person then decides
	"POST /network/name/show-handle":  routeAccessNetwork, // shows or hides the X account beside the name
	"GET /names/addresses-moved":      routeAccessPublic,
	"POST /names/claim":               routeAccessPublic,
	"POST /names/report":              routeAccessPublic,
	"POST /names/case":                routeAccessPublic,
	"POST /names/case-act":            routeAccessPublic,
}

// The routes that read no credential at all: public routes answering every caller alike, in front of
// which no gate reads a bearer, so a token sent there is never decoded, verified or counted, and the route learns an
// address and never a member. The strict_exp, forwarding client and lag.dev guest gates, which every other public
// route keeps, refuse a credential only after reading it, so these routes go without them; being public, they carry
// no client token, role or intended network gate either. A sidecar's token, a forwarding client's, a guest's and none
// are answered alike, and the route's handler reads none of them. TestCredentialUnreadRoutesArePublic holds each to
// the public class. DESIGN-COMPUTE §14.3's model routes (CO-49): "no token, so the api learns a file and an address
// but never a member" (§6.5). GET /hello is the one connect's client strategy asks, with the bearer of the request it
// goes beside, to learn that api answers: refused, each of a sidecar's requests was one more refusal on the count that
// watches for a sidecar's token where it has no business (HOME-10). GET /skills/pack names the files that a device then
// takes by the model routes (DESIGN-COMPUTE §60.4), so it too never says who asks. POST /bash/missing-commands takes a
// report that says nothing of who sends it, so that a token sent with one by mistake doesn't either (§61.4, CO-235).
var credentialUnreadRoutes = map[string]bool{
	"GET /hello":                                  true,
	"GET /skills/pack":                            true,
	"GET /compute/models/([^/]+)/index":           true,
	"HEAD /compute/models/([^/]+)/index":          true,
	"GET /compute/models/([^/]+)/chunks/([^/]+)":  true,
	"HEAD /compute/models/([^/]+)/chunks/([^/]+)": true,
	"POST /bash/missing-commands":                 true,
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

// The only routes a strict_exp bearer reaches (§7.4). Every other route refuses
// it before its handler runs, whatever its class, a new or unclassified route
// included, so an omission here fails closed. A route classified sidecar by
// §5-§21 joins this list when it lands; §7.4 names those it knows
// (/sidecar/*, /network/config/*, /network/enroll, /network/bridge/share*,
// /acl/*, POST /approval/cancel, /tls/*, /mail/*, /smtp/*, /socket/*, /dns/*,
// GET /abuse/status and POST /abuse/mail-report), and TestSidecarTokenRoutes fails a route under those paths
// that is not here. The route's own class still applies, so /smtp/appeal,
// /mail/disable, /mail/enable-again and /mail/direct-mx stay refused.
//
// POST /oauth/token is not here. §7.4 admits a sidecar there for its exchange
// alone (§7.8), and the exchange takes the client token in its form as the
// subject token, with its own DPoP proof (oauth/exchange.go), never as a bearer:
// the route is Public, so a sidecar's exchange reaches it with no bearer at all,
// and a strict_exp bearer is refused there on every grant like anywhere else.
var strictExpRoutes = map[string]bool{
	"GET /auth/refresh":           true, // with the proof
	"POST /network/auth-client":   true, // with the proof; its children inherit both marks
	"POST /network/remove-client": true, // its own client or children (the model)
	"GET /key/([^/]+)":            true,
	"POST /connect/control":       true,
	// §5.15's sidecar routes (CORE-M1-06)
	"POST /sidecar/bind":               true,
	"POST /sidecar/let-in":             true,
	"POST /sidecar/storage-holder":     true,
	"POST /sidecar/cloud-invite":       true,
	"POST /sidecar/enclave-invite":     true,
	"GET /sidecar/identity/([^/]+)":    true,
	"GET /sidecar/identity":            true,
	"GET /sidecar/signing-key/([^/]+)": true,
	// §6.8's sync routes (PROTO-M1-10)
	"GET /sidecar/sync/poll":     true,
	"GET /sidecar/sync/versions": true,
	"GET /sidecar/sync/([^/]+)":  true,
	// §20.7's limits (QUOTA-M1-03)
	"GET /sidecar/limits": true,
	// §12.5's label and alias of the bearer's own network (owner decision 421, QD-935); off forwardOnlyRoutes, so a
	// forwarding client's token is refused there
	"GET /sidecar/label": true,
	// §7.6's SCIM queue for the indexer ServiceSettings.scim_signer names; every other client token is refused 403 by
	// the model (QD-829)
	"GET /sidecar/scim-changes": true,
	// §7.6's groups at the sign-in provider; every device of somebody who is no Owner or Admin is refused 403 by the
	// model
	"GET /sidecar/directory-groups": true,
	// §18.7's wake token (SDK-M8-09)
	"POST /sidecar/push-token": true,
	// §6.16's summons of a silent own app host (PROTO-M8-02)
	"POST /sidecar/wake": true,
	// the devices of the bearer's own member that wait to be let in (decision 1232)
	"GET /sidecar/waiting": true,
	// and refusing one that waits (D-UI-69)
	"POST /sidecar/waiting-refuse": true,
	// and what a removal would sign out (decision 1592)
	"POST /sidecar/removal-preview": true,
	// §6.8's Local stores: a store holder's content-free evs hints for its sleeping subscribers (D-PROTO-24)
	"POST /sidecar/hint": true,
	// §18.8's unload beacon (TEAM-M1-10), Public: a bearer is ignored there
	"POST /sidecar/close": true,
	// §7.8's enrollment (TEAM-M1-04), Public: a bearer is ignored there
	"POST /network/enroll": true,
	// §7.5's proof of an invited person's first device, for the bearer's own bound sidecar (the model)
	"POST /network/member-invite-join": true,
	// and `ur`'s daemon reads the proofs for the invites its member made (the model)
	"GET /network/member-invite-joins": true,
	// §8.9's ack (ACL-M2-12)
	"POST /acl/ack": true,
	// §8.11's invites (ACL-M6-03)
	"POST /acl/invite":        true,
	"POST /acl/accept-invite": true,
	// §15.15's mail routes (MAIL-M7-22)
	"GET /mail/records":         true,
	"POST /mail/records/check":  true,
	"POST /mail/records/repair": true,
	"POST /mail/enable":         true,
	"POST /mail/burned":         true,
	"GET /mail/status":          true,
	// §14.14's three Client routes (SMTP-M9-19); POST /smtp/appeal is an admin's and stays off
	"POST /smtp/dkim-keys": true,
	"GET /smtp/status":     true,
	"GET /smtp/reports":    true,
	// §21.16's status (ABUSE-M5-11) and a person's mail report (§21.8), the two /abuse/ routes a sidecar reaches: the
	// form's report, cases, appeal and staff routes refuse it here
	"GET /abuse/status":       true,
	"POST /abuse/mail-report": true,
	// §16.6's cancel (MCP-M3-23)
	"POST /approval/cancel": true,
	// §13.15's certificate routes (TLS-M5-16); the two order routes take a service token, so a
	// strict_exp bearer is refused there by the controller, not by this gate
	"POST /tls/cert-order":        true,
	"GET /tls/cert-order/([^/]+)": true,
	"GET /tls/certs":              true,
	"POST /tls/cert-revoke":       true,
	// the custom-domain routes (TLS-M6-05), each a service token's
	"POST /tls/cert-register":           true,
	"POST /tls/custom-claim":            true,
	"POST /tls/custom-progress":         true,
	"POST /tls/custom-account":          true,
	"POST /tls/custom-challenge":        true,
	"GET /tls/custom-challenge/([^/]+)": true,
	// §17.16's share tables (BRIDGE-M6-02)
	"GET /network/bridge/share/([^/]+)":    true,
	"PUT /network/bridge/share/([^/]+)":    true,
	"DELETE /network/bridge/share/([^/]+)": true,
	"GET /network/bridge/shares":           true,
	// §7.9's authorization log (TEAM-M2-13); an unadmitted client reads it and
	// posts a recovery-signed statement only (the controller)
	"POST /network/config/delta":      true,
	"POST /network/config/projection": true,
	"GET /network/config/projection":  true,
	// §7.9's site loss, only while sidecar.yml's reseed is true (TEAM-M3-02)
	"POST /network/config/reseed": true,
	// §7.9's upgrade and renewal: a local store's log handed to api (owner decision 816)
	"POST /network/config/adopt": true,
	// a device's storage on its way to our servers (owner decision 1322)
	"POST /network/storage/move": true,
	"GET /network/storage/move":  true,
	// §7.9's downgrade: the hosted log stopped for the store that takes it over
	"POST /network/config/release": true,
	// DESIGN-COMPUTE §14.3's api/compute routes (CSRV-M12-04), each a sidecar's: §9.10's rights refuse what a device
	// may not do (the frame), and a client bound to no admitted sidecar is refused by the mount
	"GET /compute/balance":         true,
	"POST /compute/checkout":       true,
	"POST /compute/credits/x402":   true,
	"POST /compute/credits/crypto": true,
	"GET /compute/tiers":           true,
	"POST /compute/request":        true,
	"GET /compute/paygo":           true,
	"GET /compute/charges":         true,
	"GET /compute/statement":       true,
	"GET /compute/spend":           true,
	"POST /compute/refund":         true,
	"POST /compute/promo/redeem":   true,
	"GET /compute/terms":           true,
	"POST /compute/terms":          true,
	"GET /compute/reserve":         true,
	"POST /compute/reserve":        true,
	"GET /compute/overruns":        true,
	"POST /compute/overruns":       true,

	// what a network signed of a share (§17.16)
	"PUT /network/bridge/share/([^/]+)/statement": true,
}

// The only routes a forward_only bearer reaches (§7.4's mark row, owner
// decision 197): a sidecar's forwarding client F, which its app's VPN component
// holds, and F's window clients, which inherit the mark. Each is on
// strictExpRoutes too, since F is strict_exp; every other route of that list
// refuses F with the strict_exp gate's 403, and a lookup of the mark that fails
// refuses as a mark would. F refreshes and mints and removes its own children
// with its proof (the model limits a client token to its own children), reads
// the log, an identity and its key, and long-polls for hints; its exchange is
// the Public token route's, which takes F's token in its form (oauth's
// exchange_scopes.go gives it the config's r alone).
var forwardOnlyRoutes = map[string]bool{
	"GET /auth/refresh":                true,
	"POST /network/auth-client":        true,
	"POST /network/remove-client":      true,
	"GET /network/config/projection":   true,
	"GET /sidecar/identity/([^/]+)":    true,
	"GET /sidecar/identity":            true,
	"GET /sidecar/signing-key/([^/]+)": true,
	"GET /sidecar/sync/poll":           true,
	"GET /key/([^/]+)":                 true,
	"POST /connect/control":            true,
}

// The routes where a strict_exp bearer proves its ClientKey (§7.4).
// POST /oauth/token's exchange checks its own proof of its subject
// token (oauth/exchange.go).
var strictExpProofRoutes = map[string]bool{
	"POST /sidecar/cloud-invite":   true,
	"POST /sidecar/enclave-invite": true,
	"GET /auth/refresh":            true,
	"POST /network/auth-client":    true,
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

// The class a route's gates apply: its table entry. §7.4's stage 2 six (the G5
// and G6 routes) are Network for every network since AUTHZ1.md's step 1
// (2026-12-12), whatever stage 2's state.
func routeAccessFor(route *router.Route) routeAccess {
	key := routeAccessKey(route)
	if access, ok := routeAccessByRoute[key]; ok {
		return access
	}
	return routeAccessNetwork
}

// clientCredentialRefusesAdmin decides whether a client token is refused on
// the app admin and own client payout routes too. Tests replace it.
var clientCredentialRefusesAdmin = model.ClientCredentialRefusesAdmin

// Decides whether one client's tokens are, wherever its network stands (§7.4).
// Tests replace it.
var clientRefusesAdmin = model.ClientRefusesAdmin

// The key a strict_exp bearer's proof must be signed by. Tests replace it.
var clientProofPublicKey = model.ClientProofPublicKey

// Whether a client was removed from its network, which no client comes back
// from. Tests replace it.
var clientRemoved = func(ctx context.Context, clientId server.Id) (removed bool) {
	// a lookup that fails answers false: the proof gate's refusal stands
	server.HandleError(func() {
		_, err := model.FindActiveClientNetwork(ctx, clientId)
		removed = errors.Is(err, model.ErrActiveClientNotFound)
	})
	return
}

// The route that renews a sidecar's token.
const strictExpRefreshRouteKey = "GET /auth/refresh"

// Whether a client is a forwarding client or a child of one. Tests replace it.
var clientForwardOnly = model.ClientForwardOnly

// What a refusal of the P0 auth fix was, as counted.
const (
	p0RefusalClientAdmin = "client_admin"
	p0RefusalStrictExp   = "strict_exp_route"
	p0RefusalProof       = "strict_exp_proof"
	p0RefusalForwardOnly = "forward_only_route"
	// the one result since M1
	p0ResultRefused = "refused"
)

var childAdminCallCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "auth",
		Name:      "child_admin_calls_total",
		Help:      "Calls the P0 auth fix refuses, by route template, by what refuses them (client_admin: a child or admin_refused client on an app admin or own client payout route; strict_exp_route: a strict_exp token off its allowlist; strict_exp_proof: a strict_exp token without a good proof; forward_only_route: a forwarding client's token off its shorter allowlist) and by result, refused since M1 enforces stage 1 (logged in M0's log-only days)",
	},
	[]string{"route", "refusal", "result"},
)

func init() {
	prometheus.MustRegister(childAdminCallCounter)
}

// Counts a call the P0 auth fix refuses, and refuses it. A refusal is driven by
// client input, so it is counted, with the detail at V(1). The result label stays
// for the series M0's log-only days wrote, which counted "logged" there.
func refuseP0Call(routeKey string, refusal string, byJwt *session.ByJwt) bool {
	childAdminCallCounter.WithLabelValues(routeKey, refusal, p0ResultRefused).Inc()
	if glog.V(1) {
		glog.Infof("[auth][%s]%s %s: client %s on %s\n", byJwt.NetworkId, refusal, p0ResultRefused, byJwt.ClientId, routeKey)
	}
	return true
}

// §7.4's check: clientCredentialRefusesAdmin || clientRefusesAdmin. An Embed
// network's client tokens, and those of a client an agent key or a device
// adoption opened, are refused outright, and are not stage 1's to count; stage 1
// adds any network's child and admin_refused clients, and a client whose
// marks cannot be read (D-TEAM-1).
func refuseClientAdmin(ctx context.Context, routeKey string, byJwt *session.ByJwt) bool {
	if clientCredentialRefusesAdmin(ctx, byJwt) {
		return true
	}
	if clientRefusesAdmin(ctx, byJwt.NetworkId, *byJwt.ClientId) {
		return refuseP0Call(routeKey, p0RefusalClientAdmin, byJwt)
	}
	return false
}

// Whether a client token on an own device route is no device of the network's
// own people. A client that is top-level is its own root.
func refuseOtherDevice(ctx context.Context, byJwt *session.ByJwt) bool {
	return byJwt.RootClientId != nil && *byJwt.RootClientId != *byJwt.ClientId || clientCredentialRefusesAdmin(ctx, byJwt)
}

// Whether a strict_exp bearer on a route forwardOnlyRoutes does not hold is a
// forwarding client's, which it then refuses: true too when the mark cannot be
// read, so a failed lookup never widens a forwarding client's routes.
func refuseForwardOnly(ctx context.Context, routeKey string, byJwt *session.ByJwt) bool {
	if byJwt.ClientId == nil {
		return refuseP0Call(routeKey, p0RefusalForwardOnly, byJwt)
	}
	forwardOnly, err := clientForwardOnly(ctx, byJwt.NetworkId, *byJwt.ClientId)
	if err != nil || forwardOnly {
		return refuseP0Call(routeKey, p0RefusalForwardOnly, byJwt)
	}
	return false
}

// Whether the request's proof shows the strict_exp bearer holds its ClientKey:
// its newest bound key, the proof naming the request's method and its path at
// the api's public origin. A proof spends its jti here, whatever the gate then
// decides. The error is session.ErrAuthUnavailable where the store that holds the
// key, or the spent proofs, could not say: the proof may well be good, and a
// device that is told so asks again instead of taking it as refused.
func strictExpProofHolds(r *http.Request, bearerToken string, byJwt *session.ByJwt) (bool, error) {
	boundKey, err := clientProofPublicKey(r.Context(), *byJwt.ClientId)
	if err == nil {
		var dpopRequest *session.DpopRequest
		dpopRequest, err = session.NewApiDpopRequest(r, bearerToken, *byJwt.ClientId, boundKey)
		if err == nil {
			err = session.VerifyDpopProof(r.Context(), dpopRequest)
		}
	}
	if err != nil {
		if glog.V(1) {
			glog.Infof("[auth][%s]proof of client %s refused: %s\n", byJwt.NetworkId, byJwt.ClientId, err)
		}
		if errors.Is(err, model.ErrClientKeyUnread) || errors.Is(err, session.ErrAuthUnavailable) {
			return false, session.ErrAuthUnavailable
		}
		return false, nil
	}
	return true, nil
}

// applyRouteAccess marks the agent key routes as routes an agent key
// authenticates on, puts the client token gate in front of every admin route and
// every own client payout route, the strict_exp gate in front of every route off
// a sidecar's allowlist and the proof gate in front of the routes where a sidecar
// renews or mints, the limited sign-in gate in front of the acts that ask for a
// recent sign-in (route_limited.go), the lag.dev guest gate in front of every route but the guest's
// own, and the intended network gate in front of every route that takes a
// URnetwork credential: every class but public, whose routes do not act for the
// bearer's network (AUTHZ1.md §10). The intended network gate runs first, so a
// request meant for another network is refused before any other gate or the
// handler looks at it. The strict_exp gate runs before the client token gate, so
// a sidecar's token hears its own refusal on every route off its list. A public
// route of credentialUnreadRoutes takes none of the gates that read a bearer, the
// strict_exp, forwarding client and lag.dev guest gates included. Outside
// them all, every route but the status route answers 503 while sidecar.yml's
// restore_hold holds it (restore_hold.go).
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
		routeKey := routeAccessKey(route)
		// a public route that reads no credential has no gate that would read one; any other route keeps them all
		credentialUnread := credentialUnreadRoutes[routeKey] && access == routeAccessPublic
		if strictExpProofRoutes[routeKey] {
			route = router.RequireStrictExpProof(route, func(r *http.Request, bearerToken string, byJwt *session.ByJwt) (bool, error) {
				holds, err := strictExpProofHolds(r, bearerToken, byJwt)
				if err != nil || holds {
					return false, err
				}
				if routeKey == strictExpRefreshRouteKey && clientRemoved(r.Context(), *byJwt.ClientId) {
					// a signed revocation ends the client's proof key with the client (§7.10's Community paragraph), so it
					// can prove nothing. The handler's authentication answers a removed client 401, on which its sidecar
					// leaves the network (§5.6, §18.5); a 403 it would ask past until its token expires.
					return false, nil
				}
				return refuseP0Call(routeKey, p0RefusalProof, byJwt), nil
			})
		}
		if teamSignInRefused(routeKey) {
			route = router.RefuseTeamSignIns(route)
		}
		if !credentialUnread && terminalSignInRefused(routeKey) {
			route = router.RefuseTerminalSignIns(route)
		}
		if limitedSignInRefused(routeKey, access) {
			// nearest the handler of the gates that read a credential but the
			// proof's, so nobody is asked to sign in again for what their role or
			// their kind of credential is refused anyway
			route = router.RefuseLimitedSignIns(route, func(ctx context.Context, byJwt *session.ByJwt) bool {
				return refuseLimitedSignIn(ctx, routeKey, byJwt)
			})
		}
		switch access {
		case routeAccessNetwork, routeAccessAppAdmin:
			// §7.5's roles: a team member's credential reaches the route only
			// with its permission (route_permission.go)
			route = router.RequireRolePermission(route, func(r *http.Request) bool {
				return refuseRolePermission(r, routeKey)
			})
		default:
			if _, ok := memberPermissionByRoute[routeKey]; ok {
				route = router.RequireRolePermission(route, func(r *http.Request) bool {
					return refuseMemberPermission(r, routeKey)
				})
			}
		}
		switch access {
		case routeAccessNetwork:
			route = router.RefuseClientCredentials(route, router.RefuseEveryClientCredential)
		case routeAccessAppAdmin, routeAccessOwnClientPayout:
			route = router.RefuseClientCredentials(route, func(ctx context.Context, byJwt *session.ByJwt) bool {
				return refuseClientAdmin(ctx, routeKey, byJwt)
			})
		case routeAccessOwnDevice:
			route = router.RefuseClientCredentials(route, refuseOtherDevice)
		}
		switch {
		case credentialUnread:
		case !strictExpRoutes[routeKey]:
			route = router.RefuseStrictExpCredentials(route, func(ctx context.Context, byJwt *session.ByJwt) bool {
				return refuseP0Call(routeKey, p0RefusalStrictExp, byJwt)
			})
		case !forwardOnlyRoutes[routeKey]:
			route = router.RefuseForwardOnlyCredentials(route, func(ctx context.Context, byJwt *session.ByJwt) bool {
				return refuseForwardOnly(ctx, routeKey, byJwt)
			})
		}
		if !lagGuestRoutes[routeKey] && !credentialUnread {
			route = router.RefuseLagGuestCredentials(route)
		}
		if access != routeAccessPublic {
			route = router.RefuseIntendedNetworkMismatch(route)
		}
		// outermost, so a held route reads no credential and no row
		if !restoreHoldOpenRoutes[routeKey] {
			route = router.RefuseWhileRestoreHeld(route, restoreHeld, DefaultRestoreHoldSettings().RetryAfter)
		}
		if routeKey == "GET /compute/tiers" {
			route = router.VaryAuthorization(route)
		}
		applied = append(applied, route)
	}
	return applied
}
