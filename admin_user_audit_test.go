package server

// The admin_user_id audit (TEAM-M6-02; R-TEAM-2, D-TEAM-2, D-TEAM-3, §7.18's
// top risk): a team network's admin_user_id is a synthetic owner of record
// that never signs in, so every read of it decides whether a team member could
// pass as the network's owner. Each read, a line of non-test Go source naming
// admin_user_id or AdminUserId outside a comment, is classified here by its
// file and the function that holds it, with how many such lines that function
// has:
//
//	owner     the owner of record: the account a network bills, mails and
//	          deletes, its creation and its fixtures. Right in a team too: the
//	          team's own account is the synthetic owner
//	network   the network a user owns, its personal network: what a sign-in or
//	          a legacy credential's repair finds. A team member reaches a team
//	          only through a credential that names it (member_id), never here
//	member    who acts in the network: each such read is member-aware (a team
//	          member's credential reads network_member) or fails closed for a
//	          team, since the owner of record never matches a member's user
//
// One credential names a team's owner of record and passes the state check:
// a client credential of the team's tagged lineage, whose client is the
// network's and not a member's (QD-1194; session/by_jwt.go's
// ownerOfRecordTaggedEligible). It is strict_exp and admin_refused, so it
// reaches only a sidecar's routes; a member read there must never take the
// owner of record for a member or for a personal network's owner.
//
// A network converted into a team in place (owner decision 854;
// team-create-in-place) was its first Owner's personal network until then, and
// every read here was checked again for one: an owner read follows the team's
// owner of record from the conversion on; a network read finds the network the
// person's sign-in lands in, the converted team among them
// (NetworkOfOwnSignInSql), or reads none for that person, as its why says; and
// a member read meets a credential minted before the conversion only as the
// first Owner's membership, which the state check adopts it as
// (convertedOwnerMemberSql) and the role gate reads, never as the
// network's owner.
//
// TestAdminUserIdReadsClassified scans the source, so a new read, or one more
// in a function already listed, fails until it is classified here.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

type adminUserIdClass string

const (
	adminUserIdOwner   adminUserIdClass = "owner"
	adminUserIdNetwork adminUserIdClass = "network"
	adminUserIdMember  adminUserIdClass = "member"
)

// One function's reads: how many lines, their class and why.
type adminUserIdRead struct {
	count int
	class adminUserIdClass
	why   string
}

