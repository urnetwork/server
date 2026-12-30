// The value the reliability floors read is the share of a window's minutes a
// client was there. A minute has a row per address of the client, two for one
// connected over IPv4 and IPv6, and counts once whatever its number of rows.
package model

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// Clients that are there for a known share of the window, at one address or
// two in a minute.
type reliabilityMinutesFixture struct {
	firstBlock int64
	// there every second minute, at one address
	halfOneAddress server.Id
	// there every second minute, at two addresses
	halfTwoAddresses server.Id
	// there every minute, at two addresses
	fullTwoAddresses server.Id
	// two addresses, of which only one or the other is good in a minute
	fullEitherAddress server.Id
	// there nine minutes of ten, and at a second address in some of them
	mostSecondAddress server.Id
	// there every minute, and at another address from the middle of one on
	fullMoved server.Id
	// two addresses every minute, never good
	neverGood server.Id
}

const reliabilityMinutesMovedBlock = 100

func (self *reliabilityMinutesFixture) clientIds() []server.Id {
	return []server.Id{
		self.halfOneAddress,
		self.halfTwoAddresses,
		self.fullTwoAddresses,
		self.fullEitherAddress,
		self.mostSecondAddress,
		self.fullMoved,
		self.neverGood,
	}
}

// The rows of a client in the fixture's i-th block: whether each of its
// addresses is good, by address; an address without a row is absent.
func (self *reliabilityMinutesFixture) blockAddresses(clientId server.Id, i int64) map[byte]bool {
	switch clientId {
	case self.halfOneAddress:
		return map[byte]bool{1: i%2 == 0}
	case self.halfTwoAddresses:
		return map[byte]bool{1: i%2 == 0, 2: i%2 == 0}
	case self.fullTwoAddresses:
		return map[byte]bool{1: true, 2: true}
	case self.fullEitherAddress:
		return map[byte]bool{1: i%2 == 0, 2: i%2 == 1}
	case self.mostSecondAddress:
		if i%3 == 0 {
			return map[byte]bool{1: i%10 != 0, 2: i%10 != 0}
		}
		return map[byte]bool{1: i%10 != 0}
	case self.fullMoved:
		if i < reliabilityMinutesMovedBlock {
			return map[byte]bool{1: true}
		}
		if i == reliabilityMinutesMovedBlock {
			return map[byte]bool{1: true, 2: true}
		}
		return map[byte]bool{2: true}
	default:
		return map[byte]bool{1: false, 2: false}
	}
}

// A client's good minutes, good rows and rows in [minBlock, maxBlock).
func (self *reliabilityMinutesFixture) counts(clientId server.Id, minBlock int64, maxBlock int64) (minutes int64, goodRows int64, rows int64) {
	for block := minBlock; block < maxBlock; block += 1 {
		good := int64(0)
		for _, valid := range self.blockAddresses(clientId, block-self.firstBlock) {
			rows += 1
			if valid {
				good += 1
			}
		}
		goodRows += good
		minutes += min(good, 1)
	}
	return
}

func newReliabilityMinutesFixture(ctx context.Context, firstBlock int64, blockCount int64) *reliabilityMinutesFixture {
	f := &reliabilityMinutesFixture{
		firstBlock:        firstBlock,
		halfOneAddress:    server.NewId(),
		halfTwoAddresses:  server.NewId(),
		fullTwoAddresses:  server.NewId(),
		fullEitherAddress: server.NewId(),
		mostSecondAddress: server.NewId(),
		fullMoved:         server.NewId(),
		neverGood:         server.NewId(),
	}
	networkId := server.NewId()
	blockNumbers := []int64{}
	addressHashes := [][]byte{}
	clientIds := []server.Id{}
	valids := []bool{}
	for i := range blockCount {
		for _, clientId := range f.clientIds() {
			for address, valid := range f.blockAddresses(clientId, i) {
				// no two clients share an address
				hash := make([]byte, 32)
				hash[0] = address
				copy(hash[16:], clientId.Bytes())
				blockNumbers = append(blockNumbers, firstBlock+i)
				addressHashes = append(addressHashes, hash)
				clientIds = append(clientIds, clientId)
				valids = append(valids, valid)
			}
		}
	}
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			INSERT INTO client_reliability (
				block_number, client_address_hash, network_id, client_id,
				connection_established_count, provide_enabled_count, receive_message_count, valid
			)
			SELECT block_number, client_address_hash, $2, client_id, 1, 1, CASE WHEN valid THEN 1 ELSE 0 END, valid
			FROM unnest($1::bigint[], $3::bytea[], $4::uuid[], $5::bool[])
				AS t(block_number, client_address_hash, client_id, valid)
			`,
			blockNumbers,
			networkId,
			addressHashes,
			clientIds,
			valids,
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			INSERT INTO client_reliability_block (block_number, client_count, valid_client_count)
			SELECT block_number, 1000, 1000
			FROM generate_series($1::bigint - 60, $1::bigint + $2::bigint - 1) AS gs(block_number)
			ON CONFLICT (block_number) DO NOTHING
			`,
			firstBlock,
			blockCount,
		))
	})
	return f
}

