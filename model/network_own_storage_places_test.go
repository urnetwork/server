//go:build sidecar_pending

package model

// The places that ask whether a network keeps its own storage beside the gates' (network_own_storage_test.go), each on
// Community, on Pro without a compute plan and with one, and on a Team, Community's rules on at api
// (NetworkLogLocalSettings.CommunityLocal): a renewal's hand-back, a reap, the DNS zone and the published names, the
// TLS listen facts, a preservation hold and a legal request's production. Pro without a compute plan is answered as
// Community is in each. The adoption and the overrun's hint are controller's.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	sidecarmodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
)

// One network on each of the four plans, begun an hour ago, the first and second keeping their own storage.
func testingOwnStorageFourPlans(t testing.TB, ctx context.Context, each func(plan *testingOwnStoragePlan, networkId server.Id)) {
	t.Helper()
	names := []string{"Community", "Pro", "Compute mini, active", "Team"}
	plans := testingOwnStoragePlans(t, ctx)
	for index, name := range names {
		i := slices.IndexFunc(plans, func(plan *testingOwnStoragePlan) bool {
			return plan.name == name
		})
		if i < 0 || plans[i].own != (index < 2) {
			t.Fatalf("no plan %q, or its storage is not where the test takes it", name)
		}
		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "own-"+strings.ReplaceAll(networkId.String()[24:], "-", ""), server.NewId())
		plans[i].begin(networkId, server.NowUtc().Add(-time.Hour))
		if tier := NetworkTierOfFresh(ctx, networkId); tier != plans[i].tier {
			t.Fatalf("%s: tier %s, want %s", name, tier, plans[i].tier)
		}
		each(plans[i], networkId)
	}
}

// A renewal's hand-back is claimed and finished where api holds the log, and nowhere else: a network whose devices
// keep it, its log moved home, moves no hosted head, whatever a hand-back recorded before its plan ended still names.
func TestConfigLogHandbackOnlyWhereTheLogIsHosted(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer testingSetTeamProConfig()()
		defer Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{CommunityLocal: true, MoveHome: true})()
		testingOwnStorageFourPlans(t, ctx, func(plan *testingOwnStoragePlan, networkId server.Id) {
			base, next := sha256.Sum256([]byte("hand-back base")), sha256.Sum256([]byte("hand-back next"))
			if _, err := AdvanceNetworkAclHead(ctx, networkId, 3, base[:], false); err != nil {
				t.Fatal(err)
			}
			testingLogMoved(t, ctx, networkId)
			server.Tx(ctx, func(tx server.PgTx) {
				recordConfigLogHandbackInTx(ctx, tx, networkId)
			})
			handback, err := readConfigLogHandback(ctx, networkId)
			if err != nil || handback == nil {
				t.Fatalf("%s: hand-back %+v, %v", plan.name, handback, err)
			}
			request := sha256.Sum256([]byte("hand-back request"))
			claimed, adopted, err := claimConfigLogHandback(ctx, networkId, handback.id, request[:], 1)
			if err != nil || adopted != nil || claimed == plan.own {
				t.Errorf("%s: the claim answers %t, %v, %v", plan.name, claimed, adopted, err)
			}
			if plan.own {
				// a claim made while the network was still hosted
				server.Tx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(ctx, `
						UPDATE network_config_handback SET request_sha256 = $2, config_version = 1 WHERE network_id = $1
					`, networkId, request[:]))
				})
			}
			finished, err := finishConfigLogHandback(ctx, networkId, handback.id, request[:], &bridge.AuthPin{Version: 4, Chain: next[:]}, false)
			if err != nil || finished == plan.own {
				t.Errorf("%s: the finish answers %t, %v", plan.name, finished, err)
			}
			wantVersion, wantChain := uint64(4), next[:]
			if plan.own {
				wantVersion, wantChain = 3, base[:]
			}
			if head, err := GetNetworkAclHead(ctx, networkId); err != nil || head == nil || head.Version != wantVersion || !bytes.Equal(head.Chain, wantChain) {
				t.Errorf("%s: the hosted head stands at %+v, %v", plan.name, head, err)
			}
		})
	})
}

