package api

import (
	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/scim"
	"time"
)

// Tunables of the api route set.
type RouteSettings struct {
	// The streamed bodies of the provider work routes and of POST
	// /verify/original/close: a body idle or in transfer for 60 s ends, the
	// answer is due 300 s after the body is in hand, and a drain takes at most
	// 5 s. router.StreamingBody says what each zero leaves in place.
	ProviderWorkBody router.StreamingBody
}

func DefaultRouteSettings() *RouteSettings {
	return &RouteSettings{
		ProviderWorkBody: router.StreamingBody{
			IdleTimeout:     60 * time.Second,
			TransferTimeout: 60 * time.Second,
			ResponseTimeout: 300 * time.Second,
			DrainTimeout:    5 * time.Second,
		},
	}
}

// Routes returns the full set of api routes.
//
// It is shared by the apicli command and by integration tests that serve the
// api in-process (e.g. the proxy integration test), so both exercise the exact
// same handler set.
//
// The oauth authorization server routes (IDP.md) are served here too. Their
// issuer is a separate hostname, which the load balancer routes to this
// service; the routes themselves are path-matched, so they answer on either
// host. The issuer published in the discovery documents is what clients use.
//
// What the routes run on, the gate cache and what reads it, §21's effects and
// standing, the device grant and certs among it, a process installs before it
// serves them, through controller.InstallApiRoutes, as api's main does (alt's
// did until main retired alt for connect's lb_alt front); the routes of a
// process that installs none answer closed.
func Routes() []*router.Route {
	return routesWithReservedAttemptUpload(nil, routeOwners{})
}

// The background owners only the API lifecycle supplies. A nil owner leaves
// its route bare: the route never starts one itself.
type routeOwners struct {
	notifications  *model.ContractOriginNotifications
	appearances    *model.ProviderAppearances
	stuckProviders *controller.StuckProviderSignals
	// the override of the apps' strict window handover the find-providers2
	// answers carry
	windowStrictHandover *controller.WindowStrictHandoverControl
}

