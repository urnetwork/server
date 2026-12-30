package model

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/sdk/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The class an ARIN lookup gives an egress address: only the clean label
// (a verified subscriber without risk) is residential. A lookup of a legacy
// or overridden record, or none, is unclassified, never residential.
func TestProviderEgressClassForArinInfo(t *testing.T) {
	policyTwo := func(state string, risk bool) *server.ArinInfo {
		return &server.ArinInfo{
			ClassifierVersion:    1,
			QualityPolicyVersion: 2,
			QualityState:         state,
			NonQuality:           state != "subscriber",
			Risk:                 risk,
			DatabaseBuildEpoch:   1_764_000_000,
		}
	}
	connect.AssertEqual(t, ProviderEgressClassForArinInfo(nil), ProviderEgressClassUnclassified)
	connect.AssertEqual(t, ProviderEgressClassForArinInfo(policyTwo("subscriber", false)), ProviderEgressClassResidential)
	// a subscriber address with a proxy, VPN, Tor or geographic risk
	connect.AssertEqual(t, ProviderEgressClassForArinInfo(policyTwo("subscriber", true)), ProviderEgressClassRisk)
	connect.AssertEqual(t, ProviderEgressClassForArinInfo(policyTwo("excluded", false)), ProviderEgressClassExcluded)
	connect.AssertEqual(t, ProviderEgressClassForArinInfo(policyTwo("unknown", false)), ProviderEgressClassUnknown)
	connect.AssertEqual(t, ProviderEgressClassForArinInfo(policyTwo("unknown", true)), ProviderEgressClassRisk)
	connect.AssertEqual(t, ProviderEgressClassForArinInfo(policyTwo("ambiguous", false)), ProviderEgressClassAmbiguous)
	// a manual override answers without a database: no evidence
	connect.AssertEqual(t, ProviderEgressClassForArinInfo(&server.ArinInfo{OrgCountryCodes: []string{"us"}}), ProviderEgressClassUnclassified)
	// a legacy policy-zero record
	legacy := policyTwo("subscriber", false)
	legacy.QualityPolicyVersion = 0
	legacy.QualityState = ""
	connect.AssertEqual(t, ProviderEgressClassForArinInfo(legacy), ProviderEgressClassUnclassified)
}

func TestValidateExitClassRefusesWhatItCannotEnforce(t *testing.T) {
	connect.AssertEqual(t, ValidateExitClass(""), nil)
	connect.AssertEqual(t, ValidateExitClass(ExitClassResidential), nil)
	for _, exitClass := range []string{"Residential", "datacenter", "mobile", " residential"} {
		connect.AssertEqual(t, ValidateExitClass(exitClass) != nil, true)
	}
}

// A residential-locked find-providers2 request leaves every candidate the
// lock does not admit out of every draw, read once: refused, and read so the
// request does not read it again. A request without a class reads nothing.
func TestFindProviders2ExitClassDropsWhatTheLockRefuses(t *testing.T) {
	a, b, c := server.NewId(), server.NewId(), server.NewId()
	reads := 0
	defer Testing_SetResidentialExitRead(func(ctx context.Context, clientIds []server.Id, now time.Time) (map[server.Id]bool, error) {
		reads += 1
		return map[server.Id]bool{b: true}, nil
	})()

	refused, read := map[server.Id]bool{}, map[server.Id]bool{}
	kept, err := dropFindProviders2ExitClassRefusals(context.Background(), "", []server.Id{a, b, c}, refused, read, time.Now())
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, kept, []server.Id{a, b, c})
	connect.AssertEqual(t, reads, 0)

	kept, err = dropFindProviders2ExitClassRefusals(context.Background(), ExitClassResidential, []server.Id{a, b, c}, refused, read, time.Now())
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, kept, []server.Id{b})
	connect.AssertEqual(t, refused, map[server.Id]bool{a: true, c: true})
	connect.AssertEqual(t, read, map[server.Id]bool{a: true, c: true})
	connect.AssertEqual(t, reads, 1)

	// a failed read admits nothing: the request fails rather than widen
	defer Testing_SetResidentialExitRead(func(ctx context.Context, clientIds []server.Id, now time.Time) (map[server.Id]bool, error) {
		return nil, errors.New("read failed")
	})()
	_, err = dropFindProviders2ExitClassRefusals(context.Background(), ExitClassResidential, []server.Id{a}, map[server.Id]bool{}, nil, time.Now())
	connect.AssertEqual(t, err != nil, true)
}

