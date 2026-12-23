package work

// The stability rule on the real tables (model.ExtenderSampleSettings
// StableTimeout): the dns tick and the seed task read the open pool with the
// production query and draw stable extenders first. On 2026-12-10 one provider
// network made 59 to 147 new identities an hour, each living about 70 minutes:
// three of the ten records one dns location answered at 07:00Z were its, and
// the seed cohort drawn when its epoch turned at 00:00Z held one created at
// 23:40Z and revoked at 00:51Z. Every identity here is synthetic.

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// One active extender of networkId whose identity was created at createTime,
// with an active tcp address per family given, each failing its probes
// failures times in a row.
func createTestStableSampleExtender(
	ctx context.Context,
	networkId server.Id,
	publicKey []byte,
	index int,
	countryCode string,
	createTime time.Time,
	failures int,
	ipVersions ...int,
) server.Id {
	extenderId := server.NewId()
	now := server.NowUtc()
	addresses := []*model.NetworkExtenderAddress{}
	for _, ipVersion := range ipVersions {
		addresses = append(addresses, &model.NetworkExtenderAddress{
			IpVersion:                ipVersion,
			Ip:                       netip.MustParseAddr(testExtenderDnsIp(ipVersion, index)),
			Carriers:                 []string{connect.ExtenderCarrierTcp},
			ActivateTime:             now,
			ConsecutiveProbeFailures: failures,
			Active:                   true,
		})
	}
	model.Testing_CreateNetworkExtender(ctx, &model.NetworkExtender{
		ExtenderId:  extenderId,
		NetworkId:   networkId,
		ClientId:    server.NewId(),
		PublicKey:   publicKey,
		CreateTime:  createTime,
		TcpPort:     443,
		UdpPort:     443,
		DnsPort:     53,
		DnsTld:      connect.DefaultExtenderDnsTld,
		CountryCode: countryCode,
		Active:      true,
	}, addresses)
	return extenderId
}

// North America has three extenders active for three days. Europe has a
// churning network's identities made within the last hour, an identity three
// days old that was withdrawn an hour ago and came back, and one three days old
// whose address failed its latest probe. Every set the tick publishes, Europe's
// included, answers and vouches for the stable extenders alone, and each is
// full. Before, Europe's sets took its own addresses first, so its clients
// were answered with the churn.
func TestExtenderDnsPublishAnswersStableExtendersBeforeUnstableOnes(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		rootPublicKey := installTestExtenderWorkConfig(t, testExtenderDnsConfigYaml()...)
		publisher := stubExtenderDnsPublisher(t)
		now := server.NowUtc()

		stableKeys := map[string]bool{}
		stableIps := map[string]bool{}
		add := func(index int, countryCode string, networkId server.Id, createTime time.Time, failures int, stable bool) server.Id {
			publicKey := []byte(fmt.Sprintf("extender-public-key-stable-%05d", index))
			if stable {
				stableKeys[string(publicKey)] = true
				stableIps[testExtenderDnsIp(4, index)] = true
				stableIps[testExtenderDnsIp(6, index)] = true
			}
			return createTestStableSampleExtender(ctx, networkId, publicKey, index, countryCode, createTime, failures, 4, 6)
		}
		for _, index := range []int{1, 2, 3} {
			add(index, "us", server.NewId(), now.Add(-72*time.Hour), 0, true)
		}
		churnNetworkId := server.NewId()
		for i, index := range []int{4, 5, 6} {
			add(index, "de", churnNetworkId, now.Add(-time.Duration(20*(i+1))*time.Minute), 0, false)
		}
		flappedId := add(7, "de", server.NewId(), now.Add(-72*time.Hour), 0, false)
		model.Testing_AddNetworkExtenderRevocation(ctx, flappedId, now.Add(-time.Hour))
		add(8, "de", server.NewId(), now.Add(-72*time.Hour), 2, false)

		runTestExtenderPublish(t, ctx)
		batch := publisher.onlyApply(t)

		keySet := connect.NewExtenderRootKeySet(rootPublicKey)
		addressSetCount := 0
		for _, upsertSet := range batch.upsertSets {
			if upsertSet.ipVersion != 0 && upsertSet.countryCode == "" {
				addressSetCount += 1
				if len(upsertSet.ips) != testExtenderDnsSampleCount {
					t.Fatalf("%s answers %v, want %d addresses", upsertSet.setIdentifier(), upsertSet.ips, testExtenderDnsSampleCount)
				}
			}
			for _, ip := range upsertSet.ips {
				if !stableIps[ip] {
					t.Fatalf("%s answers %s, an unstable extender's, while the stable ones fill it: %v", upsertSet.setIdentifier(), ip, upsertSet.ips)
				}
			}
			for _, record := range upsertSet.records {
				message, err := connect.DecodeExtenderDnsRecord(record)
				if err != nil {
					t.Fatalf("%s: %v", upsertSet.setIdentifier(), err)
				}
				body, err := keySet.VerifyRecord(message.GetRecord())
				if err != nil {
					t.Fatalf("%s: %v", upsertSet.setIdentifier(), err)
				}
				if !stableKeys[string(body.PublicKey)] {
					t.Fatalf("%s vouches for %q, an unstable extender, while the stable ones fill it", upsertSet.setIdentifier(), body.PublicKey)
				}
			}
		}
		// Europe, North America and the default, each with both families
		if addressSetCount != 6 {
			t.Fatalf("%d address sets, want six", addressSetCount)
		}
		northAmerica := batch.upsertSet("extender-NA-A")
		if northAmerica == nil {
			t.Fatal("there is no North America A set")
		}
		for _, index := range []int{1, 2, 3} {
			if !slices.Contains(northAmerica.ips, testExtenderDnsIp(4, index)) {
				t.Fatalf("the North America set %v is missing its stable extender %d", northAmerica.ips, index)
			}
		}
	})
}

