package releasegates

import (
	"testing"

	"github.com/urnetwork/sidecar/sidecartest/switches"
)

// Everything the server starts with turned off, and why each is no finished thing that waits unseen: what belongs to
// Sidecar is on, for everybody, from the first release, or a line of sidecar.yml opens it (gates.go). A line leaves this
// list in the change that turns its setting on or takes it out, and a new line needs its reason.
var closedInTheServer = map[string]string{
	// Sidecar's
	"connect ExchangeSidecarPushSettings.EnableSidecarPush": "sidecar.yml's gate push opens it",
	"connect ExchangeSettings.EnableAclGate":                "nothing reads through it: the gate acl_contract_gate has a subscriber of its own",
	"controller ComputeAppleStoreSettings.SandboxCredit":    "a test purchase moves no money",
	"controller ComputePlayStoreSettings.TestCredit":        "a test purchase moves no money",
	"controller TeamStoreSettings.TestCredit":               "a test purchase moves no money",
	"model ConfigLogSettings.QueueTicksAtIssuer":            "the taskworker sets it for itself",
	"model NetworkLogLocalSettings.MoveHome":                "the change that brings a network's log and files home turns it on",
	"model TlsPublishedNamesSettings.IncludeProgramShares":  "the scan for abuse sets it for itself",
	"model communityStorageLimited":                         "a test's: free networks keep their own storage",
	"model mailDnsProviderSettings.Template":                "a fact about one DNS provider",
	"model mailDnsProviderSettings.W11":                     "a fact about one DNS provider",
	"monitor SidecarStorageSettings.FileClusters":           "monitor.yml sets it",
	"monitor SidecarStorageSettings.SidecarDump":            "monitor.yml sets it",
	". FileClusterSettings.NoChecks":                        "false is on: every service but the monitor checks",
	". PlatformClientSourceSettings.SlotRequired":           "every host's warp naming its slot; until then a missing one is slot 0, and the log says so",

	// the network's own, older than Sidecar and no part of its release
	". ContractLegacyCompactionSettings.DryRun":                               "false is on",
	". ContractLegacyExportSettings.CancelRoutine":                            "an operator's step",
	". ContractLegacyExportSettings.DropWithinHorizon":                        "an operator's step",
	". ContractLegacyExportSettings.DryRun":                                   "false is on",
	". DbMigrationVerbose":                                                    "for a person who looks",
	". TransportTlsSettings.EnableSelfSign":                                   "a test's",
	"connect AllowOnlyIpv4":                                                   "false is on",
	"connect ConnectionAnnounceSettings.EnableDrainExcuse":                    "the exchange's own setting, which is on, sets it",
	"connect ConnectionAnnounceSettings.EnableNetworkPeers":                   "the exchange's own setting, which is on, sets it",
	"connect ExchangeLocalTransportSettings.EnableLocalForward":               "the connect service turns it on",
	"connect ExchangeLocalTransportSettings.EnableLocalTransport":             "the connect service turns it on",
	"connect ExchangeMoverSettings.EnableArrivalMoves":                        "the network's operator",
	"connect ExchangeSettings.ContractHoleCompatibilityFallback":              "nothing reads it",
	"connect ExchangeStuckProviderRecycleSettings.EnableStuckProviderRecycle": "the connect service turns it on",
	"connect ProviderIntentCheckSettings.EnableNetworkPeers":                  "the exchange's own setting, which is on, sets it",
	"controller StuckProviderSignalSettings.EnableStuckProviderSignal":        "the api service turns it on",
	"controller Settings.Enabled":                                             "its own file sets it",
	"evidencemove Settings.DryRun":                                            "false is on",
	"geo/solve Settings.Huber":                                                "a choice of method",
	"mcp fetchUsePlainHttpProxy":                                              "a test's",
	"model ContractLegacySettlementSettings.ChargeLiveGrants":                 "the network's operator",
	"model EgressIndexSettings.NativeReaderEnabled":                           "the network's operator",
	"model EgressIndexSettings.RankMeasuredFirst":                             "the network's operator",
	"model EgressIndexSettings.TypedScorePages":                               "the network's operator",
	"model ProviderEgressSiteSettings.CountrySitesMayGraduate":                "the network's operator",
	"model VerifySettings.HopLatencyFromAttributedAttempt":                    "the network's operator",
	"model VerifySettings.SoftLimitsEnabled":                                  "each validator sets its own",
	"model networkDegradationSettings.Enabled":                                "its own file sets it",
	"monitor AppleReportingSettings.Enabled":                                  "monitor.yml sets it",
	"monitor DNSAliasSettings.Enabled":                                        "monitor.yml sets it",
	"monitor GooglePlayReportingSettings.Enabled":                             "monitor.yml sets it",
	"monitor LbAltStatusSettings.Enabled":                                     "monitor.yml sets it",
	"monitor PublicUdpSettings.Enabled":                                       "monitor.yml sets it",
	"monitor SubnetReplaySettings.invalid":                                    "what a file that does not read sets",
	"nginx TlsSettings.ApiTakesTls12":                                         "false is on: older clients alone",
	"oauth cimdAllowPrivateTargets":                                           "a test's",
	"proxy ProxyDeviceManagerSettings.HoldWindowIdentityRestore":              "a replacement sets it while the old one drains",
	"proxy ProxyDeviceSettings.DisableStrictWindowHandover":                   "false is on",
	"proxy ProxyDeviceSettings.DisableWindowIdentityPersistence":              "false is on",
	"reengagement OutboundCampaignSettings.LegacyReaders":                     "whoever sends the mails",
	"reengagement OutboundCampaignSettings.WaiveCooldown":                     "whoever sends the mails",
	"sidecarctl certsRenewSettings.dryRun":                                    "false is on",
	"sidecarctl certsSwapSettings.noReload":                                   "false is on",
	"task TaskWorkerSettings.ClaimRegisteredTargetsOnly":                      "a worker of its own sets it",
	"task TaskWorkerSettings.FairClaimFunctions":                              "the taskworker turns it on",
	"taskworker/work exportStatsDisabled":                                     "false is on",
}

func TestEverythingClosedInTheServerHasItsReason(t *testing.T) {
	// the made-up networks of the tests, the simulators and what one computer runs alone
	found, err := switches.Closed("..", "sidecart3", "local", "connect/perfvar", "connect/sim-latency", "competitionagent")
	if err != nil {
		t.Fatal(err)
	}
	if len(found) == 0 {
		t.Fatal("no source was read")
	}
	unlisted, stale := switches.Compare(found, closedInTheServer)
	for _, name := range unlisted {
		t.Errorf("%s starts turned off: turn it on, or say here what it waits for", name)
	}
	for _, name := range stale {
		t.Errorf("%s is on or gone: take its line out here", name)
	}
}