// Only the API lifecycle supplies this authenticated cache; the route never
// starts a background owner or dials a provider on an upload request.
func routesWithReservedAttemptUpload(reserved handlers.SnReservedAttemptUploadLane, owners routeOwners) []*router.Route {
	providerWork := handlers.NewProviderWorkHandlers()
	quotaService := handlers.NewQuotaServiceHandlers(nil, nil)
	internalGateProjection := handlers.NewInternalGateProjectionHandlers(nil)
	internalGateEdgeClient := handlers.NewInternalGateEdgeClientHandlers(nil)
	internalGateAbuseNotice := handlers.NewInternalGateAbuseNoticeHandlers(nil)
	internalGateReportKey := handlers.NewInternalGateReportKeyHandlers(nil)
	internalGateIdentityClients := handlers.NewInternalGateIdentityClientsHandlers(nil)
	verifyRequestClosure := handlers.NewVerifyRequestClosureHandlers()
	providerWorkBody := DefaultRouteSettings().ProviderWorkBody
	connectControl := handlers.ConnectControl
	if owners.notifications != nil || owners.stuckProviders != nil {
		connectControl = handlers.ConnectControlWithOwners(owners.notifications, owners.stuckProviders)
	}
	findProviders2 := handlers.NetworkFindProviders2
	if owners.appearances != nil || owners.windowStrictHandover != nil {
		findProviders2 = handlers.NetworkFindProviders2WithOwners(owners.appearances, owners.windowStrictHandover)
	}
	routes := []*router.Route{
		router.NewStreamingRoute("POST", "/provider-work/v1/owners", providerWork.ServeHTTP, providerWorkBody),
		router.NewRoute("GET", "/provider-work/v1/owners", providerWork.ServeHTTP),
		router.NewRoute("GET", "/provider-work/v1/requests", providerWork.ServeHTTP),
		router.NewStreamingRoute("POST", "/provider-work/v1/requests", providerWork.ServeHTTP, providerWorkBody),
		router.NewRoute("GET", "/provider-work/v1/requests/([^/]+)", providerWork.ServeHTTP),
		router.NewStreamingRoute("POST", "/provider-work/v1/cuts", providerWork.ServeHTTP, providerWorkBody),
		router.NewRoute("GET", "/provider-work/v1/cuts/([^/]+)", providerWork.ServeHTTP),
		router.NewStreamingRoute("POST", "/provider-work/v1/authorities", providerWork.ServeHTTP, providerWorkBody),
		router.NewRoute("GET", "/provider-work/v1/windows", providerWork.ServeHTTP),
		router.NewRoute("GET", "/privacy.txt", router.Txt),
		router.NewRoute("GET", "/terms.txt", router.Txt),
		router.NewRoute("GET", "/vdp.txt", router.Txt),
		router.NewRoute("GET", "/robots.txt", router.RobotsTxt),
		router.NewRoute("GET", "/status", router.WarpStatus),
		router.NewRoute("GET", "/clock", handlers.Clock),
		router.NewRoute("GET", "/health", handlers.Health),
		// the blocker's signed list for the apps' network updates
		router.NewRoute("GET", "/blocker/update", handlers.BlockerUpdate),
		// The sim-latency competition ended on 2026-12-21. Only its published
		// v2 round results stay, read-only and public, because the ur.xyz
		// research page links them; /decisions is the same view's alias.
		router.NewRoute("GET", "/competition/v2/rounds/([^/]+)/result", handlers.CompetitionV2RoundResult),
		router.NewRoute("GET", "/competition/v2/rounds/([^/]+)/decisions", handlers.CompetitionV2Decisions),
		// /stats/last-90 stays up: it serves a redis-exported blob and does not
		// touch the db.
		router.NewRoute("GET", "/stats/last-90", handlers.StatsLast90),
		// /stats/providers-map likewise serves a redis-exported blob (provider
		// counts by country/region + centroids), refreshed by ExportProvidersMap.
		router.NewRoute("GET", "/stats/providers-map", handlers.StatsProvidersMap),
		// The statistics apis below (plus /network/ranking and /transfer/stats
		// further down) run live aggregates tagged with server.ReplicaDb, so
		// they offload to a db replica when one is attached.
		router.NewRoute("GET", "/stats/providers", handlers.StatsProviders),
		router.NewRoute("POST", "/stats/providers-last-n", handlers.StatsProvidersLastN),
		router.NewRoute("POST", "/stats/provider-last-n", handlers.StatsProvider),
		router.NewRoute("POST", "/stats/providers-overview-last-n", handlers.StatsProvidersOverview),
		// legacy aliases (kept for existing callers during migration)
		router.NewRoute("GET", "/stats/providers-overview-last-90", handlers.StatsProvidersOverviewLast90),
		router.NewRoute("POST", "/stats/provider-last-90", handlers.StatsProviderLast90),
		router.NewRoute("POST", "/stats/leaderboard", handlers.GetLeaderboard),
		// all-time points leaderboard: reads a snapshot table (no live aggregate)
		router.NewRoute("POST", "/stats/points-leaderboard", handlers.GetPointsLeaderboard),
		router.NewRoute("POST", "/auth/login", handlers.AuthLogin),
		router.NewRoute("POST", "/auth/wallet-nonce", handlers.AuthWalletNonce),
		router.NewRoute("POST", "/auth/login-with-password", handlers.AuthLoginWithPassword),
		router.NewRoute("POST", "/auth/verify", handlers.AuthVerify),
		router.NewRoute("POST", "/auth/wallet-challenge", handlers.AuthWalletChallenge),
		router.NewRoute("GET", "/auth/refresh", handlers.AuthRefreshToken),
		router.NewRoute("POST", "/auth/network-refresh", handlers.AuthNetworkRefreshToken),
		router.NewRoute("POST", "/auth/verify-send", handlers.AuthVerifySend),
		router.NewRoute("POST", "/auth/password-reset", handlers.AuthPasswordReset),
		router.NewRoute("POST", "/auth/password-set", handlers.AuthPasswordSet),
		router.NewRoute("POST", "/auth/network-check", handlers.NetworkCheck),
		router.NewRoute("POST", "/auth/network-create", handlers.NetworkCreate),
		router.NewRoute("POST", "/auth/network-delete", handlers.RemoveNetwork),
		router.NewRoute("POST", "/auth/code-create", handlers.AuthCodeCreate),
		router.NewRoute("POST", "/auth/code-login", handlers.AuthCodeLogin),
		router.NewRoute("POST", "/auth/apple/callback", handlers.AuthAppleOAuthCallback),
		router.NewRoute("GET", "/auth/apple/callback", handlers.AuthAppleOAuthCallback),
		router.NewRoute("GET", "/auth/google/callback", handlers.AuthGoogleOAuthCallback),
		router.NewRoute("GET", "/auth/microsoft/start", handlers.AuthMicrosoftOAuthStart),
		router.NewRoute("GET", "/auth/microsoft/callback", handlers.AuthMicrosoftOAuthCallback),
		router.NewRoute("GET", "/auth/x/start", handlers.AuthXOAuthStart),
		router.NewRoute("GET", "/auth/x/callback", handlers.AuthXOAuthCallback),
		router.NewRoute("GET", "/auth/sign-in-methods", handlers.AuthSignInMethods),
		router.NewRoute("POST", "/auth/add-auth", handlers.AuthAdd),
		router.NewRoute("POST", "/auth/remove-auth", handlers.AuthRemove),
		router.NewRoute("GET", "/auth/email-change", handlers.AuthEmailChangeStatus),
		router.NewRoute("POST", "/auth/email-change", handlers.AuthEmailChange),
		router.NewRoute("POST", "/auth/email-change/confirm", handlers.AuthEmailChangeConfirm),
		router.NewRoute("POST", "/auth/email-change/cancel", handlers.AuthEmailChangeCancel),
		router.NewRoute("POST", "/auth/regenerate-seedphrase", handlers.AuthRegenerateSeedphrase),
		router.NewRoute("POST", "/auth/generate-seedphrase", handlers.AuthGenerateSeedphrase),
		router.NewRoute("POST", "/network/auth-client", handlers.AuthNetworkClient),
		router.NewRoute("POST", "/network/register-client-v1", handlers.RegisterNetworkClient),
		router.NewRoute("POST", "/network/remove-client", handlers.RemoveNetworkClient),
		router.NewRoute("POST", "/network/remove-clients", handlers.RemoveNetworkClients),
		// a provider offering itself as an extender; the handler probes the
		// caller address back before anything is stored (connect/EXTENDER.md C2)
		router.NewRoute("POST", "/network/extender-activate", handlers.ExtenderActivate),
		// the continent a client tries extenders on first, and the provider
		// latency attestations an extender forwards (connect/DESIGNNOTES4.md);
		// the latter stays for one release beside the ping report that
		// supersedes it (connect/GEOMAP.md D14)
		router.NewRoute("GET", "/network/extender-hint", handlers.ExtenderHint),
		router.NewRoute("POST", "/network/extender-latency", handlers.ExtenderLatencyReport),
		// the gated tier of the directory: a release to the calling identity,
		// and a client's report of an extender it could not reach
		// (connect/EXTENDER.md R3, R4)
		router.NewRoute("POST", "/network/extender-release", handlers.ExtenderRelease),
		router.NewRoute("POST", "/network/extender-block-report", handlers.ExtenderBlockReport),
		// what a client's and an extender's tcp camouflage came to, which only
		// increments counters (connect/EXTENDER-SPLICE-ROLLOUT.md)
		router.NewRoute("POST", "/network/extender-camouflage-report", handlers.ExtenderCamouflageReport),
		// the pings a provider or an extender measured, reported by the pinger
		// with the target's co-signature (connect/GEOMAP.md §2.5)
		router.NewRoute("POST", "/network/ping-report", handlers.ExtenderPingReport),
		// an extender's lag.dev measurement certificate, polled with its
		// activation credential (lag.dev/PLAN.md A8)
		router.NewRoute("GET", "/network/extender-measurement-cert", handlers.ExtenderMeasurementCert),
		// the public seed bundle, the origin every seed mirror copies
		// (connect/EXTENDER-UPDATE2.md §2.3, controller.ExtenderSeedPath)
		router.NewRoute("GET", "/v1/seed\\.bin", handlers.ExtenderSeed),
		router.NewRoute("POST", "/network/provider-egress-location", handlers.ProviderEgressLocationSubmit),
		router.NewRoute("GET", "/network/provider-egress-due", handlers.ProviderEgressLocationDue),
		router.NewRoute("GET", "/network/provider-blackhole-due", handlers.ProviderBlackholeCheckDue),
		router.NewRoute("POST", "/network/provider-blackhole-checks", handlers.SubmitProviderBlackholeChecks),
		router.NewRoute("POST", "/network/provider-egress-attempt", handlers.ProviderEgressLocationAttempt),
		// operator-to-server, same operator secret: the destination pool the
		// prober loads each pass (connect/GEOMAP.md §11.4), in the prober
		// module's own Pool shape
		router.NewRoute("GET", "/network/provider-egress-destinations", handlers.ProviderEgressDestinations),
		// operator-to-server, same operator secret as the egress routes above:
		// the prober fetching the network client jwt that the bootstrap task
		// minted for it. This is what makes the credential arrive without a
		// human -- until it existed the task stored a jwt nothing ever read, and
		// an operator still had to hand-carry one into the prober's environment.
		// Returns the jwt and the client id it names, and nothing else -- but do
		// NOT read that narrowness as containment. The jwt itself carries
		// network_id, user_id and network_name as readable claims, and holding
		// it is enough to regenerate this account's seedphrase. The operator
		// secret checked in the handler is the actual gate. See
		// ProberCredentialResult, which spells this out.
		router.NewRoute("GET", "/network/prober-credential", handlers.ProberCredential),
		// operator-to-server, same operator secret: the certificate pins this
		// server observed DIRECTLY for the geolocation source hosts. The
		// prober fetches them here instead of carrying a compile-time
		// constant, and refuses to probe at all if it cannot get a complete
		// set -- probing unpinned would let the provider under test forge its
		// own location, which is the thing the probe exists to catch.
		router.NewRoute("GET", "/network/geolocation-source-pins", handlers.GeolocationSourcePins),
		// operator-to-server, gated by the same operator secret as the egress
		// location ingest above: the active bandwidth probe's download target,
		// its result submission, and the byte-budget reservation the prober
		// takes before spending any probe bytes
		router.NewRoute("GET", "/network/provider-bandwidth-test", handlers.ProviderBandwidthTest),
		router.NewRoute("POST", "/network/provider-bandwidth-result", handlers.ProviderBandwidthResult),
		router.NewRoute("POST", "/network/provider-bandwidth-reserve", handlers.ProviderBandwidthReserve),
		// operator-to-server, same operator secret again: the egress-health
		// run the prober takes over the tunnel the geolocation probe already
		// opened. Until this existed the result was a log line and nothing
		// else.
		router.NewRoute("POST", "/network/provider-egress-health", handlers.ProviderEgressHealthResult),
		// client-to-server, and the only route in this group that is NOT
		// operator-secret authed: a real client network reporting that a
		// provider carried nothing. Checked and accepted; nothing stores it
		// until the apps report -- see model.SubmitProviderClientVerdict.
		router.NewRoute("POST", "/network/provider-verdict", handlers.ProviderClientVerdictSubmit),
		router.NewRoute("GET", "/network/clients", handlers.NetworkClients),
		router.NewRoute("GET", "/network/sessions", handlers.NetworkSessions),
		router.NewRoute("POST", "/network/revoke-session", handlers.RevokeNetworkSession),
		router.NewRoute("POST", "/network/revoke-other-sessions", handlers.RevokeOtherNetworkSessions),
		router.NewRoute("GET", "/network/session-operations/([^/]+)", handlers.NetworkSessionOperation),
		router.NewRoute("GET", "/network/proxies", handlers.NetworkProxies),
		router.NewRoute("POST", "/network/proxy/rotate-exit", handlers.NetworkProxyRotateExit),
		router.NewRoute("POST", "/network/proxy/wg-config", handlers.NetworkProxyWgConfig),
		router.NewRoute("POST", "/network/proxy/openvpn-profile", handlers.NetworkProxyOpenVpnProfile),
		router.NewRoute("POST", "/network/proxy/openvpn-profile/revoke", handlers.NetworkProxyOpenVpnProfileRevoke),
		router.NewRoute("GET", "/network/client-exit", handlers.NetworkGetClientExit),
		router.NewRoute("POST", "/network/client-exit", handlers.NetworkSetClientExit),
		router.NewRoute("POST", "/network/client-exit/rotate", handlers.NetworkRotateClientExit),
		router.NewRoute("POST", "/network/client-exit/release", handlers.NetworkReleaseClientExit),
		router.NewRoute("GET", "/network/peers", handlers.NetworkPeers),
		router.NewRoute("GET", "/network/provider-locations", handlers.NetworkGetProviderLocations),
		router.NewRoute("POST", "/network/find-provider-locations", handlers.NetworkFindProviderLocations),
		router.NewRoute("POST", "/network/find-provider-carriers", handlers.NetworkFindProviderCarriers),
		router.NewRoute("POST", "/network/find-providers2", findProviders2),
		router.NewRoute("GET", "/network/user", handlers.GetNetworkUser),
		// the caller's own providers: why each is or is not offered to clients,
		// with its FindProviders2 appearances per minute over the last hour
		router.NewRoute("GET", "/network/provider-status", handlers.GetProviderStatus),
		router.NewRoute("POST", "/network/user/update", handlers.UpdateNetworkName),
		router.NewRoute("GET", "/network/ranking", handlers.GetLeaderboardNetworkRanking),
		router.NewRoute("POST", "/network/ranking-visibility", handlers.SetNetworkLeaderboardPublic),
		router.NewRoute("POST", "/network/points-ranking-visibility", handlers.SetNetworkPointsLeaderboardPublic),
		router.NewRoute("POST", "/network/emoji", handlers.SetNetworkEmojiTag),

		// block locations
		router.NewRoute("POST", "/network/block-location", handlers.NetworkBlockLocation),
		router.NewRoute("POST", "/network/unblock-location", handlers.NetworkUnblockLocation),
		router.NewRoute("GET", "/network/blocked-locations", handlers.GetNetworkBlockedLocations),

		// reliability
		router.NewRoute("GET", "/network/reliability", handlers.GetNetworkReliability),

		// per-client data caps for embedded clients (EMBED1.md): set and list
		// with the network's root token or an API key; read one with either, or
		// with the client's own token
		router.NewRoute("POST", "/network/client-data-cap", handlers.NetworkClientDataCapSet),
		router.NewRoute("GET", "/network/client-data-cap", handlers.NetworkClientDataCapGet),
		router.NewRoute("GET", "/network/client-data-caps", handlers.NetworkClientDataCapsList),

		// per-client ACL groups (EMBED1.md): "isolated" keeps a client out of the
		// network's peer list. Set with the network's root token or an API key;
		// read with either, or with the client's own token
		router.NewRoute("POST", "/network/client-acl-group", handlers.NetworkClientAclGroupSet),
		router.NewRoute("GET", "/network/client-acl-group", handlers.NetworkClientAclGroupGet),

		// whether the network is Embed-enabled, its client allowance and its
		// counted clients (EMBED1.md); the data-cap and ACL-group routes above
		// refuse a network that is not. Read with the root token or an API key
		router.NewRoute("GET", "/network/embed", handlers.NetworkEmbedGet),
		// self-serve Embed (EMBED1.md §7): ask for a starter pack (editable
		// while pending), then accept the offered terms once approved, which
		// starts the pack. The network's sign-in token only
		router.NewRoute("POST", "/network/embed/request", handlers.NetworkEmbedRequest),
		router.NewRoute("POST", "/network/embed/accept", handlers.NetworkEmbedAccept),

		// the public Services contact form (EMBED1.md)
		router.NewRoute("POST", "/services/contact-sales", handlers.ServicesContactSales),

		// the public Friends of the Network application form, posted to the
		// sales channel
		router.NewRoute("POST", "/friends/apply", handlers.FriendsApply),

		// the names of the commands that `ur bash` didn't have, from devices whose person turned it on (sidecar
		// DESIGN-COMPUTE §61.4)
		router.NewRoute("POST", "/bash/missing-commands", handlers.BashMissingCommands),

		router.NewRoute("POST", "/preferences/set-preferences", handlers.AccountPreferencesSet),
		router.NewRoute("POST", "/team-launch/notice", handlers.TeamLaunchNotice),
		router.NewRoute("GET", "/preferences", handlers.AccountPreferencesGet),
		router.NewRoute("POST", "/preferences/confirm-email", handlers.ProductUpdatesEmailConfirm),
		// the account Settings switch for the epoch earnings email, which its
		// one-click unsubscribe link turns off
		// (controller/epoch_earnings_email_setting.go)
		router.NewRoute("GET", "/preferences/epoch-earnings-email", handlers.EpochEarningsEmailGet),
		router.NewRoute("POST", "/preferences/set-epoch-earnings-email", handlers.EpochEarningsEmailSet),
		router.NewRoute("POST", "/feedback/send-feedback", handlers.FeedbackSend),
		router.NewRoute("POST", "/pay/stripe", handlers.StripeWebhook),
		router.NewRoute("POST", "/pay/coinbase", handlers.CoinbaseWebhook),
		router.NewRoute("POST", "/pay/circle", handlers.CircleWebhook), // todo - deprecate this
		router.NewRoute("POST", "/pay/play", handlers.PlayWebhook),
		router.NewRoute("POST", "/pay/solana", handlers.HeliusWebhook),
		// the Alchemy webhook (ETH Address Activity; Bitcoin has none, its
		// scanner reads every block), routed by its webhook id: a fast path
		// that only brings ETH's chain read forward
		// (controller/crypto_pay_alchemy.go)
		router.NewRoute("POST", "/pay/alchemy", handlers.AlchemyWebhook),
		router.NewRoute("POST", "/solana/payment-intent", handlers.CreateSolanaPaymentIntent),
		router.NewRoute("POST", "/solana/payment-transaction", handlers.CreateSolanaPaymentTransaction),
		router.NewRoute("POST", "/stripe/payment-intent", handlers.CreateStripePaymentIntent),
		router.NewRoute("POST", "/stripe/customer-portal", handlers.StripeCreateCustomerPortal),
		router.NewRoute("POST", "/stripe/create-checkout-session", handlers.StripeCreateCheckoutSession),
		router.NewRoute("POST", "/pay/data/checkout", handlers.PayDataCheckout),
		router.NewRoute("POST", "/pay/data/network-lookup", handlers.PayDataNetworkLookup),
		router.NewRoute("POST", "/pay/data/solana-intent", handlers.PayDataSolanaIntent),
		router.NewRoute("POST", "/pay/data/solana-status", handlers.PayDataSolanaStatus),
		// crypto payments (docs/CRYPTO-PAY-API.md): USDC on Solana, Zcash,
		// Monero, TAO, Bitcoin, ETH and SOL on one invoice API; the Solana
		// routes above stay for shipped clients
		router.NewRoute("GET", "/pay/crypto/assets", handlers.CryptoPaymentAssets),
		router.NewRoute("POST", "/pay/crypto/quote", handlers.CryptoPaymentQuote),
		router.NewRoute("POST", "/pay/crypto/intent", handlers.CryptoPaymentIntent),
		router.NewRoute("POST", "/pay/data/crypto-intent", handlers.PayDataCryptoIntent),
		router.NewRoute("POST", "/pay/crypto/status", handlers.CryptoPaymentStatus),
		router.NewRoute("POST", "/pay/crypto/requote", handlers.CryptoPaymentRequote),
		// gift codes, a year of Pro each (controller/gift_checkout_controller.go,
		// mmm/GIFTOFPRIVACY.md §10.2): by card or with a coin, without signing
		// in, or with Gamma, from the signed-in network's deposit
		router.NewRoute("GET", "/pay/gift/config", handlers.GiftConfig),
		router.NewRoute("POST", "/pay/gift/checkout", handlers.GiftCheckout),
		router.NewRoute("POST", "/pay/gift/crypto-intent", handlers.GiftCryptoIntent),
		router.NewRoute("POST", "/pay/gift/gamma-intent", handlers.GiftGammaIntent),
		router.NewRoute("POST", "/pay/gift/gamma-cancel", handlers.GiftGammaCancel),
		router.NewRoute("GET", "/pay/gift/gamma-orders", handlers.GiftGammaOrders),
		router.NewRoute("POST", "/pay/gift/order", handlers.GiftOrder),
		router.NewRoute("POST", "/pay/gift/cards\\.pdf", handlers.GiftCardsPdf),
		router.NewRoute("POST", "/pay/gift/check-code", handlers.GiftCheckCode),
		// Pay with Gamma (controller/gamma_controller.go, mmm/BTCPAY.md §18):
		// SN25 gamma deposits, charged by our spender; all by API
		router.NewRoute("GET", "/pay/gamma/services.json", handlers.GammaServices),
		router.NewRoute("GET", "/pay/gamma/terms", handlers.GammaTerms),
		router.NewRoute("POST", "/pay/gamma/intent", handlers.GammaPaymentIntent),
		router.NewRoute("POST", "/pay/gamma/status", handlers.GammaPaymentStatus),
		router.NewRoute("GET", "/pay/gamma/settings", handlers.GammaSettings),
		router.NewRoute("POST", "/pay/gamma/settings", handlers.GammaSetSettings),
		router.NewRoute("POST", "/pay/gamma/claim/challenge", handlers.GammaClaimChallenge),
		router.NewRoute("POST", "/pay/gamma/claim", handlers.GammaClaim),
		router.NewRoute("GET", "/wallet/balance", handlers.WalletBalance),
		router.NewRoute("POST", "/wallet/validate-address", handlers.WalletValidateAddress),
		router.NewRoute("POST", "/wallet/circle-init", handlers.WalletCircleInit),
		router.NewRoute("POST", "/wallet/circle-transfer-out", handlers.WalletCircleTransferOut),
		router.NewRoute("GET", "/subscription/balance", handlers.SubscriptionBalance),
		// acceptance-test only: drains the caller's own balance; refused unless
		// the caller's network is in the vault allowlist (acceptance-balance-drain.yml)
		router.NewRoute("POST", "/test/balance-drain", handlers.TestBalanceDrain),
		router.NewRoute("POST", "/test/balance-restore", handlers.TestBalanceRestore),
		// onboarding program (mmm/onboarding/PLAN.md): the welcome offer, the
		// closed client event schema, the campaign token endpoints and the
		// inline Stripe payment sheet
		router.NewRoute("POST", "/onboarding/offer/issue", handlers.OnboardingOfferIssue),
		router.NewRoute("POST", "/onboarding/click", handlers.OnboardingClick),
		router.NewRoute("GET", "/onboarding/feedback/([^/]+)", handlers.OnboardingFeedbackToken),
		// the outbound answer page's two buttons (controller/reengagement_outbound_answer.go)
		router.NewRoute("POST", "/onboarding/answer", handlers.OnboardingAnswer),
		router.NewRoute("POST", "/onboarding/answer/call", handlers.OnboardingAnswerCall),
		router.NewRoute("POST", "/client/events", handlers.ClientEventsSend),
		router.NewRoute("POST", "/client/crash-reports", handlers.ClientCrashReportsSend),
		// the onboarding results side (PLAN.md "OPTIMIZATION LOOP"): the
		// nightly aggregate and the registry, behind the vault admin bearers
		router.NewRoute("GET", "/admin/onboarding/results", handlers.AdminOnboardingResults),
		router.NewRoute("GET", "/admin/onboarding/email-tracker", handlers.AdminOnboardingEmailTracker),
		router.NewRoute("GET", "/admin/onboarding/experiments", handlers.AdminOnboardingExperiments),
		// the re-engagement results (mmm/reengagement/PLAN.md "MEASUREMENT"),
		// behind the same admin bearers
		router.NewRoute("GET", "/admin/reengagement/results", handlers.AdminReengagementResults),
		router.NewRoute("POST", "/subscription/stripe/payment-sheet", handlers.StripePaymentSheet),
		router.NewRoute("GET", "/subscription/stripe/prices", handlers.StripePrices),
		// the answer to the question after a refused free trial: subscribe and
		// pay now, or not
		router.NewRoute("POST", "/subscription/stripe/trial-answer", handlers.StripeTrialAnswer),
		// the monthly card plan changes to yearly: the exact amount, then the
		// charge
		router.NewRoute("POST", "/subscription/stripe/plan-change/preview", handlers.StripePlanChangePreview),
		router.NewRoute("POST", "/subscription/stripe/plan-change", handlers.StripePlanChange),
		// the "Manage subscription" screen: every store billing the network with
		// its paid-through date and auto-renew state; cancel/resume act on
		// Stripe, the other stores are cancelled on the store itself
		router.NewRoute("GET", "/subscription/details", handlers.SubscriptionDetails),
		router.NewRoute("POST", "/subscription/cancel", handlers.SubscriptionCancel),
		router.NewRoute("POST", "/subscription/resume", handlers.SubscriptionResume),
		router.NewRoute("POST", "/subscription/check-balance-code", handlers.SubscriptionCheckBalanceCode),
		router.NewRoute("POST", "/subscription/redeem-balance-code", handlers.SubscriptionRedeemBalanceCode),
		router.NewRoute("POST", "/subscription/create-payment-id", handlers.SubscriptionCreatePaymentId),
		// client purchase reporting (UPGRADE.md §4 item 2): verify proof of
		// purchase with the store and credit through the same idempotency
		// gates as the webhooks and the payment reconciler
		router.NewRoute("POST", "/subscription/verify-play-purchase", handlers.SubscriptionVerifyPlayPurchase),
		router.NewRoute("POST", "/subscription/verify-apple-transaction", handlers.SubscriptionVerifyAppleTransaction),
		// a card payment, reported when the checkout or the payment sheet
		// finishes: read back from Stripe and credited through the webhooks'
		// own code, so a late webhook no longer delays Pro
		router.NewRoute("POST", "/subscription/verify-stripe-checkout", handlers.SubscriptionVerifyStripeCheckout),
		// x402: agents pay inline (HTTP 402 + PAYMENT-SIGNATURE in v2, X-PAYMENT in
		// v1). Both 404 while x402 is not configured/enabled -- see
		// vault/<env>/x402.yml.
		router.NewRoute("GET", "/x402/skus", handlers.X402Skus),
		router.NewRoute("POST", "/x402/purchase", handlers.X402Purchase),
		router.NewRoute("POST", "/compute/credits/x402", computeApiWithLedger(handlers.X402ComputeCredits)),
		// the agents' skus, one route each, 402 before sign-in, and their
		// discovery (controller/x402_agent_purchase.go)
		router.NewRoute("POST", "/x402/agent/([^/]+)", handlers.X402AgentPurchase),
		router.NewRoute("GET", "/\\.well-known/x402", handlers.X402WellKnown),
		router.NewRoute("POST", "/device/add", handlers.DeviceAdd),
		router.NewRoute("POST", "/device/create-share-code", handlers.DeviceCreateShareCode),
		router.NewRoute("GET", "/device/share-code/([^/]+)/qr.png", handlers.DeviceShareCodeQR),
		router.NewRoute("POST", "/device/share-status", handlers.DeviceShareStatus),
		router.NewRoute("POST", "/device/confirm-share", handlers.DeviceConfirmShare),
		router.NewRoute("POST", "/device/create-adopt-code", handlers.DeviceCreateAdoptCode),
		router.NewRoute("GET", "/device/adopt-code/([^/]+)/qr.png", handlers.DeviceAdoptCodeQR),
		router.NewRoute("POST", "/device/adopt-status", handlers.DeviceAdoptStatus),
		router.NewRoute("POST", "/device/confirm-adopt", handlers.DeviceConfirmAdopt),
		router.NewRoute("POST", "/device/remove-adopt-code", handlers.DeviceRemoveAdoptCode),
		router.NewRoute("GET", "/device/associations", handlers.DeviceAssociations),
		router.NewRoute("POST", "/device/remove-association", handlers.DeviceRemoveAssociation),
		router.NewRoute("POST", "/device/set-association-name", handlers.DeviceSetAssociationName),
		router.NewRoute("POST", "/device/set-name", handlers.DeviceSetName), router.NewRoute("POST", "/connect/control", connectControl),
		// Unauthenticated public-key lookup; see handlers.GetClientKey.
		router.NewRoute("GET", "/key/([^/]+)", handlers.GetClientKey),
		// Signed registration history for a client id. Empty list, not an
		// error, when this operator does not run the signed path.
		router.NewRoute("GET", "/key/([^/]+)/history", handlers.GetClientKeyHistory),
		router.NewRoute("POST", "/sn/client-key/observation", handlers.SnClientKeyObservation),
		router.NewRoute("POST", "/sn/client-key/observations", handlers.SnClientKeyObservations),
		// routing verification (sn/VALIDATOR.md); auth is the protocol's own
		// Ed25519 signatures, not a JWT — see handlers.Verify
		router.NewRoute("POST", "/verify", handlers.Verify),
		router.NewRoute("GET", "/verify/keys", handlers.GetVerifyKeys),
		router.NewRoute("GET", "/verify/stats", handlers.GetVerifyStats),
		router.NewRoute("GET", "/verify/proofs", handlers.GetVerifyProofs),
		router.NewRoute("POST", "/verify/original", handlers.GetVerifyOriginalRequest),
		router.NewStreamingRoute("POST", "/verify/original/close", verifyRequestClosure.ServeHTTP, providerWorkBody),
		// subnet control plane (sn/PLAN.md §5, D-13)
		router.NewRoute("POST", "/sn/wallet", handlers.SnSetWallet),
		router.NewRoute("POST", "/sn/wallet/consent", handlers.SnWalletMappingChallenge),
		router.NewRoute("POST", "/sn/wallet/consent/history", handlers.SnWalletMappingHistory),
		router.NewRoute("POST", "/sn/wallet/network-consent", handlers.SnNetworkWalletMappingChallenge),
		router.NewRoute("POST", "/sn/wallet/network-consent/history", handlers.SnNetworkWalletMappingHistory),
		router.NewRoute("POST", "/sn/wallet/hotkey-consent", handlers.SnHotkeyWalletMappingConsent),
		router.NewRoute("POST", "/sn/wallet/hotkey-consent/history", handlers.SnHotkeyWalletMappingHistory),
		router.NewRoute("POST", "/sn/wallet/hotkey-delegation", handlers.SnHotkeyNetworkDelegationChallenge),
		router.NewRoute("POST", "/sn/wallet/hotkey-delegation/history", handlers.SnHotkeyNetworkDelegationHistory),
		router.NewRoute("GET", "/sn/wallet", handlers.SnGetWallet),
		router.NewRoute("POST", "/sn/wallet/validate", handlers.SnValidateWallet),
		router.NewRoute("POST", "/sn/wallet/disconnect-code", handlers.SnWalletDisconnectCode),
		router.NewRoute("POST", "/sn/wallet/disconnect", handlers.SnWalletDisconnect),
		router.NewRoute("GET", "/sn/head", handlers.SnHead),
		// the SN Top board (LEADERTOP.md §7): public with optional auth, and
		// the caller's detail
		router.NewRoute("GET", "/sn/top", handlers.SnTop),
		router.NewRoute("GET", "/sn/top/me", handlers.SnTopMe),
		router.NewRoute("POST", "/sn/head/binding", handlers.SnHeadBinding),
		router.NewRoute("GET", "/sn/fleet/device", handlers.SnFleetDevice),
		router.NewRoute("POST", "/sn/fleet/device/signature", handlers.SnFleetDeviceSignature),
		router.NewRoute("GET", "/sn/fleet/device/binding", handlers.SnFleetDeviceBinding),
		router.NewRoute("POST", "/sn/fleet/device/leave", handlers.SnFleetDeviceLeave),
		router.NewRoute("GET", "/sn/fleet/claim", handlers.SnFleetClaim),
		router.NewRoute("POST", "/sn/fleet/authorization", handlers.SnFleetAuthorize),
		router.NewRoute("POST", "/sn/fleet/hotkey-signatures", handlers.SnFleetHotkeySignatures),
		router.NewRoute("POST", "/sn/fleet/top-up", handlers.SnFleetTopUp),
		router.NewRoute("GET", "/sn/pool/claim", handlers.SnPoolClaim),
		router.NewRoute("GET", "/sn/epoch", handlers.SnEpoch),
		router.NewRoute("GET", "/sn/artifact", handlers.SnArtifact),
		router.NewRoute("GET", "/sn/ledger/object", handlers.SnLedgerObject),
		router.NewRoute("GET", "/sn/ledger/account", handlers.SnLedgerAccount),
		// capture the flag (sn CAPTURETHEFLAG.md §9.1) and the document of
		// these routes, sn/api/operator.yml
		router.NewRoute("GET", "/sn/ctf", handlers.SnCtf),
		router.NewRoute("GET", "/sn/ctf/here", handlers.SnCtfHere),
		router.NewRoute("GET", "/sn/ctf/client", handlers.SnCtfClient),
		router.NewRoute("GET", "/sn/ctf/top", handlers.SnCtfTop),
		router.NewRoute("GET", "/sn/ctf/country/([^/]+)", handlers.SnCtfCountry),
		router.NewRoute("GET", "/sn/ctf/epoch/([^/]+)", handlers.SnCtfEpoch),
		router.NewRoute("GET", "/sn/openapi\\.yml", handlers.SnOpenApi),
		// the claim relay (apple BTEASY.md): what is pending and why, and Claim now
		router.NewRoute("GET", "/sn/claim-relay", handlers.SnClaimRelay),
		router.NewRoute("POST", "/sn/claim-relay/claim-now", handlers.SnClaimRelayClaimNow),
		router.NewRoute("GET", "/sn/attempt-artifact", handlers.SnAttemptArtifact),
		router.NewRoute("HEAD", "/sn/attempt-artifact", handlers.SnAttemptArtifactHead),
		router.NewRoute("POST", "/sn/attempt-artifact", handlers.SnUploadAttemptArtifactWithReserved(reserved)),
		router.NewRoute("POST", "/sn/validator-class", handlers.SnValidatorClassWithReserved(reserved)),
		router.NewRoute("POST", "/sn/head-summary", handlers.SnUploadHeadSummary),
		router.NewRoute("GET", "/sn/artifacts", handlers.SnArtifactHistory),
		router.NewRoute("GET", "/sn/evidence", handlers.SnEvidence),
		router.NewRoute("POST", "/sn/evidence", handlers.SnEvidence),
		router.NewRoute("GET", "/sn/evidence/history", handlers.SnEvidenceHistory),
		router.NewRoute("GET", "/hello", handlers.Hello),
		router.NewRoute("POST", "/account/api-key", handlers.CreateApiKey),
		router.NewRoute("POST", "/account/api-key/remove", handlers.DeleteApiKey),
		router.NewRoute("GET", "/account/api-keys", handlers.GetApiKeys),
		// agent keys: one-switch revoke, caps and usage (sidecar DESIGN-MCP.md
		// §51.5, §51.12)
		router.NewRoute("POST", "/account/api-key/revoke", handlers.RevokeApiKey),
		router.NewRoute("POST", "/account/api-key/policy", handlers.SetApiKeyPolicy),
		router.NewRoute("GET", "/account/usage", handlers.GetApiKeyUsage),
		// §7.8's enrollment of a sidecar's client by an auth key (TEAM-M1-04)
		router.NewRoute("POST", "/network/enroll", handlers.NetworkEnroll),
		// §7.8's auth keys, which enroll devices (TEAM-M1-03)
		router.NewRoute("GET", "/network/auth-keys", handlers.GetNetworkAuthKeys),
		router.NewRoute("POST", "/network/auth-keys", handlers.CreateNetworkAuthKey),
		router.NewRoute("POST", "/network/auth-key-revoke", handlers.RevokeNetworkAuthKey),
		router.NewRoute("POST", "/network/auth-key-name", handlers.NameNetworkAuthKey),
		// §7.8's network OAuth clients, a team's CI credentials (TEAM-M6-08)
		router.NewRoute("GET", "/network/oauth-clients", handlers.GetNetworkOauthClients),
		router.NewRoute("POST", "/network/oauth-clients", handlers.CreateNetworkOauthClient),
		router.NewRoute("POST", "/network/oauth-client-revoke", handlers.RevokeNetworkOauthClient),
		// §7.5's team networks and their members (TEAM-M6-01)
		router.NewRoute("POST", "/network/team-create", handlers.CreateNetworkTeam),
		router.NewRoute("POST", "/network/team-delete", handlers.DeleteNetworkTeam),
		router.NewRoute("GET", "/network/members", handlers.GetNetworkMembers),
		// §7.10's member removal: the server's denial at once (TEAM-M6-11)
		router.NewRoute("POST", "/network/member-remove", handlers.RemoveNetworkMember),
		router.NewRoute("POST", "/network/member-leave", handlers.LeaveNetworkTeam),
		router.NewRoute("POST", "/network/member-suspend", handlers.SuspendNetworkMember),
		router.NewRoute("POST", "/network/member-restore", handlers.RestoreNetworkMember),
		// §7.6's SCIM queue for admin devices (TEAM-M6-07)
		router.NewRoute("GET", "/network/scim-changes", handlers.GetNetworkScimChanges),
		// §7.6's SCIM bearer, issued and removed by the team's Owner (QD-828)
		router.NewRoute("POST", "/network/scim-token", handlers.SetNetworkScimToken),
		// §7.5's invitations and network switching (TEAM-M6-04)
		router.NewRoute("POST", "/network/member-invite", handlers.CreateNetworkMemberInvite),
		// a team's open invites, and taking one back (decision 1452)
		router.NewRoute("GET", "/network/member-invites", handlers.GetNetworkMemberInvites),
		router.NewRoute("POST", "/network/member-invite-revoke", handlers.RevokeNetworkMemberInvite),
		router.NewRoute("POST", "/network/member-invite-accept", handlers.AcceptNetworkMemberInvite),
		// which team an invite is for, before its person joins
		router.NewRoute("POST", "/network/member-invite-read", handlers.ReadNetworkMemberInvite),
		// the proof an invited person's first device sends the device that invited them
		router.NewRoute("POST", "/network/member-invite-join", handlers.NetworkMemberInviteJoin),
		router.NewRoute("GET", "/network/member-invite-joins", handlers.GetNetworkMemberInviteJoins),
		router.NewRoute("POST", "/auth/network-switch", handlers.NetworkSwitch),
		// the person's own sign-in for one command of `ur`, allowed on the consent page
		router.NewRoute("POST", "/auth/terminal-sign-in", handlers.TerminalSignIn),
		// AN-12's reads: the person's networks for the switcher, and a team's IdP,
		// SCIM, domains and seats for its Owners and Admins
		router.NewRoute("GET", "/account/networks", handlers.GetAccountNetworks),
		router.NewRoute("GET", "/account/removal-teams", handlers.GetAccountRemovalTeams),
		router.NewRoute("GET", "/network/team-settings", handlers.GetNetworkTeamSettings),
		// owner decision 1145: whether the team pays for its members at other networks' sites
		router.NewRoute("GET", "/network/team-charges", handlers.GetNetworkTeamCharges),
		router.NewRoute("POST", "/network/team-charges", handlers.SetNetworkTeamCharges),
		// §20.5's Becoming Team: the checkout that buys a team network its tier (QUOTA-M6-02)
		router.NewRoute("POST", "/network/team-checkout", handlers.TeamCheckout),
		// §20.9's seats: what bills a team, and adding and removing its seats
		router.NewRoute("GET", "/network/team-billing", handlers.GetNetworkTeamBilling),
		router.NewRoute("POST", "/network/team-seats-quote", handlers.TeamSeatsQuote),
		router.NewRoute("POST", "/network/team-seats", handlers.TeamSeats),
		router.NewRoute("POST", "/network/idp", handlers.CreateNetworkIdp),
		router.NewRoute("POST", "/network/idp-secret", handlers.SetNetworkIdpSecret),
		router.NewRoute("POST", "/network/idp-key", handlers.MakeNetworkIdpKey),
		router.NewRoute("POST", "/network/idp-key-use", handlers.UseNetworkIdpKey),
		router.NewRoute("POST", "/network/idp-remove", handlers.RemoveNetworkIdp),
		router.NewRoute("POST", "/network/sso-required", handlers.SetNetworkSsoRequired),
		router.NewRoute("POST", "/network/member-readmit", handlers.ReadmitNetworkMembers),
		router.NewRoute("GET", "/auth/sso/callback", handlers.NetworkSsoCallback),
		router.NewRoute("GET", "/auth/sso/keys/([^/]+)", handlers.NetworkIdpKeys),
		// §7.6's verified domains and the discovery that routes them (TEAM-M6-06)
		router.NewRoute("GET", "/network/domains", handlers.GetNetworkDomains),
		router.NewRoute("POST", "/network/domain-add", handlers.AddNetworkDomain),
		router.NewRoute("POST", "/network/domain-verify", handlers.VerifyNetworkDomain),
		router.NewRoute("POST", "/network/domain-remove", handlers.RemoveNetworkDomain),
		router.NewRoute("POST", "/auth/sso-discover", handlers.NetworkSsoDiscover),
		router.NewRoute("POST", "/auth/sso-sign-in", handlers.NetworkSsoSignIn),
		router.NewRoute("POST", "/auth/team-repair", handlers.RepairNetworkTeam),
		// §12.8's record API for the console and network credentials (DNS-M5-12)
		router.NewRoute("GET", "/network/dns", handlers.GetNetworkDns),
		router.NewRoute("POST", "/network/dns/records", handlers.WriteNetworkDnsRecords),
		router.NewRoute("POST", "/network/dns/label-reclaim", handlers.ReclaimNetworkDnsLabel),
		// §12.5's aliases (DNS-M6-01) and §12.8's custom hosts (DNS-M6-02)
		router.NewRoute("POST", "/network/dns/alias-claim", handlers.ClaimNetworkDnsAlias),
		router.NewRoute("POST", "/network/dns/alias-release", handlers.ReleaseNetworkDnsAlias),
		router.NewRoute("POST", "/network/dns/custom-host-add", handlers.AddNetworkDnsCustomHost),
		router.NewRoute("POST", "/network/dns/custom-host-remove", handlers.RemoveNetworkDnsCustomHost),
		// the network's name: claims with an X account or by right, reports and cases (DESIGN-NAMES.md)
		router.NewRoute("GET", "/network/name", handlers.GetNetworkName),
		router.NewRoute("POST", "/network/name/x-start", handlers.StartNetworkNameX),
		router.NewRoute("POST", "/network/name/x-finish", handlers.FinishNetworkNameX),
		router.NewRoute("POST", "/network/name/claim", handlers.ClaimNetworkNameWithX),
		router.NewRoute("POST", "/network/name/claim-cancel", handlers.CancelNetworkNameClaim),
		router.NewRoute("POST", "/network/name/hand-over", handlers.HandOverNetworkName),
		router.NewRoute("POST", "/network/name/object", handlers.ObjectNetworkNameClaim),
		router.NewRoute("POST", "/network/name/show-handle", handlers.ShowNetworkNameHandle),
		router.NewRoute("GET", "/names/addresses-moved", handlers.GetMovedNetworkNameAddresses),
		router.NewRoute("POST", "/names/claim", handlers.FileNetworkNameRights),
		router.NewRoute("POST", "/names/report", handlers.ReportNetworkName),
		router.NewRoute("POST", "/names/case", handlers.GetNetworkNameCase),
		router.NewRoute("POST", "/names/case-act", handlers.ActInNetworkNameCase),
		// §7.11's audit log reads and SIEM webhooks (TEAM-M6-09)
		router.NewRoute("GET", "/network/admin-events", handlers.GetNetworkAdminEvents),
		// §20.14's usage and limits (QUOTA-M2-12)
		router.NewRoute("GET", "/network/usage", handlers.GetNetworkUsage),
		router.NewRoute("POST", "/network/audit-webhook", handlers.SetNetworkAuditWebhook),
		// AN-2's pre-enrollment read of the signed-in network's availability.
		router.NewRoute("GET", "/sidecar/availability", handlers.GetSidecarAvailability),
		// §5.15's sidecar identities: the binding log and its lookups (CORE-M1-06)
		router.NewRoute("POST", "/sidecar/bind", handlers.SidecarBind),
		router.NewRoute("POST", "/sidecar/let-in", handlers.SidecarLetIn),
		router.NewRoute("POST", "/sidecar/storage-holder", handlers.SidecarStorageHolder),
		// QD-2030's single-use enrollment invite for an ordinary VM of this member.
		router.NewRoute("POST", "/sidecar/cloud-invite", handlers.CreateCloudInvite),
		// DESIGN-COMPUTE 11.10's single-use enrollment key of an indexer enclave that this device started.
		router.NewRoute("POST", "/sidecar/enclave-invite", handlers.CreateEnclaveInvite),
		router.NewRoute("GET", "/sidecar/identity/([^/]+)", handlers.GetSidecarIdentity),
		router.NewRoute("GET", "/sidecar/identity", handlers.GetSidecarIdentityByClient),
		// §5.15's signing key by its hash (owner decision 821; D-TEAM-44)
		router.NewRoute("GET", "/sidecar/signing-key/([^/]+)", handlers.GetSidecarSigningKey),
		// §6.8's sync routes: the long-poll, the versions reset and core (PROTO-M1-10); the topic route
		// comes last, so poll and versions win their paths
		router.NewRoute("GET", "/sidecar/sync/poll", handlers.GetSidecarSyncPoll),
		router.NewRoute("GET", "/sidecar/sync/versions", handlers.GetSidecarSyncVersions),
		router.NewRoute("GET", "/sidecar/sync/([^/]+)", handlers.GetSidecarSyncTopic),
		// §20.7's effective limits, for local pre-checks (QUOTA-M1-03)
		router.NewRoute("GET", "/sidecar/limits", handlers.GetSidecarLimits),
		// §12.5's label of the bearer's own network, allocated on first need, and its alias, from M2 (QD-935)
		router.NewRoute("GET", "/sidecar/label", handlers.GetSidecarLabel),
		// §7.6's SCIM removals outside the AdminSet, for the indexer ServiceSettings.scim_signer names alone (QD-829)
		router.NewRoute("GET", "/sidecar/scim-changes", handlers.GetSidecarScimChanges),
		// §7.6's groups at the team's sign-in provider, for its Owners' and Admins' devices and the scim_signer
		router.NewRoute("GET", "/sidecar/directory-groups", handlers.GetSidecarDirectoryGroups),
		// §18.7's wake token of the bearer's own client, dark until MG8 and the wake switch (SDK-M8-09)
		router.NewRoute("POST", "/sidecar/push-token", handlers.SidecarPushToken),
		// §6.16's summons of another admitted device of the caller's member, dark until MG1 and the wake switch
		// (PROTO-M8-02)
		router.NewRoute("POST", "/sidecar/wake", handlers.SidecarWake),
		// the caller's own member's devices that wait to be let in, for `ur devices` (decision 1232)
		router.NewRoute("GET", "/sidecar/waiting", handlers.GetSidecarWaiting),
		// a person refuses a device that waits (D-UI-69, decision 1452)
		router.NewRoute("POST", "/sidecar/waiting-refuse", handlers.SidecarWaitingRefuse),
		// what the removal of a device would sign out, before a person confirms it (decision 1592)
		router.NewRoute("POST", "/sidecar/removal-preview", handlers.SidecarRemovalPreview),
		// §6.8's Local stores: a Community store's holder asks for the content-free evs hints of its sleeping
		// subscribers, dark until MG1 and the wake switch (D-PROTO-24; storage-hints-wake)
		router.NewRoute("POST", "/sidecar/hint", handlers.SidecarHint),
		// §18.8's unload beacon of an ephemeral page, by its close capability (TEAM-M1-10)
		router.NewRoute("POST", "/sidecar/close", handlers.SidecarClose),
		// §15.15's mail routes: mail on for a network, and its status; dark until MG7 and a dns root (MAIL-M7-22)
		router.NewRoute("POST", "/mail/enable", handlers.MailEnable),
		router.NewRoute("POST", "/mail/disable", handlers.MailDisable),
		router.NewRoute("POST", "/mail/enable-again", handlers.MailEnableAgain),
		// a deleted Burner address refused in DNS for good (§15.9)
		router.NewRoute("POST", "/mail/burned", handlers.MailBurned),
		router.NewRoute("GET", "/mail/records", handlers.GetMailRecords),
		router.NewRoute("POST", "/mail/records/check", handlers.CheckMailRecords),
		router.NewRoute("POST", "/mail/records/repair", handlers.RepairMailRecords),
		router.NewRoute("POST", "/network/dns/connect", handlers.ConnectMailDns),
		router.NewRoute("POST", "/network/dns/dmarc-manage", handlers.ManageMailDmarc),
		router.NewRoute("GET", "/mail/status", handlers.GetMailStatus),
		// a Team's direct MX, Network class: an admin names its mail indexers or takes them back (MAIL-M7-23)
		router.NewRoute("POST", "/mail/direct-mx", handlers.PutMailDirectMx),
		router.NewRoute("DELETE", "/mail/direct-mx", handlers.DeleteMailDirectMx),
		// §14.14's smtpedge routes: a sidecar's DKIM selectors, the network's status and reports, and an admin's
		// appeal of its halts; dark until MG9 (SMTP-M9-19). A publish's mail_send and the reports' read are §8's
		// checks over api's gate cache, which the projection installs (model.SmtpApiGateOf) in each process that
		// serves this set, through controller.InstallApiRoutes; a process without it answers both 503
		router.NewRoute("POST", "/smtp/dkim-keys", handlers.SmtpDkimKeys),
		router.NewRoute("GET", "/smtp/status", handlers.GetSmtpStatus),
		router.NewRoute("GET", "/smtp/reports", handlers.GetSmtpReports),
		router.NewRoute("POST", "/smtp/appeal", handlers.SmtpAppeal),
		// §21.16's customer routes: a report from the form, the network's own cases, an Owner's or Admin's appeal and
		// the network's standing (ABUSE-M5-11)
		router.NewRoute("POST", "/abuse/report", handlers.AbuseReport),
		router.NewRoute("POST", "/abuse/mail-report", handlers.AbuseMailReport),
		router.NewRoute("GET", "/abuse/cases", handlers.AbuseCases),
		router.NewRoute("POST", "/abuse/appeal", handlers.AbuseAppeal),
		router.NewRoute("GET", "/abuse/status", handlers.AbuseStatus),
		// §21.16's staff route, x-internal, on a per-person bearer from vault's abuse-staff.yml (ABUSE-M5-12, QD-126)
		router.NewRoute("POST", "/abuse/action", handlers.AbuseAction),
		// §8.9's acks of the projection a client applied (ACL-M2-12)
		router.NewRoute("POST", "/acl/ack", handlers.AclAck),
		router.NewRoute("POST", "/acl/invite", handlers.AclInvite),
		router.NewRoute("POST", "/acl/accept-invite", handlers.AclAcceptInvite),
		// §13.15's certificate routes: an order and its status on a service token, aud certs, the
		// network's certificates, and a revocation's mark; 503 until the process installs what they run
		// on (TLS-M5-16)
		router.NewRoute("POST", "/tls/cert-order", handlers.TlsCertOrder),
		router.NewRoute("GET", "/tls/cert-order/([^/]+)", handlers.GetTlsCertOrder),
		router.NewRoute("GET", "/tls/certs", handlers.GetTlsCerts),
		router.NewRoute("POST", "/tls/cert-revoke", handlers.TlsCertRevoke),
		router.NewRoute("POST", "/tls/cert-register", handlers.TlsCertRegister),
		router.NewRoute("POST", "/tls/custom-claim", handlers.TlsCustomClaim),
		router.NewRoute("POST", "/tls/custom-progress", handlers.TlsCustomProgress),
		router.NewRoute("POST", "/tls/custom-account", handlers.TlsCustomAccount),
		router.NewRoute("POST", "/tls/custom-challenge", handlers.TlsCustomChallenge),
		router.NewRoute("GET", "/tls/custom-challenge/([^/]+)", handlers.GetTlsCustomChallenge),
		// §16.6's cancel of a server-gated approval's remaining uses (MCP-M3-23)
		router.NewRoute("POST", "/approval/cancel", handlers.ApprovalCancel),
		// §17.16's cross-network share tables, sealed (BRIDGE-M6-02)
		router.NewRoute("GET", "/network/bridge/share/([^/]+)", handlers.GetNetworkBridgeShare),
		router.NewRoute("PUT", "/network/bridge/share/([^/]+)", handlers.PutNetworkBridgeShare),
		router.NewRoute("DELETE", "/network/bridge/share/([^/]+)", handlers.EndNetworkBridgeShare),
		router.NewRoute("PUT", "/network/bridge/share/([^/]+)/statement", handlers.PutNetworkShareStatement),
		router.NewRoute("GET", "/network/bridge/shares", handlers.GetNetworkBridgeShares),
		// §7.9's authorization log (TEAM-M2-13)
		router.NewRoute("POST", "/network/config/delta", handlers.NetworkConfigDelta),
		router.NewRoute("POST", "/network/config/projection", handlers.NetworkConfigProjectionPublish),
		// §7.9's site loss: devices upload the log they keep (TEAM-M3-02)
		router.NewRoute("POST", "/network/config/reseed", handlers.NetworkConfigReseed),
		router.NewRoute("GET", "/network/config/projection", handlers.NetworkConfigProjection),
		// §7.9's upgrade and renewal: a local store's log handed to api (owner decision 816)
		router.NewRoute("POST", "/network/config/adopt", handlers.NetworkConfigAdopt),
		// how a network's storage moves from its devices to our servers (owner decision 1322)
		router.NewRoute("POST", "/network/storage/move", handlers.NetworkStorageMoveReport),
		router.NewRoute("GET", "/network/storage/move", handlers.NetworkStorageMoveGet),
		router.NewRoute("POST", "/network/config/release", handlers.NetworkConfigRelease),
		router.NewRoute("POST", "/account/payout-wallet", handlers.SetPayoutWallet),
		router.NewRoute("GET", "/account/payout-wallet", handlers.GetPayoutWallet),
		router.NewRoute("POST", "/account/circle-wallet", handlers.CircleWebhook),
		router.NewRoute("POST", "/account/wallet", handlers.CreateAccountWallet),
		router.NewRoute("GET", "/account/wallets", handlers.GetAccountWallets),
		router.NewRoute("POST", "/account/wallets/remove", handlers.RemoveWallet),
		router.NewRoute("POST", "/account/wallets/verify-seeker", handlers.VerifyHoldingSeekerToken),
		router.NewRoute("GET", "/account/payments", handlers.GetAccountPayments),
		router.NewRoute("GET", "/account/referral-code", handlers.GetNetworkReferralCode),
		router.NewRoute("GET", "/account/referral-network", handlers.GetReferralNetwork),
		router.NewRoute("GET", "/account/unlink-referral-network", handlers.UnlinkReferralNetwork),
		router.NewRoute("POST", "/account/set-referral", handlers.SetNetworkReferral),
		router.NewRoute("POST", "/account/change-name", handlers.ChangeNetworkName),
		router.NewRoute("POST", "/account/claim-name", handlers.ClaimNetworkName),
		router.NewRoute("GET", "/account/points", handlers.GetAccountPoints),
		router.NewRoute("GET", "/account/epochs", handlers.GetAccountEpochs),
		router.NewRoute("GET", "/account/balance-codes", handlers.GetNetworkRedeemedBalanceCodes),
		router.NewRoute("POST", "/referral-code/validate", handlers.ValidateReferralCode),
		router.NewRoute("GET", "/transfer/stats", handlers.TransferStats),
		router.NewRoute("GET", "/connect", handlers.AuthConnect),
		router.NewRoute("POST", "/connect", handlers.AuthConnect),
		router.NewRoute("POST", "/apple/notification", handlers.AppleNotification),
		router.NewRoute("GET", "/my-ip-info", handlers.MyIPInfo),
		// lag.dev (lag.dev/PLAN.md A1, A4, A6, A7): a guest session, the
		// extenders that serve the measurement api, a track's tickets, and the
		// reports extenders post with their activation credential
		router.NewRoute("POST", "/lag/session", handlers.LagSession),
		router.NewRoute("GET", "/lag/extenders", handlers.LagExtenders),
		router.NewRoute("POST", "/lag/track", handlers.LagTrack),
		router.NewRoute("POST", "/network/extender-lag-report", handlers.ExtenderLagReport),
		// lag.dev drift tests (lag.dev/DRIFTTEST.md P1): an Embed network
		// allocates and reads them with its credential, and the widget starts,
		// finishes and reads runs with the token alone
		router.NewRoute("POST", "/lag/drift-test", handlers.LagDriftTestAllocate),
		router.NewRoute("GET", "/lag/drift-test", handlers.LagDriftTestGet),
		router.NewRoute("POST", "/lag/drift-test/start", handlers.LagDriftTestStart),
		router.NewRoute("POST", "/lag/drift-test/finish", handlers.LagDriftTestFinish),
		router.NewRoute("POST", "/lag/drift-test/result", handlers.LagDriftTestResult),
		router.NewRoute("POST", "/updates/brevo", handlers.BrevoWebhook),
		// the one-click unsubscribe link of an email a recipient can stop
		// (controller/email_unsubscribe.go): POST unsubscribes, GET asks
		router.NewRoute("GET", "/email/unsubscribe/([^/]+)", handlers.EmailUnsubscribe),
		router.NewRoute("POST", "/email/unsubscribe/([^/]+)", handlers.EmailUnsubscribe),
		router.NewRoute("POST", "/log/([^/]+)/upload", handlers.LogUpload),
	}

	// every route is classified by credential (route_authz.go, AUTHZ1.md);
	// the idempotency record runs behind the credential gates
	// (route_idempotency.go)
	// ServiceHost.Quota's Postgres half for the hosts with none, on their internal bearers (QUOTA-M2-11; QD-055)
	routes = append(routes, quotaService.Routes()...)
	// the authorization log for the gate hosts that read it through api, on their internal bearers (ACL-M4-05; QD-680)
	routes = append(routes, internalGateProjection.Routes()...)
	// an edge block's urnetwork-edge client jwts, on the edge class's internal bearer (TLS-M5-11; QD-812)
	routes = append(routes, internalGateEdgeClient.Routes()...)
	// a role mail's notice from the platform listener, its header facts alone, on the platform listener's internal
	// bearer (QD-1070, owner decision 612)
	routes = append(routes, internalGateAbuseNotice.Routes()...)
	// the network mail key the platform listener's intake seals a network's reports to, its public key alone, on the
	// platform listener's internal bearer (plan-SMTP-report-seal-key, QD-075)
	routes = append(routes, internalGateReportKey.Routes()...)
	// §5.15's sidecar_id to client lookup for the hint writers of hosts with no Postgres, on gkm's and mxedge's internal
	// bearers (plan-KEYS-hint-addressing, QD-146)
	routes = append(routes, internalGateIdentityClients.Routes()...)
	// a local model file's chunk index and chunks from the api's mirror, public and read with no credential
	// (DESIGN-COMPUTE §14.3, CO-49; compute_models_mount.go, CSRV-M11-01)
	routes = append(routes, computeModelRoutes()...)
	// the skill library's signed statement, whose files the model routes serve (DESIGN-COMPUTE §60.4)
	routes = append(routes, skillPackRoutes()...)
	// §14.3's api/compute routes, sidecar/handler's frame under the session's auth, each answering not_built until its
	// task registers its handler (DESIGN-COMPUTE §14.3; sidecar_handler_mount.go, CSRV-M12-04)
	routes = append(routes, computeApiRoutes()...)
	// §7.6's SCIM 2.0 for a team's IdP, on the team's SCIM bearer (TEAM-M6-07), checked against the SHA-256
	// network_team keeps (QD-828): whatever serves this route set installs that source, which holds no state, so a
	// SCIM request reads the column and answers 503 only while the binary does not link MG6
	scim.SetBearerSource(scim.NetworkTeamBearerSource())
	routes = append(routes, scim.Routes()...)
	return applyRouteAccess(applyRouteIdempotency(append(routes, oauthRoutes()...)))
}