// A reap revokes the reaped sidecar's identity itself where no tick of api's will: on a network that keeps its own
// storage, its hosted head standing or not, and on a hosted one until its log is adopted.
func TestReapReadsWhereTheLogIs(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer testingSetTeamProConfig()()
		testingOwnStorageFourPlans(t, ctx, func(plan *testingOwnStoragePlan, networkId server.Id) {
			local := func(communityLocal bool) (local bool) {
				defer Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{CommunityLocal: communityLocal})()
				server.Tx(ctx, func(tx server.PgTx) {
					local = reapedNetworkLogLocalInTx(ctx, tx, networkId)
				})
				return
			}
			if local(false) {
				t.Errorf("%s: local with Community's rules off", plan.name)
			}
			if !local(true) {
				t.Errorf("%s: hosted with no head", plan.name)
			}
			testDnsCommunityHead(ctx, networkId)
			if read := local(true); read != plan.own {
				t.Errorf("%s: with a head, local %t", plan.name, read)
			}
		})
	})
}

// Community's rules for a zone's edge addresses, and for the names the edge routes, reach the networks that keep their
// own storage alone.
func TestDnsCommunityRulesFollowWhereTheStorageIs(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer testingSetTeamProConfig()()
		testingOwnStorageFourPlans(t, ctx, func(plan *testingOwnStoragePlan, networkId server.Id) {
			read := func(communityLocal bool) (zone bool, names bool) {
				defer Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{CommunityLocal: communityLocal})()
				server.Db(ctx, func(conn server.PgConn) {
					_, zone = dnsZoneVerificationWithQuery(ctx, conn, networkId, server.NowUtc())
					names = isNetworkUnderCommunityRulesWithQuery(ctx, conn, networkId)
				})
				return
			}
			if zone, names := read(false); zone || names {
				t.Errorf("%s: Community's rules reach its zone %t and its names %t while they are off", plan.name, zone, names)
			}
			if zone, names := read(true); zone != plan.own || names != plan.own {
				t.Errorf("%s: Community's rules reach its zone %t and its names %t", plan.name, zone, names)
			}
			// in a grace the hosted head's grants still say what the zone publishes, and the devices' names are beside them
			testDnsCommunityHead(ctx, networkId)
			if zone, names := read(true); zone || names != plan.own {
				t.Errorf("%s: with a hosted head Community's rules reach its zone %t and its names %t", plan.name, zone, names)
			}
		})
	})
}