// Every read, by file (from the module root) and function ("<decl>" for a
// declaration outside a function, "Type.Method" for a method).
var adminUserIdReads = map[string]map[string]adminUserIdRead{
	"apikey/apikey.go": {
		"GetNetworkByApiKey":          {count: 2, class: adminUserIdMember, why: "a personal network's key acts as its owner; MG6 binaries take getTeamAwareNetworkByApiKey"},
		"getTeamAwareNetworkByApiKey": {count: 1, class: adminUserIdMember, why: "a team key acts as its creator's live membership, else is no key"},
	},
	"bringyourctl/balance_move_redeemed.go": {
		"redeemedBalanceMoveText": {count: 1, class: adminUserIdOwner, why: "an operator's report of the account"},
	},
	"bringyourctl/network_remove.go": {
		"<decl>":                    {count: 1, class: adminUserIdOwner, why: "the account an operator's removal names"},
		"readNetworkRemovePlanInTx": {count: 4, class: adminUserIdOwner, why: "the account's deletion by an operator: the account named must be the network's owner of record, or the removal is refused"},
		"networkRemoveDigest":       {count: 1, class: adminUserIdOwner, why: "the account in the digest an operator confirms"},
		"networkRemovePlanText":     {count: 2, class: adminUserIdOwner, why: "an operator's report of the account"},
	},
	"bringyourctl/wallets_remove_refused_key.go": {
		"readWalletsRemoveRefusedKey": {count: 1, class: adminUserIdOwner, why: "an operator's report of the networks an account is the owner of record of, which the command keeps"},
	},
	"computehost/host.go": {
		"hostPersonalNetworkOwner": {count: 1, class: adminUserIdOwner, why: "the account a personal network's compute charges count to (D-CACL-9); a team answers no owner, never its owner of record"},
	},
	"connect/sim-latency/fleet.go": {
		"Fleet.newSimProvider": {count: 2, class: adminUserIdOwner, why: "a simulation's provider networks"},
	},
	"connect/sim-latency/provision.go": {
		"provisionIdentityBatch": {count: 1, class: adminUserIdOwner, why: "a simulation creates its networks"},
	},
	"controller/auth_controller.go": {
		"NetworkRefreshTokenAs": {count: 1, class: adminUserIdMember, why: "a member's token is checked against its membership, an owner's against admin_user_id; a token minted before its network converted into a team reaches here adopted as the first Owner's membership (session's convertedOwnerMemberSql), so it takes the member branch and is re-minted naming the member"},
	},
	"controller/config_log_controller.go": {
		"configOwnerMember": {count: 2, class: adminUserIdMember, why: "the owner a genesis names, base 1's and a moved log's, and who may give a move up: a team's live Owner membership, never its owner of record, else the personal network's owner"},
	},
	"controller/email_unsubscribe.go": {
		"emailUnsubscribePost": {count: 1, class: adminUserIdOwner, why: "unsubscribe uses the account's current mail address and schedules the account's product update sync"},
	},
	"controller/network_storage_devices_controller.go": {
		"NetworkStorageMoveGetDevices": {count: 1, class: adminUserIdMember, why: "which device is told of every device of the network and when it was heard: a personal network's owner's own. A team fails closed, asked beside the read (NetworkIsTeam), since the one credential that names its owner of record is a tagged lineage's, no person's device (QD-1194)"},
	},
	"controller/product_updates_controller.go": {
		"mirrorProductUpdatesNetworkAdmins":        {count: 1, class: adminUserIdOwner, why: "the account's marketing mail"},
		"scheduleSyncProductUpdatesForNetworkInTx": {count: 1, class: adminUserIdOwner, why: "the account's marketing mail"},
	},
	"controller/reengagement_suppress.go": {
		"SuppressNetworksMarketing": {count: 1, class: adminUserIdOwner, why: "the account's marketing mail, suppressed"},
	},
	"db_migrations.go": {
		"<decl>": {count: 5, class: adminUserIdOwner, why: "the column and its indexes"},
	},
	"model/abuse_action_model.go": {
		"AbuseNoticeRecipientsInTx": {count: 1, class: adminUserIdOwner, why: "§21's notices go to the account, and from MG6 to each live Owner and Admin by network_member"},
	},
	"model/abuse_production_model.go": {
		"<decl>":                        {count: 1, class: adminUserIdOwner, why: "a legal production's account record (api-1)"},
		"exportAbuseProductionAccounts": {count: 3, class: adminUserIdOwner, why: "a legal production's account and its sign-ins; a team's members come from network_member"},
	},
	"model/abuse_retention_model.go": {
		"holdDeletionTables": {count: 1, class: adminUserIdOwner, why: "a hold's copy of the deleted network's row"},
	},
	"model/account_api_key_model.go": {
		"Test_GetNetworkByApiKey": {count: 1, class: adminUserIdOwner, why: "a test helper reading the key's network"},
	},
	"model/account_model.go": {
		"FindNetworksByName":              {count: 1, class: adminUserIdOwner, why: "an operator's search for the account"},
		"FindNetworksByUserAuth":          {count: 1, class: adminUserIdNetwork, why: "the network a sign-in owns"},
		"removeNetworkWithAuthority":      {count: 4, class: adminUserIdOwner, why: "the account's deletion"},
		"lockPaymentNetworkForRemoveInTx": {count: 3, class: adminUserIdOwner, why: "the account's deletion"},
	},
	"model/account_removal_target.go": {
		"AccountRemoval.resolveInTx": {count: 2, class: adminUserIdMember, why: "self-deletion finds the caller's personal network, Team deletion requires the confirmed Owner membership and a separate synthetic owner of record"},
	},
	"model/account_owner.go": {
		"networkAdminInTx": {count: 1, class: adminUserIdMember, why: "main's payout wallet disconnect, which the network's own sign-in alone may make: a team member's user never matches the owner of record, so it fails closed for a team; the email change, the person's own account in a team too (QD-1716), asks it and else a live membership (networkAccountHolderInTx)"},
	},
	"model/account_preferences_model.go": {
		"AccountProductUpdatesUnsubscribeForEmailInTx": {count: 1, class: adminUserIdOwner, why: "the account's mail preferences"},
	},
	"model/auth_code_session.go": {
		"authCodeRefusal":      {count: 1, class: adminUserIdMember, why: "the refusal checks the same maker as login, the personal owner or the team's live member"},
		"authCodeLoginSession": {count: 1, class: adminUserIdMember, why: "a code logs in as its maker: a personal network's owner, or in a team the maker's live membership, which the login names, never the owner of record (QD-1716)"},
	},
	"model/auth_model.go": {
		"AuthPasswordSet":  {count: 1, class: adminUserIdNetwork, why: "whether the reset's network, the one the user signs in to (NetworkOfOwnSignInSql), is the user's own: its sessions retired and codes ended where it is, a personal network; in a team its first Owner converted, the person's own account alone, its own codes and credentials, never the team's sessions (QD-1716)"},
		"GetUserAuthsInTx": {count: 1, class: adminUserIdOwner, why: "the account's sign-ins"},
		"getUserAuth":      {count: 1, class: adminUserIdOwner, why: "the account's sign-in"},
	},
	"model/auth_sso_stored.go": {
		"legalHoldUserIdsInTx": {count: 2, class: adminUserIdOwner, why: "whose stored sign-ins a live hold keeps as they are: the held network's account, as in a legal production (exportAbuseProductionAccounts). It grants nothing. A team's owner of record has no sign-in, and its people, an Owner among them, are read from network_member beside it"},
	},

	"model/cloud_invite_model.go": {
		"cloudInviteCallerInTx": {count: 1, class: adminUserIdMember, why: "a VM invite requires the personal owner or a current Team member with OwnDevices. The bound client must belong to that caller and cannot be tagged"},
	},
	"model/config_log_restore.go": {
		"ConfigReseedAdminSidecar": {count: 1, class: adminUserIdMember, why: "a re-seed's admin: a personal network's owner; in a team only an Owner's or Admin's live membership"},
	},
	"model/device_association_model.go": {
		"DeviceConfirmAdopt": {count: 1, class: adminUserIdOwner, why: "the adopting account's sign-in kind"},
	},
	"model/edge_client_model.go": {
		"MintEdgeClient": {count: 1, class: adminUserIdOwner, why: "the platform's urnetwork-edge network that sidecar.yml names: its clients' jwts carry its account, as a prober's do"},
	},
	"model/email_unsubscribe_model.go": {
		"GetNetworkAdminUserIdAndUserAuth": {count: 3, class: adminUserIdOwner, why: "the network account that receives mail and its login address"},
	},
	"model/hosted_proxy_plan.go": {
		"<decl>": {count: 3, class: adminUserIdOwner, why: "when the account got its first address, by its sign-ins, which the free plan's grace for a hosted proxy goes by. It lets nobody act. A team's owner of record has no sign-in, so a team with no plan any more gets no grace by it"},
	},
	"model/lag_guest_model.go": {
		"CreateLagGuestNetwork": {count: 1, class: adminUserIdOwner, why: "a guest network's creation"},
		"removeExpiredLagGuest": {count: 1, class: adminUserIdOwner, why: "a guest network's removal"},
	},
	"model/mail_dns_custom_model.go": {
		"mailDnsAuthorizesChange": {count: 1, class: adminUserIdMember, why: "a personal owner may change mail DNS only outside a Team. A Team requires the caller's matching active membership with both Admin and Policy permissions"},
	},
	"model/mail_dns_store_model.go": {
		"mailDnsAdmin": {count: 1, class: adminUserIdMember, why: "only a personal network's owner may request repair without a live Owner or Admin membership. A converted team excludes its former personal owner"},
	},
	"model/network_client_owner_model.go": {
		"readNetworkEnrollKeyWhere": {count: 1, class: adminUserIdOwner, why: "a team's tagged client is minted on the team's own account, its owner of record (QD-1194), while the mint runs on its sponsor's live membership; the state check takes that credential only as a tagged lineage's client credential"},
	},
	"model/network_grace_reason_model.go": {
		"clientPersonPermits": {count: 1, class: adminUserIdMember, why: "a personal network's one person; a team's caller is read by its live membership's role, never as the owner of record"},
	},
	"model/network_client_remove_signed.go": {
		"lockRemoveClientSignedNetworkInTx": {count: 1, class: adminUserIdMember, why: "a signed client removal's caller: a personal network's owner acts as its Owner, and a team answers no owner, its caller's role read from network_member"},
	},
	"model/network_domain_model.go": {
		"personalNetworkOwnerInTx": {count: 1, class: adminUserIdMember, why: "only a personal network accepts its owner of record. A team answers no owner here, and its domains and mail routes ask its live membership's role beside it"},
	},
	"model/network_grant_target_model.go": {
		"LiveNetworkRefusal": {count: 1, class: adminUserIdNetwork, why: "a rejected user id can suggest the network it owns, never one it joined as a member"},
	},
	"model/network_member_auth_model.go": {
		"GetNetworkSignInsOfUser": {count: 1, class: adminUserIdNetwork, why: "the user's own network beside its memberships; a network converted into a team is among the memberships"},
		"NetworkOfOwnSignInSql":   {count: 1, class: adminUserIdNetwork, why: "the network a sign-in lands in, for the password, code, SSO, wallet and seed phrase sign-ins and the account read: the user's own personal network, else the team it converted in place, by the membership whose member_id is the user's id (owner decision 854), whose credential the state check takes as that membership"},
		"ResolveNetworkSignIn":    {count: 1, class: adminUserIdMember, why: "a personal network's owner, else a team's live membership, a converted network's first Owner's among them"},
	},
	"model/network_member_leave_model.go": {
		"networkMemberLeave.keepInTx": {count: 1, class: adminUserIdOwner, why: "the owner of the new personal network a person left with none is given (QD-1722): the person, never an owner of record"},
	},
	"model/network_membership_list_model.go": {
		"getNetworkSignInsOfUserWithQuery": {count: 1, class: adminUserIdNetwork, why: "the account read's personal networks, those the user owns that are no team; a team, a network converted in place among them, is listed only by the user's live membership, never by its owner of record"},
	},
	"model/network_model.go": {
		"<decl>":                           {count: 1, class: adminUserIdOwner, why: "Network's field"},
		"GetNetwork":                       {count: 2, class: adminUserIdOwner, why: "the network's row"},
		"Testing_CreateGuestNetwork":       {count: 1, class: adminUserIdOwner, why: "a fixture"},
		"Testing_CreateLegacyGuestNetwork": {count: 1, class: adminUserIdOwner, why: "a fixture"},
		"Testing_CreateNetwork":            {count: 1, class: adminUserIdOwner, why: "a fixture"},
		"Testing_CreateNetworkByWallet":    {count: 1, class: adminUserIdOwner, why: "a fixture"},
		"Testing_CreateNetworkSso":         {count: 1, class: adminUserIdOwner, why: "a fixture"},
		"getNetworkAdminUserAuth":          {count: 1, class: adminUserIdOwner, why: "the account's sign-in"},
		"networkCreateAuthJwt":             {count: 1, class: adminUserIdOwner, why: "a personal network's creation"},
		"networkCreateSeedphrase":          {count: 1, class: adminUserIdOwner, why: "a personal network's creation"},
		"networkCreateUserAuth":            {count: 1, class: adminUserIdOwner, why: "a personal network's creation"},
		"networkCreateWalletAuth":          {count: 1, class: adminUserIdOwner, why: "a personal network's creation"},
	},
	"model/network_name_index_backfill.go": {
		"ApplyNetworkNameIndexBackfill": {count: 1, class: adminUserIdOwner, why: "the backfill rechecks the owning account and its sign-in kind before indexing a name"},
		"CensusNetworkNameIndex":        {count: 1, class: adminUserIdOwner, why: "the census classifies names by the owning account's presence and sign-in kind"},
	},
	"model/network_names_model.go": {
		"networkNameActs": {count: 1, class: adminUserIdMember, why: "who acts for the network in what concerns its name: a personal network's owner; in a team a live member whose role holds the Admin permission, read from network_member (memberRenamesNetwork). A client's credential is refused before the read, so a tagged lineage's, which names a team's owner of record, acts for nobody"},
	},
	"model/network_plan_end_notice.go": {
		"returnedMailAddressesInTx":   {count: 1, class: adminUserIdNetwork, why: "the networks that the person of a mail address owns, at which our servers noted that the address sent mail back; the team that theirs converted into, which keeps that note, is read beside them (NetworkOfOwnSignInSql)"},
		"GetNetworkIdOfSignInAddress": {count: 1, class: adminUserIdNetwork, why: "the reader's own network, for the language of a mail to them alone. It reads none for a person whose network converted into a team, and the mail then goes by the network it is about"},
	},
	"model/network_rename_model.go": {
		"networkRenamer.rename": {count: 1, class: adminUserIdMember, why: "a personal network's owner renames it; in a team, whose owner of record no member's user is, a live member whose role holds the Admin permission does, read from network_member"},
	},
	"model/network_sign_out_model.go": {
		"planNetworkSignOutInTx": {count: 3, class: adminUserIdOwner, why: "the account's sign-out of every session"},
	},
	"model/network_team_model.go": {
		"networkTeams.convert":           {count: 1, class: adminUserIdOwner, why: "the conversion's read of the personal network's owner under its lock (D-TEAM-2; owner decision 854); a network with a team row is refused before the owner is compared"},
		"convertNetworkToTeamWritesInTx": {count: 1, class: adminUserIdOwner, why: "both conversions' one move of admin_user_id, from the person or agent it still names to the team's synthetic owner of record (D-TEAM-2; owner decision 854)"},
		"networkTeams.createBeside":      {count: 1, class: adminUserIdOwner, why: "a fixture's team beside a personal network, made with its synthetic owner of record (D-TEAM-2)"},
	},
	"model/network_user_model.go": {
		"FindNetworkIdByWalletAddress": {count: 1, class: adminUserIdNetwork, why: "the network a wallet sign-in owns; no route reads it, and it finds no network converted into a team, which its first Owner no longer owns"},
	},
	"model/network_verified_model.go": {
		"networkVerifiedSql": {count: 1, class: adminUserIdMember, why: "a personal network's owner's verified sign-in verifies it (QD-350); a team's owner of record has none, so a team verifies by payment or a live Owner's verified sign-in read from network_member (§21.7), member-aware"},
	},
	"model/network_wallet_mapping_consent.go": {
		"checkNetworkWalletMappingOwner": {count: 1, class: adminUserIdOwner, why: "the account's wallet consent"},
	},
	"model/onboarding_campaign_model.go": {
		"NetworkEnrollmentFacts": {count: 1, class: adminUserIdOwner, why: "the account's onboarding"},
	},
	"model/paid_guest_model.go": {
		"paidGuestNetworkIdsInTx": {count: 2, class: adminUserIdMember, why: "whether anyone can sign in to a paid network again: a personal network's owner; in a team its live Owners by network_member, never its owner of record, which never signs in"},
	},
	"model/pro_tier_model.go": {
		"ReadComputeNetworkBilling": {count: 1, class: adminUserIdOwner, why: "the payer of the compute of a personal network whose log is its own devices'; a team's synthetic owner of record is never a payer"},
	},
	"model/prober_identity_model.go": {
		"createProberNetwork":   {count: 1, class: adminUserIdOwner, why: "an internal prober network"},
		"getNetworkAdminUserId": {count: 2, class: adminUserIdOwner, why: "an internal prober network"},
	},
	"model/prober_shard_model.go": {
		"BeginProberShard": {count: 1, class: adminUserIdOwner, why: "an internal prober network"},
		"reapProberShard":  {count: 1, class: adminUserIdOwner, why: "an internal prober network"},
	},
	"model/product_updates_email.go": {
		"GetAdminNetworkId":                    {count: 1, class: adminUserIdOwner, why: "the account whose confirmed product updates address the sync uses"},
		"ProductUpdatesEmailAddressSuppressed": {count: 1, class: adminUserIdOwner, why: "the account's marketing suppression applies to its login address"},
	},
	"model/product_updates_model.go": {
		"<decl>":                                  {count: 1, class: adminUserIdOwner, why: "the account's marketing mail"},
		"GetNetworkAdminUserIdInTx":               {count: 2, class: adminUserIdOwner, why: "the account's marketing mail"},
		"GetProductUpdateUserEmailsForUser":       {count: 1, class: adminUserIdOwner, why: "the account's marketing mail"},
		"GetProductUpdatesInitialSyncUser":        {count: 1, class: adminUserIdOwner, why: "the owning account's mail preferences and onboarding determine eligibility"},
		"ListMarketingSuppressedNetworkAdmins":    {count: 2, class: adminUserIdOwner, why: "the account's marketing mail"},
		"ListNoMarketingCountryNetworkAdmins":     {count: 2, class: adminUserIdOwner, why: "the account's marketing mail"},
		"ListProductUpdatesInitialSyncUserIds":    {count: 6, class: adminUserIdOwner, why: "the first sync enumerates eligible accounts and their login addresses"},
		"SetProductUpdatesInitialSyncMarkersInTx": {count: 2, class: adminUserIdOwner, why: "the sync marks only networks and addresses still owned by the same account"},
	},
	"model/product_updates_unsubscribe.go": {
		"ListProductUpdatesOnNetworksForEmail": {count: 1, class: adminUserIdOwner, why: "the account's marketing mail, by the address it signs in with"},
	},
	"model/reengagement_model.go": {
		"<decl>":                        {count: 1, class: adminUserIdOwner, why: "the account's reengagement mail"},
		"SuppressNetworksMarketingInTx": {count: 3, class: adminUserIdOwner, why: "the account's reengagement mail, suppressed"},
	},
	"model/reengagement_outbound_model.go": {
		"ListOutboundCandidates": {count: 1, class: adminUserIdOwner, why: "the account's outbound campaign mail: the address the stream may mail"},
		"ListOutboundDue":        {count: 1, class: adminUserIdOwner, why: "the account's outbound campaign mail: its address's mail provider, for the day's Gmail limit"},
		"NetworkHasTeam":         {count: 1, class: adminUserIdOwner, why: "the account's outbound campaign mail: whether the person it mails holds a team membership; a team's owner of record holds none, and the team's own row answers for it"},
	},
	"model/security_notice_model.go": {
		"<decl>":                    {count: 3, class: adminUserIdOwner, why: "security notices go to the account's sign-ins"},
		"securityNoticeNetworkInTx": {count: 1, class: adminUserIdNetwork, why: "the network a user's own account change is told under, the one it signs in to (NetworkOfOwnSignInSql), and whether the user administers it: where it does not, a team its first Owner converted, the notice goes to the person's own addresses, never the team's admins (QD-1716)"},
	},
	"model/sn_fleet_auto.go": {
		"SetSnFleetAutoAuthorization": {count: 1, class: adminUserIdOwner, why: "the account's fleet authorization"},
	},
	"model/stripe_invoice_payment_failure_model.go": {
		"GetAccountEmailInTx": {count: 2, class: adminUserIdOwner, why: "the account's billing mail"},
	},
	"model/oauth_application_model.go": {
		"OauthApproverStandsInTx": {count: 1, class: adminUserIdMember, why: "who may have an application act for the network: a team's live membership with the permission, asked first, else the personal network's owner"},
	},
	"model/team_x402_model.go": {
		"CheckTeamX402Purchase":   {count: 1, class: adminUserIdOwner, why: "an agent's network, no team yet, asked before its payment what teamX402RequireTeamInTx asks after it: a team answers before this read, by its own subscription"},
		"teamX402RequireTeamInTx": {count: 1, class: adminUserIdOwner, why: "an agent's network, no team yet, read under its lock before its conversion, whose first Owner the account becomes"},
	},
	"model/tls_charge_grant_model.go": {
		"HoldTlsChargePayerInTx": {count: 1, class: adminUserIdMember, why: "who pays a visitor's charge: a team's live membership, asked first, else the personal network's owner"},
	},
	"model/test_balance_drain_model.go": {
		"<decl>": {count: 2, class: adminUserIdOwner, why: "the account's balance"},
	},
	"model/transfer_balance_code_move_model.go": {
		"<decl>":                         {count: 1, class: adminUserIdOwner, why: "the account's balance move"},
		"readRedeemedBalanceMoveNetwork": {count: 3, class: adminUserIdOwner, why: "the account's balance move"},
	},
	"model/unreachable_guest_model.go": {
		"<decl>":                   {count: 1, class: adminUserIdNetwork, why: "whether the guest owns another network, one of the reasons its account can still be reached"},
		"LockUnreachableGuestInTx": {count: 2, class: adminUserIdOwner, why: "whether the account is a guest that nobody can reach, so its purchase may move; a team's owner of record is no guest, so a team fails closed"},
	},
	"model/x402_agent_network_model.go": {
		"CreateX402AgentNetwork": {count: 1, class: adminUserIdOwner, why: "a personal network's creation"},
	},
	"session/by_jwt.go": {
		"LoadByJwtFromClientId":   {count: 1, class: adminUserIdMember, why: "a client's owner credential: refused for a team's client"},
		"getNetworkIdForUser":     {count: 1, class: adminUserIdNetwork, why: "a legacy credential's repair; never a member credential; a network converted into a team is no longer its first Owner's own, so its credentials with no network_id stay refused"},
		"validateByJwtStateQuery": {count: 4, class: adminUserIdMember, why: "an owner's credential, which in a team the owner of record's change time refuses but for a client credential of a tagged lineage (QD-1194); a member credential takes validateMemberByJwtStateQuery, and one minted before its network converted into a team, whose user is no longer the network's admin, is read in the same query as its first Owner's membership and adopted as it (convertedOwnerMemberSql), never as the owner"},
	},
	"session/revocation_record.go": {
		"RotateCredentialRecordsInTx": {count: 1, class: adminUserIdOwner, why: "the owner's records; member credentials stay on the query"},
		"queryRevocationRecordFacts":  {count: 1, class: adminUserIdMember, why: "an owner's record covers only a tagged client on a team (QD-1194). Member credentials, including the converted network's first Owner, use the membership query"},
	},
	"session/session_mint.go": {
		"MintHostedSession": {count: 1, class: adminUserIdOwner, why: "main's hosted proxy lineage follows the account's credential cutoff past a password reset (main's owner decision 4); a timestamp, never an identity"},
	},
	"session/session_operation.go": {
		"EnforceSessionOperation": {count: 1, class: adminUserIdMember, why: "an owner's operation: a member actor is cancelled, failing closed"},
	},
	"sidecart3/recovery_snapshot.go": {
		"AddRecoveryIdentities": {count: 1, class: adminUserIdOwner, why: "T3's snapshot of the account's row and sign-ins, which §19.10's restore brings back"},
	},
}

