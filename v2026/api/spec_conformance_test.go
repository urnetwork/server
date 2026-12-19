package api

// spec_conformance_test.go guards parity between the published OpenAPI spec
// (connect/api/bringyour.yml) and the Go implementation that serves it.
//
// It is pure reflection + yaml parsing: no database, redis, or env is needed.
// Run with:
//
//	go test ./api/ -run 'TestSpec' -v
//
// Two properties are asserted:
//
//   - TestSpecConformance: for every registered endpoint, every property in the
//     spec's request schema exists (with a compatible type) in the Go argument
//     struct, and every property in the spec's response schema exists in the Go
//     result struct. This is a one-directional "SPEC ⊆ IMPL" check: the server
//     must faithfully accept/emit everything the spec promises. Extra impl
//     fields not in the spec are logged as drift, not failed.
//
//   - TestSpecRoutesImplemented: every spec path+method has a matching route in
//     Routes(), and every route Routes() serves, streaming routes included, is
//     documented: a /competition/ route in sn/api/competition.yml, a /sn/ctf
//     route and GET /sn/openapi.yml in sn/api/operator.yml, every other route
//     here. An undocumented route fails.
//
// Security/auth parity is intentionally out of scope (not reflectable).

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/urfoundation/sn/v2026/payoutartifact"
	snprotocol "github.com/urfoundation/sn/v2026/protocol"
	"github.com/urnetwork/connect/v2026/protocol"

	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"

	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
)

// ----------------------------------------------------------------------------
// Registry: implemented endpoint -> Go request/response types.
//
// Built by reading api.go routes -> the handler in api/handlers -> the wrapped
// model.*/controller.* function -> its argument struct (input) and result
// struct (output). argType is nil when the endpoint takes no JSON body (GET
// endpoints, or endpoints whose args come from path/query params).
// ----------------------------------------------------------------------------

type specEndpoint struct {
	method     string
	path       string       // spec path form, e.g. "/log/{clientId}/upload"
	argType    reflect.Type // nil if no request body
	resultType reflect.Type // nil if no/opaque response
}

func rt(v any) reflect.Type { return reflect.TypeOf(v) }