// A network that becomes local, its compute plan ended, keeps what is its own: its label, its alias and its verified
// domain, at each step from the plan's end to the hosted head's going, and no other network can take one in between.
// Its zone's * and @ stay as its grants set them while the head stands, then follow its verification, as a Community
// network's do: a verified network's answer, and an unverified one's do not, though a grant had published them.
func TestDnsZoneOfANetworkThatBecomesLocal(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer testDnsCommunityOn()()
		for _, c := range []struct {
			name     string
			verified bool
		}{
			{name: "verified", verified: true},
			{name: "not verified", verified: false},
		} {
			world, alias := newTestDnsAliasWorld(t, ctx, sidecar.AbuseStandingStandard, true)
			world.limits.set(DnsEntriesLimitKey, 10)
			networkId, root := world.networkId, world.root
			label := world.label()
			domain := "shop-" + label + ".example"
			begin := server.NowUtc().Add(-time.Hour)

			// a compute plan's network with a hosted log, whose grant publishes a host: * answers, @ does not
			testingAddProSubscriptionBalance(ctx, networkId, begin, begin.AddDate(0, 1, 0))
			Testing_SetNetworkComputePlan(ctx, networkId, sidecarmodel.ComputeTierLevelMini, sidecarmodel.ComputeTierStateActive, begin)
			testDnsCommunityHead(ctx, networkId)
			if _, err := SyncDnsEdgeRecords(ctx, networkId, root, DnsEdgeGrants{Wildcard: true}); err != nil {
				t.Fatal(err)
			}
			if _, err := world.claimAlias(ctx, alias); err != nil {
				t.Fatal(err)
			}
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`INSERT INTO network_domain (network_id, domain, challenge, verify_time, check_time) VALUES ($1, $2, 'c', $3, $3)`,
					networkId, domain, server.NowUtc(),
				))
				if !c.verified {
					// neither its owner's sign-in nor a balance somebody paid for verifies it (networkVerifiedSql)
					server.RaisePgResult(tx.Exec(ctx, `
						UPDATE transfer_balance SET net_revenue_nano_cents = 0, subsidy_net_revenue_nano_cents = 0 WHERE network_id = $1
					`, networkId))
					server.RaisePgResult(tx.Exec(ctx, `
						UPDATE network_user_auth_password SET verified = false
						WHERE user_id = (SELECT admin_user_id FROM network WHERE network_id = $1)
					`, networkId))
				}
			})
			server.Db(ctx, func(conn server.PgConn) {
				if verified := isNetworkVerifiedWithQuery(ctx, conn, networkId, server.NowUtc()); verified != c.verified {
					t.Fatalf("%s: verified %t", c.name, verified)
				}
			})

			other := *world
			other.networkId = testDnsEdgeNetwork(ctx)
			world.abuse.Set(connect.Id(other.networkId), sidecar.AbuseStandingStandard, true)
			draw := testDnsLabelDrawBytes(t, label)
			drawAgain := append(slices.Clone(draw), bytes.Repeat([]byte{0}, 64)...)
			requireOwn := func(when string, wildcard bool, apex bool) {
				t.Helper()
				// every writer of a zone: its next write, its verification's refresh
				if _, err := EnsureNetworkZone(ctx, networkId, root); err != nil {
					t.Fatalf("%s, %s: %v", c.name, when, err)
				}
				UpdateNetworkVerified(ctx, networkId)
				state := testDnsEdgeState(ctx, root, networkId)
				if state == nil || state.EdgeWildcard != wildcard || state.EdgeApex != apex {
					t.Errorf("%s, %s: the zone reads %+v, want * %t and @ %t", c.name, when, state, wildcard, apex)
				}
				served := testDnsSnapshotRows(t, ctx, root)
				testDnsEdgeServed(t, served, "*."+world.apex, wildcard)
				testDnsEdgeServed(t, served, world.apex, apex)
				if owned := GetNetworkLabel(ctx, networkId, root); owned != label {
					t.Errorf("%s, %s: its label reads %q, want %q", c.name, when, owned, label)
				}
				for _, name := range []string{label, alias} {
					if owner, _, err := ResolveNetworkLabel(ctx, root, name, false); err != nil || owner != networkId {
						t.Errorf("%s, %s: %q resolves to %s, %v", c.name, when, name, owner, err)
					}
				}
				if domains := GetNetworkVerifiedDomains(ctx, networkId); !slices.Equal(domains, []string{domain}) {
					t.Errorf("%s, %s: its verified domains read %v", c.name, when, domains)
				}
				// another network: its alias, its label by name and by the draw, and its verified domain
				for _, name := range []string{label, alias} {
					if _, err := other.claimAlias(ctx, name); err == nil {
						t.Errorf("%s, %s: another network claimed %q", c.name, when, name)
					}
				}
				restore := Testing_SetDnsLabelRandom(&repeatingDnsLabelReader{draw: drawAgain})
				if drawn, err := EnsureNetworkLabel(ctx, server.NewId(), root); !errors.Is(err, ErrDnsLabelDrawsSpent) {
					t.Errorf("%s, %s: another network drew %q, %v", c.name, when, drawn, err)
				}
				restore()
				if domains := GetNetworkVerifiedDomains(ctx, other.networkId); len(domains) != 0 {
					t.Errorf("%s, %s: another network holds %v", c.name, when, domains)
				}
			}
			requireOwn("on its compute plan", true, false)
			Testing_SetNetworkComputePlan(ctx, networkId, sidecarmodel.ComputeTierLevelMini, sidecarmodel.ComputeTierStateRetry, begin)
			requireOwn("while a payment is retried", true, false)
			Testing_SetNetworkComputePlan(ctx, networkId, sidecarmodel.ComputeTierLevelMini, sidecarmodel.ComputeTierStateEnded, begin)
			if !NetworkKeepsOwnStorageFresh(ctx, networkId) {
				t.Fatalf("%s: its storage is still hosted", c.name)
			}
			requireOwn("its plan ended and its hosted copy in the grace", true, false)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_acl_head WHERE network_id = $1`, networkId))
			})
			requireOwn("its hosted copy gone", c.verified, c.verified)
		}
	})
}

// The listen facts carry tls_endpoints where no grant activation at api counts them: on a network that keeps its own
// storage. A hosted network's never read the standing. With Community's rules off the tier's free alone is counted so.
func TestTlsListenFactsCountEndpointsWhereTheStorageIsOwn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer testingSetTeamProConfig()()
		defer Testing_SetEnforceSidecarLimits(true)()
		for _, tier := range []NetworkTier{NetworkTierFree, NetworkTierPro} {
			defer Testing_SetSidecarLimits(tier, map[string]int64{sidecar.AclTlsEndpointsLimitKey: 3})()
		}
		standingRead := false
		defer Testing_SetTlsEndpointStandingLimit(func(context.Context, server.Id) (int64, error) {
			standingRead = true
			return -1, nil
		})()
		testingOwnStorageFourPlans(t, ctx, func(plan *testingOwnStoragePlan, networkId server.Id) {
			testDnsScopeSource(t, networkId)
			for _, communityLocal := range []bool{false, true} {
				counted := plan.tier == NetworkTierFree
				if communityLocal {
					counted = plan.own
				}
				standingRead = false
				restore := Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{CommunityLocal: communityLocal})
				facts, err := GetTlsListenFacts(ctx, networkId, server.NowUtc())
				restore()
				if err != nil {
					t.Fatalf("%s: %v", plan.name, err)
				}
				want := int64(-1)
				if counted {
					want = 3
				}
				if facts.TlsEndpoints != want || standingRead != counted {
					t.Errorf("%s, Community's rules %t: %d endpoints, want %d, the standing read %t", plan.name, communityLocal, facts.TlsEndpoints, want, standingRead)
				}
			}
		})
	})
}

// The listen facts read the scope labels from the process's own gate cache over its own store, which holds a log of none
// of these networks. Of a network that keeps its own storage they say so, whatever its plan, and carry the rest; a
// hosted network has no facts until its log is read, nor has any network while Community's rules are off. Where the
// log is that does not read is an error, never either answer.
func TestTlsListenFactsWhereTheLogIsAtHome(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer testingSetTeamProConfig()()
		clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
		settings := sidecar.DefaultAclGateSettings()
		settings.PollInterval = 0
		settings.Log = sidecar.NewNoopLogger()
		source := sidecar.NewAclGateDirectSource(sidecartest.NewFakeRedis(ctx, clock, nil, nil, nil), sidecartest.NewFakeBlobs(clock, nil, nil, nil), settings)
		cache := sidecar.NewAclGateCache(ctx, source, clock, settings)
		defer cache.Close()
		defer SetDnsScopeLabelSource(DnsScopeLabelSourceOf(cache))()
		var genesisErr error
		defer Testing_SetNetworkLogHasGenesis(func(context.Context, server.Id) (bool, error) {
			return genesisErr == nil, genesisErr
		})()
		testingOwnStorageFourPlans(t, ctx, func(plan *testingOwnStoragePlan, networkId server.Id) {
			for _, communityLocal := range []bool{false, true} {
				restore := Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{CommunityLocal: communityLocal})
				facts, err := GetTlsListenFacts(ctx, networkId, server.NowUtc())
				if plan.own && communityLocal {
					if err != nil || facts == nil || !facts.ScopeLabelsLocal || len(facts.ScopeLabels) != 0 || facts.Tier != string(plan.tier) || !facts.Verified {
						t.Errorf("%s: the facts are %+v, %v", plan.name, facts, err)
					}
				} else if facts != nil || !errors.Is(err, ErrDnsScopeUnknown) {
					t.Errorf("%s, Community's rules %t: a log not read answered %+v, %v", plan.name, communityLocal, facts, err)
				}
				if !plan.own && communityLocal {
					genesisErr = errors.New("the store did not read")
					if facts, err := GetTlsListenFacts(ctx, networkId, server.NowUtc()); facts != nil || !errors.Is(err, genesisErr) {
						t.Errorf("%s: a store that does not read answered %+v, %v", plan.name, facts, err)
					}
					genesisErr = nil
				}
				restore()
			}
		})
	})
}

// A preservation hold on a network that keeps its own storage is placed at once with no hosted log to read, and a
// legal request's production reaches what URnetwork holds of it: Pro without a compute plan exactly as Community. A
// hosted network's hold needs its hosted log, and its production reads its store's sections.
func TestHoldAndProductionWhereTheStorageIsOwn(t *testing.T) {
	requireLegalHoldTables(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer testingSetTeamProConfig()()
		defer testDnsCommunityOn()()
		newTestLegalHoldStore(t)
		SetAbuseHoldSoftStateSource(NewAbuseHoldSoftStateSource(nil, nil))
		SetAbuseProductionPushHistorySource(nil)
		names := []string{"Community", "Pro", "Compute mini, active", "Team"}
		plans := testingOwnStoragePlans(t, ctx)
		var community map[string]string
		for _, name := range names {
			plan := plans[slices.IndexFunc(plans, func(plan *testingOwnStoragePlan) bool {
				return plan.name == name
			})]
			world := newTestProductionWorld(t, ctx)
			sockets := newTestAbuseProductionSockets(t, ctx, world)
			restore := Testing_SetAbuseProductionSocketStore(sockets.store)
			produce := testAbuseProductionRequest(t, ctx, world)
			now := server.NowUtc()
			plan.begin(world.networkId, now.Add(-time.Hour))

			// how each section of the production reads
			sections := func() map[string]string {
				production := produce(now, DefaultAbuseProductionSettings())
				states := map[string]string{}
				for _, section := range production.Sections {
					states[section.Name] = string(section.State) + ": " + section.Reason
				}
				return states
			}
			before := sections()
			for _, section := range testAbuseProductionStoreSections() {
				if noStore := strings.HasPrefix(before[section], string(AbuseProductionStateNoStoreHeld)); noStore != plan.own {
					t.Errorf("%s: %s reads %s", name, section, before[section])
				}
			}
			if community == nil {
				community = before
			} else if plan.own {
				for section, state := range community {
					if before[section] != state {
						t.Errorf("%s: %s reads %s, Community's %s", name, section, before[section], state)
					}
				}
			}

			hold, inserted, err := PlaceLegalHold(ctx, &LegalHoldArgs{
				NetworkId: world.networkId,
				CaseId:    world.caseId,
				Kind:      sidecar.HoldKindPreserve2703f,
			}, now, nil)
			if plan.own {
				if err != nil || !inserted {
					t.Fatalf("%s: placing a hold: inserted %t, %v", name, inserted, err)
				}
				if headers, keys := testHoldSoftStateParts(t, ctx, hold.NetworkId, hold.CaseId); len(headers) != 1 || !headers[0].Complete || len(keys) != 0 {
					t.Errorf("%s: the hold's soft state: %d parts, %d keys", name, len(headers), len(keys))
				}
				for section, state := range sections() {
					if before[section] != state {
						t.Errorf("%s: under the hold %s reads %s, before %s", name, section, state, before[section])
					}
				}
			} else if inserted || !errors.Is(err, ErrHoldPlacementSnapshotUnavailable) {
				t.Errorf("%s: a hold with its hosted log unread: inserted %t, %v", name, inserted, err)
			}
			restore()
		}
	})
}
