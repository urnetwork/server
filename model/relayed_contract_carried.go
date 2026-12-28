package model

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// The relayed bytes of contracts bound to a stream (owner decision 10; DESIGN.md 20.6). A stream is
// the way two devices reach each other directly, and until that way is up, for good where they can't
// reach each other, and after it is lost, its frames go over our relay like any other. Those bytes
// count; the ones that go direct never do.
//
//	who knows  the relay alone, and only gross: frames of a pair are sealed, so a resident sees the
//	           source, the destination and the length, never the contract. No device is asked how its
//	           bytes went
//	carried    the source's resident adds what its forward to the destination took, less each frame's
//	           own fields, twice a second (connect/resident_forward_carried.go), to one Redis hash
//	           per ordered pair. The hash exists only while a relayed contract bound to a stream is
//	           open for the pair, so for any other pair nothing is kept
//	counted    at the contract's outcome, once by its id: the least of its settled count, what the
//	           pair's relay carried since the contract was created, and what it carried and no
//	           contract has counted yet
//	so         a pair's contracts never count more than the relay carried between the two, however
//	           the devices report; a contract all of whose bytes went direct counts nothing
//	           but what the relay carried beside them, which is the setup of the direct way
//	unknown    counts nothing: with Redis lost, the outcome's process ending before its post ran, and
//	           what the relay carried in the last moment before the close, unless another contract of
//	           the pair is open by then, which counts it
//	custody    such a contract has its payer in its row and no reservation: at its creation nobody
//	           knows whether it will go direct
//	empty      so an empty balance refuses the bytes, not the contract: while no balance of the network
//	           has room (RelayedBalanceHasRoom) the relay takes a trickle of the pair's
//
// A pair's hash holds `carried`, `counted` and, under each open contract's id, what was carried when
// it was bound. The last contract's outcome deletes it.

const (
	relayCarriedKeyTtl       = 2 * DefaultContractExpiration
	relayCarriedRedisTimeout = time.Second
)

var relayCarriedByteCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_relayed_stream_contract_bytes_total",
	Help: "Settled bytes of relayed contracts bound to a stream, by whether our relay carried them",
}, []string{"way"})

func init() {
	prometheus.MustRegister(relayCarriedByteCounter)
}

func relayCarriedKeys(sourceId server.Id, destinationId server.Id) []string {
	return []string{"relay-carried:v1:{" + sourceId.String() + ":" + destinationId.String() + "}"}
}

// ARGV: contract id, ttl in ms. A contract bound twice keeps its first mark.
var relayCarriedOpenScript = server.NewRedisScript("relay_carried_open", `
redis.call('HSETNX', KEYS[1], 'carried', '0')
redis.call('HSETNX', KEYS[1], 'counted', '0')
redis.call('HSETNX', KEYS[1], ARGV[1], redis.call('HGET', KEYS[1], 'carried'))
redis.call('PEXPIRE', KEYS[1], ARGV[2])
return 1
`)

// ARGV: bytes, ttl in ms. Answers whether the pair is counted.
var relayCarriedAddScript = server.NewRedisScript("relay_carried_add", `
if redis.call('EXISTS', KEYS[1]) == 0 then return 0 end
redis.call('HINCRBY', KEYS[1], 'carried', ARGV[1])
redis.call('PEXPIRE', KEYS[1], ARGV[2])
return 1
`)

// ARGV: contract id, settled bytes.
var relayCarriedTakeScript = server.NewRedisScript("relay_carried_take", `
local bound = redis.call('HGET', KEYS[1], ARGV[1])
if not bound then return 0 end
local carried = tonumber(redis.call('HGET', KEYS[1], 'carried'))
local counted = tonumber(redis.call('HGET', KEYS[1], 'counted'))
local take = math.max(0, math.min(tonumber(ARGV[2]), carried - tonumber(bound), carried - counted))
redis.call('HDEL', KEYS[1], ARGV[1])
if redis.call('HLEN', KEYS[1]) <= 2 then
    redis.call('DEL', KEYS[1])
else
    redis.call('HINCRBY', KEYS[1], 'counted', string.format('%.0f', take))
end
return take
`)

