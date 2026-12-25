package model

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// Pure

// A device's exit is its own client's: a credential without a client, the
// network's token or an API key, is refused with a 400 on every route before
// any read.
func TestClientExitRefusesACredentialWithoutAClient(t *testing.T) {
	networkSession := &session.ClientSession{
		Ctx:   context.Background(),
		ByJwt: &session.ByJwt{NetworkId: server.NewId(), UserId: server.NewId()},
	}
	for _, clientSession := range []*session.ClientSession{networkSession, {Ctx: context.Background()}} {
		_, err := SetClientExit(&ClientExitArgs{}, clientSession)
		connect.AssertEqual(t, errors.Is(err, errClientExitNeedsClient), true)
		_, err = GetClientExit(clientSession)
		connect.AssertEqual(t, errors.Is(err, errClientExitNeedsClient), true)
		_, err = RotateClientExit(&ClientExitRotateArgs{}, clientSession)
		connect.AssertEqual(t, errors.Is(err, errClientExitNeedsClient), true)
		_, err = ReleaseClientExit(&ClientExitReleaseArgs{}, clientSession)
		connect.AssertEqual(t, errors.Is(err, errClientExitNeedsClient), true)
	}
	connect.AssertEqual(t, errClientExitNeedsClient.Error(), "400 A device's unique exit is read and set with the device's own client token.")
}

func testClientExitSession(ctx context.Context, networkId server.Id, clientId server.Id) *session.ClientSession {
	clientSession := session.Testing_CreateClientSession(ctx, (&session.ByJwt{
		NetworkId: networkId,
		UserId:    server.NewId(),
	}).Client(server.NewId(), clientId))
	// an address no geolocation places: best available is the US
	clientSession.ClientAddress = "0.0.0.0:0"
	return clientSession
}

// What the server cannot do is refused with a 400 before the Pro check: two
// targets, a replace mode a device cannot hold (strict needs a hosted
// device's gate), an exit class it cannot enforce.
func TestSetClientExitRefusesWhatItCannotDo(t *testing.T) {
	defer Testing_SetClientExitPro(func(ctx context.Context, networkId server.Id, fresh bool) bool {
		t.Fatal("the Pro check ran before the arguments were checked")
		return false
	})()
	clientSession := testClientExitSession(context.Background(), server.NewId(), server.NewId())
	locationId, locationGroupId := server.NewId(), server.NewId()
	for args, message := range map[*ClientExitArgs]string{
		{LocationId: &locationId, LocationGroupId: &locationGroupId}: "400 Give location_id or location_group_id, not both.",
		{Replace: UniqueExitReplaceStrict}:                           `400 replace must be "auto" or "manual".`,
		{Replace: "sometimes"}:                                       `400 replace must be "auto" or "manual".`,
		{ExitClass: "datacenter"}:                                    `400 exit_class must be "residential".`,
	} {
		_, err := SetClientExit(args, clientSession)
		if err == nil {
			t.Fatalf("%+v was accepted", args)
		}
		connect.AssertEqual(t, err.Error(), message)
	}
}

