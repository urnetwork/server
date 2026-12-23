package model

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// One presence sample of epoch with a provider observation of each of
// clientIds. An epoch's sample index is recorded once, so one sample holds
// them all.
func testCtfRetentionPresence(t testing.TB, key StDeploymentKey, epoch uint64, clientIds ...server.Id) {
	t.Helper()
	sourceTime := server.NowUtc()
	observations := []*CtfPresenceObservation{}
	for _, clientId := range clientIds {
		observations = append(observations, &CtfPresenceObservation{Role: CtfRoleProvider, ClientId: clientId, CountryCode: "is"})
	}
	if !RecordCtfPresenceSample(
		t.Context(),
		&CtfPresenceSample{DeploymentKey: key, NoId: 1, Epoch: epoch, SampleIndex: 1, SampleTime: server.NowUtc(), HeadBlock: 9_600_028, ProviderSourceTime: &sourceTime, Providers: len(clientIds)},
		observations,
	) {
		t.Fatalf("epoch %d's sample was not recorded", epoch)
	}
}

// Places the census as just captured: its epoch ended an hour ago, so its
// commitment window is open and only a finalized root covers it, where a
// census ended more than CtfCommitWindowClosedAfter ago with no commitment
// counts as covered already (ctfNeverCommittedSql).
func testCtfRetentionJustEnded(census *CtfCensus) {
	census.EndTime = server.NowUtc().Add(-time.Hour)
	census.StartTime = census.EndTime.Add(-7 * 24 * time.Hour)
	census.CaptureTime = census.EndTime.Add(time.Minute)
	census.ProviderSourceTime = census.EndTime
}

// A finalized CTF ledger covering firstEpoch through epoch.
func testCtfRetentionFinalized(t testing.TB, key StDeploymentKey, firstEpoch uint64, epoch uint64) {
	t.Helper()
	ctx := t.Context()
	ledgerHash := testCtfHash(fmt.Sprintf("ledger %d", epoch))
	CreateCtfLedger(ctx, &CtfLedger{DeploymentKey: key, NoId: 1, Epoch: epoch, FirstEpoch: firstEpoch, LedgerHash: ledgerHash, Root: testCtfHash("root"), Header: []byte("{}"), Status: CtfLedgerStatusBuilt})
	seq := epoch
	if !SetCtfLedgerStatus(ctx, key, 1, epoch, ledgerHash, &CtfLedgerStatusUpdate{Status: CtfLedgerStatusFinalized, Seq: &seq}) {
		t.Fatalf("the ledger of epoch %d was not finalized", epoch)
	}
}

// Once an epoch's census is built (owner 2026-12-12, "Short, deletable"): the
// presence of that epoch and every one before goes, and the epoch being
// sampled keeps its own; census members go eight epochs on once their epoch is
// covered; and a deleted account's members go as soon as it is. Epoch 9's
// census has just ended, so only a finalized root covers it. Before, presence
// stayed four epochs after its census and members sixty, a deleted account's
// as long as anyone's.
func TestCtfDataAfterACensusKeepsOnlyWhatItsReadersNeed(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		key := testStDeploymentKey
		liveNetworkId := server.NewId()
		Testing_CreateNetwork(ctx, liveNetworkId, "ctf-retention-"+liveNetworkId.String()[24:], server.NewId())
		// no network row: a deleted account
		deletedNetworkId := server.NewId()
		for epoch := uint64(1); epoch <= 9; epoch++ {
			census, objects, members, pots, exclusions := testCtfCensus(key, epoch)
			census.CensusHash = testCtfHash(fmt.Sprintf("census %d", epoch))
			objects[0].Ref = census.CensusHash
			networkId := liveNetworkId
			if epoch == 5 || epoch == 9 {
				networkId = deletedNetworkId
			}
			if epoch == 9 {
				testCtfRetentionJustEnded(census)
			}
			members[0].NetworkId = &networkId
			if !CreateCtfCensus(ctx, census, objects, members, pots, exclusions) {
				t.Fatalf("the census of epoch %d was not created", epoch)
			}
		}
		testCtfRetentionFinalized(t, key, 1, 8)
		for epoch := uint64(7); epoch <= 10; epoch++ {
			testCtfRetentionPresence(t, key, epoch, server.NewId())
		}

		RemoveCtfDataAfterCensus(ctx, key, 1, 9, newCtfDataConfig(nil))

		for epoch, want := range map[uint64]int{7: 0, 8: 0, 9: 0, 10: 1} {
			if got := len(GetCtfPresences(ctx, key, 1, epoch)); got != want {
				t.Errorf("epoch %d keeps %d presences, want %d", epoch, got, want)
			}
			if got := len(GetCtfPresenceSamples(ctx, key, 1, epoch)); got != want {
				t.Errorf("epoch %d keeps %d samples, want %d", epoch, got, want)
			}
		}
		for epoch := uint64(1); epoch <= 9; epoch++ {
			want := 3
			switch epoch {
			case 1:
				// eight epochs back from epoch 9, and covered
				want = 0
			case 5:
				// the deleted account's member, covered
				want = 2
			}
			if got := len(GetCtfCensusMembers(ctx, key, 1, epoch)); got != want {
				t.Errorf("epoch %d keeps %d members, want %d", epoch, got, want)
			}
		}

		// the deleted account's member of epoch 9 goes once a root covers it
		testCtfRetentionFinalized(t, key, 9, 9)
		connect.AssertEqual(t, RemoveCoveredCtfCensusMembersOfDeletedNetworks(ctx, key, 1), int64(1))
		connect.AssertEqual(t, len(GetCtfCensusMembers(ctx, key, 1, 9)), 2)
		if len(GetCtfCensuses(ctx, key, 1, 1, 9)) != 9 {
			t.Fatal("the retention removed a census")
		}
	})
}

