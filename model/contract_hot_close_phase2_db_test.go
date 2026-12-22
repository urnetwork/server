package model

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"

	"github.com/urfoundation/sn/payoutartifact"
)

// The phase 2 readers of the side tables of a HOT contract close
// (docs/HOT-CONTRACT-CLOSE.md): the companion origin and pair reads, the
// removed client's contracts, the probe shard's, a payer's due summary and
// digest, the two closure scans, an epoch's usage and the zero carry judge.
// Each returns the same rows from its side statement as from its previous one,
// with the replaced indexes and without them, and the state row alone moves
// it. The database, its operator's step and the comparison are
// contract_hot_close_db_test.go's.

// One contract of the phase 2 fixture, moved to its state by the statement
// shape its writer uses.
type contractHotClosePhase2Contract struct {
	source, destination               server.Id
	sourceNetwork, destinationNetwork server.Id
	payer                             *server.Id
	// before now
	created time.Duration
	// after now; negative is past
	expires   time.Duration
	companion bool
	byteCount int64
	// the outcome it closes with, before now; "" leaves it open
	outcome ContractOutcome
	closed  time.Duration
	// disputed at the closed time instead
	dispute bool
	// it has an escrow
	escrow bool
	// final reports
	sourceFinal, destinationFinal bool
}