func registry() []specEndpoint {
	return []specEndpoint{
		{"GET", "/clock", nil, rt(model.ClockResult{})},
		{"GET", "/health", nil, rt(model.NetworkHealthResult{})},
		{"GET", "/stats/last-90", nil, rt(model.Stats{})},
		{"GET", "/stats/providers", nil, rt(model.StatsProvidersResult{})},
		{"POST", "/stats/providers-last-n", rt(model.StatsProvidersArgs{}), rt(model.StatsProvidersResult{})},
		{"POST", "/stats/provider-last-n", rt(model.StatsProviderArgs{}), rt(model.StatsProviderResult{})},
		{"POST", "/stats/providers-overview-last-n", rt(model.StatsProvidersOverviewArgs{}), rt(model.StatsProvidersOverviewResult{})},
		{"POST", "/stats/leaderboard", rt(controller.GetLeaderboardArgs{}), rt(model.LeaderboardResult{})},

		{"POST", "/auth/login", rt(model.AuthLoginArgs{}), rt(model.AuthLoginResult{})},
		{"POST", "/auth/login-with-password", rt(model.AuthLoginWithPasswordArgs{}), rt(model.AuthLoginWithPasswordResult{})},
		{"POST", "/auth/verify", rt(model.AuthVerifyArgs{}), rt(model.AuthVerifyResult{})},
		{"GET", "/auth/refresh", nil, rt(controller.RefreshTokenResult{})},
		{"POST", "/auth/network-refresh", nil, rt(controller.NetworkRefreshTokenResult{})},
		{"POST", "/auth/verify-send", rt(controller.AuthVerifySendArgs{}), rt(controller.AuthVerifySendResult{})},
		{"POST", "/auth/password-reset", rt(controller.AuthPasswordResetArgs{}), rt(controller.AuthPasswordResetResult{})},
		{"POST", "/auth/password-set", rt(model.AuthPasswordSetArgs{}), rt(controller.AuthPasswordSetResult{})},
		{"POST", "/auth/network-check", rt(model.NetworkCheckArgs{}), rt(model.NetworkCheckResult{})},
		{"POST", "/auth/network-create", rt(model.NetworkCreateArgs{}), rt(model.NetworkCreateResult{})},
		{"POST", "/auth/network-delete", nil, rt(controller.NetworkRemoveResult{})},
		{"POST", "/auth/code-create", rt(model.AuthCodeCreateArgs{}), rt(model.AuthCodeCreateResult{})},
		{"POST", "/auth/code-login", rt(model.AuthCodeLoginArgs{}), rt(model.AuthCodeLoginResult{})},
		{"POST", "/auth/add-auth", rt(controller.AddAuthArgs{}), rt(controller.AddAuthResult{})},
		{"POST", "/auth/remove-auth", rt(controller.RemoveAuthArgs{}), rt(controller.RemoveAuthResult{})},
		{"GET", "/auth/email-change", nil, rt(controller.AuthEmailChangeStatusResult{})},
		{"POST", "/auth/email-change", rt(controller.AuthEmailChangeArgs{}), rt(controller.AuthEmailChangeResult{})},
		{"POST", "/auth/email-change/confirm", rt(controller.AuthEmailChangeConfirmArgs{}), rt(controller.AuthEmailChangeConfirmResult{})},
		{"POST", "/auth/email-change/cancel", rt(controller.AuthEmailChangeCancelArgs{}), rt(controller.AuthEmailChangeCancelResult{})},
		{"POST", "/auth/regenerate-seedphrase", rt(controller.RegenerateSeedphraseArgs{}), rt(controller.RegenerateSeedphraseResult{})},
		{"POST", "/auth/generate-seedphrase", rt(controller.GenerateSeedphraseArgs{}), rt(controller.GenerateSeedphraseResult{})},

		{"POST", "/network/auth-client", rt(model.AuthNetworkClientArgs{}), rt(model.AuthNetworkClientResult{})},
		{"POST", "/network/remove-client", rt(model.RemoveNetworkClientArgs{}), rt(model.RemoveNetworkClientResult{})},
		{"GET", "/network/clients", nil, rt(model.NetworkClientsResult{})},
		{"POST", "/network/proxy/wg-config", rt(model.ProxyWgConfigArgs{}), rt(model.ProxyWgConfigResult{})},
		{"POST", "/network/proxy/openvpn-profile", rt(model.ProxyOpenVpnProfileArgs{}), rt(model.ProxyOpenVpnProfileResult{})},
		{"POST", "/network/proxy/openvpn-profile/revoke", rt(model.ProxyOpenVpnRevokeArgs{}), rt(model.ProxyOpenVpnRevokeResult{})},
		{"GET", "/network/client-exit", nil, rt(model.ClientExitResult{})},
		{"POST", "/network/client-exit", rt(model.ClientExitArgs{}), rt(model.ClientExitResult{})},
		{"POST", "/network/client-exit/rotate", rt(model.ClientExitRotateArgs{}), rt(model.ClientExitResult{})},
		{"POST", "/network/client-exit/release", rt(model.ClientExitReleaseArgs{}), rt(model.ClientExitResult{})},
		{"GET", "/network/peers", nil, rt(model.NetworkPeersResult{})},
		{"GET", "/network/provider-locations", nil, rt(model.FindLocationsResult{})},
		{"POST", "/network/find-provider-locations", rt(model.FindLocationsArgs{}), rt(model.FindLocationsResult{})},
		{"POST", "/network/find-provider-carriers", rt(model.FindProviderCarriersArgs{}), rt(model.FindProviderCarriersResult{})},
		{"POST", "/network/find-providers2", rt(model.FindProviders2Args{}), rt(model.FindProviders2Result{})}, {"GET", "/network/ranking", nil, rt(controller.GetNetworkRankingResult{})},
		{"POST", "/network/ranking-visibility", rt(controller.SetNetworkRankingPublicArgs{}), rt(controller.SetNetworkRankingPublicResult{})},
		{"POST", "/network/block-location", rt(controller.NetworkBlockLocationArgs{}), rt(controller.NetworkBlockLocationResult{})},
		{"POST", "/network/unblock-location", rt(controller.NetworkUnblockLocationArgs{}), rt(controller.NetworkUnblockLocationResult{})},
		{"GET", "/network/blocked-locations", nil, rt(controller.GetNetworkBlockedLocationsResult{})},
		{"GET", "/network/reliability", nil, rt(controller.GetNetworkReliabilityResult{})},
		{method: "GET", path: "/network/provider-status", argType: nil, resultType: rt(controller.GetProviderStatusResult{})},
		{"GET", "/network/user", nil, rt(controller.GetNetworkUserResult{})},
		{"POST", "/network/user/update", rt(controller.UpdateNetworkNameArgs{}), rt(controller.UpdateNetworkNameResult{})},
		{method: "POST", path: "/network/extender-activate", argType: rt(controller.ExtenderActivateArgs{}), resultType: rt(controller.ExtenderActivateResult{})},
		{method: "GET", path: "/network/extender-hint", argType: nil, resultType: rt(controller.ExtenderHintResult{})},
		{method: "POST", path: "/network/extender-latency", argType: rt(controller.ExtenderLatencyReportArgs{}), resultType: rt(controller.ExtenderLatencyReportResult{})},
		// the gated release and its block reports (connect/EXTENDER.md R3, R4;
		// connect/EXTENDER-UPDATE2.md contract R)
		{method: "POST", path: "/network/extender-release", argType: rt(controller.ExtenderReleaseArgs{}), resultType: rt(controller.ExtenderReleaseResult{})},
		{method: "POST", path: "/network/extender-block-report", argType: rt(controller.ExtenderBlockReportArgs{}), resultType: rt(controller.ExtenderBlockReportResult{})},
		{method: "POST", path: "/network/extender-camouflage-report", argType: rt(controller.ExtenderCamouflageReportArgs{}), resultType: rt(controller.ExtenderCamouflageReportResult{})},
		{method: "POST", path: "/network/ping-report", argType: rt(controller.ExtenderPingReportArgs{}), resultType: rt(controller.ExtenderPingReportResult{})},
		// an extender's lag.dev measurement certificate (lag.dev/PLAN.md A8)
		{method: "GET", path: "/network/extender-measurement-cert", argType: nil, resultType: rt(controller.ExtenderMeasurementCertResult{})},
		// the prober module's own pool type is the response (connect/GEOMAP.md §11.4)
		{method: "GET", path: "/network/provider-egress-destinations", argType: nil, resultType: rt(egresshealth.Pool{})},
		// per-client data caps for embedded clients (EMBED1.md)
		{method: "POST", path: "/network/client-data-cap", argType: rt(model.SetClientDataCapArgs{}), resultType: rt(model.ClientDataCapResult{})},
		{method: "GET", path: "/network/client-data-cap", argType: nil, resultType: rt(model.ClientDataCapResult{})},
		{method: "GET", path: "/network/client-data-caps", argType: nil, resultType: rt(model.ListClientDataCapsResult{})},
		// per-client ACL groups (EMBED1.md)
		{method: "POST", path: "/network/client-acl-group", argType: rt(model.SetNetworkClientAclGroupArgs{}), resultType: rt(model.NetworkClientAclGroupResult{})},
		{method: "GET", path: "/network/client-acl-group", argType: nil, resultType: rt(model.NetworkClientAclGroupResult{})},
		{method: "GET", path: "/network/embed", argType: nil, resultType: rt(model.NetworkEmbedResult{})},
		{method: "POST", path: "/network/embed/request", argType: rt(model.NetworkEmbedRequestArgs{}), resultType: rt(model.NetworkEmbedResult{})},
		{method: "POST", path: "/network/embed/accept", argType: rt(model.NetworkEmbedAcceptArgs{}), resultType: rt(model.NetworkEmbedResult{})},
		// the public Services contact form (EMBED1.md)
		{method: "POST", path: "/services/contact-sales", argType: rt(model.ServicesContactSalesArgs{}), resultType: rt(model.ServicesContactSalesResult{})},
		{method: "POST", path: "/friends/apply", argType: rt(model.FriendsApplyArgs{}), resultType: rt(model.FriendsApplyResult{})},

		{"POST", "/preferences/set-preferences", rt(model.AccountPreferencesSetArgs{}), rt(model.AccountPreferencesSetResult{})},
		{"GET", "/preferences", nil, rt(model.AccountPreferencesGetResult{})},
		{"GET", "/preferences/epoch-earnings-email", nil, rt(controller.EpochEarningsEmailResult{})},
		{"POST", "/preferences/set-epoch-earnings-email", rt(controller.EpochEarningsEmailSetArgs{}), rt(controller.EpochEarningsEmailSetResult{})},
		{"POST", "/feedback/send-feedback", rt(model.FeedbackSendArgs{}), rt(model.FeedbackSendResult{})},
		{"POST", "/log/{clientId}/upload", nil, rt(controller.UploadLogFileResult{})},

		{"GET", "/wallet/balance", nil, rt(controller.WalletBalanceResult{})},
		{"POST", "/wallet/validate-address", rt(controller.WalletValidateAddressArgs{}), rt(controller.WalletValidateAddressResult{})},
		{"POST", "/wallet/circle-init", nil, rt(controller.WalletCircleInitResult{})},
		{"POST", "/wallet/circle-transfer-out", rt(controller.WalletCircleTransferOutArgs{}), rt(controller.WalletCircleTransferOutResult{})},

		{"GET", "/subscription/balance", nil, rt(controller.SubscriptionBalanceResult{})},
		{"POST", "/subscription/check-balance-code", rt(model.CheckBalanceCodeArgs{}), rt(model.CheckBalanceCodeResult{})},
		{"POST", "/subscription/redeem-balance-code", rt(controller.RedeemBalanceCodeArgs{}), rt(model.RedeemBalanceCodeResult{})},
		{"POST", "/subscription/create-payment-id", rt(model.SubscriptionCreatePaymentIdArgs{}), rt(model.SubscriptionCreatePaymentIdResult{})},
		{"POST", "/subscription/verify-stripe-checkout", rt(controller.VerifyStripeCheckoutArgs{}), rt(controller.VerifyStorePurchaseResult{})},

		{"POST", "/device/add", rt(model.DeviceAddArgs{}), rt(model.DeviceAddResult{})},
		{"POST", "/device/create-share-code", rt(model.DeviceCreateShareCodeArgs{}), rt(model.DeviceCreateShareCodeResult{})},
		{"POST", "/device/share-status", rt(model.DeviceShareStatusArgs{}), rt(model.DeviceShareStatusResult{})},
		{"POST", "/device/confirm-share", rt(model.DeviceConfirmShareArgs{}), rt(model.DeviceConfirmShareResult{})},
		{"POST", "/device/create-adopt-code", rt(model.DeviceCreateAdoptCodeArgs{}), rt(model.DeviceCreateAdoptCodeResult{})},
		{"POST", "/device/adopt-status", rt(model.DeviceAdoptStatusArgs{}), rt(model.DeviceAdoptStatusResult{})},
		{"POST", "/device/confirm-adopt", rt(model.DeviceConfirmAdoptArgs{}), rt(model.DeviceConfirmAdoptResult{})},
		{"POST", "/device/remove-adopt-code", rt(model.DeviceRemoveAdoptCodeArgs{}), rt(model.DeviceRemoveAdoptCodeResult{})},
		{"GET", "/device/associations", nil, rt(model.DeviceAssociationsResult{})},
		{"POST", "/device/remove-association", rt(model.DeviceRemoveAssociationArgs{}), rt(model.DeviceRemoveAssociationResult{})},
		{"POST", "/device/set-association-name", rt(model.DeviceSetAssociationNameArgs{}), rt(model.DeviceSetAssociationNameResult{})},
		{"POST", "/device/set-name", rt(model.DeviceSetNameArgs{}), rt(model.DeviceSetNameResult{})},
		{"POST", "/connect/control", rt(controller.ConnectControlArgs{}), rt(controller.ConnectControlResult{})},
		// no JSON body (303 SSO redirect) — presence-only, covered by hasOperation
		{"GET", "/connect", nil, nil},
		{"POST", "/connect", nil, nil},
		// oneOf request (VerifySeed|VerifyExtend); VerifyArgs is the superset.
		// Response is a polymorphic interface{}, so it stays unchecked (nil).
		{"POST", "/verify", rt(controller.VerifyArgs{}), nil},
		// the streaming posts (router.NewStreamingRoute): the provider work
		// intake and the request closure take signed originals. The request
		// and authority receipts are anonymous structs in the handler.
		{"POST", "/provider-work/v1/owners", rt(protocol.OriginalWorkOwnerEnrollment{}), rt(protocol.OriginalWorkOwnerReceipt{})},
		{"POST", "/provider-work/v1/requests", rt(protocol.OriginalWorkRequest{}), nil},
		{"POST", "/provider-work/v1/cuts", rt(protocol.OriginalWorkCutSubmission{}), rt(protocol.OriginalWorkCutReceipt{})},
		{"POST", "/provider-work/v1/authorities", rt(payoutartifact.WholeWorkAuthority{}), nil},
		{"POST", "/verify/original/close", rt(snprotocol.ProviderAttemptRequestClosure{}), rt(model.VerifyRequestClosureResult{})},
		{"GET", "/key/{clientId}", nil, rt(controller.GetClientKeyResult{})},
		{"GET", "/key/{clientId}/history", nil, rt(controller.GetClientKeyHistoryResult{})},
		{"GET", "/hello", nil, rt(controller.HelloResult{})},
		{method: "GET", path: "/my-ip-info", argType: nil, resultType: rt(controller.MyIpInfoResult{})},

		{"POST", "/account/api-key", rt(model.CreateApiKeyArgs{}), rt(model.CreateApiKeyResult{})},
		{"POST", "/account/api-key/remove", rt(controller.DeleteApiKeyArgs{}), rt(controller.DeleteApiKeyResult{})},
		{"GET", "/account/api-keys", nil, rt(controller.GetApiKeysResult{})},
		{"POST", "/account/payout-wallet", rt(model.SetPayoutWalletArgs{}), rt(model.SetPayoutWalletResult{})},
		{"GET", "/account/payout-wallet", nil, rt(controller.GetPayoutWalletResult{})},
		{"GET", "/account/points", nil, rt(controller.AccountPointsResult{})},
		{"GET", "/account/payments", nil, rt(controller.GetNetworkAccountPaymentsResult{})},
		{"POST", "/account/wallet", rt(model.CreateAccountWalletExternalArgs{}), rt(model.CreateAccountWalletResult{})},
		{"GET", "/account/wallets", nil, rt(model.GetAccountWalletsResult{})},
		{"POST", "/account/wallets/remove", rt(model.RemoveWalletArgs{}), rt(model.RemoveWalletResult{})},
		{"POST", "/account/wallets/verify-seeker", rt(controller.VerifySeekerNftHolderArgs{}), rt(controller.VerifySeekerNftHolderResult{})},
		{"GET", "/account/balance-codes", nil, rt(controller.GetNetworkRedeemedBalanceCodesResult{})},
		{"GET", "/account/referral-code", nil, rt(controller.NetworkReferralResult{})},
		{"POST", "/account/change-name", rt(controller.ChangeNetworkNameArgs{}), rt(controller.ChangeNetworkNameResult{})},
		{"POST", "/account/claim-name", rt(controller.ClaimNetworkNameArgs{}), rt(controller.ClaimNetworkNameResult{})},
		{"POST", "/referral-code/validate", rt(controller.ValidateReferralCodeArgs{}), rt(controller.ValidateNetworkReferralCodeResult{})},
		{"GET", "/account/referral-network", nil, rt(controller.GetNetworkReferralResult{})},
		{"GET", "/account/unlink-referral-network", nil, rt(controller.UnlinkReferralNetworkResult{})},
		{"POST", "/account/set-referral", rt(controller.SetNetworkReferralArgs{}), rt(controller.SetNetworkReferralResult{})},

		{"GET", "/transfer/stats", nil, rt(model.TransferStats{})},
		{"POST", "/solana/payment-intent", rt(controller.SolanaPaymentIntentArgs{}), rt(controller.SolanaPaymentIntentResult{})},
		{method: "POST", path: "/solana/payment-transaction", argType: rt(controller.SolanaPaymentTransactionArgs{}), resultType: rt(controller.SolanaPaymentTransactionResult{})},
		{"POST", "/stripe/payment-intent", rt(controller.StripeCreatePaymentIntentArgs{}), rt(controller.StripeCreatePaymentIntentResult{})},
		{"POST", "/stripe/customer-portal", rt(controller.StripeCreateCustomerPortalArgs{}), rt(controller.StripeCreateCustomerPortalResult{})},
		{method: "POST", path: "/stripe/create-checkout-session", argType: rt(controller.StripeCreateCheckoutSessionArgs{}), resultType: rt(controller.StripeCreateCheckoutSessionResult{})},
		{method: "POST", path: "/subscription/stripe/payment-sheet", argType: rt(controller.StripePaymentSheetArgs{}), resultType: rt(controller.StripePaymentSheetResult{})},
		{method: "POST", path: "/subscription/cancel", argType: rt(controller.SubscriptionCancelArgs{}), resultType: rt(controller.SubscriptionCancelResult{})},
		{method: "POST", path: "/subscription/resume", argType: rt(controller.SubscriptionCancelArgs{}), resultType: rt(controller.SubscriptionCancelResult{})},
		// the re-engagement results page: its row's JSON names are the
		// analysis's contract
		{"GET", "/admin/reengagement/results", nil, rt(controller.AdminReengagementResultsResult{})},
		{"POST", "/pay/data/checkout", rt(controller.PayDataCheckoutArgs{}), rt(controller.PayDataCheckoutResult{})},
		{"POST", "/pay/data/network-lookup", rt(controller.PayDataNetworkLookupArgs{}), rt(controller.PayDataNetworkLookupResult{})},
		{method: "POST", path: "/pay/data/solana-intent", argType: rt(controller.PayDataSolanaIntentArgs{}), resultType: rt(controller.PayDataSolanaIntentResult{})},
		{method: "POST", path: "/pay/data/solana-status", argType: rt(controller.PayDataSolanaStatusArgs{}), resultType: rt(controller.PayDataSolanaStatusResult{})},
		// crypto payments (docs/CRYPTO-PAY-API.md)
		{method: "GET", path: "/pay/crypto/assets", argType: nil, resultType: rt(controller.CryptoPaymentAssetsResult{})},
		{method: "POST", path: "/pay/crypto/intent", argType: rt(controller.CreateCryptoPaymentIntentArgs{}), resultType: rt(controller.CryptoPaymentIntentResult{})},
		{method: "POST", path: "/pay/data/crypto-intent", argType: rt(controller.CreateDataCryptoPaymentIntentArgs{}), resultType: rt(controller.CryptoPaymentIntentResult{})},
		{method: "POST", path: "/pay/crypto/status", argType: rt(controller.CryptoPaymentStatusArgs{}), resultType: rt(controller.CryptoPaymentStatusResult{})},
		{method: "POST", path: "/pay/crypto/requote", argType: rt(controller.CryptoPaymentRequoteArgs{}), resultType: rt(controller.CryptoPaymentIntentResult{})},
		{method: "POST", path: "/pay/crypto/quote", argType: rt(controller.CryptoPaymentQuoteArgs{}), resultType: rt(controller.CryptoPaymentQuoteResult{})},
		// gift codes (controller/gift_*_controller.go, mmm/GIFTOFPRIVACY.md §10.2)
		{method: "GET", path: "/pay/gift/config", argType: nil, resultType: rt(controller.GiftConfigResult{})},
		{method: "POST", path: "/pay/gift/checkout", argType: rt(controller.GiftCheckoutArgs{}), resultType: rt(controller.GiftCheckoutResult{})},
		{method: "POST", path: "/pay/gift/crypto-intent", argType: rt(controller.GiftCryptoIntentArgs{}), resultType: rt(controller.GiftCryptoIntentResult{})},
		{method: "POST", path: "/pay/gift/gamma-intent", argType: rt(controller.GiftGammaIntentArgs{}), resultType: rt(controller.GiftGammaIntentResult{})},
		{method: "POST", path: "/pay/gift/gamma-cancel", argType: rt(controller.GiftOrderStatusArgs{}), resultType: rt(controller.GiftGammaCancelResult{})},
		{method: "GET", path: "/pay/gift/gamma-orders", argType: nil, resultType: rt(controller.GiftGammaOrdersResult{})},
		{method: "POST", path: "/pay/gift/order", argType: rt(controller.GiftOrderStatusArgs{}), resultType: rt(controller.GiftOrderStatusResult{})},
		{method: "POST", path: "/pay/gift/check-code", argType: rt(controller.GiftCheckCodeArgs{}), resultType: rt(controller.GiftCheckCodeResult{})},
		{method: "POST", path: "/pay/alchemy", argType: rt(controller.AlchemyWebhookArgs{}), resultType: rt(controller.AlchemyWebhookResult{})},
		// Pay with Gamma (controller/gamma_controller.go)
		{method: "GET", path: "/pay/gamma/services.json", argType: nil, resultType: rt(controller.GammaServicesDocument{})},
		{method: "GET", path: "/pay/gamma/terms", argType: nil, resultType: rt(controller.GammaTermsResult{})},
		{method: "POST", path: "/pay/gamma/intent", argType: rt(controller.CreateGammaPaymentIntentArgs{}), resultType: rt(controller.GammaPaymentIntentResult{})},
		{method: "POST", path: "/pay/gamma/status", argType: rt(controller.GammaPaymentStatusArgs{}), resultType: rt(controller.GammaPaymentStatusResult{})},
		{method: "GET", path: "/pay/gamma/settings", argType: nil, resultType: rt(controller.GammaSettingsResult{})},
		{method: "POST", path: "/pay/gamma/settings", argType: rt(controller.GammaSettingsArgs{}), resultType: rt(controller.GammaSettingsResult{})},

		{"GET", "/verify/keys", nil, rt(controller.GetVerifyKeysResult{})},
		{"POST", "/sn/wallet", rt(controller.SnSetWalletArgs{}), rt(controller.SnSetWalletResult{})},
		{"GET", "/sn/pool/claim", nil, rt(controller.SnPoolClaimResult{})},
		{"GET", "/sn/epoch", nil, rt(model.StEpochSummary{})},
		{"GET", "/sn/wallet", nil, rt(controller.SnGetWalletResult{})},
		{"POST", "/sn/wallet/consent", rt(controller.SnWalletMappingChallengeArgs{}), rt(controller.SnWalletMappingChallengeResult{})},
		{"POST", "/sn/wallet/consent/history", rt(controller.SnWalletMappingHistoryArgs{}), rt(controller.SnWalletMappingHistoryResult{})},
		{"POST", "/sn/wallet/network-consent", rt(controller.SnNetworkWalletMappingChallengeArgs{}), rt(controller.SnWalletMappingChallengeResult{})},
		{"POST", "/sn/wallet/network-consent/history", rt(controller.SnNetworkWalletMappingHistoryArgs{}), rt(controller.SnWalletMappingHistoryResult{})},
		{"POST", "/sn/wallet/hotkey-consent", rt(controller.SnHotkeyWalletMappingConsentArgs{}), rt(controller.SnHotkeyWalletMappingConsentResult{})},
		{"POST", "/sn/wallet/hotkey-consent/history", rt(controller.SnHotkeyWalletMappingHistoryArgs{}), rt(controller.SnHotkeyWalletMappingHistoryResult{})},
		{"POST", "/sn/wallet/hotkey-delegation", rt(controller.SnHotkeyNetworkDelegationChallengeArgs{}), rt(controller.SnWalletMappingChallengeResult{})},
		{"POST", "/sn/wallet/hotkey-delegation/history", rt(controller.SnHotkeyNetworkDelegationHistoryArgs{}), rt(controller.SnWalletMappingHistoryResult{})},
		{"POST", "/sn/wallet/validate", rt(controller.SnValidateWalletArgs{}), rt(controller.SnValidateWalletResult{})},
		{"POST", "/sn/wallet/disconnect-code", rt(controller.SnWalletDisconnectCodeArgs{}), rt(controller.SnWalletDisconnectCodeResult{})},
		{"POST", "/sn/wallet/disconnect", rt(controller.SnWalletDisconnectArgs{}), rt(controller.SnWalletDisconnectResult{})},
		{"GET", "/sn/head", nil, rt(controller.SnHeadResult{})},
		{"GET", "/sn/ledger/account", nil, rt(controller.StLedgerV2AccountsResult{})},
		{"GET", "/sn/claim-relay", nil, rt(controller.SnClaimRelayResult{})},
		{"POST", "/sn/claim-relay/claim-now", rt(controller.SnClaimRelayClaimNowArgs{}), rt(controller.SnClaimRelayClaimNowResult{})},
		{"GET", "/sn/top", nil, rt(controller.SnTopResult{})},
		{"GET", "/sn/top/me", nil, rt(controller.SnTopMeResult{})},
		{"POST", "/sn/head/binding", rt(controller.SnHeadBindingArgs{}), rt(controller.SnHeadBindingResult{})},
		{"GET", "/sn/fleet/device", nil, rt(controller.SnFleetDeviceResult{})},
		{"POST", "/sn/fleet/device/signature", rt(controller.SnFleetDeviceSignatureArgs{}), rt(controller.SnFleetDeviceSignatureResult{})},
		{"GET", "/sn/fleet/device/binding", nil, rt(controller.SnFleetDeviceBindingResult{})},
		{"POST", "/sn/fleet/device/leave", rt(controller.SnFleetDeviceLeaveArgs{}), rt(controller.SnFleetDeviceLeaveResult{})},
		{"GET", "/sn/fleet/claim", nil, rt(controller.SnFleetClaimResult{})},
		{"POST", "/sn/fleet/authorization", rt(controller.SnFleetAuthorizationArgs{}), rt(controller.SnFleetAuthorizationResult{})},
		{"POST", "/sn/fleet/hotkey-signatures", rt(controller.SnFleetHotkeySignaturesArgs{}), rt(controller.SnFleetHotkeySignaturesResult{})},
		{"POST", "/sn/fleet/top-up", nil, rt(controller.SnFleetTopUpResult{})},
		{"POST", "/sn/head-summary", rt(controller.SnHeadSummary{}), nil},
		{"GET", "/account/epochs", nil, rt(controller.AccountEpochsResult{})},
	}
}