// An account deletion removes its clients' presence at once, its census
// members once their epoch is covered, and its awards' link to the account,
// leaving the awards (owner 2026-12-12). Epoch 7 is covered; epoch 9's census
// has just ended, so it is covered only once a finalized root covers it.
// Another account's rows stay. Before, all of it was kept as settlement
// evidence.
func TestDeletedNetworkCleanupRemovesTheAccountsCtfRows(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		key := testStDeploymentKey
		fixture := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-deleted-"+server.NewId().String()[24:])
		live := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-live-"+server.NewId().String()[24:])
		deletedClientId, liveClientId := fixture.ClientIds[0], live.ClientIds[0]

		testCtfRetentionPresence(t, key, 10, deletedClientId, liveClientId)
		for _, epoch := range []uint64{7, 9} {
			census, objects, members, pots, exclusions := testCtfCensus(key, epoch)
			census.CensusHash = testCtfHash(fmt.Sprintf("census %d", epoch))
			objects[0].Ref = census.CensusHash
			members[0].ClientId, members[0].NetworkId = deletedClientId, &fixture.NetworkId
			members[1].ClientId, members[1].NetworkId = liveClientId, &live.NetworkId
			if epoch == 9 {
				testCtfRetentionJustEnded(census)
			}
			if !CreateCtfCensus(ctx, census, objects, members, pots, exclusions) {
				t.Fatalf("the census of epoch %d was not created", epoch)
			}
		}
		testCtfRetentionFinalized(t, key, 7, 7)
		server.Tx(ctx, func(tx server.PgTx) {
			for rank, owner := range map[int][2]server.Id{1: {deletedClientId, fixture.NetworkId}, 2: {liveClientId, live.NetworkId}} {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO ctf_award (
							deployment_key, no_id, epoch, role, country_code, rank, unit, unit_family,
							client_id, coldkey, slot_rao, pot_rao, deferred, network_id
						)
						VALUES ($1, 1, 7, 1, 'is', $2, $3, 4, $4, $5, 1, 0, false, $6)
					`,
					string(key),
					rank,
					make([]byte, 32),
					owner[0],
					make([]byte, 32),
					owner[1],
				))
			}
		})
		clientMembers := func(clientId server.Id) map[uint64]bool {
			epochs := map[uint64]bool{}
			for _, member := range GetCtfCensusClientMembers(ctx, key, 1, clientId, 1, 10) {
				epochs[member.Epoch] = true
			}
			return epochs
		}
		awardNetworks := func() map[int]*server.Id {
			networks := map[int]*server.Id{}
			for _, award := range GetCtfAwards(ctx, key, 1, 7) {
				networks[award.Rank] = award.NetworkId
			}
			return networks
		}

		deletedNetwork := removeDeletedNetworkFixture(t, fixture)
		result := RemoveDeletedNetworkData(ctx, deletedNetwork, server.NowUtc(), DefaultDeletedNetworkCleanupSettings())
		connect.AssertEqual(t, result.RowCounts["ctf_presence"], int64(1))
		connect.AssertEqual(t, result.RowCounts["ctf_census_member"], int64(1))
		connect.AssertEqual(t, result.RowCounts[DeletedNetworkCleanupUnlinkedCtfAwards], int64(1))

		presences := map[server.Id]bool{}
		for _, presence := range GetCtfPresences(ctx, key, 1, 10) {
			presences[presence.ClientId] = true
		}
		connect.AssertEqual(t, presences, map[server.Id]bool{liveClientId: true})
		// epoch 7 is covered, 9 is not yet
		connect.AssertEqual(t, clientMembers(deletedClientId), map[uint64]bool{9: true})
		connect.AssertEqual(t, clientMembers(liveClientId), map[uint64]bool{7: true, 9: true})
		networks := awardNetworks()
		if len(networks) != 2 || networks[1] != nil || networks[2] == nil || *networks[2] != live.NetworkId {
			t.Fatalf("the awards' networks after the cleanup: %v", networks)
		}

		// epoch 9's member goes once a root covers it
		testCtfRetentionFinalized(t, key, 8, 9)
		connect.AssertEqual(t, RemoveCoveredCtfCensusMembersOfDeletedNetworks(ctx, key, 1), int64(1))
		connect.AssertEqual(t, clientMembers(deletedClientId), map[uint64]bool{})
		connect.AssertEqual(t, clientMembers(liveClientId), map[uint64]bool{7: true, 9: true})
	})
}
