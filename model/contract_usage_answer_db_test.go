// The settlement's answers about a contract's user on a real database: every
// way a contract closes stores one that says what its names say, and an epoch
// read after the names are gone is the epoch read before.
package model

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// Publishes the test's measurement payers, and makes this process read them
// again.
func publishUsageAnswerTestMeasurement(t testing.TB, ctx context.Context, networkIds ...server.Id) map[server.Id]bool {
	t.Helper()
	measurement := map[server.Id]bool{}
	for _, networkId := range networkIds {
		measurement[networkId] = true
	}
	PublishStMeasurementNetworks(ctx, measurement)
	Testing_ForgetContractMeasurementNetworks()
	t.Cleanup(Testing_ForgetContractMeasurementNetworks)
	return measurement
}

// The row the epoch reader reads of a closed contract, with its snapshot.
func readUsageAnswerTestRow(t testing.TB, ctx context.Context, contractId server.Id) (*stEpochUsageRow, *contractUsageSnapshot) {
	t.Helper()
	row := &stEpochUsageRow{contractId: contractId, live: true}
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `
			SELECT provider_usage, close_time,
				CASE WHEN usage_origin_is_source THEN source_network_id WHEN NOT usage_origin_is_source THEN destination_network_id END,
				payer_network_id, create_time, usage_answer
			FROM transfer_contract WHERE contract_id = $1 AND outcome IS NOT NULL
		`, contractId).Scan(&row.data, &row.closedAt, &row.originNetworkId, &row.payerNetworkId, &row.createTime, &row.answer))
	})
	snapshot, err := checkStEpochUsageRow(row, 8)
	if err != nil {
		t.Fatal(err)
	}
	return row, snapshot
}