func contractHotClosePhase2Insert(t testing.TB, ctx context.Context, now time.Time, contract contractHotClosePhase2Contract) server.Id {
	t.Helper()
	contractId := contractIdMintedAt(now.Add(-contract.created))
	server.Tx(ctx, func(tx server.PgTx) {
		var companionContractId *server.Id
		if contract.companion {
			origin := server.NewId()
			companionContractId = &origin
		}
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO transfer_contract (
				contract_id, source_network_id, source_id, destination_network_id, destination_id,
				payer_network_id, transfer_byte_count, companion_contract_id, create_time, expiration_time
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		`, contractId, contract.sourceNetwork, contract.source, contract.destinationNetwork, contract.destination,
			contract.payer, contract.byteCount, companionContractId, now.Add(-contract.created), now.Add(contract.expires)))
		if contract.escrow {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO transfer_escrow (contract_id, balance_id, balance_byte_count) VALUES ($1, $2, $3)`,
				contractId, server.NewId(), contract.byteCount))
		}
		for party, final := range map[string]bool{ContractPartySource: contract.sourceFinal, ContractPartyDestination: contract.destinationFinal} {
			if final {
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO contract_close (contract_id, party, used_transfer_byte_count, close_time, checkpoint) VALUES ($1, $2, 0, $3, false)
				`, contractId, party, now.Add(-time.Minute)))
			}
		}
	})
	server.Tx(ctx, func(tx server.PgTx) {
		switch {
		case contract.dispute:
			server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET dispute = true, close_time = $2 WHERE contract_id = $1 AND outcome IS NULL`,
				contractId, now.Add(-contract.closed)))
		case contract.outcome != "":
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE transfer_contract SET outcome = $2, close_time = $3, provider_usage = $4, dispute = false
				WHERE contract_id = $1 AND outcome IS NULL
			`, contractId, contract.outcome, now.Add(-contract.closed), contractIdDayFixtureUsage))
		}
	})
	return contractId
}

// A pair of clients whose origins the companion reads choose from, plain and
// chained alike.
type contractHotCloseOriginPair struct {
	name                string
	source, destination server.Id
	// the earliest eligible plain and chained origin; nil when the pair has
	// none
	plain, chained *server.Id
}

type contractHotClosePhase2Fixture struct {
	*contractHotCloseFixture
	sourceNetwork, destinationNetwork server.Id
	pairs                             []*contractHotCloseOriginPair
	shardKey                          ProberShardKey
	shardNetworkId                    server.Id
	settledShardNetworkId             server.Id
	zeroCarryClientIds                []server.Id
}

// The phase 1 fixture with the rows the phase 2 readers distinguish.
func contractHotClosePhase2TestFixture(t testing.TB, ctx context.Context) *contractHotClosePhase2Fixture {
	t.Helper()
	f := &contractHotClosePhase2Fixture{
		contractHotCloseFixture: contractHotCloseTestFixture(t, ctx),
		sourceNetwork:           server.NewId(),
		destinationNetwork:      server.NewId(),
		shardKey:                ProberShardKey{TaskId: server.NewId(), Epoch: server.NewId()},
		shardNetworkId:          server.NewId(),
		settledShardNetworkId:   server.NewId(),
	}
	insert := func(contract contractHotClosePhase2Contract) server.Id {
		return contractHotClosePhase2Insert(t, ctx, f.now, contract)
	}
	ago := func(minutes int) time.Duration { return time.Duration(minutes) * time.Minute }

	// the origin pairs: each open and lingering row by its age, the lingering
	// ones closed inside their deadline
	for _, shape := range []struct {
		name            string
		open, lingering []int
	}{
		{name: "an open origin first", open: []int{20, 10}, lingering: []int{15}},
		{name: "a lingering origin first", open: []int{8}, lingering: []int{25, 12}},
		{name: "open origins only", open: []int{9, 7}},
		{name: "a lingering origin only", lingering: []int{9}},
		{name: "no eligible origin"},
	} {
		pair := &contractHotCloseOriginPair{name: shape.name, source: server.NewId(), destination: server.NewId()}
		f.pairs = append(f.pairs, pair)
		for _, companion := range []bool{false, true} {
			base := contractHotClosePhase2Contract{
				source: pair.source, destination: pair.destination,
				sourceNetwork: f.sourceNetwork, destinationNetwork: f.destinationNetwork,
				payer: &f.sourceNetwork, companion: companion, escrow: true,
			}
			if companion {
				// a chained origin's payer is its own destination
				base.payer = &f.destinationNetwork
			}
			earliest := 0
			var earliestId *server.Id
			add := func(age int, contract contractHotClosePhase2Contract) {
				contract.created = ago(age)
				contract.expires = ago(40)
				contract.byteCount = int64(100 * age)
				contractId := insert(contract)
				if earliest < age {
					earliest = age
					earliestId = &contractId
				}
			}
			for _, age := range shape.open {
				add(age, base)
			}
			for _, age := range shape.lingering {
				closed := base
				closed.outcome = ContractOutcomeSettled
				closed.closed = ago(age - 1)
				add(age, closed)
			}
			if companion {
				pair.chained = earliestId
			} else {
				pair.plain = earliestId
			}
			// never an origin: an open contract past its deadline, one whose
			// close is older than the linger, and one closed past its deadline
			expired := base
			expired.created, expired.expires, expired.byteCount = ago(70), -ago(10), 7000
			insert(expired)
			old := base
			old.created, old.expires, old.byteCount, old.outcome, old.closed = ago(58), ago(2), 5800, ContractOutcomeSettled, ago(50)
			insert(old)
			late := base
			late.created, late.expires, late.byteCount, late.outcome, late.closed = ago(66), -ago(6), 6600, ContractOutcomeSettled, ago(3)
			insert(late)
		}
	}
	// the first pair also has a disputed origin, which lingers as a close
	// does, an escrow with a report and a contract without an escrow; and a
	// contract to the pair's source, for the removed client's other direction
	first := f.pairs[0]
	base := contractHotClosePhase2Contract{
		source: first.source, destination: first.destination,
		sourceNetwork: f.sourceNetwork, destinationNetwork: f.destinationNetwork,
		payer: &f.sourceNetwork, expires: ago(30), escrow: true,
	}
	disputed := base
	disputed.created, disputed.byteCount, disputed.dispute, disputed.closed = ago(5), 900, true, ago(4)
	insert(disputed)
	reported := base
	reported.created, reported.byteCount, reported.sourceFinal = ago(6), 60, true
	insert(reported)
	unescrowed := base
	unescrowed.created, unescrowed.byteCount, unescrowed.escrow = ago(4), 40, false
	insert(unescrowed)
	back := base
	back.source, back.destination = first.destination, server.NewId()
	back.created, back.byteCount = ago(3), 30
	insert(back)
	back.source, back.destination = server.NewId(), first.source
	insert(back)

	// the prober: the destination network pays the chained origins, so their
	// reservation is the maximum
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `INSERT INTO prober_identity (singleton, network_id, client_id) VALUES (true, $1, $2)
			ON CONFLICT (singleton) DO UPDATE SET network_id = excluded.network_id, client_id = excluded.client_id`, f.destinationNetwork, server.NewId()))
		for index, run := range []struct {
			key       ProberShardKey
			networkId server.Id
		}{
			{key: f.shardKey, networkId: f.shardNetworkId},
			{key: ProberShardKey{TaskId: server.NewId(), Epoch: server.NewId()}, networkId: f.settledShardNetworkId},
		} {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO prober_shard_run (task_id, epoch, shard_index, shard_count, network_id, user_id, client_id, device_id, balance_id, state, create_time, deadline, next_cleanup_time)
				VALUES ($1, $2, $3, 4, $4, $5, $6, $7, $8, 'draining', $9, $9, $9)
			`, run.key.TaskId, run.key.Epoch, index, run.networkId, server.NewId(), server.NewId(), server.NewId(), server.NewId(), f.now))
		}
	})
	shard := contractHotClosePhase2Contract{
		source: server.NewId(), destination: server.NewId(), sourceNetwork: f.shardNetworkId, destinationNetwork: server.NewId(),
		payer: &f.shardNetworkId, created: ago(11), expires: ago(20), byteCount: 11,
	}
	for _, reports := range [][2]bool{{true, true}, {true, false}, {false, false}, {true, true}} {
		contract := shard
		contract.sourceFinal, contract.destinationFinal = reports[0], reports[1]
		insert(contract)
	}
	shardDisputed := shard
	shardDisputed.sourceFinal, shardDisputed.destinationFinal, shardDisputed.dispute, shardDisputed.closed = true, true, true, ago(2)
	insert(shardDisputed)
	shardSettled := shard
	shardSettled.sourceFinal, shardSettled.destinationFinal, shardSettled.outcome, shardSettled.closed = true, true, ContractOutcomeSettled, ago(2)
	insert(shardSettled)
	shardSettled.payer = &f.settledShardNetworkId
	insert(shardSettled)

	// a canceled contract closed inside the epoch's window
	canceled := base
	canceled.source, canceled.destination, canceled.created, canceled.byteCount = server.NewId(), server.NewId(), ago(30), 31
	canceled.outcome, canceled.closed = "canceled", ago(14)
	insert(canceled)

	// the zero carry judge's candidates: one busy past the read limit with a
	// carrying contract among the older ones, one with idle sessions,
	// companions and other uncounted contracts, one with nothing in its window
	networkIds := zeroCarryTestNetworks(ctx, 3)
	young := zeroCarryTestNetworksCreated(ctx, 1, f.now.Add(-24*time.Hour))
	busy := &egressTestProvider{clientId: server.NewId(), networkId: server.NewId()}
	mixed := &egressTestProvider{clientId: server.NewId(), networkId: server.NewId()}
	quiet := &egressTestProvider{clientId: server.NewId(), networkId: server.NewId()}
	for i := range 4 {
		zeroCarryTestContractsWith(ctx, t, busy, networkIds, 1, zeroCarryTestContract{closedAgo: ago(10 * (i + 1))})
	}
	zeroCarryTestContractsWith(ctx, t, busy, networkIds[:1], 1, zeroCarryTestContract{byteCount: 4096, closedAgo: ago(95)})
	zeroCarryTestContractsWith(ctx, t, busy, young, 1, zeroCarryTestContract{byteCount: 1, closedAgo: ago(96)})
	for i, contract := range []zeroCarryTestContract{
		{sourceReport: "idle"},
		{sourceReport: "unacked"},
		{sourceReport: "idle_checkpoint"},
		{companion: true},
		{unconfirmed: true},
		{byteCount: 12},
		// created before the window, closed inside it
		{openFor: ProviderZeroCarryWindow},
	} {
		contract.closedAgo = ago(7 * (i + 1))
		zeroCarryTestContractsWith(ctx, t, mixed, networkIds[:1], 1, contract)
	}
	zeroCarryTestContractsWith(ctx, t, quiet, networkIds, 1, zeroCarryTestContract{closedAgo: ProviderZeroCarryWindow + ago(30)})
	f.zeroCarryClientIds = []server.Id{busy.clientId, mixed.clientId, quiet.clientId, server.NewId()}
	return f
}