// skips are matched endpoints whose request/response body cannot be reflected
// against the spec. They are logged, not failed. (They are still expected to be
// present as routes; TestSpecRoutesImplemented covers that.)
func skips() map[string]string {
	return map[string]string{
		"GET /device/share-code/{code}/qr.png": "image/png response, no JSON schema",
		"GET /device/adopt-code/{code}/qr.png": "image/png response, no JSON schema",
		"POST /pay/gift/cards.pdf":             "application/pdf response, no JSON schema",
	}
}

// driftAllow lists impl json field names that are intentionally emitted but are
// not in the spec (dual-emit deprecated aliases). They are not reported as drift.
var driftAllow = map[string]bool{
	"wallet_login":   true,
	"account_points": true,
	"share_code":     true,
}

const maxDepth = 4

// ----------------------------------------------------------------------------
// Spec parsing
// ----------------------------------------------------------------------------

type specDoc struct {
	root    map[string]any
	paths   map[string]any
	schemas map[string]any
}

func loadSpec(t *testing.T) *specDoc {
	return loadSpecAt(t, "..", "..", "connect", "api", "bringyour.yml")
}

func loadCompetitionSpec(t *testing.T) *specDoc {
	return loadSpecAt(t, "..", "..", "sn", "api", "competition.yml")
}