// ARGV: contract id, bytes that this contract of the pair counted in full, having no stream. It may
// have had one that ended before the join.
var relayCarriedCountedScript = server.NewRedisScript("relay_carried_counted", `
if redis.call('EXISTS', KEYS[1]) == 0 then return 0 end
redis.call('HDEL', KEYS[1], ARGV[1])
if redis.call('HLEN', KEYS[1]) <= 2 then
    redis.call('DEL', KEYS[1])
else
    redis.call('HINCRBY', KEYS[1], 'counted', ARGV[2])
end
return 1
`)

// Runs one of the pair's scripts within relayCarriedRedisTimeout.
func runRelayCarriedScript(ctx context.Context, script *server.RedisScript, sourceId server.Id, destinationId server.Id, args ...any) (value int64, err error) {
	ctx, cancel := context.WithTimeout(ctx, relayCarriedRedisTimeout)
	defer cancel()
	err = server.RedisWithDeadline(ctx, func(client server.RedisClient) error {
		var err error
		value, err = script.Run(ctx, client, relayCarriedKeys(sourceId, destinationId), args...).Int64()
		return err
	})
	return
}

// Has the pair's residents count from here on, for a contract just bound to a stream. Before the
// contract is answered, so before a byte of it. Outside any transaction.
func openRelayCarried(ctx context.Context, contractId server.Id, sourceId server.Id, destinationId server.Id) {
	if _, err := runRelayCarriedScript(ctx, relayCarriedOpenScript, sourceId, destinationId, contractId.String(), relayCarriedKeyTtl.Milliseconds()); err != nil {
		glog.Infof("[quota][relayed]contract %s on a stream isn't counted: %s\n", contractId, err)
	}
}

// Adds bytes that the relay took from the source for the destination. The answer is false where no
// contract of the pair counts them, and nothing is kept.
func AddRelayCarried(ctx context.Context, sourceId server.Id, destinationId server.Id, byteCount ByteCount) (bool, error) {
	open, err := runRelayCarriedScript(ctx, relayCarriedAddScript, sourceId, destinationId, int64(byteCount), relayCarriedKeyTtl.Milliseconds())
	return open == 1, err
}

// The relayed part of the settled bytes of a contract bound to a stream, taken once.
func takeRelayCarried(ctx context.Context, contractId server.Id, sourceId server.Id, destinationId server.Id, settled ByteCount) ByteCount {
	counted, err := runRelayCarriedScript(ctx, relayCarriedTakeScript, sourceId, destinationId, contractId.String(), int64(settled))
	if err != nil {
		glog.Infof("[quota][relayed]what the relay carried of contract %s isn't known; uncounted: %s\n", contractId, err)
		return 0
	}
	return min(max(0, ByteCount(counted)), settled)
}

// Journals the relayed part of a contract that was bound to a stream, after its outcome's commit: no
// Redis inside a transaction. False where tx takes no post, and then nothing is counted.
func settleRelayCarriedPostCommit(ctx context.Context, tx server.PgTx, contractId server.Id, sourceId server.Id, destinationId server.Id, payerNetworkId server.Id, createTime time.Time, settled ByteCount) bool {
	return server.AddTxPostCommit(tx, "relay_carried/"+contractId.String(), func() any {
		postCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), server.TxPostCommitTimeout)
		defer cancel()
		server.HandleError(func() {
			counted := takeRelayCarried(postCtx, contractId, sourceId, destinationId, settled)
			relayCarriedByteCounter.WithLabelValues(sidecar.QuotaMeterRelay).Add(float64(counted))
			relayCarriedByteCounter.WithLabelValues("uncounted").Add(float64(settled - counted))
			server.Tx(postCtx, func(tx server.PgTx) {
				journalRelayedContractInTx(postCtx, tx, contractId, payerNetworkId, createTime, counted)
			}, server.TxReadCommitted)
		})
		return nil
	})
}

// After the outcome of a relayed contract without a stream, which counts all of its settled bytes:
// what the relay carried of them is not for a contract of the pair that got a stream meanwhile.
func countedRelayCarriedPostCommit(ctx context.Context, tx server.PgTx, contractId server.Id, sourceId server.Id, destinationId server.Id, settled ByteCount) {
	server.AddTxPostCommit(tx, "relay_carried/"+contractId.String(), func() any {
		if _, err := runRelayCarriedScript(context.WithoutCancel(ctx), relayCarriedCountedScript, sourceId, destinationId, contractId.String(), int64(settled)); err != nil {
			glog.Infof("[quota][relayed]contract %s of a pair isn't noted as counted: %s\n", contractId, err)
		}
		return nil
	})
}