// Setting, reading and rotating a unique exit are UR Pro: a network not on
// Pro is answered with upgrade_required and no exit, checked fresh before a
// set and from the cache on a read or a rotate.
func TestClientExitIsAProFeature(t *testing.T) {
	freshChecks := []bool{}
	defer Testing_SetClientExitPro(func(ctx context.Context, networkId server.Id, fresh bool) bool {
		freshChecks = append(freshChecks, fresh)
		return false
	})()
	agent := false
	defer Testing_SetIsAgentSession(func(clientSession *session.ClientSession) bool { return agent })()
	clientSession := testClientExitSession(context.Background(), server.NewId(), server.NewId())
	results := []*ClientExitResult{}
	result, err := SetClientExit(&ClientExitArgs{}, clientSession)
	connect.AssertEqual(t, err, nil)
	results = append(results, result)
	result, err = GetClientExit(clientSession)
	connect.AssertEqual(t, err, nil)
	results = append(results, result)
	result, err = RotateClientExit(&ClientExitRotateArgs{}, clientSession)
	connect.AssertEqual(t, err, nil)
	results = append(results, result)
	for _, result := range results {
		connect.AssertEqual(t, result.Exit == nil, true)
		connect.AssertEqual(t, result.Error.UpgradeRequired, true)
		connect.AssertEqual(t, result.Error.Message, "A unique exit IP is a UR Pro feature. Upgrade to UR Pro to use an exit IP no other device on your account shares.")
	}
	connect.AssertEqual(t, freshChecks, []bool{true, false, false})

	// an agent is offered no plan
	agent = true
	result, err = GetClientExit(clientSession)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, result.Error.UpgradeRequired, true)
	connect.AssertEqual(t, result.Error.Message, "The network's plan doesn't include a unique exit IP. A person can add a plan at https://ur.io.")
}

// Database

// A Pro network's device, active in the network, with its own session.
func testClientExitDevice(ctx context.Context, networkId server.Id) (clientId server.Id, clientSession *session.ClientSession) {
	clientId = server.NewId()
	Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "device", "device")
	return clientId, testClientExitSession(ctx, networkId, clientId)
}

// The cause, pinned: a VPN device draws its window from the same ranked pool
// every device and proxy of its network draws from, so two devices of one
// network share exits. With a unique exit, devices and a unique-exit hosted
// proxy of one network hold pairwise distinct keys, an address several
// providers share at most once; a device beyond the supply is refused rather
// than given a duplicate.
// The device reads its exit back, without an address, pinned to one provider.
func TestDeviceUniqueExitsNeverShareAnExitWithTheNetworksOthers(t *testing.T) {
	useSyntheticIpDb(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		providers = testExitProviders(ctx, []string{
			// three providers behind one address
			"198.51.100.7", "198.51.100.7", "198.51.100.7",
			"198.51.100.8", "198.51.100.9",
		}, 2)
		networkId, userSession := testUniqueExitProNetwork(ctx)

		// a unique-exit hosted proxy takes one key first
		proxy := testAuthUniqueExitProxy(t, userSession, UniqueExitReplaceAuto)
		connect.AssertEqual(t, proxy.Error == nil, true)

		providerClientIds := map[server.Id]bool{}
		for range 2 {
			_, deviceSession := testClientExitDevice(ctx, networkId)
			result, err := SetClientExit(&ClientExitArgs{}, deviceSession)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.Error == nil, true)
			exit := result.Exit
			connect.AssertEqual(t, exit.State, ProxyExitStateAssigned)
			connect.AssertEqual(t, exit.ReplaceMode, UniqueExitReplaceAuto)
			connect.AssertEqual(t, exit.PollSeconds, 15)
			connect.AssertEqual(t, exit.CountryCode, "us")
			providerClientIds[exit.ProviderClientId] = true

			read, err := GetClientExit(deviceSession)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, read.Exit.ExitId, exit.ExitId)
			connect.AssertEqual(t, read.Exit.ProviderClientId, exit.ProviderClientId)
		}
		connect.AssertEqual(t, len(providerClientIds), 2)
		keys := testLiveExitKeys(ctx, networkId)
		connect.AssertEqual(t, len(keys), 3)
		connect.AssertEqual(t, testDistinctKeys(keys), true)

		// three keys in the pool, three held: a fourth exit is refused
		_, deviceSession := testClientExitDevice(ctx, networkId)
		result, err := SetClientExit(&ClientExitArgs{}, deviceSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Exit == nil, true)
		connect.AssertEqual(t, result.Error.NoUniqueSupply, true)
		connect.AssertEqual(t, len(testLiveExitKeys(ctx, networkId)), 3)
	})
}