// The seed task draws a cohort of stable extenders while they can fill it: a
// fleet of ten extenders active for three days beside a churning network's
// four new identities, an identity withdrawn an hour ago and back, and one
// whose address failed its latest probe. Before, each of those was a candidate
// like any other, and the network quota made a place in the cohort for every
// one of them.
func TestExtenderSeedTaskDrawsStableExtendersBeforeUnstableOnes(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		server.UseLocalBlobStoreForTest(t, t.TempDir(), "blob", 1<<20)
		rootPublicKey := installTestExtenderWorkConfig(t, "seed:", "  enabled: true")
		rootKeys := connect.NewExtenderRootKeySet(rootPublicKey)
		clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
		defer clientSession.Cancel()
		now := server.NowUtc()

		stableKeys := map[string]bool{}
		fleetNetworkId := server.NewId()
		for index := range 10 {
			publicKey := testExtenderSeedPublicKey(4_000_000 + index)
			stableKeys[string(publicKey)] = true
			createTestStableSampleExtender(ctx, fleetNetworkId, publicKey, 1+index, "us", now.Add(-72*time.Hour), 0, 4, 6)
		}
		churnNetworkId := server.NewId()
		for i := range 4 {
			createTestStableSampleExtender(ctx, churnNetworkId, testExtenderSeedPublicKey(4_000_100+i), 101+i, "us", now.Add(-time.Duration(20*(i+1))*time.Minute), 0, 4, 6)
		}
		flappedId := createTestStableSampleExtender(ctx, server.NewId(), testExtenderSeedPublicKey(4_000_200), 201, "us", now.Add(-72*time.Hour), 0, 4, 6)
		model.Testing_AddNetworkExtenderRevocation(ctx, flappedId, now.Add(-time.Hour))
		createTestStableSampleExtender(ctx, server.NewId(), testExtenderSeedPublicKey(4_000_201), 202, "us", now.Add(-72*time.Hour), 2, 4, 6)

		result, err := ExtenderSeed(&ExtenderSeedArgs{}, clientSession)
		if err != nil {
			t.Fatalf("ExtenderSeed: %v", err)
		}
		if result.Outcome != extenderSeedOutcomePublished {
			t.Fatalf("the pass: %+v", result)
		}
		store, ok := server.LoadBlobStore()
		if !ok {
			t.Fatal("no blob store")
		}
		artifact, err := controller.ReadExtenderSeedLatest(ctx, store, testExtenderWorkNetworkHost)
		if err != nil {
			t.Fatal(err)
		}
		envelope, err := connect.ParseExtenderSeedEnvelope(artifact)
		if err != nil {
			t.Fatal(err)
		}
		bundle, err := connect.VerifyExtenderSeed(envelope, rootKeys, []string{testExtenderWorkNetworkHost}, server.NowUtc())
		if err != nil {
			t.Fatalf("the stored bundle does not verify: %s", err)
		}
		if len(bundle.Records) != ExtenderSeedMaxRecordCount {
			t.Fatalf("%d records, want a full cohort of the stable fleet", len(bundle.Records))
		}
		for _, record := range bundle.Records {
			if !stableKeys[string(record.Body.PublicKey)] {
				t.Fatalf("the cohort holds an unstable extender while the stable fleet can fill it")
			}
		}
	})
}