// Replaces every name of the closed contracts with the zero id, as the unlink
// does and as a close that keeps no name will. A payer that is not the usage
// origin stays, as only it can be counted.
func removeUsageAnswerTestNames(t testing.TB, ctx context.Context) {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			UPDATE transfer_contract SET
				source_id = $1, source_network_id = $1, destination_id = $1, destination_network_id = $1,
				payer_network_id = CASE
					WHEN payer_network_id = CASE WHEN usage_origin_is_source THEN source_network_id ELSE destination_network_id END THEN $1
					ELSE payer_network_id END
			WHERE outcome IS NOT NULL AND usage_answer IS NOT NULL
		`, server.Id{}))
	})
}

// Real contracts, closed by every path that writes an outcome:
//   - two final reports, funded, to another network;
//   - the same within one network, whose receiver's share is the pool's;
//   - within one network without a balance;
//   - within a declared measurement network;
//   - a return contract, whose usage origin is its destination;
//   - checkpoints only, at the deadline, from the proof the expiry retained;
//   - checkpoints only, at the deadline, without one;
//   - a funded one whose billing fails, which the forced close quarantines.
//
// Each stores the answer its names give, and the epoch is the same bytes read
// from the names, and from the answers once the names are gone.
func TestContractCloseStoresTheUsageAnswer(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		start := server.NowUtc().Add(-time.Minute)
		userNetwork, providerNetwork, ownNetwork, testNetwork, brokeNetwork := server.NewId(), server.NewId(), server.NewId(), server.NewId(), server.NewId()
		id := contractPayoutTestId
		user, provider, ownUser, ownProvider, testUser, testProvider, brokeUser := id(1), id(2), id(3), id(4), id(5), id(6), id(7)
		addContractPayoutTestClients(ctx, map[server.Id]server.Id{user: userNetwork, provider: providerNetwork, ownUser: ownNetwork, ownProvider: ownNetwork,
			testUser: testNetwork, testProvider: testNetwork, brokeUser: brokeNetwork})
		for _, networkId := range []server.Id{userNetwork, ownNetwork, testNetwork, brokeNetwork} {
			addContractPayoutTestBalance(ctx, networkId, 1_000_000)
		}
		measurement := publishUsageAnswerTestMeasurement(t, ctx, testNetwork)

		funded := func(sourceNetwork server.Id, source server.Id, destinationNetwork server.Id, destination server.Id) server.Id {
			t.Helper()
			escrow, err := CreateTransferEscrow(ctx, sourceNetwork, source, destinationNetwork, destination, 1000)
			if err != nil {
				t.Fatal(err)
			}
			return escrow.ContractId
		}
		report := func(contractId server.Id, checkpoint bool, bytes ByteCount, clientIds ...server.Id) {
			t.Helper()
			for _, clientId := range clientIds {
				if err := CloseContract(ctx, contractId, clientId, bytes, checkpoint); err != nil {
					t.Fatal(err)
				}
			}
		}
		atDeadline := func(contractId server.Id) {
			t.Helper()
			if _, err := ReconcileContractAtDeadline(ctx, contractId, server.NowUtc()); err != nil {
				t.Fatal(err)
			}
		}
		want := map[string]*contractUsageAnswer{}
		contractIds := map[string]server.Id{}
		add := func(name string, contractId server.Id, answer contractUsageAnswer) {
			contractIds[name], want[name] = contractId, &answer
		}

		cross := funded(userNetwork, user, providerNetwork, provider)
		report(cross, false, 700, user, provider)
		add("funded, another network", cross, contractUsageAnswer{funding: contractUsageFunded, payerIsOrigin: true})

		own := funded(ownNetwork, ownUser, ownNetwork, ownProvider)
		report(own, false, 701, ownUser, ownProvider)
		add("funded, own network", own, contractUsageAnswer{funding: contractUsageFunded, payerIsOrigin: true, ownShares: 1})

		free, err := CreateContractNoEscrow(ctx, ownNetwork, ownUser, ownNetwork, ownProvider, 1000)
		if err != nil {
			t.Fatal(err)
		}
		report(free, false, 702, ownUser, ownProvider)
		add("unfunded, own network", free, contractUsageAnswer{funding: contractUsageUnfunded, ownShares: 1})

		test := funded(testNetwork, testUser, testNetwork, testProvider)
		report(test, false, 703, testUser, testProvider)
		add("a measurement payer", test, contractUsageAnswer{funding: contractUsageMeasurement, payerIsOrigin: true, ownShares: 1})

		forward := funded(userNetwork, user, providerNetwork, provider)
		returnId, _, err := CreateCompanionContract(ctx, providerNetwork, provider, userNetwork, user, 1000, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		report(returnId, false, 704, provider, user)
		add("a return contract", returnId, contractUsageAnswer{funding: contractUsageFunded, payerIsOrigin: true})

		report(forward, true, 705, user, provider)
		server.Tx(ctx, func(tx server.PgTx) {
			_, err := prepareContractExpiryInTx(ctx, tx, forward, server.NowUtc().Add(time.Hour))
			server.Raise(err)
		})
		atDeadline(forward)
		add("the deadline, from a retained proof", forward, contractUsageAnswer{funding: contractUsageFunded, payerIsOrigin: true})

		late := funded(ownNetwork, ownUser, ownNetwork, ownProvider)
		report(late, true, 706, ownUser, ownProvider)
		atDeadline(late)
		add("the deadline", late, contractUsageAnswer{funding: contractUsageFunded, payerIsOrigin: true, ownShares: 1})

		broke := funded(brokeNetwork, brokeUser, providerNetwork, provider)
		report(broke, true, 707, brokeUser, provider)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM transfer_balance WHERE network_id=$1`, brokeNetwork))
		})
		// its billing error is reported, and the contract closes all the same
		_, _ = ForceCloseOpenContractIds(ctx, server.NowUtc().Add(time.Hour), 10, 1, 0, 0)
		add("a forced close whose billing fails", broke, contractUsageAnswer{funding: contractUsageFunded, payerIsOrigin: true})

		for name, contractId := range contractIds {
			row, snapshot := readUsageAnswerTestRow(t, ctx, contractId)
			if row.answer == nil {
				t.Errorf("%s: no answer", name)
				continue
			}
			answer, err := decodeContractUsageAnswer(*row.answer, len(snapshot.Providers))
			if err != nil || *answer != *want[name] {
				t.Errorf("%s: answered %+v, %v, want %+v", name, answer, err, *want[name])
			}
			if snapshot.ByteCount == 0 {
				t.Errorf("%s: the fixture has no usage", name)
			}
			if _, compared, err := stContractOriginOf(row, snapshot, measurement); err != nil || compared != stUsageAnswerSame {
				t.Errorf("%s: the answer compares %q with the names, %v", name, compared, err)
			}
		}

		end := server.NowUtc().Add(time.Minute)
		epoch := func() string {
			t.Helper()
			amendment := StExtenderAmendment{FirstEpoch: 8}
			usages, pool, err := GetStEpochAmendedUsageAtEpoch(ctx, 8, start, end, amendment, measurement)
			if err != nil {
				t.Fatal(err)
			}
			// the epoch's rows as its record encodes them
			return string(encodeUsageAnswerTestEpoch(t, usages, pool))
		}
		before := epoch()
		removeUsageAnswerTestNames(t, ctx)
		for name, contractId := range contractIds {
			if row, _ := readUsageAnswerTestRow(t, ctx, contractId); row.named() {
				t.Errorf("%s still names its user", name)
			}
		}
		if after := epoch(); after != before {
			t.Fatalf("without the names the epoch reads\n%s\nwith them\n%s", after, before)
		}
	})
}