// Over http, exit_class is a UR Pro feature: a caller without a network, or
// whose network is not on UR Pro, is refused in auth-client's shape
// (upgrade_required, with a message), and a Pro network's caller is admitted.
// A request without the field, or with a value the server cannot enforce, is
// left to FindProviders2: the value is checked before the plan.
func TestFindProviders2ExitClassRefusalNeedsAProNetwork(t *testing.T) {
	proNetworkId := server.NewId()
	defer Testing_SetFindProviders2ExitClassPro(func(ctx context.Context, networkId server.Id) bool {
		return networkId == proNetworkId
	})()
	agentNetworkId := server.NewId()
	defer Testing_SetIsAgentSession(func(clientSession *session.ClientSession) bool {
		return clientSession.ByJwt.NetworkId == agentNetworkId
	})()
	caller := func(networkId server.Id) *session.ClientSession {
		return &session.ClientSession{
			Ctx:   context.Background(),
			ByJwt: session.NewByJwt(networkId, server.NewId(), "network", false, false),
		}
	}

	// an agent is told that a person can add a plan, and is offered none
	agentRefusal := FindProviders2ExitClassRefusal(caller(agentNetworkId), ExitClassResidential)
	connect.AssertEqual(t, agentRefusal.UpgradeRequired, true)
	connect.AssertEqual(t, agentRefusal.Message, "The network's plan doesn't include residential-only exits (exit_class). A person can add a plan at https://ur.io.")

	for _, clientSession := range []*session.ClientSession{nil, {Ctx: context.Background()}, caller(server.NewId())} {
		refusal := FindProviders2ExitClassRefusal(clientSession, ExitClassResidential)
		if refusal == nil {
			t.Fatalf("a caller without a Pro network was admitted")
		}
		connect.AssertEqual(t, refusal.UpgradeRequired, true)
		connect.AssertEqual(t, refusal.Message, "Residential-only exits are a UR Pro feature. Upgrade to UR Pro to use exit_class.")
	}
	connect.AssertEqual(t, FindProviders2ExitClassRefusal(caller(proNetworkId), ExitClassResidential) == nil, true)
	connect.AssertEqual(t, FindProviders2ExitClassRefusal(nil, "") == nil, true)
	connect.AssertEqual(t, FindProviders2ExitClassRefusal(nil, "datacenter") == nil, true)
}

// An exit_class the server cannot enforce is refused before any read, with
// the "<status> message" error the router answers as a 400.
func TestFindProviders2RefusesAnUnknownExitClassAsABadRequest(t *testing.T) {
	_, err := FindProviders2(&FindProviders2Args{ExitClass: "datacenter"}, &session.ClientSession{Ctx: context.Background()})
	if err == nil {
		t.Fatalf("an unknown exit_class was accepted")
	}
	connect.AssertEqual(t, err.Error(), `400 exit_class must be "residential".`)
	connect.AssertEqual(t, errors.Is(err, errUnknownExitClass), true)
}

// Fixtures

// A provider as the lock sees it: the class its probed egress address was
// given, how long ago, and whether its connection carries the ARIN
// non-Quality flag in the reliability rollup.
type testClassedProvider struct {
	address              string
	egressClass          string
	connectionNonQuality bool
	classAge             time.Duration
}