// Every phase 2 reader over the fixture, with its previous statement.
func contractHotClosePhase2TestReaders(f *contractHotClosePhase2Fixture) []contractHotCloseTestReader {
	render := func(statement string) string {
		return unexpiredContractDaysAt(f.now).render(statement)
	}
	closeFloor := f.now.Add(-45 * time.Minute)
	allIds := server.Id{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	readers := []contractHotCloseTestReader{}
	rows := func(id *server.Id) int {
		if id == nil {
			return 0
		}
		return 1
	}
	for _, pair := range f.pairs {
		for _, origin := range []struct {
			path       string
			statements *companionOriginStatements
		}{
			{path: "from the lingering set", statements: companionOriginLingerStatements},
			{path: "from the closed pair range", statements: companionOriginLegacyStatements},
		} {
			add := func(name string, legacy string, side string, minRows int, args ...any) {
				readers = append(readers, contractHotCloseTestReader{
					name: fmt.Sprintf("%s, %s, %s", name, pair.name, origin.path), legacy: render(legacy), side: render(side), args: args, minRows: minRows,
				})
			}
			side := companionOriginOpenSetStatements
			add("companion origin exists", origin.statements.exists, side.exists, 1, pair.source, pair.destination, closeFloor)
			add("zero escrow plain origin", origin.statements.zeroEscrowPlainOrigin, side.zeroEscrowPlainOrigin, rows(pair.plain), pair.source, pair.destination, closeFloor)
			// the companion's own source and destination networks, reversed
			add("zero escrow chained origin", origin.statements.zeroEscrowChainedOrigin, side.zeroEscrowChainedOrigin, rows(pair.chained),
				pair.source, pair.destination, closeFloor, f.destinationNetwork, f.sourceNetwork)
			// a request the origin covers, and one that reads the prober's
			// maximum
			for _, requested := range []ByteCount{17, math.MaxInt64} {
				add(fmt.Sprintf("plain origin for %d bytes", requested), origin.statements.plainOrigin, side.plainOrigin, rows(pair.plain),
					pair.source, pair.destination, closeFloor, f.destinationNetwork, requested)
				// before the inherited payer's handoff, and after it
				for _, payer := range []server.Id{f.sourceNetwork, f.destinationNetwork} {
					add(fmt.Sprintf("chained origin for %d bytes, handed off %t", requested, payer == f.destinationNetwork), origin.statements.chainedOrigin, side.chainedOrigin, rows(pair.chained),
						pair.source, pair.destination, closeFloor, payer, f.destinationNetwork, f.sourceNetwork, requested)
				}
			}
		}
		readers = append(readers, contractHotCloseTestReader{
			name: "open transfer escrows, " + pair.name, legacy: render(openTransferEscrowsSql), side: render(openTransferEscrowsSideSql),
			args: []any{pair.source, pair.destination, ByteCount(1500)}, unordered: true,
		})
	}
	first := f.pairs[0]
	readers = append(readers,
		contractHotCloseTestReader{name: "open transfer escrows, a larger bound", legacy: render(openTransferEscrowsSql), side: render(openTransferEscrowsSideSql),
			args: []any{first.source, first.destination, ByteCount(1 << 20)}, minRows: 3, unordered: true},
		contractHotCloseTestReader{name: "a removed client's open contracts", legacy: render(removedClientOpenContractsSql), side: render(removedClientOpenContractsSideSql),
			args: []any{first.source, clientRemovedOpenContractLimit}, minRows: 4, unordered: true},
		contractHotCloseTestReader{name: "a removed destination's open contracts", legacy: render(removedClientOpenContractsSql), side: render(removedClientOpenContractsSideSql),
			args: []any{first.destination, clientRemovedOpenContractLimit}, minRows: 4, unordered: true},
		contractHotCloseTestReader{name: "the shard's reported contracts", legacy: proberShardReportedContractsSql, side: proberShardReportedContractsSideSql,
			args: []any{f.shardKey.TaskId, f.shardKey.Epoch, ContractPartySource, ContractPartyDestination}, minRows: 3},
		contractHotCloseTestReader{name: "the shard's unresolved contracts", legacy: proberShardHasUnresolvedContractsSql, side: proberShardHasUnresolvedContractsSideSql,
			args: []any{f.shardNetworkId}, minRows: 1},
		contractHotCloseTestReader{name: "a settled shard's unresolved contracts", legacy: proberShardHasUnresolvedContractsSql, side: proberShardHasUnresolvedContractsSideSql,
			args: []any{f.settledShardNetworkId}, minRows: 1},
		contractHotCloseTestReader{name: "the startup closure page", legacy: unresolvedContractExpirationPageSql, side: unresolvedContractExpirationPageSideSql,
			args: []any{1000, server.Id{}}, minRows: 20},
		contractHotCloseTestReader{name: "a short startup closure page", legacy: unresolvedContractExpirationPageSql, side: unresolvedContractExpirationPageSideSql,
			args: []any{3, f.openLegacyDue}, minRows: 3},
		contractHotCloseTestReader{name: "the synchronous closure page", legacy: synchronousContractClosurePageSql, side: synchronousContractClosurePageSideSql,
			args: []any{server.Id{}, f.now.Add(-8 * time.Minute), 1000}, minRows: 10},
		contractHotCloseTestReader{name: "the synchronous closure page's end", legacy: synchronousContractClosurePageSql, side: synchronousContractClosurePageSideSql,
			args: []any{allIds, f.now, 1000}},
	)
	for _, payer := range []struct {
		name      string
		networkId server.Id
	}{
		{name: "a payer's", networkId: f.payerA},
		{name: "a legacy payer's", networkId: f.payerB},
		{name: "the prober's", networkId: f.destinationNetwork},
		{name: "an unknown payer's", networkId: server.NewId()},
	} {
		readers = append(readers,
			contractHotCloseTestReader{name: payer.name + " due summary", legacy: payerDueContractsSummarySql, side: payerDueContractsSummarySideSql,
				args: []any{payer.networkId, f.now, f.now.Add(-DefaultContractExpiration), DefaultContractExpiration.Seconds()}, minRows: 1},
			contractHotCloseTestReader{name: payer.name + " due digest", legacy: payerDueContractsDigestSql, side: payerDueContractsDigestSideSql,
				args: []any{payer.networkId, f.now, f.now.Add(-DefaultContractExpiration)}, minRows: 1},
		)
	}
	readers = append(readers, contractHotClosePhase2TestEpochReaders(f.now.Add(-2*time.Hour), f.now.Add(time.Minute), 10)...)
	readers = append(readers, contractHotClosePhase2TestEpochReaders(f.now.Add(-17*time.Minute), f.now.Add(-10*time.Minute), 1)...)
	froms := []time.Time{}
	for range f.zeroCarryClientIds {
		froms = append(froms, f.now.Add(-ProviderZeroCarryWindow))
	}
	floor := providerZeroCarryContractIdFloor(f.now.Add(-ProviderZeroCarryWindow))
	for _, limit := range []int{5, 1000} {
		readers = append(readers, contractHotCloseTestReader{
			name: fmt.Sprintf("zero carry evidence, %d contracts", limit), legacy: providerZeroCarryEvidenceSql(), side: providerZeroCarryEvidenceSideSql(),
			args: []any{f.zeroCarryClientIds, froms, f.now, floor, limit}, minRows: 4, unordered: true,
		})
		for _, older := range []int{3, 100} {
			readers = append(readers, contractHotCloseTestReader{
				name:   fmt.Sprintf("zero carry confirmation, %d contracts and %d older", limit, older),
				legacy: providerZeroCarryConfirmationSql(), side: providerZeroCarryConfirmationSideSql(),
				args: []any{f.zeroCarryClientIds, froms, f.now, floor, limit, older}, minRows: 4, unordered: true,
			})
		}
	}
	return readers
}

// The epoch's reads of a window with at least minRows credited contracts.
func contractHotClosePhase2TestEpochReaders(start time.Time, end time.Time, minRows int) []contractHotCloseTestReader {
	window := fmt.Sprintf(" of %s", end.Sub(start))
	args := []any{start, end}
	return []contractHotCloseTestReader{
		{name: "epoch usage" + window, legacy: stEpochProviderUsageSql, side: stEpochProviderUsageSideSql, args: args, minRows: minRows, unordered: true},
		{name: "whole epoch usage" + window, legacy: stEpochProviderUsageSql, side: stEpochProviderUsageWholeSideSql, args: args, minRows: minRows, unordered: true},
		{name: "amended epoch usage" + window, legacy: stEpochAmendedUsageSql, side: stEpochAmendedUsageSideSql, args: args, minRows: minRows, unordered: true},
		{name: "whole amended epoch usage" + window, legacy: stEpochAmendedUsageSql, side: stEpochAmendedUsageWholeSideSql, args: args, minRows: minRows, unordered: true},
		{name: "epoch usage bound" + window, legacy: stEpochProviderUsageBoundSql, side: stEpochProviderUsageBoundSideSql, args: []any{start, end, 1 << 20}, minRows: 1},
		{name: "epoch usage bound of 2" + window, legacy: stEpochProviderUsageBoundSql, side: stEpochProviderUsageBoundSideSql, args: []any{start, end, 2}, minRows: 1},
		// the credited rows, then the window's inventory
		{name: "epoch census" + window, legacy: stEpochProviderOriginalUsageSql, side: stEpochProviderOriginalUsageSideSql, args: args, minRows: minRows + 1, unordered: true},
	}
}

// The same reads between the two moves: the open side from its sets, the
// window still from transfer_contract.
func contractHotClosePhase2TestEpochOpenSideReaders(start time.Time, end time.Time, minRows int) []contractHotCloseTestReader {
	window := fmt.Sprintf(" of %s, the open side alone", end.Sub(start))
	args := []any{start, end}
	return []contractHotCloseTestReader{
		{name: "epoch usage" + window, legacy: stEpochProviderUsageSql, side: stEpochProviderUsageOpenSideSql, args: args, minRows: minRows, unordered: true},
		{name: "amended epoch usage" + window, legacy: stEpochAmendedUsageSql, side: stEpochAmendedUsageOpenSideSql, args: args, minRows: minRows, unordered: true},
		{name: "epoch usage bound" + window, legacy: stEpochProviderUsageBoundSql, side: stEpochProviderUsageBoundOpenSideSql, args: []any{start, end, 1 << 20}, minRows: 1},
		{name: "epoch census" + window, legacy: stEpochProviderOriginalUsageSql, side: stEpochProviderOriginalUsageOpenSideSql, args: args, minRows: minRows + 1, unordered: true},
	}
}

// Requires every reader's side statement to return its previous one's rows.
// Returns the previous rows by reader.
func requireContractHotCloseReadersMatch(t testing.TB, ctx context.Context, readers []contractHotCloseTestReader, stage string) map[string][]string {
	t.Helper()
	previous := map[string][]string{}
	for _, reader := range readers {
		if _, ok := previous[reader.name]; ok {
			t.Fatalf("two readers are named %s", reader.name)
		}
		legacy := reader.rows(t, ctx, reader.legacy)
		if len(legacy) < reader.minRows {
			t.Fatalf("%s, %s: the previous statement read %d rows, want at least %d: %v", reader.name, stage, len(legacy), reader.minRows, legacy)
		}
		side := reader.rows(t, ctx, reader.side)
		if !slices.Equal(legacy, side) {
			t.Fatalf("%s, %s: the side statement differs\n previous %v\n side     %v", reader.name, stage, legacy, side)
		}
		previous[reader.name] = legacy
	}
	return previous
}

// Each phase 2 reader returns the same rows from its side statement as from
// its previous one: with the replaced indexes, without them, and once a credited
// contract has no close time, which refuses every epoch window.
func TestContractHotClosePhase2ReadersMatchTheirPreviousStatements(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		contractHotCloseTestDatabase(t, ctx)
		f := contractHotClosePhase2TestFixture(t, ctx)
		contractHotCloseTestMirrors(t, ctx)
		readers := append(contractHotClosePhase2TestReaders(f),
			contractHotClosePhase2TestEpochOpenSideReaders(f.now.Add(-2*time.Hour), f.now.Add(time.Minute), 10)...)
		previous := requireContractHotCloseReadersMatch(t, ctx, readers, "with the indexes")

		// the fixture tells the readers apart: the origins are the ones it
		// names, and the busy candidate's older search stops at its bound or
		// finds the carrying contract
		for _, pair := range f.pairs {
			for _, origin := range []struct {
				name string
				want *server.Id
			}{
				{name: "plain origin for 17 bytes", want: pair.plain},
				{name: "chained origin for 17 bytes, handed off true", want: pair.chained},
				{name: "zero escrow plain origin", want: pair.plain},
				{name: "zero escrow chained origin", want: pair.chained},
			} {
				rows := previous[fmt.Sprintf("%s, %s, from the lingering set", origin.name, pair.name)]
				if origin.want == nil {
					if len(rows) != 0 {
						t.Fatalf("%s, %s: read %v, want none", origin.name, pair.name, rows)
					}
				} else if len(rows) != 1 || !strings.HasPrefix(rows[0], origin.want.String()) {
					t.Fatalf("%s, %s: read %v, want %s", origin.name, pair.name, rows, *origin.want)
				}
			}
			exists := previous[fmt.Sprintf("companion origin exists, %s, from the lingering set", pair.name)]
			if want := fmt.Sprintf("%t", pair.plain != nil || pair.chained != nil); !slices.Equal(exists, []string{want}) {
				t.Fatalf("companion origin exists, %s: read %v, want %s", pair.name, exists, want)
			}
		}
		if short, long := previous["zero carry confirmation, 5 contracts and 3 older"], previous["zero carry confirmation, 5 contracts and 100 older"]; slices.Equal(short, long) {
			t.Fatalf("the older search's bound changes nothing: %v", short)
		}
		if got := previous["a settled shard's unresolved contracts"]; !slices.Equal(got, []string{"false"}) {
			t.Fatalf("a settled shard has unresolved contracts: %v", got)
		}

		contractHotCloseTestDropReplacedIndexes(t, ctx)
		if without := requireContractHotCloseReadersMatch(t, ctx, readers, "without the indexes"); !reflect.DeepEqual(previous, without) {
			t.Fatal("the previous statements answer differently without the indexes")
		}

		// a credited contract without a close time, which only historical rows
		// are: the usage guard refuses new ones
		undated := contractHotClosePhase2Insert(t, ctx, f.now, contractHotClosePhase2Contract{
			source: server.NewId(), destination: server.NewId(), sourceNetwork: server.NewId(), destinationNetwork: server.NewId(),
			created: 13 * time.Minute, expires: 30 * time.Minute, byteCount: 13,
		})
		server.MaintenanceDb(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, `ALTER TABLE transfer_contract DISABLE TRIGGER transfer_contract_usage_guard`))
			server.RaisePgResult(conn.Exec(ctx, `UPDATE transfer_contract SET outcome = 'settled' WHERE contract_id = $1`, undated))
			server.RaisePgResult(conn.Exec(ctx, `ALTER TABLE transfer_contract ENABLE TRIGGER transfer_contract_usage_guard`))
		}, server.OptReadWrite(), server.OptNoRetry())
		contractHotCloseTestMirrors(t, ctx)
		epochReaders := append(contractHotClosePhase2TestEpochReaders(f.now.Add(-2*time.Hour), f.now.Add(time.Minute), 1),
			contractHotClosePhase2TestEpochOpenSideReaders(f.now.Add(-2*time.Hour), f.now.Add(time.Minute), 1)...)
		refused := requireContractHotCloseReadersMatch(t, ctx, epochReaders, "with an undated credited contract")
		if rows := refused["epoch usage of 2h1m0s"]; len(rows) != 1 || !strings.HasPrefix(rows[0], undated.String()) {
			t.Fatalf("the undated contract does not refuse the window: %v", rows)
		}
	})
}