func loadOperatorSpec(t *testing.T) *specDoc {
	return loadSpecAt(t, "..", "..", "sn", "api", "operator.yml")
}

// operatorOwned reports the routes sn/api/operator.yml alone documents: the
// capture the flag routes and the document itself. GET /sn/ledger/account is
// in both documents.
func operatorOwned(path string) bool {
	return path == "/sn/ctf" || strings.HasPrefix(path, "/sn/ctf/") || path == "/sn/openapi.yml"
}

func loadSpecAt(t *testing.T, pathParts ...string) *specDoc {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	dir := filepath.Dir(thisFile)
	specPath := filepath.Join(append([]string{dir}, pathParts...)...)

	data, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatalf("read %s: %s", specPath, err)
	}
	var root map[string]any
	if err := yaml.Unmarshal(data, &root); err != nil {
		t.Fatalf("parse %s: %s", specPath, err)
	}
	components := asMap(root["components"])
	return &specDoc{
		root:    root,
		paths:   asMap(root["paths"]),
		schemas: asMap(components["schemas"]),
	}
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asSlice(v any) []any {
	s, _ := v.([]any)
	return s
}

// resolve follows a chain of $ref into components.schemas.
func (s *specDoc) resolve(sch map[string]any) map[string]any {
	for i := 0; i < 16 && sch != nil; i++ {
		ref, ok := sch["$ref"].(string)
		if !ok {
			return sch
		}
		name := ref[strings.LastIndex(ref, "/")+1:]
		sch = asMap(s.schemas[name])
	}
	return sch
}