// testClassedExitProviders creates one provider per entry, probed twice with
// its address (so its key is stable), its egress classified as given, and a
// rollup row with its connection's flags.
func testClassedExitProviders(ctx context.Context, entries []testClassedProvider) []*testExitProvider {
	now := server.NowUtc()
	providers := []*testExitProvider{}
	for _, entry := range entries {
		provider := &testExitProvider{clientId: server.NewId(), ip: netip.MustParseAddr(entry.address)}
		SetProviderEgressLocation(ctx, &ProviderEgressLocation{
			ClientId:    provider.clientId,
			LocationId:  server.NewId(),
			CountryCode: "us",
			ObservedAt:  now,
		})
		for i := range 2 {
			SetProviderEgressKeyAndClass(ctx, provider.clientId, provider.ip, entry.egressClass, 1_764_000_000, now.Add(-entry.classAge).Add(time.Duration(i-2)*time.Minute))
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO network_client_location_reliability (client_id, update_block_number, arin_risk, arin_non_quality)
					VALUES ($1, 1, false, $2)
				`,
				provider.clientId,
				entry.connectionNonQuality,
			))
		})
		providers = append(providers, provider)
	}
	return providers
}

func testBestAvailableState() *ExtendedProxyDeviceState {
	return &ExtendedProxyDeviceState{
		ProxyDeviceState: ProxyDeviceState{
			Location: &sdk.ConnectLocation{
				ConnectLocationId: &sdk.ConnectLocationId{BestAvailable: true},
			},
		},
	}
}

func testAuthConfiguredProxy(t testing.TB, userSession *session.ClientSession, proxyConfig *ProxyConfig) *AuthNetworkClientResult {
	if proxyConfig.InitialDeviceState == nil {
		proxyConfig.InitialDeviceState = testBestAvailableState()
	}
	result, err := AuthNetworkClient(
		&AuthNetworkClientArgs{
			Description: "residential lock",
			DeviceSpec:  "residential lock",
			ProxyConfig: proxyConfig,
		},
		userSession,
	)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, result != nil, true)
	return result
}

// The lock's read admits exactly the providers with a fresh residential
// egress class and a connection without an ARIN flag: not a hosting or
// unknown egress, not a residential egress behind a non-Quality connection,
// not a stale class, and not a provider whose address was stored
// unclassified.
func TestResidentialExitClientIdsAdmitsOnlyFreshResidentialProviders(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := DefaultResidentialExitSettings()
		settings.ClassMaxAge = time.Hour
		defer Testing_SetResidentialExitSettings(settings)()
		providers := testClassedExitProviders(ctx, []testClassedProvider{
			{address: "198.51.100.30", egressClass: ProviderEgressClassResidential},
			{address: "198.51.100.31", egressClass: ProviderEgressClassUnknown},
			{address: "198.51.100.32", egressClass: ProviderEgressClassExcluded},
			{address: "198.51.100.33", egressClass: ProviderEgressClassResidential, connectionNonQuality: true},
			{address: "198.51.100.34", egressClass: ProviderEgressClassResidential, classAge: 2 * time.Hour},
			{address: "198.51.100.35", egressClass: ProviderEgressClassRisk},
		})
		unclassified := testExitProviders(ctx, []string{"198.51.100.36"}, 2)[0]
		clientIds := []server.Id{unclassified.clientId}
		for _, provider := range providers {
			clientIds = append(clientIds, provider.clientId)
		}
		admitted, err := ResidentialExitClientIds(ctx, clientIds, server.NowUtc())
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, admitted, map[server.Id]bool{providers[0].clientId: true})
	})
}

// The cause, pinned. A hosted proxy's draw can rank a hosting exit first: a
// Quality draw short of its count borrows Speed and Online providers, which
// need no subscriber classification. A small US hosting ASN's space
// classifies as unknown in the ARIN database of 2026-11-22, like the first
// exit here. Without the lock the unique-exit allocator pins that exit. With exit_class
// residential the same ranked pool never does: the residential provider is
// chosen, and once the network holds it the next locked create is refused
// rather than given a hosting exit.
func TestResidentialLockNeverPinsAHostingExit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		providers = testClassedExitProviders(ctx, []testClassedProvider{
			// a hosting exit, ranked first
			{address: "198.51.100.40", egressClass: ProviderEgressClassUnknown},
			// reviewed hosting
			{address: "198.51.100.41", egressClass: ProviderEgressClassExcluded},
			// a residential egress address behind a hosting connection
			{address: "198.51.100.42", egressClass: ProviderEgressClassResidential, connectionNonQuality: true},
			// residential, ranked last
			{address: "198.51.100.43", egressClass: ProviderEgressClassResidential},
		})
		hosting, residential := providers[0], providers[3]

		_, plainSession := testUniqueExitProNetwork(ctx)
		plain := testAuthConfiguredProxy(t, plainSession, &ProxyConfig{UniqueExit: true})
		connect.AssertEqual(t, plain.Error == nil, true)
		connect.AssertEqual(t, loadLiveProxyExitAssignment(ctx, *plain.ClientId).ProviderClientId, hosting.clientId)

		lockedNetworkId, lockedSession := testUniqueExitProNetwork(ctx)
		locked := testAuthConfiguredProxy(t, lockedSession, &ProxyConfig{UniqueExit: true, ExitClass: ExitClassResidential})
		connect.AssertEqual(t, locked.Error == nil, true)
		connect.AssertEqual(t, loadLiveProxyExitAssignment(ctx, *locked.ClientId).ProviderClientId, residential.clientId)
		connect.AssertEqual(t, locked.ProxyConfigResult.Exit.ExitClass, ExitClassResidential)
		config := GetProxyDeviceConfig(ctx, locked.ProxyConfigResult.ProxyId)
		connect.AssertEqual(t, config.ExitClass, ExitClassResidential)
		connect.AssertEqual(t, GetProxyExits(ctx, []server.Id{*locked.ClientId})[*locked.ClientId].ExitClass, ExitClassResidential)

		refused := testAuthConfiguredProxy(t, lockedSession, &ProxyConfig{UniqueExit: true, ExitClass: ExitClassResidential})
		connect.AssertEqual(t, refused.Error != nil, true)
		connect.AssertEqual(t, refused.Error.NoUniqueSupply, true)
		connect.AssertEqual(t, strings.Contains(refused.Error.Message, "residential"), true)
		connect.AssertEqual(t, refused.ClientId == nil, true)
		connect.AssertEqual(t, len(testLiveExitKeys(ctx, lockedNetworkId)), 1)
	})
}

// A locked exit whose provider stops passing the lock is moved at once in
// auto mode, to another residential exit, and held in manual mode: never
// kept carrying traffic as if it were residential.
func TestSweepProxyExitsMovesALockedExitThatStopsBeingResidential(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		signals := newTestExitSignals()
		defer signals.install()()
		providers = testClassedExitProviders(ctx, []testClassedProvider{
			{address: "198.51.100.50", egressClass: ProviderEgressClassResidential},
			{address: "198.51.100.51", egressClass: ProviderEgressClassResidential},
			{address: "198.51.100.52", egressClass: ProviderEgressClassResidential},
		})
		_, autoSession := testUniqueExitProNetwork(ctx)
		auto := *testAuthConfiguredProxy(t, autoSession, &ProxyConfig{UniqueExit: true, ExitClass: ExitClassResidential}).ClientId
		_, manualSession := testUniqueExitProNetwork(ctx)
		manual := *testAuthConfiguredProxy(t, manualSession, &ProxyConfig{UniqueExit: true, UniqueExitReplace: UniqueExitReplaceManual, ExitClass: ExitClassResidential}).ClientId
		autoFirst := loadLiveProxyExitAssignment(ctx, auto)
		manualFirst := loadLiveProxyExitAssignment(ctx, manual)

		// both providers' next probes classify their addresses as hosting
		now := server.NowUtc()
		for _, provider := range providers {
			if provider.clientId == autoFirst.ProviderClientId || provider.clientId == manualFirst.ProviderClientId {
				SetProviderEgressKeyAndClass(ctx, provider.clientId, provider.ip, ProviderEgressClassExcluded, 1_764_000_000, now.Add(time.Minute))
			}
		}
		sweep := SweepProxyExits(ctx, now.Add(2*time.Minute), DefaultUniqueExitSettings(), nil)
		connect.AssertEqual(t, sweep.ReplacedCount, 1)
		connect.AssertEqual(t, sweep.HeldCount, 1)

		autoNext := loadLiveProxyExitAssignment(ctx, auto)
		connect.AssertEqual(t, autoNext.ProviderClientId != autoFirst.ProviderClientId, true)
		admitted, err := ResidentialExitClientIds(ctx, []server.Id{autoNext.ProviderClientId}, now.Add(2*time.Minute))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, admitted[autoNext.ProviderClientId], true)

		held := GetProxyExits(ctx, []server.Id{manual})[manual]
		connect.AssertEqual(t, held.State, ProxyExitStateReplacing)
		connect.AssertEqual(t, held.StateReason, ProxyExitReasonManual)
		connect.AssertEqual(t, loadLiveProxyExitAssignment(ctx, manual).FailingReason, ProxyExitReasonExitClass)
	})
}

// A strict proxy never takes a new address: a confirm that sees one keeps the
// pinned key and marks the exit failing ip_changed, the sweeper holds it with
// that reason and never moves it, and the pinned address answering again
// reactivates it. Only rotate-exit moves it.
func TestStrictUniqueExitHoldsAChangedAddressAndReopensOnItsOwn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		signals := newTestExitSignals()
		defer signals.install()()
		providers = testExitProviders(ctx, []string{"192.0.2.210", "192.0.2.211"}, 2)
		_, userSession := testUniqueExitProNetwork(ctx)
		created := testAuthConfiguredProxy(t, userSession, &ProxyConfig{UniqueExit: true, UniqueExitReplace: UniqueExitReplaceStrict})
		connect.AssertEqual(t, created.Error == nil, true)
		connect.AssertEqual(t, created.ProxyConfigResult.Exit.ReplaceMode, UniqueExitReplaceStrict)
		connect.AssertEqual(t, GetProxyDeviceConfig(ctx, created.ProxyConfigResult.ProxyId).UniqueExitStrict, true)
		proxy := *created.ClientId
		first := loadLiveProxyExitAssignment(ctx, proxy)
		var pinnedIp netip.Addr
		for _, provider := range providers {
			if provider.clientId == first.ProviderClientId {
				pinnedIp = provider.ip
			}
		}
		pinnedKey := UniqueExitEgressKey(pinnedIp)
		otherKey := UniqueExitEgressKey(netip.MustParseAddr("192.0.2.250"))
		now := server.NowUtc()

		connect.AssertEqual(t, ConfirmProxyExit(ctx, proxy, first.AssignmentId, pinnedKey, now), ProxyExitConfirmMatch)
		device := GetProxyExitForDevice(ctx, proxy)
		connect.AssertEqual(t, device.State, proxyExitAssignmentActive)
		connect.AssertEqual(t, device.ReplaceMode, UniqueExitReplaceStrict)
		connect.AssertEqual(t, device.FailingReason, "")

		connect.AssertEqual(t, ConfirmProxyExit(ctx, proxy, first.AssignmentId, otherKey, now.Add(time.Minute)), ProxyExitConfirmChangedHeld)
		changed := loadLiveProxyExitAssignment(ctx, proxy)
		connect.AssertEqual(t, string(changed.EgressKey), string(pinnedKey))
		connect.AssertEqual(t, changed.FailingReason, ProxyExitReasonIpChanged)
		connect.AssertEqual(t, GetProxyExitForDevice(ctx, proxy).FailingReason, ProxyExitReasonIpChanged)

		settings := DefaultUniqueExitSettings()
		SweepProxyExits(ctx, now.Add(2*time.Minute), settings, nil)
		held := GetProxyExits(ctx, []server.Id{proxy})[proxy]
		connect.AssertEqual(t, held.State, ProxyExitStateReplacing)
		connect.AssertEqual(t, held.StateReason, ProxyExitReasonIpChanged)
		// an hour on, with supply, a strict exit is still not moved, by either
		// lane of the sweep
		SweepProxyExits(ctx, now.Add(62*time.Minute), settings, nil)
		RetryHeldProxyExits(ctx, now.Add(62*time.Minute), settings, nil)
		connect.AssertEqual(t, loadLiveProxyExitAssignment(ctx, proxy).AssignmentId, first.AssignmentId)
		connect.AssertEqual(t, ConfirmProxyExit(ctx, proxy, first.AssignmentId, otherKey, now.Add(63*time.Minute)), ProxyExitConfirmStale)

		// the pinned address is back
		connect.AssertEqual(t, ConfirmProxyExit(ctx, proxy, first.AssignmentId, pinnedKey, now.Add(64*time.Minute)), ProxyExitConfirmMatch)
		reopened := GetProxyExits(ctx, []server.Id{proxy})[proxy]
		connect.AssertEqual(t, reopened.State, ProxyExitStateAssigned)
		connect.AssertEqual(t, *reopened.ExitId, first.AssignmentId)
		connect.AssertEqual(t, loadLiveProxyExitAssignment(ctx, proxy).State, proxyExitAssignmentActive)

		// the customer's rotate moves it
		rotated := testRotateExit(t, userSession, proxy)
		connect.AssertEqual(t, rotated.Error == nil, true)
		connect.AssertEqual(t, loadLiveProxyExitAssignment(ctx, proxy).ProviderClientId != first.ProviderClientId, true)
	})
}

// A residential lock without unique_exit is Pro only and checks supply where
// the proxy's device will draw, before the create is counted; its device
// config carries the class. Values the server cannot enforce are refused.
func TestAuthNetworkClientResidentialLockWithoutUniqueExit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testUniqueExitEnv(t, func() []*testExitProvider { return nil })()
		var mutex sync.Mutex
		supplied := false
		suppliedClasses := []string{}
		suppliedStrict := []bool{}
		defer Testing_SetExitClassSupplySource(func(clientSession *session.ClientSession, specs []*ProviderSpec, exitClass string, strict bool) (bool, error) {
			mutex.Lock()
			defer mutex.Unlock()
			suppliedClasses = append(suppliedClasses, exitClass)
			suppliedStrict = append(suppliedStrict, strict)
			return supplied, nil
		})()

		freeNetworkId, freeSession := testUniqueExitNetwork(ctx)
		free := testAuthConfiguredProxy(t, freeSession, &ProxyConfig{ExitClass: ExitClassResidential})
		connect.AssertEqual(t, free.Error.UpgradeRequired, true)
		connect.AssertEqual(t, free.ClientId == nil, true)
		connect.AssertEqual(t, testNetworkActiveProxyCount(ctx, freeNetworkId), 0)

		networkId, userSession := testUniqueExitProNetwork(ctx)
		unknown := testAuthConfiguredProxy(t, userSession, &ProxyConfig{ExitClass: "datacenter"})
		connect.AssertEqual(t, unknown.Error.Message, errUnknownExitClass.Error())
		locations := testAuthConfiguredProxy(t, userSession, &ProxyConfig{ExitLocationIds: []server.Id{server.NewId()}})
		connect.AssertEqual(t, locations.Error.Message, "exit_location_ids requires unique_exit.")
		mode := testAuthConfiguredProxy(t, userSession, &ProxyConfig{UniqueExit: true, UniqueExitReplace: "sticky"})
		connect.AssertEqual(t, strings.Contains(mode.Error.Message, `"strict"`), true)

		none := testAuthConfiguredProxy(t, userSession, &ProxyConfig{ExitClass: ExitClassResidential})
		connect.AssertEqual(t, none.Error.NoResidentialSupply, true)
		connect.AssertEqual(t, none.ClientId == nil, true)
		connect.AssertEqual(t, testNetworkActiveProxyCount(ctx, networkId), 0)

		mutex.Lock()
		supplied = true
		mutex.Unlock()
		locked := testAuthConfiguredProxy(t, userSession, &ProxyConfig{ExitClass: ExitClassResidential})
		connect.AssertEqual(t, locked.Error == nil, true)
		config := GetProxyDeviceConfig(ctx, locked.ProxyConfigResult.ProxyId)
		connect.AssertEqual(t, config.ExitClass, ExitClassResidential)
		connect.AssertEqual(t, config.UniqueExit, false)
		connect.AssertEqual(t, testNetworkActiveProxyCount(ctx, networkId), 1)
		connect.AssertEqual(t, suppliedClasses, []string{ExitClassResidential, ExitClassResidential})

		// a proxy without a class checks nothing and carries none
		plain := testAuthConfiguredProxy(t, userSession, &ProxyConfig{})
		connect.AssertEqual(t, plain.Error == nil, true)
		connect.AssertEqual(t, GetProxyDeviceConfig(ctx, plain.ProxyConfigResult.ProxyId).ExitClass, "")
		connect.AssertEqual(t, len(suppliedClasses), 2)

		// a proxy kept to its location checks the supply its device will find
		kept := testBestAvailableState()
		kept.StrictLocation = true
		strict := testAuthConfiguredProxy(t, userSession, &ProxyConfig{ExitClass: ExitClassResidential, InitialDeviceState: kept})
		connect.AssertEqual(t, strict.Error == nil, true)
		connect.AssertEqual(t, suppliedStrict, []bool{false, false, true})
	})
}

// exit_location_ids draws a unique exit from every named location, in place
// of the device location: a set of states. Unknown locations and more than
// the cap are refused before anything is drawn.
func TestUniqueExitLocationIdsDrawFromEveryNamedLocation(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		providers = testExitProviders(ctx, []string{"192.0.2.220"}, 2)
		var mutex sync.Mutex
		drawnSpecs := [][]*ProviderSpec{}
		source := testExitSource(func() []*testExitProvider { return providers })
		defer Testing_SetUniqueExitCandidateSource(func(clientSession *session.ClientSession, specs []*ProviderSpec, excludeClientIds []server.Id, count int, exitClass string) ([]*FindProvidersProvider, error) {
			mutex.Lock()
			drawnSpecs = append(drawnSpecs, specs)
			mutex.Unlock()
			return source(clientSession, specs, excludeClientIds, count, exitClass)
		})()

		states := []server.Id{}
		for _, name := range []string{"Testeast One", "Testeast Two"} {
			region := &Location{
				LocationType: LocationTypeRegion,
				Region:       fmt.Sprintf("%s %s", name, server.NewId()),
				Country:      "United States",
				CountryCode:  "us",
			}
			CreateLocation(ctx, region)
			states = append(states, region.LocationId)
		}
		_, userSession := testUniqueExitProNetwork(ctx)

		created := testAuthConfiguredProxy(t, userSession, &ProxyConfig{UniqueExit: true, ExitLocationIds: states})
		connect.AssertEqual(t, created.Error == nil, true)
		connect.AssertEqual(t, 0 < len(drawnSpecs), true)
		connect.AssertEqual(t, len(drawnSpecs[0]), 2)
		connect.AssertEqual(t, *drawnSpecs[0][0].LocationId, states[0])
		connect.AssertEqual(t, *drawnSpecs[0][1].LocationId, states[1])

		unknown := testAuthConfiguredProxy(t, userSession, &ProxyConfig{UniqueExit: true, ExitLocationIds: []server.Id{states[0], server.NewId()}})
		connect.AssertEqual(t, strings.HasPrefix(unknown.Error.Message, "exit_location_ids names an unknown location"), true)
		tooMany := make([]server.Id, DefaultUniqueExitSettings().MaxExitLocationIds+1)
		for i := range tooMany {
			tooMany[i] = server.NewId()
		}
		capped := testAuthConfiguredProxy(t, userSession, &ProxyConfig{UniqueExit: true, ExitLocationIds: tooMany})
		connect.AssertEqual(t, strings.HasPrefix(capped.Error.Message, "exit_location_ids may name at most"), true)
	})
}
