package server

import "testing"

// The catalog monitor follows each of these DDL texts to its version. Each is
// registered exactly once, so the first match is the only one, and its version
// names that migration.
func TestSchemaMigrationVersionsNameTheirMigrations(t *testing.T) {
	for _, test := range []struct {
		name    string
		sql     string
		version func() int
	}{
		{"SN chain census", snChainSchemaSql, SnChainSchemaMigrationVersion},
		{"SN top board", snTopSchemaSql, SnTopSchemaMigrationVersion},
		{"SN top replica provenance", snTopReplicaSchemaSql, SnTopReplicaSchemaMigrationVersion},
		{"verify cohort census", verifyCohortCensusSchemaSql, VerifyCohortCensusSchemaMigrationVersion},
		{"verify cohort rolling census", verifyCohortRollingSchemaSql, VerifyCohortRollingSchemaMigrationVersion},
		{"subscription store country", subscriptionRenewalCountrySchemaSql, SubscriptionRenewalCountrySchemaMigrationVersion},
		{"extender activation run", extenderActivationRunSchemaSql, ExtenderActivationRunSchemaMigrationVersion},
		{"extender measurement api probes", networkExtenderMeasurementProbeSchemaSql, NetworkExtenderMeasurementProbeSchemaMigrationVersion},
		{"onboarding platform distribution", networkOnboardingDistributionSql, NetworkOnboardingDistributionMigrationVersion},
		{"per-cycle Pro grants", ProGrantCycleSql, ProGrantCycleVersion},
		{"ping target evidence refusals", networkPingTargetEvidenceSchemaSql, NetworkPingTargetEvidenceSchemaMigrationVersion},
		{"extender address ports", networkExtenderAddressPortsSchemaSql, NetworkExtenderAddressPortsSchemaMigrationVersion},
		{"URL failed later legs and post-quantum outcome", ProviderEgressFp2EvidenceSql, ProviderEgressFp2EvidenceMigrationVersion},
		{"gift orders and Pro gift codes", GiftSchemaSql, GiftSchemaVersion},
		{"gift code voids and order refunds", GiftRefundSchemaSql, GiftRefundSchemaVersion},
		{"gift orders paid with Gamma", GiftGammaSchemaSql, GiftGammaSchemaVersion},
		{name: "provider session legacy drop guard", sql: providerWorkSessionEventLegacyDropGuardSql, version: ProviderWorkSessionEventLegacyDropGuardMigrationVersion},
		{name: "provider session provider append", sql: providerWorkSessionProviderAppendSql, version: ProviderWorkSessionProviderAppendMigrationVersion},
		{name: "provider session head retention guard", sql: providerWorkSessionHeadRetentionGuardSql, version: ProviderWorkSessionHeadRetentionGuardMigrationVersion},
		{name: "client key history seven-day floor", sql: clientKeyHistoryRetentionSevenDayFloorSql, version: ClientKeyHistoryRetentionSevenDayFloorMigrationVersion},
		{name: "exact-job second recovery", sql: CompetitionSecondRecoveryMigrationSql(), version: CompetitionSecondRecoveryMigrationVersion},
		{name: "lingering origins' side table", sql: contractOriginLingerSchemaSql, version: ContractOriginLingerMigrationVersion},
		{name: "record of deleted accounts", sql: deletedNetworkSchemaSql, version: DeletedNetworkSchemaMigrationVersion},
		{name: "App Store subscriptions moved from deleted accounts", sql: appleSubscriptionMoveSchemaSql, version: AppleSubscriptionMoveSchemaMigrationVersion},
		{name: "accounts deleted before their record, backfilled", sql: DeletedNetworkBackfillSql, version: DeletedNetworkBackfillMigrationVersion},
		{name: "price tier evidence on the purchase intents", sql: priceTierEvidenceSchemaSql, version: PriceTierEvidenceSchemaMigrationVersion},
		{name: "referral terms", sql: networkReferralTermsSchemaSql, version: NetworkReferralTermsSchemaMigrationVersion},
		{name: "residential lock egress class columns", sql: proxyResidentialLockEgressClassColumnsSql, version: func() int { return ProxyResidentialLockMigrationVersion().EgressClassColumns }},
		{name: "residential lock unique-exit class column", sql: proxyResidentialLockUniqueExitClassColumnSql, version: func() int { return ProxyResidentialLockMigrationVersion().UniqueExitClassColumn }},
		{name: "where a sign-up came from", sql: networkAcquisitionSchemaSql, version: NetworkAcquisitionMigrationVersion},
		{name: "wireguard peers with a shared secret", sql: proxyClientWgPeerSchemaSql, version: ProxyClientWgPeerMigrationVersion},
		{name: "the email answer a feedback carries", sql: accountFeedbackEmailReasonSchemaSql, version: AccountFeedbackEmailReasonSchemaVersion},
		{name: "Pro (Founder) table", sql: networkFounderSchemaSql, version: NetworkFounderSchemaMigrationVersion},
		{name: "Pro (Founder) cutoff", sql: NetworkFounderCutoffSql, version: NetworkFounderCutoffMigrationVersion},
		{name: "escrow revision trigger bounded by its contracts", sql: netEscrowContractsBoundedRevisionSql, version: NetEscrowContractsBoundedRevisionMigrationVersion},
		{name: "product updates email", sql: productUpdatesEmailSchemaSql, version: ProductUpdatesEmailSchemaMigrationVersion},
		{name: "Embed monthly data grant", sql: networkEmbedGrantSchemaSql, version: NetworkEmbedGrantSchemaMigrationVersion},
		{name: "carrier facts on provider egress locations", sql: providerCarrierEgressColumnsSql, version: func() int { return ProviderCarrierMigrationVersion().EgressColumns }},
		{name: "self-serve Embed requests and terms acceptances", sql: embedRequestSchemaSql, version: EmbedRequestSchemaMigrationVersion},
		{name: "self-serve Embed request history", sql: embedRequestHistorySchemaSql, version: EmbedRequestHistorySchemaMigrationVersion},
		{name: "network bans", sql: networkBanSchemaSql, version: NetworkBanSchemaMigrationVersion},
		{name: "network ban warnings", sql: networkBanWarningSchemaSql, version: NetworkBanWarningSchemaMigrationVersion},
		{name: "the daily grant's progress", sql: transferBalanceGrantProgressSchemaSql, version: TransferBalanceGrantProgressSchemaMigrationVersion},
		{name: "agent accounts", sql: agentAccountsSchemaSql, version: AgentAccountsMigrationVersion},
		{name: "one-click unsubscribe", sql: emailUnsubscribeSchemaSql, version: EmailUnsubscribeSchemaMigrationVersion},
		{name: "the fronts' post-quantum server keys", sql: platformAuthServerKeySchemaSql, version: PlatformAuthServerKeySchemaMigrationVersion},
		{name: "confidential oauth clients' secret hash", sql: oauthClientSecretSchemaSql, version: OauthClientSecretSchemaMigrationVersion},
		{name: "the weekly pay-in sweep", sql: payinSweepSchemaSql, version: PayinSweepSchemaMigrationVersion},
		{name: "monitor write heartbeat", sql: monitorHeartbeatSchemaSql, version: MonitorHeartbeatSchemaMigrationVersion},
		{name: "durable idempotency records", sql: httpIdempotencySchemaSql, version: HttpIdempotencySchemaMigrationVersion},
		{name: "one open purchase per account and item", sql: purchaseReuseSchemaSql, version: PurchaseReuseSchemaMigrationVersion},
		{name: "crypto payments unlinked with a refund hash", sql: cryptoPaymentRefundSchemaSql, version: CryptoPaymentRefundSchemaMigrationVersion},
		{name: "SSO sign-ins keyed by the provider's subject", sql: ssoProviderSubSchemaSql, version: SsoProviderSubSchemaMigrationVersion},
		{name: "the OpenVPN profiles of hosted proxies", sql: proxyClientOpenVpnProfileSchemaSql, version: ProxyClientOpenVpnProfileMigrationVersion},
		{name: "the provider list's hourly transfer rollup", sql: providerTransferRollupSchemaSql, version: ProviderTransferRollupSchemaMigrationVersion},
		{name: "the provider list's day rows packed to 90%", sql: providerTransferDayFillfactorSql, version: ProviderTransferDayFillfactorMigrationVersion},
		{name: "network_client's pages kept a tenth free, its vacuum at a pace of its own", sql: networkClientStorageSql, version: NetworkClientStorageMigrationVersion},
		{name: "the unused provider exit day record dropped", sql: providerEgressExitDayDropSql, version: ProviderEgressExitDayDropMigrationVersion},
		{name: "Top 200 members without a prefix hash", sql: snFleetAutoPrefixSql, version: SnFleetAutoPrefixMigrationVersion},
		{name: "the payout holds' extender ids", sql: stPayoutHoldExtenderSchemaSql, version: StPayoutHoldExtenderSchemaMigrationVersion},
		{name: "an authorization code's refresh family", sql: oauthCodeRefreshFamilySchemaSql, version: OauthCodeRefreshFamilySchemaMigrationVersion},
		{name: "the address a password reset code was sent to", sql: userAuthResetAddressSchemaSql, version: UserAuthResetAddressSchemaMigrationVersion},
		{name: "the OpenVPN profiles a proxy's revoke revoked", sql: proxyClientOpenVpnProfileRevokeSchemaSql, version: ProxyClientOpenVpnProfileRevokeMigrationVersion},
		{name: "the side tables of a HOT contract close", sql: contractHotCloseSchemaSql, version: ContractHotCloseMigrationVersion},
		{name: "a Gamma purchase that waits for another one", sql: gammaSecondPurchaseSchemaSql, version: GammaSecondPurchaseSchemaMigrationVersion},
		{name: "Google Play purchases moved from accounts that are gone", sql: playPurchaseMoveSchemaSql, version: PlayPurchaseMoveSchemaMigrationVersion},
		{name: "merged location ids", sql: locationMergeSchemaSql, version: LocationMergeSchemaMigrationVersion},
		{name: "the day a guest account was last used", sql: guestUseDaySchemaSql, version: GuestUseDaySchemaMigrationVersion},
		{name: "provider session journal opt-in", sql: providerWorkSessionMutationOptInSql, version: ProviderWorkSessionMutationOptInMigrationVersion},
		{name: "the last destination catalog that loaded", sql: providerEgressCatalogSchemaSql, version: ProviderEgressCatalogSchemaMigrationVersion},
		{name: "what the sign-in tokens were used for", sql: signInTokenUseSchemaSql, version: SignInTokenUseSchemaMigrationVersion},
		{name: "agent spending", sql: agentSpendSchemaSql, version: AgentSpendMigrationVersion},
	} {
		registered := 0
		for _, migration := range migrations {
			if sqlMigration, ok := migration.(*SqlMigration); ok && sqlMigration.sql == test.sql {
				registered++
			}
		}
		version := test.version()
		if registered != 1 || version < 1 || len(migrations) < version {
			t.Fatalf("%s DDL is registered %d times, at version %d", test.name, registered, version)
		}
		if sqlMigration, ok := migrations[version-1].(*SqlMigration); !ok || sqlMigration.sql != test.sql {
			t.Fatalf("%s version %d does not name its migration", test.name, version)
		}
	}
}