// properties returns the merged property map of a schema, resolving $ref and
// flattening allOf. Keys are json property names; values are the (unresolved)
// property schemas.
func (s *specDoc) properties(sch map[string]any) map[string]any {
	sch = s.resolve(sch)
	out := map[string]any{}
	if sch == nil {
		return out
	}
	// merge allOf, plus oneOf/anyOf (union of variant properties — the Go
	// request struct is expected to be a superset of all variants, e.g. /verify).
	for _, key := range []string{"allOf", "oneOf", "anyOf"} {
		for _, member := range asSlice(sch[key]) {
			for k, v := range s.properties(asMap(member)) {
				out[k] = v
			}
		}
	}
	for k, v := range asMap(sch["properties"]) {
		out[k] = v
	}
	return out
}

// kind returns the spec type of a schema: string/integer/number/boolean/array/
// object, or "" when it cannot be determined (e.g. bare oneOf/anyOf).
func (s *specDoc) kind(sch map[string]any) string {
	sch = s.resolve(sch)
	if sch == nil {
		return ""
	}
	if t, ok := sch["type"].(string); ok {
		return t
	}
	// 3.1 nullable: type: [array, "null"]
	if ts, ok := sch["type"].([]any); ok {
		for _, t := range ts {
			if t, ok := t.(string); ok && t != "null" {
				return t
			}
		}
	}
	// nullable ref: oneOf: [{$ref}, {type: "null"}]
	if alts, ok := sch["oneOf"].([]any); ok && len(alts) == 2 {
		for _, alt := range alts {
			if alt, ok := alt.(map[string]any); ok && alt["type"] != "null" {
				return s.kind(alt)
			}
		}
	}
	if _, ok := sch["allOf"]; ok {
		return "object"
	}
	if _, ok := sch["properties"]; ok {
		return "object"
	}
	return ""
}

// operation returns the request and response(200) JSON schemas for a spec
// path+method, or nil when absent.
func (s *specDoc) operation(method, path string) (req, resp map[string]any) {
	methods := asMap(s.paths[path])
	op := asMap(methods[strings.ToLower(method)])
	if op == nil {
		return nil, nil
	}
	if rb := asMap(op["requestBody"]); rb != nil {
		req = asMap(asMap(asMap(rb["content"])["application/json"])["schema"])
	}
	responses := asMap(op["responses"])
	for _, status := range []string{"200", "201", "202", "203", "204"} {
		if success := asMap(responses[status]); success != nil {
			resp = asMap(asMap(asMap(success["content"])["application/json"])["schema"])
			break
		}
	}
	return req, resp
}

// hasOperation reports whether the spec declares this path+method at all — even
// when it has no JSON request/response body (e.g. a redirect).
func (s *specDoc) hasOperation(method, path string) bool {
	return asMap(asMap(s.paths[path])[strings.ToLower(method)]) != nil
}

// ----------------------------------------------------------------------------
// Go reflection
// ----------------------------------------------------------------------------

// typeName renders a reflect.Type for messages, dereferencing pointers so the
// underlying struct name is shown (e.g. "model.AuthLoginArgs").
func typeName(t reflect.Type) string {
	if t == nil {
		return "<nil>"
	}
	return deref(t).String()
}

func deref(t reflect.Type) reflect.Type {
	for t != nil && t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	return t
}

// goFields walks the exported fields of a struct type, honoring json tags and
// flattening embedded/anonymous structs. Returns json name -> field type.
func goFields(t reflect.Type) map[string]reflect.Type {
	out := map[string]reflect.Type{}
	t = deref(t)
	if t == nil || t.Kind() != reflect.Struct {
		return out
	}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.PkgPath != "" { // unexported
			continue
		}
		name := ""
		if tag := f.Tag.Get("json"); tag != "" {
			name = strings.Split(tag, ",")[0]
		}
		if name == "-" {
			continue
		}
		// Embedded struct with no json name: promote (flatten) its fields.
		if f.Anonymous && name == "" {
			if ft := deref(f.Type); ft != nil && ft.Kind() == reflect.Struct {
				for k, v := range goFields(ft) {
					if _, exists := out[k]; !exists {
						out[k] = v
					}
				}
				continue
			}
		}
		if name == "" {
			name = f.Name
		}
		out[name] = f.Type
	}
	return out
}

var (
	jsonMarshalerType = reflect.TypeOf((*json.Marshaler)(nil)).Elem()
	textMarshalerType = reflect.TypeOf((*interface {
		MarshalText() ([]byte, error)
	})(nil)).Elem()
)