func encodeUsageAnswerTestEpoch(t testing.TB, usages []*StProviderUsage, pool *StEpochExtenderPool) []byte {
	t.Helper()
	reader := newStEpochAmendedUsage(8, StExtenderAmendment{FirstEpoch: 8}, nil)
	for _, usage := range usages {
		copied := *usage
		reader.clientIdUsages[usage.ClientId] = &copied
	}
	// the count of payers is a set's size in the reader and a number in its
	// result, so the result's is put back
	reader.pool = *pool
	return []byte(usageAnswerTestResult(t, reader, newStEpochRelayReader(8, StExtenderAmendment{FirstEpoch: 8}, nil)) + " payers " + string(rune('0'+pool.Payers)))
}

// The epoch reader reads the payer the row stores, not one the settlement
// resolves for billing: an escrowed contract whose row lacks its payer is
// unfunded to the reader, and so it is in the answer.
func TestContractUsageAnswerTakesTheStoredPayer(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId := server.NewId()
		user, provider := contractPayoutTestId(1), contractPayoutTestId(2)
		addContractPayoutTestClients(ctx, map[server.Id]server.Id{user: networkId, provider: networkId})
		addContractPayoutTestBalance(ctx, networkId, 1000)
		publishUsageAnswerTestMeasurement(t, ctx)
		escrow, err := CreateTransferEscrow(ctx, networkId, user, networkId, provider, 1000)
		if err != nil {
			t.Fatal(err)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET payer_network_id = NULL WHERE contract_id = $1`, escrow.ContractId))
		})
		for _, clientId := range []server.Id{user, provider} {
			if err := CloseContract(ctx, escrow.ContractId, clientId, 500, false); err != nil {
				t.Fatal(err)
			}
		}
		row, snapshot := readUsageAnswerTestRow(t, ctx, escrow.ContractId)
		if _, compared, err := stContractOriginOf(row, snapshot, nil); err != nil || compared != stUsageAnswerSame {
			t.Fatalf("the answer compares %q with the row, %v", compared, err)
		}
		if answer, err := decodeContractUsageAnswer(*row.answer, len(snapshot.Providers)); err != nil || answer.funding != contractUsageUnfunded {
			t.Fatalf("a contract whose row names no payer: %+v, %v", answer, err)
		}
	})
}

// Until the measurement payers were published once, nothing says which payers
// measure, and a close stores no answer; its names stay the only source. The
// published set reaches a process within its refresh interval, by an injected
// one here, and writing the same set again changes nothing.
func TestContractUsageAnswerNeedsThePublishedMeasurementPayers(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		Testing_ForgetContractMeasurementNetworks()
		t.Cleanup(Testing_ForgetContractMeasurementNetworks)
		networkId := server.NewId()
		user, provider := contractPayoutTestId(1), contractPayoutTestId(2)
		addContractPayoutTestClients(ctx, map[server.Id]server.Id{user: networkId, provider: networkId})
		addContractPayoutTestBalance(ctx, networkId, 10_000)
		closeOne := func() *stEpochUsageRow {
			t.Helper()
			escrow, err := CreateTransferEscrow(ctx, networkId, user, networkId, provider, 1000)
			if err != nil {
				t.Fatal(err)
			}
			for _, clientId := range []server.Id{user, provider} {
				if err := CloseContract(ctx, escrow.ContractId, clientId, 500, false); err != nil {
					t.Fatal(err)
				}
			}
			row, _ := readUsageAnswerTestRow(t, ctx, escrow.ContractId)
			return row
		}
		if row := closeOne(); row.answer != nil {
			t.Fatalf("answered %d before any payer was published", *row.answer)
		}

		clock := time.Now()
		process := newContractTxCache(defaultContractTxCacheSettings(), readStMeasurementNetworks)
		process.now = func() time.Time { return clock }
		read := func() (set *contractMeasurementNetworkSet) {
			server.Tx(ctx, func(tx server.PgTx) {
				set = process.get(ctx, tx)
			})
			return
		}
		PublishStMeasurementNetworks(ctx, map[server.Id]bool{})
		if set := read(); !set.published || len(set.networkIds) != 0 {
			t.Fatalf("an empty published set reads %+v", set)
		}
		updateTime := func() (updated time.Time) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT update_time FROM st_measurement_networks`).Scan(&updated))
			})
			return
		}
		PublishStMeasurementNetworks(ctx, map[server.Id]bool{networkId: true, server.NewId(): false})
		published := updateTime()
		PublishStMeasurementNetworks(ctx, map[server.Id]bool{networkId: true})
		if again := updateTime(); !again.Equal(published) {
			t.Fatal("the same set was written again")
		}
		clock = clock.Add(defaultContractTxCacheSettings().RefreshInterval - time.Nanosecond)
		if set := read(); len(set.networkIds) != 0 {
			t.Fatalf("read again before its interval: %+v", set)
		}
		clock = clock.Add(time.Nanosecond)
		if set := read(); !set.published || len(set.networkIds) != 1 || !set.networkIds[networkId] {
			t.Fatalf("the published set reads %+v", set)
		}
		Testing_ForgetContractMeasurementNetworks()
		row := closeOne()
		if row.answer == nil {
			t.Fatal("no answer once the payers are published")
		}
		if answer, err := decodeContractUsageAnswer(*row.answer, 1); err != nil || answer.funding != contractUsageMeasurement {
			t.Fatalf("a declared payer's contract: %+v, %v", answer, err)
		}
	})
}