// Fails unless the client window counts minutes, and the shares and the rows
// as before.
func assertReliabilityMinutes(t testing.TB, ctx context.Context, label string, f *reliabilityMinutesFixture, lb reliabilityRunningLookback, minBlock int64, maxBlock int64) {
	t.Helper()
	rows := map[server.Id]reliabilityRunningRow{}
	server.Db(ctx, func(conn server.PgConn) {
		for _, row := range readReliabilityRunningRows(t, ctx, conn, lb.lookbackIndex) {
			rows[row.clientId] = row
		}
	})
	names := []string{"half, one address", "half, two addresses", "full, two addresses", "full, either address", "most, second address at times", "full, moved", "never good"}
	for i, clientId := range f.clientIds() {
		minutes, goodRows, observedRows := f.counts(clientId, minBlock, maxBlock)
		row := rows[clientId]
		if row.independentSum != float64(minutes) {
			t.Errorf("%s: %s: %.0f good minutes of %d, want %d", label, names[i], row.independentSum, maxBlock-minBlock, minutes)
		}
		// an address of its own is a whole share
		if row.reliabilitySum != float64(goodRows) || row.observedRowCount != observedRows {
			t.Errorf("%s: %s: shares %.3f and rows %d, want %d and %d", label, names[i], row.reliabilitySum, row.observedRowCount, goodRows, observedRows)
		}
	}
}

// Both paths count a client's minute once: the staged step, over reads that
// split the window, and the score writer's single transaction. A client there
// for too few minutes is under the floor however many addresses it has.
func TestReliabilityRunningCountsMinutesOnce(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		useReliabilityStageSettings(t, 7)
		f := newReliabilityMinutesFixture(ctx, reliabilityBlockNumber(server.NowUtc().Add(-24*time.Hour)), 160)
		lb := reliabilityStageLookbacks[0]

		// from nothing, then 25 minutes in and 25 out, the move among those in
		maxTime := reliabilityStageBlockTime(f.firstBlock + 95)
		for _, label := range []string{"first window", "rolled window"} {
			newMin, newMax := reliabilityStageBounds(lb, maxTime)
			reference, referenceWindow := reliabilityStageReference(t, ctx, lb, newMin, newMax)
			advanceReliabilityRunningLookback(ctx, maxTime, lb)
			assertReliabilityMinutes(t, ctx, label, f, lb, newMin, newMax)
			assertReliabilityStageMatches(t, ctx, label, lb, reference, referenceWindow)
			maxTime = maxTime.Add(25 * ReliabilityBlockDuration)
		}

		window := testingReadRunningWindow(ctx, lb.lookbackIndex)
		blockCount := float64(window.maxBlockNumber - window.minBlockNumber)
		server.Db(ctx, func(conn server.PgConn) {
			for _, row := range readReliabilityRunningRows(t, ctx, conn, lb.lookbackIndex) {
				weight := row.independentSum / blockCount
				if 1 < weight {
					t.Errorf("client is there for %.2f of the window", weight)
				}
				below := row.clientId == f.halfOneAddress || row.clientId == f.halfTwoAddresses || row.clientId == f.mostSecondAddress
				if passes := providerReliabilityPasses(map[int]float64{1: weight}, map[int]float64{1: 0.95}); passes && below {
					t.Errorf("client there for too few minutes passes a floor of 0.95 at %.2f", weight)
				}
			}
		})
	})
}