// marshalsToString reports whether t (or *t) has custom JSON/text marshaling,
// which for our types (server.Id, time.Time, ...) means a JSON string.
func marshalsToString(t reflect.Type) bool {
	if t == nil {
		return false
	}
	cands := []reflect.Type{t}
	if t.Kind() != reflect.Ptr {
		cands = append(cands, reflect.PointerTo(t))
	}
	for _, c := range cands {
		if c.Implements(jsonMarshalerType) || c.Implements(textMarshalerType) {
			return true
		}
	}
	return false
}

// kindCompatible reports whether a Go type can carry a spec value of specKind.
func kindCompatible(specKind string, t reflect.Type) bool {
	orig := t
	t = deref(t)
	if t == nil {
		return specKind == "object" // interface{} etc.
	}
	k := t.Kind()
	switch specKind {
	case "string":
		if k == reflect.String {
			return true
		}
		if k == reflect.Slice && t.Elem().Kind() == reflect.Uint8 { // []byte -> base64 string
			return true
		}
		// time.Time, server.Id, and other string-marshaling types
		return marshalsToString(t) || marshalsToString(orig)
	case "integer":
		switch k {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			return true
		}
		return false
	case "number":
		return k == reflect.Float32 || k == reflect.Float64
	case "boolean":
		return k == reflect.Bool
	case "array":
		return k == reflect.Slice || k == reflect.Array
	case "object":
		return k == reflect.Struct || k == reflect.Map || k == reflect.Interface
	}
	return true // unknown spec kind: don't fail
}

// ----------------------------------------------------------------------------
// TestSpecConformance
// ----------------------------------------------------------------------------

type conformanceChecker struct {
	t    *testing.T
	spec *specDoc
}

// check asserts SPEC ⊆ IMPL for one (spec schema, Go type) pair and recurses
// into nested objects/arrays up to maxDepth. It also logs impl fields that are
// absent from the spec (drift).
func (c *conformanceChecker) check(endpoint, prefix string, specSch map[string]any, goType reflect.Type, depth int) {
	specProps := c.spec.properties(specSch)
	if len(specProps) == 0 {
		return
	}
	goFlds := goFields(goType)

	// SPEC ⊆ IMPL: every spec property must exist with a compatible type.
	for name, propAny := range specProps {
		prop := asMap(propAny)
		specKind := c.spec.kind(prop)
		gt, ok := goFlds[name]
		if !ok {
			c.t.Errorf("[%s] spec field %q (spec kind %q) is missing in Go type %s",
				endpoint, prefix+name, specKind, typeName(goType))
			continue
		}
		if specKind != "" && !kindCompatible(specKind, gt) {
			c.t.Errorf("[%s] field %q: spec kind %q is incompatible with Go type %s",
				endpoint, prefix+name, specKind, gt)
			continue
		}
		if depth >= maxDepth || specKind == "" {
			continue
		}
		switch specKind {
		case "object":
			resolved := c.spec.resolve(prop)
			if len(c.spec.properties(resolved)) > 0 {
				if et := deref(gt); et != nil && et.Kind() == reflect.Struct {
					c.check(endpoint, prefix+name+".", resolved, et, depth+1)
				}
			}
		case "array":
			items := asMap(c.spec.resolve(prop)["items"])
			if items != nil && c.spec.kind(items) == "object" && len(c.spec.properties(items)) > 0 {
				if et := deref(gt); et != nil && (et.Kind() == reflect.Slice || et.Kind() == reflect.Array) {
					if elem := deref(et.Elem()); elem != nil && elem.Kind() == reflect.Struct {
						c.check(endpoint, prefix+name+"[].", items, elem, depth+1)
					}
				}
			}
		}
	}

	// Drift (informational): impl fields absent from the spec.
	for name, gt := range goFlds {
		if _, ok := specProps[name]; ok {
			continue
		}
		if driftAllow[name] {
			continue
		}
		c.t.Logf("[drift] %s: impl field %q (%s) is not in the spec", endpoint, prefix+name, gt)
	}
}

func TestSpecConformance(t *testing.T) {
	spec := loadSpec(t)
	checker := &conformanceChecker{t: t, spec: spec}

	skip := skips()
	covered := 0

	for _, ep := range registry() {
		endpoint := ep.method + " " + ep.path
		if !spec.hasOperation(ep.method, ep.path) {
			t.Errorf("[%s] endpoint is in the registry but not found in the spec", endpoint)
			continue
		}
		req, resp := spec.operation(ep.method, ep.path)
		if ep.argType != nil && req != nil {
			checker.check(endpoint+" (request)", "", req, ep.argType, 0)
		}
		if ep.resultType != nil && resp != nil {
			checker.check(endpoint+" (response)", "", resp, ep.resultType, 0)
		}
		covered++
	}

	// Log the intentional skips with their reasons.
	skipKeys := make([]string, 0, len(skip))
	for k := range skip {
		skipKeys = append(skipKeys, k)
	}
	sort.Strings(skipKeys)
	for _, k := range skipKeys {
		t.Logf("[skip] %s: %s", k, skip[k])
	}

	t.Logf("spec conformance: %d endpoints covered, %d skipped", covered, len(skip))
}

// ----------------------------------------------------------------------------
// TestSpecRoutesImplemented
// ----------------------------------------------------------------------------

var (
	reRegexCapture = regexp.MustCompile(`\(\[\^/\]\+\)`)
	reSpecParam    = regexp.MustCompile(`\{[^/}]+\}`)
)

// normalizePath collapses both Go regex capture groups and OpenAPI path params
// to a common "{}" token so the two route forms can be compared.
func normalizePath(p string) string {
	p = strings.TrimPrefix(p, "^")
	p = strings.TrimSuffix(p, "$")
	// route patterns are regexes that escape a literal dot (`/\.well-known/jwks\.json`); the spec writes it plain
	p = strings.ReplaceAll(p, "\\.", ".")
	p = reRegexCapture.ReplaceAllString(p, "{}")
	p = reSpecParam.ReplaceAllString(p, "{}")
	return p
}