// What the epoch readers' chooser gives when it refuses a read.
const contractHotClosePhase2TestRefused = "refused"

// Whichever statements the choosers give the phase 2 readers now, by reader.
func contractHotClosePhase2TestChosen(ctx context.Context, windowStart time.Time) map[string]string {
	origins := companionOriginStatementsFor(ctx)
	shard := proberShardContractStatementsFor(ctx)
	summary, digest := payerDueContractSetStatements(ctx)
	epoch, err := stEpochUsageStatementsFor(ctx, windowStart)
	if err != nil {
		refused := contractHotClosePhase2TestRefused
		epoch = &stEpochUsageStatements{bound: refused, usage: refused, wholeUsage: refused, originalUsage: refused,
			amendedUsage: refused, wholeAmendedUsage: refused, wholeWindowSettings: []string{refused}}
	}
	zeroCarry := providerZeroCarryStatementsFor(ctx, windowStart)
	return map[string]string{
		"companion origin exists":    origins.exists,
		"plain origin":               origins.plainOrigin,
		"chained origin":             origins.chainedOrigin,
		"zero escrow plain origin":   origins.zeroEscrowPlainOrigin,
		"zero escrow chained origin": origins.zeroEscrowChainedOrigin,
		"open transfer escrows":      openTransferEscrowsStatement(ctx),
		"removed client":             removedClientOpenContractsStatement(ctx),
		"shard reported":             shard.reported,
		"shard unresolved":           shard.hasUnresolved,
		"due summary":                summary,
		"due digest":                 digest,
		"startup closure":            UnresolvedContractExpirationPageStatement(ctx),
		"synchronous closure":        synchronousContractClosurePageStatement(ctx),
		"epoch usage":                epoch.usage,
		"whole epoch usage":          epoch.wholeUsage,
		"epoch bound":                epoch.bound,
		"epoch census":               epoch.originalUsage,
		"amended epoch usage":        epoch.amendedUsage,
		"whole amended epoch usage":  epoch.wholeAmendedUsage,
		"whole window settings":      strings.Join(epoch.wholeWindowSettings, "; "),
		"zero carry evidence":        zeroCarry.evidence(),
		"zero carry confirmation":    zeroCarry.confirmation(),
	}
}