// The network window, which pays by the rows, keeps counting them.
func TestReliabilityRunningNetworkWindowCountsRows(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		useReliabilityStageSettings(t, 7)
		f := newReliabilityMinutesFixture(ctx, reliabilityBlockNumber(server.NowUtc().Add(-24*time.Hour)), 160)
		lb := reliabilityStageLookbacks[1]
		maxTime := reliabilityStageBlockTime(f.firstBlock + 120)
		advanceReliabilityRunningLookback(ctx, maxTime, lb)
		newMin, newMax := reliabilityStageBounds(lb, maxTime)
		server.Db(ctx, func(conn server.PgConn) {
			for _, row := range readReliabilityRunningRows(t, ctx, conn, lb.lookbackIndex) {
				if _, goodRows, _ := f.counts(row.clientId, newMin, newMax); row.independentSum != float64(goodRows) {
					t.Errorf("network window counts %.0f, want the %d good rows", row.independentSum, goodRows)
				}
			}
		})
	})
}

// A window another version wrote holds sums counted its way. Rolling it would
// take out minutes that went in twice once, so both paths count it anew, and
// leave the network window as it is. The version may be older or newer: a
// writer put back to an earlier one meets the windows of the later.
func TestReliabilityRunningRecountsAnotherVersionsWindow(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		useReliabilityStageSettings(t, 7)
		f := newReliabilityMinutesFixture(ctx, reliabilityBlockNumber(server.NowUtc().Add(-24*time.Hour)), 160)
		client, network := reliabilityStageLookbacks[0], reliabilityStageLookbacks[1]
		maxTime := reliabilityStageBlockTime(f.firstBlock + 95)
		advanceReliabilityRunningLookback(ctx, maxTime, client)
		advanceReliabilityRunningLookback(ctx, maxTime, network)
		networkRecomputeBlock := testingReadRunningWindow(ctx, network.lookbackIndex).lastRecomputeBlock

		advance := map[string]func(maxTime time.Time, lb reliabilityRunningLookback){
			"staged": func(maxTime time.Time, lb reliabilityRunningLookback) {
				advanceReliabilityRunningLookback(ctx, maxTime, lb)
			},
			"single transaction": func(maxTime time.Time, lb reliabilityRunningLookback) {
				newMin, newMax := reliabilityStageBounds(lb, maxTime)
				server.MaintenanceTx(ctx, func(tx server.PgTx) {
					updateClientReliabilityRunningLookbackAtBoundsInTx(tx, ctx, lb, newMin, newMax, false)
				}, server.TxReadCommitted)
			},
		}
		for _, c := range []struct {
			path    string
			version int
		}{
			{"staged", reliabilityObservationVersion - 1},
			{"single transaction", reliabilityObservationVersion - 1},
			{"staged", reliabilityObservationVersion + 1},
			{"single transaction", reliabilityObservationVersion + 1},
		} {
			label := fmt.Sprintf("%s, version %d", c.path, c.version)
			// as a writer of the version leaves it: sums counted its way, here
			// by row, and its own version with new tokens
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `
					UPDATE client_reliability_running SET independent_sum = reliability_sum WHERE lookback_index = $1
				`, client.lookbackIndex))
				server.RaisePgResult(tx.Exec(ctx, `
					UPDATE client_reliability_running_window
					SET observation_version = $2,
						observation_write_token = gen_random_uuid(),
						degraded_classification_write_token = gen_random_uuid()
					WHERE lookback_index = $1
				`, client.lookbackIndex, c.version))
			})
			maxTime = maxTime.Add(5 * ReliabilityBlockDuration)
			advance[c.path](maxTime, client)
			advance[c.path](maxTime, network)
			newMin, newMax := reliabilityStageBounds(client, maxTime)
			assertReliabilityMinutes(t, ctx, label, f, client, newMin, newMax)
			if window := testingReadRunningWindow(ctx, client.lookbackIndex); window.lastRecomputeBlock != newMax || !reliabilityRunningObservationCurrent(window) {
				t.Errorf("%s: another version's window was rolled: %+v", label, window)
			}
			if window := testingReadRunningWindow(ctx, network.lookbackIndex); window.lastRecomputeBlock != networkRecomputeBlock {
				t.Errorf("%s: the network window was recomputed: %+v", label, window)
			}
		}
	})
}