var adminUserIdPattern = regexp.MustCompile(`admin_user_id|AdminUserId`)

// The reads in the module's non-test Go source, by file and function.
func scanAdminUserIdReads(t *testing.T, root string) map[string]map[string]int {
	t.Helper()
	reads := map[string]map[string]int{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			name := entry.Name()
			if path != root && (name == "vendor" || name == "testdata" || strings.HasPrefix(name, ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !adminUserIdPattern.Match(src) {
			return nil
		}
		fileSet := token.NewFileSet()
		file, err := parser.ParseFile(fileSet, path, src, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		for i, line := range strings.Split(string(src), "\n") {
			if !adminUserIdPattern.MatchString(line) || strings.HasPrefix(strings.TrimSpace(line), "//") {
				continue
			}
			lineNumber := i + 1
			holder := "<file>"
			for _, decl := range file.Decls {
				if lineNumber < fileSet.Position(decl.Pos()).Line || fileSet.Position(decl.End()).Line < lineNumber {
					continue
				}
				switch d := decl.(type) {
				case *ast.FuncDecl:
					holder = d.Name.Name
					if d.Recv != nil && 0 < len(d.Recv.List) {
						receiver := d.Recv.List[0].Type
						if star, ok := receiver.(*ast.StarExpr); ok {
							receiver = star.X
						}
						if ident, ok := receiver.(*ast.Ident); ok {
							holder = ident.Name + "." + holder
						}
					}
				case *ast.GenDecl:
					holder = "<decl>"
				}
			}
			if reads[rel] == nil {
				reads[rel] = map[string]int{}
			}
			reads[rel][holder] += 1
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return reads
}

// Every read of admin_user_id is classified, with its count, and every
// classified read still exists.
func TestAdminUserIdReadsClassified(t *testing.T) {
	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	reads := scanAdminUserIdReads(t, root)
	files := []string{}
	for file := range reads {
		files = append(files, file)
	}
	sort.Strings(files)
	total := 0
	for _, file := range files {
		for holder, count := range reads[file] {
			total += count
			classified, ok := adminUserIdReads[file][holder]
			if !ok {
				t.Errorf("%s %s reads admin_user_id %d times, unclassified: say whether it is the owner of record, the user's own network or who acts in the network, and make a member read member-aware or fail closed for a team", file, holder, count)
				continue
			}
			if classified.count != count {
				t.Errorf("%s %s reads admin_user_id %d times, classified for %d: classify the new read", file, holder, count, classified.count)
			}
			switch classified.class {
			case adminUserIdOwner, adminUserIdNetwork, adminUserIdMember:
			default:
				t.Errorf("%s %s has no class", file, holder)
			}
			if classified.why == "" {
				t.Errorf("%s %s says nothing of why", file, holder)
			}
		}
	}
	for file, holders := range adminUserIdReads {
		for holder := range holders {
			if reads[file][holder] == 0 {
				t.Errorf("%s %s is classified and reads admin_user_id no more: take it out", file, holder)
			}
		}
	}
	if total == 0 {
		t.Fatal("the scan found no read, so it read no source")
	}
}
