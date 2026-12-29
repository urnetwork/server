package api

// spec_conformance_test.go guards parity between the published OpenAPI spec
// (connect/api/bringyour.yml and sidecar/api/sidecar.yml) and the Go implementation that serves it.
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
//     here. An undocumented route fails. A path whose own `servers:`
//     names none of the spec's top-level servers belongs to another host.
//     connect/api/check-routes.sh runs the GKM, EVS and socket engine checks
//     alongside the API check. A foreign route in Routes() fails.
//
// Security/auth parity is intentionally out of scope (not reflectable).

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/urfoundation/sn/payoutartifact"
	snprotocol "github.com/urfoundation/sn/protocol"
	"github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/smtpedgeservice"
	"github.com/urnetwork/sidecar/socketsservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/qualityprobe/egresshealth"

	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/quotahost"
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
		{"POST", "/network/enroll", rt(model.NetworkEnrollArgs{}), rt(model.NetworkEnrollResult{})},
		{"POST", "/network/idp", rt(model.CreateNetworkIdpArgs{}), rt(model.CreateNetworkIdpResult{})},
		{"GET", "/network/domains", nil, rt(model.GetNetworkDomainsResult{})},
		{"POST", "/network/domain-add", rt(model.NetworkDomainArgs{}), rt(model.NetworkDomainResult{})},
		{"POST", "/network/domain-verify", rt(model.NetworkDomainArgs{}), rt(model.NetworkDomainResult{})},
		{"POST", "/network/idp-secret", rt(model.NetworkIdpSecretArgs{}), rt(model.NetworkIdpChangeResult{})},
		{"POST", "/network/idp-key", rt(model.NetworkIdpKeyArgs{}), rt(model.NetworkIdpChangeResult{})},
		{"POST", "/network/idp-key-use", rt(model.NetworkIdpKeyUseArgs{}), rt(model.NetworkIdpChangeResult{})},
		{"POST", "/network/idp-remove", rt(model.NetworkIdpRemoveArgs{}), rt(model.NetworkIdpChangeResult{})},
		{"POST", "/network/sso-required", rt(model.NetworkSsoRequiredArgs{}), rt(model.NetworkIdpChangeResult{})},
		{"POST", "/network/member-readmit", rt(model.NetworkMemberReadmitArgs{}), rt(model.NetworkMemberReadmitResult{})},
		{"POST", "/auth/team-repair", rt(model.NetworkTeamRepairArgs{}), rt(model.NetworkTeamRepairResult{})},
		{"POST", "/network/domain-remove", rt(model.NetworkDomainArgs{}), rt(model.NetworkDomainResult{})},
		{"POST", "/auth/sso-discover", rt(controller.NetworkSsoDiscoverArgs{}), rt(controller.NetworkSsoDiscoverResult{})},
		{"POST", "/auth/sso-sign-in", rt(controller.NetworkSsoSignInArgs{}), rt(controller.NetworkSsoSignInResult{})},
		{"GET", "/network/admin-events", nil, rt(model.GetNetworkAdminEventsResult{})},
		{"GET", "/network/dns", nil, rt(sidecar.NetworkDns{})},
		{method: "GET", path: "/sidecar/availability", resultType: rt(model.SidecarAvailabilityResult{})},
		{"GET", "/sidecar/label", nil, rt(sidecar.SidecarLabel{})},
		{"GET", "/mail/records", nil, rt(model.MailRecords{})},
		{"POST", "/mail/records/check", nil, rt(model.MailRecords{})},
		{"POST", "/mail/records/repair", nil, rt(model.MailRecords{})},
		{"POST", "/network/dns/connect", rt(model.MailDnsConnectArgs{}), rt(model.MailDnsChange{})},
		{"POST", "/network/dns/dmarc-manage", rt(model.MailDnsManageArgs{}), rt(model.MailDnsChange{})},
		{"POST", "/network/dns/records", rt(sidecar.DnsRecordsRequest{}), rt(sidecar.DnsRecordsAnswer{})},
		{"POST", "/network/dns/label-reclaim", rt(sidecar.DnsLabelReclaimRequest{}), rt(sidecar.DnsLabelReclaimAnswer{})},
		{"POST", "/network/dns/alias-claim", rt(sidecar.DnsAliasClaimRequest{}), rt(sidecar.DnsAliasAnswer{})},
		{"GET", "/network/name", nil, rt(controller.NetworkNameResult{})},
		{"POST", "/network/name/x-start", rt(controller.NetworkNameXStartArgs{}), rt(controller.NetworkNameXStartResult{})},
		{"POST", "/network/name/x-finish", rt(controller.NetworkNameXFinishArgs{}), rt(controller.NetworkNameOfferResult{})},
		{"POST", "/network/name/claim", rt(controller.NetworkNameClaimArgs{}), rt(controller.NetworkNameClaimResult{})},
		{"POST", "/network/name/claim-cancel", rt(controller.NetworkNameClaimIdArgs{}), rt(controller.NetworkNameDoneResult{})},
		{"POST", "/network/name/hand-over", rt(controller.NetworkNameHandOverArgs{}), rt(controller.NetworkNameHandOverResult{})},
		{"POST", "/network/name/object", rt(controller.NetworkNameObjectArgs{}), rt(controller.NetworkNameDoneResult{})},
		{"POST", "/network/name/show-handle", rt(controller.NetworkNameShowHandleArgs{}), rt(controller.NetworkNameDoneResult{})},
		{"GET", "/names/addresses-moved", nil, rt(controller.NetworkNameMovedAddressesResult{})},
		{"POST", "/names/claim", rt(controller.NetworkNameRightsArgs{}), rt(controller.NetworkNameDoneResult{})},
		{"POST", "/names/report", rt(controller.NetworkNameReportArgs{}), rt(controller.NetworkNameDoneResult{})},
		{"POST", "/names/case", rt(controller.NetworkNameCaseArgs{}), rt(controller.NetworkNameCaseResult{})},
		{"POST", "/names/case-act", rt(controller.NetworkNameCaseActArgs{}), rt(controller.NetworkNameCaseResult{})},
		{"POST", "/network/dns/alias-release", rt(sidecar.DnsAliasReleaseRequest{}), rt(sidecar.DnsAliasAnswer{})},
		{"POST", "/network/dns/custom-host-add", rt(sidecar.DnsCustomHostAddRequest{}), rt(sidecar.DnsCustomHostAnswer{})},
		{"POST", "/network/dns/custom-host-remove", rt(sidecar.DnsCustomHostRemoveRequest{}), rt(sidecar.DnsCustomHostAnswer{})},
		{"POST", "/network/audit-webhook", rt(model.NetworkAuditWebhookArgs{}), rt(model.NetworkAuditWebhookResult{})},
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
		// what `ur bash` didn't have, by name alone (sidecar DESIGN-COMPUTE §61.4)
		{method: "POST", path: "/bash/missing-commands", argType: rt(controller.MissingCommandsArgs{}), resultType: rt(controller.MissingCommandsResult{})},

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
		{"GET", "/network/auth-keys", nil, rt(model.GetNetworkAuthKeysResult{})},
		{"POST", "/network/auth-keys", rt(model.CreateAuthKeyArgs{}), rt(model.CreateAuthKeyResult{})},
		{"POST", "/network/auth-key-revoke", rt(model.RevokeAuthKeyArgs{}), rt(model.RevokeAuthKeyResult{})},
		{"POST", "/network/auth-key-name", rt(model.NameAuthKeyArgs{}), rt(model.NameAuthKeyResult{})},
		{"POST", "/network/team-create", rt(model.CreateNetworkTeamArgs{}), rt(model.CreateNetworkTeamResult{})},
		{"POST", "/network/team-delete", rt(model.DeleteNetworkTeamArgs{}), rt(controller.NetworkRemoveResult{})},
		{"GET", "/network/members", nil, rt(model.GetNetworkMembersResult{})},
		// AN-12's reads
		{"GET", "/account/networks", nil, rt(model.GetAccountNetworksResult{})},
		{"GET", "/account/removal-teams", nil, rt(controller.GetAccountRemovalTeamsResult{})},
		{"GET", "/network/team-settings", nil, rt(model.GetNetworkTeamSettingsResult{})},
		{"GET", "/network/team-charges", nil, rt(model.GetNetworkTeamChargesResult{})},
		{"POST", "/network/team-charges", rt(model.SetNetworkTeamChargesArgs{}), rt(model.SetNetworkTeamChargesResult{})},
		{"POST", "/network/member-remove", rt(controller.RemoveNetworkMemberArgs{}), rt(controller.RemoveNetworkMemberResult{})},
		{"POST", "/network/member-suspend", rt(controller.SuspendNetworkMemberArgs{}), rt(controller.SuspendNetworkMemberResult{})},
		{"POST", "/network/member-restore", rt(controller.SuspendNetworkMemberArgs{}), rt(controller.SuspendNetworkMemberResult{})},
		{"POST", "/network/member-leave", rt(controller.LeaveNetworkTeamArgs{}), rt(controller.LeaveNetworkTeamResult{})},
		{"POST", "/auth/terminal-sign-in", rt(controller.TerminalSignInArgs{}), rt(controller.TerminalSignInResult{})},
		{"POST", "/network/member-invite-join", rt(model.NetworkMemberInviteJoinArgs{}), rt(model.NetworkMemberInviteJoinResult{})},
		{"GET", "/network/member-invite-joins", nil, rt(model.GetNetworkMemberInviteJoinsResult{})},
		{"GET", "/network/member-invites", nil, rt(model.GetNetworkMemberInvitesResult{})},
		{"POST", "/network/member-invite-read", rt(model.ReadNetworkMemberInviteArgs{}), rt(model.ReadNetworkMemberInviteResult{})},
		{"POST", "/network/member-invite-revoke", rt(model.RevokeNetworkMemberInviteArgs{}), rt(model.RevokeNetworkMemberInviteResult{})},
		{"POST", "/sidecar/let-in", rt(model.SidecarLetInArgs{}), rt(controller.SidecarLetInResult{})},
		{"POST", "/sidecar/storage-holder", rt(model.SidecarStorageHolderArgs{}), rt(model.SidecarStorageHolderResult{})},
		{"POST", "/sidecar/waiting-refuse", rt(controller.SidecarWaitingRefuseArgs{}), rt(controller.SidecarWaitingRefuseResult{})},
		{"POST", "/sidecar/removal-preview", rt(controller.SidecarRemovalPreviewArgs{}), rt(controller.SidecarRemovalPreviewResult{})},
		{"GET", "/network/scim-changes", nil, rt(model.GetNetworkScimChangesResult{})},
		{"GET", "/sidecar/scim-changes", nil, rt(model.GetNetworkScimChangesResult{})},
		{"GET", "/sidecar/directory-groups", nil, rt(model.GetSidecarDirectoryGroupsResult{})},
		{"POST", "/network/scim-token", rt(model.NetworkScimTokenArgs{}), rt(model.NetworkScimTokenResult{})},
		{"GET", "/network/oauth-clients", nil, rt(model.GetNetworkOauthClientsResult{})},
		{"POST", "/network/oauth-clients", rt(model.CreateNetworkOauthClientArgs{}), rt(model.CreateNetworkOauthClientResult{})},
		{"POST", "/network/oauth-client-revoke", rt(model.RevokeNetworkOauthClientArgs{}), rt(model.RevokeNetworkOauthClientResult{})},
		// Account › Connected apps (oauth/charge_grant.go)
		{"GET", "/oauth/charge-grants", nil, rt(oauth.GetChargeGrantsResult{})},
		{"POST", "/oauth/charge-grant-revoke", rt(oauth.RevokeChargeGrantArgs{}), rt(oauth.RevokeChargeGrantResult{})},
		{"GET", "/oauth/applications", nil, rt(oauth.GetApplicationsResult{})},
		{"POST", "/oauth/application-revoke", rt(oauth.RevokeApplicationArgs{}), rt(oauth.RevokeApplicationResult{})},
		{"POST", "/network/team-checkout", rt(controller.TeamCheckoutArgs{}), rt(controller.TeamCheckoutResult{})},
		{"GET", "/network/team-billing", nil, rt(controller.NetworkTeamBillingResult{})},
		{"POST", "/network/team-seats-quote", rt(controller.TeamSeatsQuoteArgs{}), rt(controller.TeamSeatsQuoteResult{})},
		{"POST", "/network/team-seats", rt(controller.TeamSeatsArgs{}), rt(controller.TeamSeatsResult{})},
		{"POST", "/acl/ack", rt(model.AclAckArgs{}), rt(model.AclAckResult{})},
		{"POST", "/acl/invite", rt(model.AclInviteArgs{}), rt(model.AclInviteResult{})},
		// oneOf response (NetworkBridgeShareResult|AclLookInviteResult): the share holds every field of a look's but
		// its end
		{"POST", "/acl/accept-invite", rt(model.AclAcceptInviteArgs{}), rt(struct {
			model.NetworkBridgeShareResult
			ExpireTime time.Time `json:"expire_time"`
		}{})},
		{"GET", "/network/bridge/shares", nil, rt(model.NetworkBridgeSharesResult{})},
		{"DELETE", "/network/bridge/share/{shareId}", nil, rt(model.EndNetworkBridgeShareResult{})},
		{"PUT", "/network/bridge/share/{shareId}/statement", rt(model.PutNetworkShareStatementArgs{}), rt(model.PutNetworkShareStatementResult{})},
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
		{method: "POST", path: "/subscription/stripe/trial-answer", argType: rt(controller.StripeTrialAnswerArgs{}), resultType: rt(controller.StripeTrialAnswerResult{})},
		{method: "POST", path: "/subscription/stripe/plan-change/preview", argType: rt(controller.StripePlanChangePreviewArgs{}), resultType: rt(controller.StripePlanChangePreviewResult{})},
		{method: "POST", path: "/subscription/stripe/plan-change", argType: rt(controller.StripePlanChangeArgs{}), resultType: rt(controller.StripePlanChangeResult{})},
		{method: "POST", path: "/subscription/cancel", argType: rt(controller.SubscriptionCancelArgs{}), resultType: rt(controller.SubscriptionCancelResult{})},
		{method: "POST", path: "/subscription/resume", argType: rt(controller.SubscriptionCancelArgs{}), resultType: rt(controller.SubscriptionCancelResult{})},
		// the outbound answer page's two buttons, which ur.io's page calls
		{"POST", "/onboarding/answer", rt(controller.OnboardingAnswerArgs{}), rt(controller.OnboardingAnswerResult{})},
		{"POST", "/onboarding/answer/call", rt(controller.OnboardingAnswerCallArgs{}), rt(controller.OnboardingAnswerCallResult{})},
		{"GET", "/onboarding/feedback/{token}", nil, rt(controller.OnboardingFeedbackTokenResult{})},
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
		// the internal gate's quota routes (QUOTA-M2-11), whose bodies are quotahost's wire
		{"GET", "/internal/gate/limits/{network_id}", nil, rt(sidecar.QuotaLimits{})},
		{"GET", "/internal/gate/over-limit", nil, rt(quotahost.QuotaApiOverLimit{})},
		{"GET", "/internal/gate/draw-order/{network_id}", nil, rt(quotahost.QuotaApiDrawOrder{})},
		{"POST", "/internal/gate/usage-batch", rt(quotahost.QuotaApiUsageBatch{}), rt(quotahost.QuotaApiUsageBatchResult{})},
		// the internal gate's projection reads (ACL-M4-05): the client route's body, and a base's rows as raw bytes
		{"GET", "/internal/gate/projection/{network_id}", nil, rt(controller.NetworkConfigProjectionResult{})},
		{"GET", "/internal/gate/rows/{network_id}/{rows_sha256}", nil, nil},
		{"GET", "/internal/gate/listen-facts/{network_id}", nil, rt(socketsservice.TlsListenFacts{})},
		// an edge block's client mint (TLS-M5-11, QD-812)
		{"POST", "/internal/gate/edge-client", rt(server.EdgeClientMintArgs{}), rt(server.EdgeClientMintResult{})},
		// a role mail's notice from the platform listener (QD-1070, owner decision 612)
		{"POST", "/internal/gate/abuse-notice", rt(server.AbuseNoticeGateArgs{}), rt(server.AbuseNoticeGateResult{})},
		// the network mail key the platform listener's intake seals reports to (plan-SMTP-report-seal-key, QD-075)
		{"GET", "/internal/gate/report-key/{network_id}", nil, rt(smtpedgeservice.SmtpReportKeyReply{})},
		// a Team direct MX's probe outcome from mxedge's prober (QD-1103, owner decision 639)
		{"POST", "/internal/gate/mail-direct-mx-probe", rt(server.MailDirectMxProbeGateArgs{}), rt(server.MailDirectMxProbeGateResult{})},
		// §5.15's sidecar_id to client lookup (plan-KEYS-hint-addressing, QD-146, QD-1171)
		{"POST", "/internal/gate/sidecar-identity-clients", rt(server.SidecarIdentityClientsGateArgs{}), rt(server.SidecarIdentityClientsGateResult{})},
		// §21.16's customer routes (ABUSE-M5-11)
		{"POST", "/abuse/report", rt(handlers.AbuseReportArgs{}), rt(handlers.AbuseReportResult{})},
		{"POST", "/abuse/mail-report", rt(handlers.AbuseMailReportArgs{}), rt(handlers.AbuseMailReportResult{})},
		{"GET", "/abuse/cases", nil, rt(model.AbuseNetworkCasesResult{})},
		{"POST", "/abuse/appeal", rt(model.AbuseAppealArgs{}), rt(model.AbuseAppealResult{})},
		{"GET", "/abuse/status", nil, rt(sidecar.AbuseStatus{})},
		// §15.9's deleted Burner addresses, refused in DNS
		{"POST", "/mail/burned", rt(sidecar.MailBurnedArgs{}), rt(sidecar.MailBurnedResult{})},
		// §14.14's smtpedge routes (SMTP-M9-19)
		{"POST", "/smtp/dkim-keys", rt(sidecar.SmtpDkimKeysArgs{}), rt(sidecar.SmtpDkimKeysResult{})},
		{"GET", "/smtp/status", nil, rt(model.SmtpStatusResult{})},
		{"GET", "/smtp/reports", nil, rt(model.SmtpReportsResult{})},
		{"POST", "/smtp/appeal", rt(handlers.SmtpAppealArgs{}), rt(handlers.SmtpAppealResult{})},
		// §21.16's staff route (ABUSE-M5-12): each kind reads its own body, so only the envelope is reflected
		{"POST", "/abuse/action", nil, rt(controller.AbuseStaffResult{})},
	}
}