// The state row alone moves each phase 2 reader, and only as far as it says:
// nothing before the operator's step; with that step alone, only the zero carry
// judge over a window that starts after close_set_from; the open readers and
// the epoch reads' open side with the open set's complete time; and everything
// back once the row is gone. An epoch's window stays on
// transfer_contract_closed_usage whatever the row says, and takes the close set
// once that index is gone.
func TestContractHotCloseStateRowAloneMovesThePhase2Readers(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		contractHotCloseReads.forget()
		contractOriginLingerReads.forget()
		t.Cleanup(contractHotCloseReads.forget)
		t.Cleanup(contractOriginLingerReads.forget)
		previous := map[string]string{
			"companion origin exists":    companionOriginExistsSql,
			"plain origin":               companionPlainOriginSql,
			"chained origin":             companionChainedOriginSql,
			"zero escrow plain origin":   zeroEscrowPlainOriginSql,
			"zero escrow chained origin": zeroEscrowChainedOriginSql,
			"open transfer escrows":      openTransferEscrowsSql,
			"removed client":             removedClientOpenContractsSql,
			"shard reported":             proberShardReportedContractsSql,
			"shard unresolved":           proberShardHasUnresolvedContractsSql,
			"due summary":                payerDueContractsSummarySql,
			"due digest":                 payerDueContractsDigestSql,
			"startup closure":            unresolvedContractExpirationPageSql,
			"synchronous closure":        synchronousContractClosurePageSql,
			"epoch usage":                stEpochProviderUsageSql,
			"whole epoch usage":          stEpochProviderUsageSql,
			"epoch bound":                stEpochProviderUsageBoundSql,
			"epoch census":               stEpochProviderOriginalUsageSql,
			"amended epoch usage":        stEpochAmendedUsageSql,
			"whole amended epoch usage":  stEpochAmendedUsageSql,
			"whole window settings":      strings.Join(stEpochProviderUsageWholeWindowSettings, "; "),
			"zero carry evidence":        providerZeroCarryEvidenceSql(),
			"zero carry confirmation":    providerZeroCarryConfirmationSql(),
		}
		openSide := map[string]string{
			"companion origin exists":    companionOriginExistsSideSql,
			"plain origin":               companionPlainOriginSideSql,
			"chained origin":             companionChainedOriginSideSql,
			"zero escrow plain origin":   zeroEscrowPlainOriginSideSql,
			"zero escrow chained origin": zeroEscrowChainedOriginSideSql,
			"open transfer escrows":      openTransferEscrowsSideSql,
			"removed client":             removedClientOpenContractsSideSql,
			"shard reported":             proberShardReportedContractsSideSql,
			"shard unresolved":           proberShardHasUnresolvedContractsSideSql,
			"due summary":                payerDueContractsSummarySideSql,
			"due digest":                 payerDueContractsDigestSideSql,
			"startup closure":            unresolvedContractExpirationPageSideSql,
			"synchronous closure":        synchronousContractClosurePageSideSql,
		}
		zeroCarrySide := map[string]string{
			"zero carry evidence":     providerZeroCarryEvidenceSideSql(),
			"zero carry confirmation": providerZeroCarryConfirmationSideSql(),
		}
		epochOpenSide := map[string]string{
			"epoch usage":               stEpochProviderUsageOpenSideSql,
			"whole epoch usage":         stEpochProviderUsageOpenSideSql,
			"epoch bound":               stEpochProviderUsageBoundOpenSideSql,
			"epoch census":              stEpochProviderOriginalUsageOpenSideSql,
			"amended epoch usage":       stEpochAmendedUsageOpenSideSql,
			"whole amended epoch usage": stEpochAmendedUsageOpenSideSql,
		}
		epochSide := map[string]string{
			"epoch usage":               stEpochProviderUsageSideSql,
			"whole epoch usage":         stEpochProviderUsageWholeSideSql,
			"epoch bound":               stEpochProviderUsageBoundSideSql,
			"epoch census":              stEpochProviderOriginalUsageSideSql,
			"amended epoch usage":       stEpochAmendedUsageSideSql,
			"whole amended epoch usage": stEpochAmendedUsageWholeSideSql,
			"whole window settings":     strings.Join(stEpochProviderUsageWholeWindowSideSettings, "; "),
		}
		requireChosen := func(stage string, windowStart time.Time, sides ...map[string]string) {
			t.Helper()
			want := map[string]string{}
			for name, statement := range previous {
				want[name] = statement
			}
			for _, side := range sides {
				for name, statement := range side {
					want[name] = statement
				}
			}
			got := contractHotClosePhase2TestChosen(ctx, windowStart)
			if len(got) != len(want) {
				t.Fatalf("%s: %d readers, want %d", stage, len(got), len(want))
			}
			for name, statement := range want {
				if got[name] != statement {
					t.Errorf("%s: %s chose another statement than wanted:\n%s", stage, name, got[name])
				}
			}
		}
		state := func(statement string) {
			t.Helper()
			server.Db(ctx, func(conn server.PgConn) {
				server.RaisePgResult(conn.Exec(ctx, statement))
			})
			contractHotCloseReads.forget()
		}

		now := server.NowUtc()
		before, after := now.Add(-24*time.Hour), now.Add(24*time.Hour)
		requireChosen("before the operator's step", after)
		contractHotCloseTestDatabase(t, ctx)
		requireChosen("with the triggers, a window before them", before)
		requireChosen("with the triggers, a window after them", after, zeroCarrySide)
		state(`UPDATE contract_hot_close_state SET open_set_complete_time = now() AT TIME ZONE 'UTC' + interval '1 hour' WHERE singleton`)
		requireChosen("with an open set complete in an hour", before)
		state(`UPDATE contract_hot_close_state SET open_set_complete_time = now() AT TIME ZONE 'UTC' - interval '1 second' WHERE singleton`)
		requireChosen("with the open set, a window before the triggers", before, openSide, epochOpenSide)
		requireChosen("with the open set, a window after the triggers", after, openSide, zeroCarrySide, epochOpenSide)
		state(`UPDATE contract_hot_close_state SET open_set_complete_time = NULL, close_set_complete_time = now() AT TIME ZONE 'UTC' - interval '1 second' WHERE singleton`)
		requireChosen("with the close set alone", before, zeroCarrySide)
		contractHotCloseTestComplete(t, ctx)
		requireChosen("with both sets", before, openSide, zeroCarrySide, epochOpenSide)

		// an origin read needs its lingering set too
		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, `UPDATE contract_origin_linger_state SET complete_time = now() AT TIME ZONE 'UTC' + interval '1 hour'`))
		})
		contractOriginLingerReads.forget()
		if companionOriginStatementsFor(ctx) != companionOriginLegacyStatements {
			t.Fatal("an origin read uses the open set without the lingering set")
		}
		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, `UPDATE contract_origin_linger_state SET complete_time = now() AT TIME ZONE 'UTC' - interval '1 second'`))
		})
		contractOriginLingerReads.forget()

		state(server.ContractHotCloseRollbackStateSql)
		requireChosen("after the rollback", after)

		// the indexes' part, without a change of the state row
		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, `INSERT INTO contract_hot_close_state (capture_time, close_set_from) VALUES (now() AT TIME ZONE 'UTC', now() AT TIME ZONE 'UTC')`))
		})
		contractHotCloseTestComplete(t, ctx)
		requireChosen("with both sets again", before, openSide, zeroCarrySide, epochOpenSide)
		contractHotCloseTestDropReplacedIndexes(t, ctx)
		requireChosen("with both sets and no replaced index", before, openSide, zeroCarrySide, epochSide)
	})
}