// A sliced read with extender parties gives the same rows, pool and relay
// bytes from the names and, once they are gone, from the answers. The fixture
// is the relay read's: own, other, unfunded, measurement and archived
// contracts, before, in and after the window.
func TestStEpochSlicesReadTheSameWithoutNames(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		start := time.Date(2026, 11, 27, 18, 25, 0, 0, time.UTC)
		end := start.Add(3 * time.Hour)
		id := contractPayoutTestId
		measurement := map[server.Id]bool{id(109): true}
		outcome := stRelayDbOutcome("settled")
		type contract struct {
			origin server.Id
			payer  *server.Id
			hops   []ContractParticipant
			bytes  ByteCount
			after  time.Duration
		}
		own, other, test := id(101), id(102), id(109)
		extender := ContractParticipant{ClientId: id(20), NetworkId: id(120)}
		for _, c := range []contract{
			{origin: own, payer: &own, hops: []ContractParticipant{{ClientId: id(1), NetworkId: own}, extender}, bytes: 1001, after: time.Minute},
			{origin: other, payer: &other, hops: []ContractParticipant{{ClientId: id(1), NetworkId: own}, extender}, bytes: 2003, after: 70 * time.Minute},
			{origin: other, payer: &other, hops: []ContractParticipant{{ClientId: id(2), NetworkId: other}}, bytes: 3001, after: 80 * time.Minute},
			{origin: own, hops: []ContractParticipant{{ClientId: id(1), NetworkId: own}, extender}, bytes: 401, after: 90 * time.Minute},
			{origin: test, payer: &test, hops: []ContractParticipant{{ClientId: id(9), NetworkId: test}, extender}, bytes: 501, after: 130 * time.Minute},
			{origin: other, payer: &other, hops: []ContractParticipant{{ClientId: id(1), NetworkId: own}}, bytes: 0, after: 131 * time.Minute},
			{origin: own, payer: &other, hops: []ContractParticipant{{ClientId: id(3), NetworkId: own}, extender}, bytes: 601, after: 170 * time.Minute},
		} {
			snapshot, err := newContractUsageSnapshot(c.bytes, c.hops)
			if err != nil {
				t.Fatal(err)
			}
			parties := []server.Id{}
			for _, hop := range c.hops {
				if hop == extender {
					parties = append(parties, hop.ClientId)
				}
			}
			contractId := addStRelayDbContract(t, ctx, stRelayDbContract{created: start.Add(c.after - 5*time.Minute), closed: start.Add(c.after), outcome: outcome,
				origin: c.origin, payer: c.payer, providers: snapshot.Providers, parties: parties})
			answer := newContractUsageAnswer(&contractUsageOrigin{networkId: c.origin, payerNetworkId: c.payer}, snapshot.Providers, measurement).encode()
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET usage_answer = $2 WHERE contract_id = $1`, contractId, answer))
			})
		}
		amendment := StExtenderAmendment{FirstEpoch: 8}
		relaySettings := DefaultStEpochRelaySettings()
		read := func(span time.Duration) string {
			t.Helper()
			usages, pool, err := GetStEpochAmendedUsageInSlices(ctx, 8, start, end, amendment, measurement, StEpochUsageSlices{Span: span, Attempts: 1})
			if err != nil {
				t.Fatal(err)
			}
			relay, err := GetStEpochExtenderRelay(ctx, 8, start, end, amendment, measurement, relaySettings)
			if err != nil {
				t.Fatal(err)
			}
			if relay.Contracts == 0 || pool.Contracts == 0 || pool.UnfundedContracts == 0 || pool.MeasurementContracts == 0 || pool.Payers != 2 {
				t.Fatalf("the fixture misses a case: pool %+v, relay %+v", pool, relay)
			}
			clientIds := []server.Id{}
			for clientId := range relay.ClientIdRelayBytes {
				clientIds = append(clientIds, clientId)
			}
			slices.SortFunc(clientIds, func(a, b server.Id) int { return a.Cmp(b) })
			result := string(encodeUsageAnswerTestEpoch(t, usages, pool))
			for _, clientId := range clientIds {
				result += " " + clientId.String() + ByteCountHumanReadable(relay.ClientIdRelayBytes[clientId])
			}
			return result
		}
		whole, sliced := read(0), read(time.Hour)
		if whole != sliced {
			t.Fatalf("the sliced read differs from the whole one:\n%s\n%s", sliced, whole)
		}
		removeUsageAnswerTestNames(t, ctx)
		for _, span := range []time.Duration{0, time.Hour, 7 * time.Minute} {
			if got := read(span); got != whole {
				t.Fatalf("without names, in slices of %s:\n%s\nwith them\n%s", span, got, whole)
			}
		}
	})
}