// skips are matched endpoints whose request/response body cannot be reflected
// against the spec. They are logged, not failed. (They are still expected to be
// present as routes; TestSpecRoutesImplemented covers that.)
func skips() map[string]string {
	return map[string]string{
		"GET /device/share-code/{code}/qr.png":               "image/png response, no JSON schema",
		"GET /device/adopt-code/{code}/qr.png":               "image/png response, no JSON schema",
		"GET /internal/gate/rows/{network_id}/{rows_sha256}": "application/octet-stream response, no JSON schema",
		"POST /pay/gift/cards.pdf":                           "application/pdf response, no JSON schema",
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

// The published spec: connect's api/bringyour.yml and, for the routes only Sidecar has, sidecar's api/sidecar.yml, read
// as one document. Each file is valid by itself, so what both use stands in both.
func loadSpec(t *testing.T) *specDoc {
	t.Helper()
	connectSpec := loadSpecAt(t, "URNETWORK_CONNECT_OPENAPI_SPEC", "..", "..", "connect", "api", "bringyour.yml")
	sidecarSpec := loadSpecAt(t, "URNETWORK_SIDECAR_OPENAPI_SPEC", "..", "..", "sidecar", "api", "sidecar.yml")
	joined, err := joinSpecs(connectSpec, sidecarSpec)
	if err != nil {
		t.Fatal(err)
	}
	return joined
}

// The two specs as one, the first's own keys kept. An error names a path that stands in both, a shared component that
// is not the same in both, or a spec with no path.
func joinSpecs(connectSpec *specDoc, sidecarSpec *specDoc) (*specDoc, error) {
	if len(connectSpec.paths) == 0 || len(sidecarSpec.paths) == 0 {
		return nil, fmt.Errorf("the specs hold %d and %d paths", len(connectSpec.paths), len(sidecarSpec.paths))
	}
	paths := maps.Clone(connectSpec.paths)
	for path, item := range sidecarSpec.paths {
		if _, ok := paths[path]; ok {
			return nil, fmt.Errorf("%s is in both specs", path)
		}
		paths[path] = item
	}
	components := map[string]any{}
	for section, named := range asMap(connectSpec.root["components"]) {
		components[section] = maps.Clone(asMap(named))
	}
	for section, named := range asMap(sidecarSpec.root["components"]) {
		if components[section] == nil {
			components[section] = map[string]any{}
		}
		all := asMap(components[section])
		for name, component := range asMap(named) {
			if other, ok := all[name]; ok && !reflect.DeepEqual(other, component) {
				return nil, fmt.Errorf("components/%s/%s differs between the two specs", section, name)
			}
			all[name] = component
		}
	}
	root := maps.Clone(connectSpec.root)
	root["paths"] = paths
	root["components"] = components
	return &specDoc{root: root, paths: paths, schemas: asMap(components["schemas"])}, nil
}

func TestJoinSpecs(t *testing.T) {
	document := func(path string, schemas map[string]any) *specDoc {
		paths := map[string]any{}
		if path != "" {
			paths[path] = map[string]any{"get": map[string]any{}}
		}
		return &specDoc{root: map[string]any{"components": map[string]any{"schemas": schemas}}, paths: paths, schemas: schemas}
	}
	shared := map[string]any{"type": "object"}
	joined, err := joinSpecs(document("/a", map[string]any{"Shared": shared, "A": shared}), document("/b", map[string]any{"Shared": shared, "B": shared}))
	if err != nil {
		t.Fatal(err)
	}
	if len(joined.paths) != 2 || len(joined.schemas) != 3 || len(asMap(joined.root["paths"])) != 2 {
		t.Errorf("joined %d paths and %d schemas", len(joined.paths), len(joined.schemas))
	}
	for name, pair := range map[string][2]*specDoc{
		"a path in both":           {document("/a", nil), document("/a", nil)},
		"a shared schema's change": {document("/a", map[string]any{"Shared": shared}), document("/b", map[string]any{"Shared": map[string]any{"type": "string"}})},
		"a spec with no path":      {document("/a", nil), document("", nil)},
	} {
		if _, err := joinSpecs(pair[0], pair[1]); err == nil {
			t.Errorf("%s: joined", name)
		}
	}
}

func loadCompetitionSpec(t *testing.T) *specDoc {
	return loadSpecAt(t, "URNETWORK_COMPETITION_OPENAPI_SPEC", "..", "..", "sn", "api", "competition.yml")
}

func loadOperatorSpec(t *testing.T) *specDoc {
	return loadSpecAt(t, "URNETWORK_OPERATOR_OPENAPI_SPEC", "..", "..", "sn", "api", "operator.yml")
}

// operatorOwned reports the routes sn/api/operator.yml alone documents: the
// capture the flag routes and the document itself. GET /sn/ledger/account is
// in both documents.
func operatorOwned(path string) bool {
	return path == "/sn/ctf" || strings.HasPrefix(path, "/sn/ctf/") || path == "/sn/openapi.yml"
}

func loadSpecAt(t *testing.T, pathEnv string, pathParts ...string) *specDoc {
	t.Helper()
	specPath := os.Getenv(pathEnv)
	if specPath == "" {
		specPath = filepath.Join(pathParts...)
	}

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

func TestSpecSidecarAvailability(t *testing.T) {
	spec := loadSpec(t)
	const path = "/sidecar/availability"
	operation := asMap(asMap(spec.paths[path])["get"])
	security := asSlice(operation["security"])
	if len(security) != 1 || len(asMap(security[0])) != 1 || asMap(security[0])["BearerAuth"] == nil {
		t.Fatalf("%s security = %v, want a sign-in's bearer token", path, security)
	}

	request, response := spec.operation("GET", path)
	schema := spec.resolve(response)
	if request != nil || !slices.Equal(asSlice(schema["required"]), []any{"v", "available", "reason", "components"}) {
		t.Fatalf("%s request schema = %v, required response fields = %v", path, request, schema["required"])
	}
	properties := spec.properties(schema)
	if version := asMap(properties["v"])["const"]; version != model.SidecarAvailabilityVersion {
		t.Errorf("%s version = %v, want %d", path, version, model.SidecarAvailabilityVersion)
	}
	wantReasons := []any{"", model.NetworkEnrollCodeNotPreview, model.SidecarAvailabilityReasonGateClosed, model.SidecarAvailabilityReasonClientUnsupported}
	if reasons := asSlice(asMap(properties["reason"])["enum"]); !slices.Equal(reasons, wantReasons) {
		t.Errorf("%s reasons = %v, want %v", path, reasons, wantReasons)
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
	specKeys := specOperationKeys(spec)
	otherHostPaths := specOtherHostPaths(spec.root)

	missing, planned := unimplementedOperations(spec.paths, implKeys, otherHostPaths)
	for _, k := range planned {
		t.Logf("spec endpoint %q is planned (x-status) and not yet in Routes()", k)
	}
	// once a planned route is served its marker is stale, and fails
	var plannedRouted []string
	for path, methodsAny := range spec.paths {
		for method, operation := range asMap(methodsAny) {
			if key := strings.ToUpper(method) + " " + normalizePath(path); implKeys[key] && asMap(operation)["x-status"] == "planned" {
				plannedRouted = append(plannedRouted, key)
			}
		}
	}
	for _, k := range missing {
		t.Errorf("spec endpoint %q has no matching route in Routes()", k)
	}
	sort.Strings(plannedRouted)
	for _, k := range plannedRouted {
		t.Errorf("spec endpoint %q is marked x-status: planned but Routes() serves it: remove its x-status: planned marker from its spec", k)
	}

	undocumented := undocumentedRoutes(implKeys, specKeys, specOperationKeys(loadCompetitionSpec(t)), specOperationKeys(loadOperatorSpec(t)))
	for _, k := range undocumented {
		t.Errorf("route %q is served but not documented", k)
	}
	// neither spec may list the routes sn/api/operator.yml owns
	for key := range specKeys {
		if _, path, _ := strings.Cut(key, " "); operatorOwned(path) {
			t.Errorf("spec endpoint %q belongs in sn/api/operator.yml alone", key)
		}
	}

	for _, k := range apiGkmRoutes(implKeys) {
		t.Errorf("route %q is gkm's, which serves it on its own host, and api must not", k)
	}
	for _, k := range apiOtherHostRoutes(implKeys, otherHostPaths) {
		t.Errorf("route %q is on a path the spec gives a host of its own, and api must not serve it", k)
	}

	t.Logf("spec routes: %d spec endpoints, %d impl routes, %d spec endpoints unmatched, %d impl routes undocumented",
		len(specKeys), len(implKeys), len(missing), len(undocumented))
}

// Whether a "METHOD path" key is gkm's. sidecar.yml documents gkm's routes,
// but server/cli/gkm serves them on gkm's own host from sidecar's gkmservice,
// never api, so connect/api/check-routes.sh holds them to gkmservice's route
// table, as this file holds the rest to Routes().
func gkmRoute(key string) bool {
	_, path, _ := strings.Cut(key, " ")
	return strings.HasPrefix(path, "/gkm/")
}

// The normalized paths whose own `servers:` entry names none of the spec's
// top-level servers (connect-m1-c11-route-scope): each is served on a host of
// its own, never by api. A path whose own servers name one of api's hosts, as
// api-v4 or api-v6, stays api's.
func specOtherHostPaths(root map[string]any) map[string]bool {
	urls := func(servers any) map[string]bool {
		out := map[string]bool{}
		for _, server := range asSlice(servers) {
			if url, ok := asMap(server)["url"].(string); ok {
				out[url] = true
			}
		}
		return out
	}
	apiUrls := urls(root["servers"])
	otherHostPaths := map[string]bool{}
	for path, item := range asMap(root["paths"]) {
		own := urls(asMap(item)["servers"])
		if len(own) == 0 {
			continue
		}
		onApi := false
		for url := range own {
			if apiUrls[url] {
				onApi = true
			}
		}
		if !onApi {
			otherHostPaths[normalizePath(path)] = true
		}
	}
	return otherHostPaths
}

// Whether a "METHOD path" key's path is one otherHostPaths names.
func otherHostRoute(key string, otherHostPaths map[string]bool) bool {
	_, path, _ := strings.Cut(key, " ")
	return otherHostPaths[path]
}

// The "METHOD path" keys, sorted, of the spec operations Routes() lacks, and
// apart from them those it lacks that the spec marks `x-status: planned`: a
// route a later change lands, logged rather than failed so the spec can lead
// the implementation by one deploy. A gkm operation, or one on a path another
// host serves, is in neither, planned or not, since api never serves one.
func unimplementedOperations(paths map[string]any, implKeys map[string]bool, otherHostPaths map[string]bool) (missing []string, planned []string) {
	for path, methodsAny := range paths {
		for method, operation := range asMap(methodsAny) {
			switch method {
			case "get", "head", "post", "put", "delete", "patch":
			default:
				continue
			}
			key := strings.ToUpper(method) + " " + normalizePath(path)
			if implKeys[key] || gkmRoute(key) || otherHostRoute(key, otherHostPaths) {
				continue
			}
			if asMap(operation)["x-status"] == "planned" {
				planned = append(planned, key)
			} else {
				missing = append(missing, key)
			}
		}
	}
	sort.Strings(missing)
	sort.Strings(planned)
	return missing, planned
}

// The routes Routes() serves on a path the spec gives a host of its own, sorted,
// each of them drift. gkm's say so under their own name.
func apiOtherHostRoutes(implKeys map[string]bool, otherHostPaths map[string]bool) []string {
	var keys []string
	for key := range implKeys {
		if otherHostRoute(key, otherHostPaths) && !gkmRoute(key) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

// The gkm routes Routes() serves, sorted, each of them drift whatever the spec
// says.
func apiGkmRoutes(implKeys map[string]bool) []string {
	var gkmKeys []string
	for key := range implKeys {
		if gkmRoute(key) {
			gkmKeys = append(gkmKeys, key)
		}
	}
	sort.Strings(gkmKeys)
	return gkmKeys
}

// A gkm operation the spec no longer marks planned is not one api lacks, and an
// operation api lacks still fails unless it is planned.
func TestSpecGkmOperationsAreNotApis(t *testing.T) {
	paths := map[string]any{
		"/hello":                     map[string]any{"get": map[string]any{}},
		"/provider-work/v1/cuts":     map[string]any{"post": map[string]any{}},
		"/provider-work/v1/plans":    map[string]any{"post": map[string]any{"x-status": "planned"}},
		"/gkm/welcomes":              map[string]any{"get": map[string]any{}},
		"/gkm/groups/{group_id}":     map[string]any{"get": map[string]any{"x-status": "planned"}},
		"/gkm/repos/{repo_id}/forms": map[string]any{"get": map[string]any{}, "post": map[string]any{}},
	}
	implKeys := map[string]bool{"GET /hello": true}
	missing, planned := unimplementedOperations(paths, implKeys, nil)
	if want := []string{"POST /provider-work/v1/cuts"}; !slices.Equal(missing, want) {
		t.Errorf("missing = %v, want %v", missing, want)
	}
	if want := []string{"POST /provider-work/v1/plans"}; !slices.Equal(planned, want) {
		t.Errorf("planned = %v, want %v", planned, want)
	}
}

// A path whose own servers name none of api's is another host's: its
// operations, planned or served, are not ones api lacks, and api serving one is
// drift. One whose own servers name an api host stays api's.
func TestSpecOtherHostOperationsAreNotApis(t *testing.T) {
	evsServers := []any{map[string]any{"url": "https://evs.example"}}
	root := map[string]any{
		"servers": []any{
			map[string]any{"url": "https://api.example"},
			map[string]any{"url": "https://api-v4.example"},
		},
		"paths": map[string]any{
			"/hello": map[string]any{"get": map[string]any{}},
			"/evs/v1/repos/{repo_id}": map[string]any{
				"servers": evsServers,
				"put":     map[string]any{},
				"get":     map[string]any{"x-status": "planned"},
			},
			"/network/v4-only": map[string]any{
				"servers": []any{map[string]any{"url": "https://api-v4.example"}},
				"post":    map[string]any{},
			},
		},
	}
	otherHostPaths := specOtherHostPaths(root)
	if want := map[string]bool{"/evs/v1/repos/{}": true}; len(otherHostPaths) != 1 || !otherHostPaths["/evs/v1/repos/{}"] {
		t.Fatalf("other hosts' paths %v, want %v", otherHostPaths, want)
	}
	implKeys := map[string]bool{"GET /hello": true, "PUT /evs/v1/repos/{}": true}
	missing, planned := unimplementedOperations(asMap(root["paths"]), implKeys, otherHostPaths)
	if want := []string{"POST /network/v4-only"}; !slices.Equal(missing, want) {
		t.Errorf("missing = %v, want %v", missing, want)
	}
	if len(planned) != 0 {
		t.Errorf("planned = %v, want none", planned)
	}
	if got, want := apiOtherHostRoutes(implKeys, otherHostPaths), []string{"PUT /evs/v1/repos/{}"}; !slices.Equal(got, want) {
		t.Errorf("api's other-host routes = %v, want %v", got, want)
	}
}

// A gkm route api registers is drift, documented or not.
func TestSpecGkmRouteApiServesIsReported(t *testing.T) {
	implKeys := map[string]bool{
		"GET /hello":        true,
		"GET /gkm/welcomes": true,
		"POST /gkmish":      true,
	}
	if got, want := apiGkmRoutes(implKeys), []string{"GET /gkm/welcomes"}; !slices.Equal(got, want) {
		t.Errorf("api's gkm routes = %v, want %v", got, want)
	}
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
// (operatorKeys), and every other route by bringyour.yml or sidecar.yml (specKeys); a route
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

// The sim-latency competition ended on 2026-12-21; only its published v2
// round results are still served.
func competitionRegistry() []specEndpoint {
	return []specEndpoint{
		{method: "GET", path: "/competition/v2/rounds/{roundId}/result", resultType: rt(model.CompetitionV2RoundResult{})},
		{method: "GET", path: "/competition/v2/rounds/{roundId}/decisions", resultType: rt(model.CompetitionV2RoundResult{})},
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