// The phase 2 readers' functions answer alike before the state row is
// complete, after it, and without the replaced indexes, and each reads the side
// table only after.
func TestContractHotClosePhase2ReaderFunctionsAnswerAlikeOnEitherPath(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		contractHotCloseTestDatabase(t, ctx)
		contractOriginLingerReads.forget()
		t.Cleanup(contractOriginLingerReads.forget)
		f := contractHotClosePhase2TestFixture(t, ctx)
		observed, statements, closeScope := observePgStatements(t, ctx)
		defer closeScope()

		read := func(sideTables bool) map[string]string {
			t.Helper()
			answers := map[string]string{}
			answer := func(name string, table string, do func() any) {
				t.Helper()
				statements.take()
				data, err := json.Marshal(do())
				server.Raise(err)
				answers[name] = string(data)
				reads := statements.take()
				usesTable := slices.ContainsFunc(reads, func(statement string) bool {
					return strings.Contains(statement, "FROM "+table)
				})
				if usesTable != sideTables {
					t.Fatalf("%s reads %s: %t, want %t: %q", name, table, usesTable, sideTables, reads)
				}
			}
			for _, pair := range f.pairs {
				answer("companion origin exists, "+pair.name, "contract_open_set", func() any {
					return CompanionOriginExists(observed, pair.destination, pair.source, time.Hour)
				})
				answer("open transfer escrows, "+pair.name, "contract_open_set", func() any {
					contractIds := []string{}
					for _, escrow := range GetOpenTransferEscrowsOrderedByCreateTime(observed, pair.source, pair.destination, 1<<20) {
						contractIds = append(contractIds, fmt.Sprintf("%s %d", escrow.ContractId, escrow.TransferByteCount))
					}
					return contractIds
				})
			}
			for _, payerNetworkId := range []server.Id{f.payerA, f.payerB} {
				answer(fmt.Sprintf("%s due summary", payerNetworkId), "contract_open_set", func() any {
					summary, err := SummarizePayerDueContracts(observed, payerNetworkId, f.now)
					server.Raise(err)
					return summary
				})
				answer(fmt.Sprintf("%s due digest", payerNetworkId), "contract_open_set", func() any {
					count, digest, err := DigestPayerDueContracts(observed, payerNetworkId, f.now)
					server.Raise(err)
					return []any{count, digest}
				})
			}
			for _, confirming := range []bool{false, true} {
				answer(fmt.Sprintf("zero carry evidence, confirming %t", confirming), "contract_close_set", func() any {
					candidates := []providerZeroCarryPageRow{}
					for _, clientId := range f.zeroCarryClientIds {
						candidates = append(candidates, providerZeroCarryPageRow{clientId: clientId, candidate: true})
					}
					rows := []string{}
					for clientId, evidence := range readProviderZeroCarryEvidence(observed, f.now, candidates, zeroCarryTestSettings(), confirming) {
						rows = append(rows, fmt.Sprintf("%s %+v", clientId, evidence))
					}
					slices.Sort(rows)
					if len(rows) != len(f.zeroCarryClientIds) {
						t.Fatalf("the zero carry read answers %d candidates of %d", len(rows), len(f.zeroCarryClientIds))
					}
					return rows
				})
			}
			return answers
		}

		previous := read(false)
		contractHotCloseTestComplete(t, ctx)
		if side := read(true); !reflect.DeepEqual(previous, side) {
			t.Fatalf("the readers answer differently through the side tables\n previous %v\n side     %v", previous, side)
		}
		contractHotCloseTestDropReplacedIndexes(t, ctx)
		if side := read(true); !reflect.DeepEqual(previous, side) {
			t.Fatalf("without the replaced indexes the readers answer differently\n previous %v\n side     %v", previous, side)
		}
	})
}