// TestNormalizePath pins the two route forms normalizePath has to reconcile:
// the regex the route table registers, and the path the spec documents.
func TestNormalizePath(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		// the oauth discovery routes are the reason the unescape exists
		{"escaped dot", `^/\.well-known/jwks\.json$`, "/.well-known/jwks.json"},
		{"escaped dot only", `^/\.well-known/openid-configuration$`, "/.well-known/openid-configuration"},
		{"unescaped dot is left alone", "^/privacy.txt$", "/privacy.txt"},
		{"regex capture group", "^/log/([^/]+)/upload$", "/log/{}/upload"},
		{"spec path param", "/log/{clientId}/upload", "/log/{}/upload"},
		// a route that needs the unescape and the capture rewrite at once
		{"capture group and escaped dot", `^/competition/round/([^/]+)/providers\.yml$`, "/competition/round/{}/providers.yml"},
		{"anchors trimmed", "^/hello$", "/hello"},
		{"no anchors to trim", "/hello", "/hello"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := normalizePath(tc.in); got != tc.want {
				t.Errorf("normalizePath(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// a route pattern and the spec path it documents must normalize to the same key
func TestNormalizePathMatchesSpecForm(t *testing.T) {
	route := normalizePath(`^/\.well-known/jwks\.json$`)
	spec := normalizePath("/.well-known/jwks.json")
	if route != spec {
		t.Errorf("route form %q and spec form %q do not normalize alike", route, spec)
	}
}

// implRouteKeys returns the normalized "METHOD path" keys for every route.
// Route exposes method+pattern only via String() ("METHOD ^pattern$").
func implRouteKeys() map[string]bool {
	out := map[string]bool{}
	for _, r := range Routes() {
		id := r.String() // e.g. "GET ^/hello$"
		method, pattern, ok := strings.Cut(id, " ")
		if !ok {
			continue
		}
		out[method+" "+normalizePath(pattern)] = true
	}
	return out
}

// A removed route must leave the implemented-schema registry even if its Go
// types survive for another consumer or its planned schema remains published.
func TestSpecRegistryRoutesImplemented(t *testing.T) {
	implKeys := implRouteKeys()
	for _, endpoint := range registry() {
		key := endpoint.method + " " + normalizePath(endpoint.path)
		if !implKeys[key] {
			t.Errorf("registry endpoint %q has no matching implemented route", key)
		}
	}
}

func TestSpecRoutesImplemented(t *testing.T) {
	spec := loadSpec(t)
	implKeys := implRouteKeys()

	specKeys := map[string]bool{}
	var missing []string
	for path, methodsAny := range spec.paths {
		for method := range asMap(methodsAny) {
			switch method {
			case "get", "head", "post", "put", "delete", "patch":
			default:
				continue
			}
			key := strings.ToUpper(method) + " " + normalizePath(path)
			specKeys[key] = true
			if !implKeys[key] {
				// An operation the spec marks `x-status: planned` documents a
				// route that a later change lands; it is logged, not failed,
				// so the spec can lead the implementation by one deploy.
				if asMap(asMap(methodsAny)[method])["x-status"] == "planned" {
					t.Logf("spec endpoint %q is planned (x-status) and not yet in Routes()", key)
					continue
				}
				missing = append(missing, key)
			}
		}
	}

	sort.Strings(missing)
	for _, k := range missing {
		t.Errorf("spec endpoint %q has no matching route in Routes()", k)
	}

	undocumented := undocumentedRoutes(implKeys, specKeys, specOperationKeys(loadCompetitionSpec(t)), specOperationKeys(loadOperatorSpec(t)))
	for _, k := range undocumented {
		t.Errorf("route %q is served but not documented", k)
	}
	// bringyour.yml must not list the routes sn/api/operator.yml owns
	for key := range specKeys {
		if _, path, _ := strings.Cut(key, " "); operatorOwned(path) {
			t.Errorf("spec endpoint %q belongs in sn/api/operator.yml, not bringyour.yml", key)
		}
	}

	t.Logf("spec routes: %d spec endpoints, %d impl routes, %d spec endpoints unmatched, %d impl routes undocumented",
		len(specKeys), len(implKeys), len(missing), len(undocumented))
}

// specOperationKeys returns the normalized "METHOD path" key of every
// operation a spec documents.
func specOperationKeys(spec *specDoc) map[string]bool {
	keys := map[string]bool{}
	for path, methodsAny := range spec.paths {
		for method := range asMap(methodsAny) {
			switch method {
			case "get", "head", "post", "put", "delete", "patch":
				keys[strings.ToUpper(method)+" "+normalizePath(path)] = true
			}
		}
	}
	return keys
}

// A served HEAD route, such as HEAD /sn/attempt-artifact, is documented by its
// path item's head operation; a path item's other keys are not operations.
func TestSpecOperationKeysReadHead(t *testing.T) {
	spec := &specDoc{paths: map[string]any{
		"/sn/attempt-artifact": map[string]any{
			"parameters": []any{},
			"get":        map[string]any{},
			"head":       map[string]any{},
		},
	}}
	got := specOperationKeys(spec)
	want := map[string]bool{"GET /sn/attempt-artifact": true, "HEAD /sn/attempt-artifact": true}
	if !maps.Equal(got, want) {
		t.Errorf("spec operation keys = %v, want %v", got, want)
	}
}

// undocumentedRoutes returns, sorted, the served route keys no spec documents.
// A /competition/ route is documented by sn/api/competition.yml
// (competitionKeys), a route operatorOwned names by sn/api/operator.yml
// (operatorKeys), and every other route by bringyour.yml (specKeys); a route
// listed only in another document is undocumented.
func undocumentedRoutes(implKeys, specKeys, competitionKeys, operatorKeys map[string]bool) []string {
	var undocumented []string
	for key := range implKeys {
		documented := specKeys[key]
		_, path, _ := strings.Cut(key, " ")
		switch {
		case strings.HasPrefix(path, "/competition/"):
			documented = competitionKeys[key]
		case operatorOwned(path):
			documented = operatorKeys[key]
		}
		if !documented {
			undocumented = append(undocumented, key)
		}
	}
	sort.Strings(undocumented)
	return undocumented
}

// A served route that no spec documents is reported, a streaming route like
// any other, a competition route counts as documented only by
// sn/api/competition.yml, and a capture the flag route or the document only
// by sn/api/operator.yml.
func TestSpecUndocumentedRoutesAreReported(t *testing.T) {
	implKeys := map[string]bool{
		"GET /hello":                  true,
		"POST /provider-work/v1/cuts": true,
		"GET /competition/info":       true,
		"POST /competition/score":     true,
		"GET /sn/ctf":                 true,
		"GET /sn/ctf/top":             true,
		"GET /sn/openapi.yml":         true,
		"GET /sn/ledger/account":      true,
	}
	specKeys := map[string]bool{"GET /hello": true, "POST /competition/score": true, "GET /sn/ctf/top": true, "GET /sn/ledger/account": true}
	competitionKeys := map[string]bool{"GET /competition/info": true}
	operatorKeys := map[string]bool{"GET /sn/ctf": true, "GET /sn/openapi.yml": true, "GET /sn/ledger/account": true}
	got := undocumentedRoutes(implKeys, specKeys, competitionKeys, operatorKeys)
	want := []string{"GET /sn/ctf/top", "POST /competition/score", "POST /provider-work/v1/cuts"}
	if !slices.Equal(got, want) {
		t.Errorf("undocumented routes = %v, want %v", got, want)
	}
}

// operatorRegistry maps the routes sn/api/operator.yml documents to their Go
// answers. The document is held to its own examples in sn (api/operator_test.go);
// here every property it gives an answer must be a Go JSON field of a
// compatible type, nullable ones pointers.
func operatorRegistry() []specEndpoint {
	return []specEndpoint{
		{"GET", "/sn/ctf", nil, rt(controller.SnCtfResult{})},
		{"GET", "/sn/ctf/here", nil, rt(controller.SnCtfHereResult{})},
		{"GET", "/sn/ctf/country/{cc}", nil, rt(controller.SnCtfCountryResult{})},
		{"GET", "/sn/ctf/top", nil, rt(controller.SnCtfTopResult{})},
		{"GET", "/sn/ctf/epoch/{epoch}", nil, rt(controller.SnCtfEpochResult{})},
		{"GET", "/sn/ctf/client", nil, rt(controller.SnCtfClientResult{})},
		// kind, label and unavailable_pools
		{"GET", "/sn/ledger/account", nil, rt(controller.StLedgerV2AccountsResult{})},
		// the document itself, as YAML
		{"GET", "/sn/openapi.yml", nil, nil},
	}
}

func TestOperatorSpecConformance(t *testing.T) {
	spec := loadOperatorSpec(t)
	checker := &conformanceChecker{t: t, spec: spec}
	covered := map[string]bool{}
	for _, ep := range operatorRegistry() {
		endpoint := ep.method + " " + ep.path
		covered[endpoint] = true
		if !spec.hasOperation(ep.method, ep.path) {
			t.Errorf("[%s] endpoint is in the registry but not found in the spec", endpoint)
			continue
		}
		req, resp := spec.operation(ep.method, ep.path)
		if ep.argType != nil && req != nil {
			checker.check(endpoint+" (request)", "", req, ep.argType, 0)
		}
		if ep.resultType != nil && resp != nil {
			checker.check(endpoint+" (response)", "", resp, ep.resultType, 0)
		}
	}
	// every operation of the document has its Go answer here
	for key := range specOperationKeys(spec) {
		found := false
		for endpoint := range covered {
			method, path, _ := strings.Cut(endpoint, " ")
			if key == method+" "+normalizePath(path) {
				found = true
			}
		}
		if !found {
			t.Errorf("operator spec endpoint %q is not in operatorRegistry", key)
		}
	}
}

func TestOperatorSpecRoutesImplemented(t *testing.T) {
	implKeys := implRouteKeys()
	for key := range specOperationKeys(loadOperatorSpec(t)) {
		if !implKeys[key] {
			t.Errorf("operator spec endpoint %q has no matching route in Routes()", key)
		}
	}
	for _, endpoint := range operatorRegistry() {
		if key := endpoint.method + " " + normalizePath(endpoint.path); !implKeys[key] {
			t.Errorf("operator registry endpoint %q has no matching implemented route", key)
		}
	}
}

// Only GET /sn/ctf/client takes a credential, a client's bearer token; every
// other operation of the document is public and says so with security: [].
func TestOperatorSpecSecurity(t *testing.T) {
	spec := loadOperatorSpec(t)
	if security, ok := spec.root["security"]; ok && len(asSlice(security)) != 0 {
		t.Errorf("operator spec root security = %v, want none", security)
	}
	for path, methodsAny := range spec.paths {
		for method, operationAny := range asMap(methodsAny) {
			switch method {
			case "get", "post", "put", "delete", "patch":
			default:
				continue
			}
			key := strings.ToUpper(method) + " " + path
			security, overrides := asMap(operationAny)["security"]
			requirements := asSlice(security)
			if key == "GET /sn/ctf/client" {
				if !overrides || len(requirements) != 1 || len(asMap(requirements[0])) != 1 || asMap(requirements[0])["BearerAuth"] == nil {
					t.Errorf("%s must declare security [BearerAuth: []], has %v", key, security)
				}
				continue
			}
			if !overrides || len(requirements) != 0 {
				t.Errorf("public operation %s must declare security: [], has %v", key, security)
			}
		}
	}
}

func competitionRegistry() []specEndpoint {
	return []specEndpoint{
		{"GET", "/competition/healthz", nil, rt(controller.HealthResult{})},
		{"GET", "/competition/readyz", nil, rt(controller.ReadinessResult{})},
		{"GET", "/competition/info", nil, rt(controller.InfoResult{})},
		{"GET", "/competition/leaderboard", nil, rt(controller.SeasonLeaderboardResult{})},
		{"POST", "/competition/generate-staging-round", nil, rt(controller.RoundResult{})},
		{"POST", "/competition/close-staging-round", nil, rt(controller.RoundResult{})},
		{"POST", "/competition/generate-round", rt(controller.GenerateRoundArgs{}), rt(controller.RoundResult{})},
		{"GET", "/competition/round/{roundId}/providers.yml", nil, nil},
		{"POST", "/competition/score", rt(controller.ScoreArgs{}), rt(controller.ScoreAcceptedResult{})},
		{"GET", "/competition/score/{jobId}", nil, rt(controller.ScoreJobResult{})},
		{method: "POST", path: "/competition/v2/score", argType: rt(controller.ScoreArgs{}), resultType: rt(controller.ScoreAcceptedResult{})},
		{method: "POST", path: "/competition/v2/score/preflight", argType: rt(controller.ScoreArgs{}), resultType: rt(model.CompetitionV2SubmissionPreflight{})},
		{method: "GET", path: "/competition/v2/score/{jobId}", resultType: rt(controller.ScoreJobResult{})},
		{method: "GET", path: "/competition/v2/rounds/{roundId}/result", resultType: rt(model.CompetitionV2RoundResult{})},
		{method: "GET", path: "/competition/v2/rounds/{roundId}/decisions", resultType: rt(model.CompetitionV2RoundResult{})},
		{method: "POST", path: "/competition/v2/rounds/{roundId}/seal", resultType: rt(model.CompetitionV2RoundResult{})},
		{method: "POST", path: "/competition/v2/rounds/{roundId}/reviews", argType: rt(model.CompetitionIntegrityReviewRequest{}), resultType: rt(model.CompetitionIntegrityReviewResult{})},
		{method: "GET", path: "/competition/v2/events", resultType: rt(model.CompetitionRewardEventPage{})},
		{method: "POST", path: "/competition/v2/receipts", argType: rt(model.CompetitionSettlementReceipt{}), resultType: rt(model.CompetitionSettlementReceipt{})},
		{method: "POST", path: "/competition/v2/source/{generation}/readiness", resultType: rt(model.CompetitionSourceReadiness{})},
		{method: "POST", path: "/competition/v2/holds", argType: rt(model.CompetitionAutomationHoldArgs{}), resultType: rt(model.CompetitionAutomationHold{})},
		{method: "POST", path: "/competition/v2/rounds/{roundId}/incidents", argType: rt(model.CompetitionAutomationIncidentArgs{}), resultType: rt(model.CompetitionAutomationIncident{})},
	}
}

func TestCompetitionSpecConformance(t *testing.T) {
	spec := loadCompetitionSpec(t)
	checker := &conformanceChecker{t: t, spec: spec}
	for _, ep := range competitionRegistry() {
		endpoint := ep.method + " " + ep.path
		if !spec.hasOperation(ep.method, ep.path) {
			t.Errorf("[%s] endpoint is in the registry but not found in the spec", endpoint)
			continue
		}
		req, resp := spec.operation(ep.method, ep.path)
		if ep.argType != nil && req != nil {
			checker.check(endpoint+" (request)", "", req, ep.argType, 0)
		}
		if ep.resultType != nil && resp != nil {
			checker.check(endpoint+" (response)", "", resp, ep.resultType, 0)
		}
	}
}

func TestCompetitionSpecRoutesImplemented(t *testing.T) {
	spec := loadCompetitionSpec(t)
	implKeys := implRouteKeys()
	for path, methodsAny := range spec.paths {
		for method := range asMap(methodsAny) {
			switch method {
			case "get", "post", "put", "delete", "patch":
			default:
				continue
			}
			key := strings.ToUpper(method) + " " + normalizePath(path)
			if !implKeys[key] {
				t.Errorf("competition spec endpoint %q has no matching route in Routes()", key)
			}
		}
	}
}

func TestCompetitionSpecSecurity(t *testing.T) {
	spec := loadCompetitionSpec(t)
	rootSecurity := asSlice(spec.root["security"])
	if len(rootSecurity) != 1 || asMap(rootSecurity[0])["CompetitionBearerAuth"] == nil {
		t.Fatal("competition spec must default every operation to CompetitionBearerAuth")
	}
	public := map[string]bool{
		"GET /competition/healthz":                       true,
		"GET /competition/info":                          true,
		"GET /competition/leaderboard":                   true,
		"GET /competition/round/{roundId}/providers.yml": true,
		"GET /competition/v2/rounds/{roundId}/result":    true,
		"GET /competition/v2/rounds/{roundId}/decisions": true,
	}
	for path, methodsAny := range spec.paths {
		for method, operationAny := range asMap(methodsAny) {
			if method != "get" && method != "post" {
				continue
			}
			key := strings.ToUpper(method) + " " + path
			operation := asMap(operationAny)
			security, overrides := operation["security"]
			if public[key] {
				if !overrides || len(asSlice(security)) != 0 {
					t.Errorf("public operation %s must explicitly override security with []", key)
				}
			} else if overrides {
				t.Errorf("authenticated operation %s must inherit root bearer security", key)
			}
		}
	}
}