// The same set gets the same exit back, with a new replace mode stored in
// place; another location moves it to a new exit, released as the device's
// change, within the device's set limit, and a set over the limit keeps the
// exit. A rotate moves it within its own limit, and a release frees its key
// for the network's next device.
func TestDeviceUniqueExitSetRotateAndRelease(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		now := server.NowUtc().Truncate(time.Minute).Add(time.Minute)
		defer Testing_SetUniqueExitRotateNow(func() time.Time { return now })()
		providers = testExitProviders(ctx, []string{
			"198.51.100.20", "198.51.100.21", "198.51.100.22", "198.51.100.23",
		}, 2)
		networkId, _ := testUniqueExitProNetwork(ctx)
		clientId, deviceSession := testClientExitDevice(ctx, networkId)
		// two places to draw from: the candidate source answers both alike
		region := &Location{LocationType: LocationTypeRegion, Region: "Synthetic Region", Country: "United States", CountryCode: "us"}
		CreateLocation(ctx, region)
		usLocationId := region.CountryLocationId
		otherLocation := region

		first, err := SetClientExit(&ClientExitArgs{LocationId: &usLocationId}, deviceSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, first.Error == nil, true)
		connect.AssertEqual(t, *first.Exit.LocationId, usLocationId)

		// the same set: the same exit, the new mode in place, nothing counted
		now = now.Add(time.Second)
		again, err := SetClientExit(&ClientExitArgs{LocationId: &usLocationId, Replace: UniqueExitReplaceManual}, deviceSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, again.Error == nil, true)
		connect.AssertEqual(t, again.Exit.ExitId, first.Exit.ExitId)
		connect.AssertEqual(t, again.Exit.ReplaceMode, UniqueExitReplaceManual)

		// another location within the set interval is refused, the exit kept
		limited, err := SetClientExit(&ClientExitArgs{LocationId: &otherLocation.LocationId}, deviceSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, limited.Error.RateLimited, true)
		connect.AssertEqual(t, limited.Exit.ExitId, first.Exit.ExitId)

		// past it, the exit moves
		now = now.Add(GetUniqueExitSettings().ClientExitSetMinInterval)
		moved, err := SetClientExit(&ClientExitArgs{LocationId: &otherLocation.LocationId}, deviceSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, moved.Error == nil, true)
		connect.AssertEqual(t, moved.Exit.ExitId != first.Exit.ExitId, true)
		connect.AssertEqual(t, moved.Exit.ProviderClientId != first.Exit.ProviderClientId, true)
		connect.AssertEqual(t, *moved.Exit.LocationId, otherLocation.LocationId)
		connect.AssertEqual(t, testReleaseReason(ctx, first.Exit.ExitId), ProxyExitReasonDeviceChange)

		// a rotate moves it, and a second rotate within the minute is refused
		rotated, err := RotateClientExit(&ClientExitRotateArgs{}, deviceSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, rotated.Error == nil, true)
		connect.AssertEqual(t, rotated.Exit.ExitId != moved.Exit.ExitId, true)
		connect.AssertEqual(t, testReleaseReason(ctx, moved.Exit.ExitId), ProxyExitReasonRotate)
		refused, err := RotateClientExit(&ClientExitRotateArgs{}, deviceSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, refused.Error.RateLimited, true)
		connect.AssertEqual(t, refused.Exit.ExitId, rotated.Exit.ExitId)

		// a release ends the exit; the device reads none, and releasing again
		// answers the same
		for range 2 {
			released, err := ReleaseClientExit(&ClientExitReleaseArgs{}, deviceSession)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, released.Exit == nil && released.Error == nil, true)
		}
		connect.AssertEqual(t, testReleaseReason(ctx, rotated.Exit.ExitId), ProxyExitReasonDeviceRelease)
		read, err := GetClientExit(deviceSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, read.Exit == nil && read.Error == nil, true)
		connect.AssertEqual(t, len(GetProxyExits(ctx, []server.Id{clientId})), 0)
		connect.AssertEqual(t, len(testLiveExitKeys(ctx, networkId)), 0)

		// a rotate without an exit says so
		none, err := RotateClientExit(&ClientExitRotateArgs{}, deviceSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, none.Error.Message, "This device has no unique exit.")
	})
}