// The contract life the origin reads serve, through the public creators, from
// the open set and without the replaced indexes: a companion takes the open
// origin, zero escrow takes the same one, another companion still takes it once
// it closed early, and once it is past its deadline a reply chains to the
// earliest open companion.
func TestContractHotCloseCompanionsTakeTheirOriginsFromTheOpenSet(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := WithProviderWorkSessionSource(t.Context(), nil)
		contractHotCloseTestDatabase(t, ctx)
		contractOriginLingerReads.forget()
		t.Cleanup(contractOriginLingerReads.forget)
		contractHotCloseTestComplete(t, ctx)
		contractHotCloseTestDropReplacedIndexes(t, ctx)
		clients := newEscrowSelectionTestClients(t, ctx)
		addContractPayoutTestBalance(ctx, clients.payerNetworkId, 1<<20)
		addContractPayoutTestBalance(ctx, clients.providerNetworkId, 1<<20)

		requireOrigin := func(stage string, companion *TransferEscrow, err error, want server.Id) {
			t.Helper()
			if err != nil || companion == nil || companion.CompanionContractId == nil || *companion.CompanionContractId != want {
				t.Fatalf("%s: the companion = %+v, %v, want one on %s", stage, companion, err, want)
			}
		}
		origin, err := clients.create(ctx, 1024, false)
		server.Raise(err)
		if escrows := GetOpenTransferEscrowsOrderedByCreateTime(ctx, clients.payerId, clients.providerId, 2048); len(escrows) != 1 || escrows[0].ContractId != origin.ContractId {
			t.Fatalf("the pair's open escrows = %+v", escrows)
		}
		companion, err := clients.create(ctx, 1024, true)
		requireOrigin("an open origin", companion, err, origin.ContractId)
		zeroEscrow, err := CreateZeroEscrowCompanionContract(ctx, clients.providerNetworkId, clients.providerId,
			clients.payerNetworkId, clients.payerId, 1024, time.Hour)
		requireOrigin("an open origin, zero escrow", zeroEscrow, err, origin.ContractId)

		// the origin settles before its deadline: it lingers
		for _, party := range []server.Id{clients.payerId, clients.providerId} {
			server.Raise(CloseContract(ctx, origin.ContractId, party, 0, false))
		}
		contractHotCloseTestMirrors(t, ctx)
		lingering, err := clients.create(ctx, 512, true)
		requireOrigin("a lingering origin", lingering, err, origin.ContractId)

		// past the origin's deadline a request in its direction chains to the
		// earliest open companion
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET expiration_time = create_time - interval '1 second' WHERE contract_id = $1`, origin.ContractId))
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM contract_origin_linger WHERE contract_id = $1`, origin.ContractId))
		})
		chained, err := CreateCompanionTransferEscrow(ctx, clients.payerNetworkId, clients.payerId,
			clients.providerNetworkId, clients.providerId, 256, time.Hour)
		requireOrigin("a chained reply", chained, err, companion.ContractId)
		stranger := newEscrowSelectionTestClients(t, ctx)
		if missing, err := stranger.create(ctx, 1024, true); err == nil || missing != nil {
			t.Fatalf("a companion without an origin = %+v, %v", missing, err)
		}
		contractHotCloseTestMirrors(t, ctx)
	})
}

// An epoch's usage and census through the side tables are the original read's,
// which keeps the previous statements: above and below the size of a whole
// window, with the replaced indexes, when only the open side has moved, and
// without them, and the refusal of an identity that is both live and archived.
// The sums are the oracle's.
func TestContractHotCloseEpochUsageMatchesTheOriginalRead(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		// unpartitioned: the seeded ids are digests, of no contract day
		contractHotCloseReads.forget()
		t.Cleanup(contractHotCloseReads.forget)
		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, server.ContractHotCloseOperatorSql))
		})
		contractHotCloseTestComplete(t, ctx)
		start := server.NowUtc().Truncate(time.Hour).Add(-3 * time.Hour)
		providers := newStWholeWindowTestProviders()
		providers.seed(t, ctx, "hot-close-epoch", start, payoutartifact.MaxClosedWorkRecords+200)
		archiveStWholeWindowTestRows(t, ctx, "hot-close-epoch", 3, 4, 777)
		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, `ANALYZE transfer_contract; ANALYZE st_provider_usage_archive; ANALYZE contract_close_set; ANALYZE contract_open_set`))
		})
		windows := []struct {
			name string
			end  time.Time
		}{
			{name: "a whole window", end: start.Add(time.Hour)},
			{name: "a census window", end: stWholeWindowTestEnd(t, ctx, start, 300)},
		}
		for _, stage := range []string{"with the indexes", "without the indexes"} {
			if stage == "without the indexes" {
				contractHotCloseTestDropReplacedIndexes(t, ctx)
			}
			for _, window := range windows {
				label := window.name + " " + stage
				observed, statements, closeScope := observePgStatements(t, ctx)
				_, err := getStEpochProviderUsageWithCensus(observed, 17, start, window.end, nil, nil)
				reads := statements.take()
				closeScope()
				if err != nil {
					t.Fatalf("%s: %v", label, err)
				}
				for table, want := range map[string]bool{"contract_close_unstamped": true, "contract_close_set": stage == "without the indexes"} {
					if slices.ContainsFunc(reads, func(statement string) bool { return strings.Contains(statement, "FROM "+table) }) != want {
						t.Fatalf("%s: the epoch read uses %s: %t, want %t: %q", label, table, !want, want, reads)
					}
				}
				read := requireStWholeWindowTestEqual(t, ctx, label, 17, start, window.end)
				requireStWholeWindowTestOracle(t, ctx, label, start, window.end, read)
			}
		}
		// the refusal of one identity live and archived
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO transfer_contract
				(contract_id,source_id,source_network_id,destination_id,destination_network_id,transfer_byte_count,usage_origin_is_source,outcome,close_time,provider_usage)
				SELECT contract_id,$1,$1,$2,$2,1000000,true,outcome,close_time,provider_usage FROM st_provider_usage_archive WHERE contract_id=md5('hot-close-epoch-777')::uuid`,
				server.NewId(), server.NewId()))
		})
		read := requireStWholeWindowTestEqual(t, ctx, "a duplicate", 17, start, start.Add(time.Hour))
		if !bytes.Contains([]byte(read.Err), []byte("has both live and archived usage")) {
			t.Fatalf("the duplicate's refusal is %q", read.Err)
		}
	})
}