// The sweeper keeps a device's exit honest as it keeps a proxy's: an offline
// provider is moved after the grace, and the provider changes for the device
// to re-pin; a removed device's exit is released and its row ended.
func TestSweepProxyExitsMovesAndReleasesADevicesExit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		signals := newTestExitSignals()
		defer signals.install()()
		providers = testExitProviders(ctx, []string{"198.51.100.30", "198.51.100.31", "198.51.100.32"}, 2)
		networkId, _ := testUniqueExitProNetwork(ctx)
		clientId, deviceSession := testClientExitDevice(ctx, networkId)
		settings := GetUniqueExitSettings()

		set, err := SetClientExit(&ClientExitArgs{}, deviceSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, set.Error == nil, true)
		pinned := set.Exit.ProviderClientId

		t0 := server.NowUtc()
		signals.set(map[server.Id]bool{pinned: true}, map[server.Id]bool{})
		SweepProxyExits(ctx, t0, settings, nil)
		SweepProxyExits(ctx, t0.Add(settings.ReplacementGrace), settings, nil)
		read, err := GetClientExit(deviceSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, read.Exit.ProviderClientId != pinned, true)
		connect.AssertEqual(t, read.Exit.State, ProxyExitStateAssigned)

		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET active = false WHERE client_id = $1`, clientId))
		})
		SweepProxyExits(ctx, t0.Add(2*settings.ReplacementGrace), settings, nil)
		connect.AssertEqual(t, len(testLiveExitKeys(ctx, networkId)), 0)
		connect.AssertEqual(t, len(loadProxyUniqueExitConfigs(ctx, []server.Id{clientId})), 0)
	})
}

// A network that lost Pro reads no exit and can still release it, which
// frees its key; a residential set draws only what the lock admits.
func TestDeviceUniqueExitAfterProEndsAndUnderTheResidentialLock(t *testing.T) {
	useSyntheticIpDb(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		classed := testClassedExitProviders(ctx, []testClassedProvider{
			{address: "198.51.100.40", egressClass: ProviderEgressClassExcluded},
			{address: "198.51.100.41", egressClass: ProviderEgressClassResidential},
		})
		providers = classed
		networkId, _ := testUniqueExitProNetwork(ctx)
		_, deviceSession := testClientExitDevice(ctx, networkId)

		result, err := SetClientExit(&ClientExitArgs{ExitClass: ExitClassResidential}, deviceSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Error == nil, true)
		connect.AssertEqual(t, result.Exit.ProviderClientId, classed[1].clientId)
		connect.AssertEqual(t, result.Exit.ExitClass, ExitClassResidential)

		pro := false
		defer Testing_SetClientExitPro(func(ctx context.Context, networkId server.Id, fresh bool) bool {
			return pro
		})()
		read, err := GetClientExit(deviceSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, read.Exit == nil, true)
		connect.AssertEqual(t, read.Error.UpgradeRequired, true)
		released, err := ReleaseClientExit(&ClientExitReleaseArgs{}, deviceSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, released.Error == nil, true)
		connect.AssertEqual(t, len(testLiveExitKeys(ctx, networkId)), 0)

		// the one residential exit is the network's again: its next device
		// takes it
		pro = true
		_, nextSession := testClientExitDevice(ctx, networkId)
		next, err := SetClientExit(&ClientExitArgs{ExitClass: ExitClassResidential}, nextSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, next.Error == nil, true)
		connect.AssertEqual(t, next.Exit.ProviderClientId, classed[1].clientId)
	})
}

// The release reason of an assignment, "" while it is live.
func testReleaseReason(ctx context.Context, assignmentId server.Id) (reason string) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT release_reason FROM proxy_exit_assignment WHERE assignment_id = $1`,
			assignmentId,
		).Scan(&reason))
	})
	return
}
