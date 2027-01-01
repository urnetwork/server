// Scoped expiry leaves debit-backed projections to their existing recovery owner.
// Financial state and the clock are checked across a blocked release and lost ACK.
package model

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/task"
)

// A command arrival, rather than elapsed time, ends the baseline's blocked
// projection. Disabling the hook restores the same real fixture for recovery.
type redisExpiryProjectionGate struct {
	enabled atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (self *redisExpiryProjectionGate) DialHook(next redis.DialHook) redis.DialHook {
	return next
}

func (self *redisExpiryProjectionGate) wait(ctx context.Context) error {
	select {
	case self.entered <- struct{}{}:
	default:
	}
	<-self.release
	if err := ctx.Err(); err != nil {
		return err
	}
	return errors.New("synthetic projection unavailable")
}

func (self *redisExpiryProjectionGate) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, command redis.Cmder) error {
		// Health checks, a new connection's handshake, the existing live clock
		// increment and the bounded contract hole delta that every terminal
		// claim publishes after its commit (3a13e513) remain available.
		// Reconciliation's actual EVAL is the blocked dependency witness.
		if self.enabled.Load() && !redisConnectionSetupCommand(command) && command.Name() != "incrby" && !contractHoleEventCommand(command) {
			return self.wait(ctx)
		}
		return next(ctx, command)
	}
}

// A pool that dials during the gated window sends these before any command.
func redisConnectionSetupCommand(command redis.Cmder) bool {
	switch command.Name() {
	case "ping", "hello", "auth", "select", "readonly", "client":
		return true
	}
	return false
}

// The lifecycle delta revokes transport permission, not grant credit. Its
// own one-second Redis bound limits what it can cost the repair's budget.
// The script is sent by its digest, and by its text to a node without it.
func contractHoleEventCommand(command redis.Cmder) bool {
	args := command.Args()
	if len(args) < 2 {
		return false
	}
	switch command.Name() {
	case "eval":
		return args[1] == contractHoleEventScript
	case "evalsha":
		return args[1] == contractHoleEventRedisScript.Hash()
	}
	return false
}

// A script call, by its text (EVAL) or its digest (EVALSHA): the arguments
// are in the same places.
func redisScriptCommand(command redis.Cmder) bool {
	return command.Name() == "eval" || command.Name() == "evalsha"
}

func (self *redisExpiryProjectionGate) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, commands []redis.Cmder) error {
		// The payer client's best-effort data usage meter is a counter
		// increment like the clock's, posted by each settlement that used
		// bytes (92206301). A connection handshake also passes; every other
		// pipeline is a blocked witness.
		if self.enabled.Load() && !clientDataUsageCommands(commands) && !redisConnectionSetupCommands(commands) {
			return self.wait(ctx)
		}
		return next(ctx, commands)
	}
}

// A handshake's pipelined setup, such as SELECT or CLIENT SETNAME.
func redisConnectionSetupCommands(commands []redis.Cmder) bool {
	for _, command := range commands {
		if !redisConnectionSetupCommand(command) {
			return false
		}
	}
	return 0 < len(commands)
}

// Exactly RecordClientDataUsage's transaction: one block hash increment and
// its expiry, and no other key.
func clientDataUsageCommands(commands []redis.Cmder) bool {
	names := []string{}
	for _, command := range commands {
		names = append(names, command.Name())
		if command.Name() == "hincrby" || command.Name() == "expire" {
			key, ok := command.Args()[1].(string)
			if !ok || !strings.HasPrefix(key, "client_data_usage.") {
				return false
			}
		}
	}
	return slices.Equal(names, []string{"multi", "hincrby", "expire", "exec"})
}

// The public model must observe every selected outcome without entering debit
// reconciliation or stream cleanup. Its existing clock attempt must still run.
// The old path is canceled only after its actual projection command arrives;
// every admitted callback is then joined before inspecting durable accounting.
func repairRedisExpiryWithProjectionGate(t testing.TB, ctx context.Context, request ContractExpiryRepairRequest) ContractExpiryRepairResult {
	t.Helper()
	gate := &redisExpiryProjectionGate{entered: make(chan struct{}, 1), release: make(chan struct{})}
	server.Redis(ctx, func(client server.RedisClient) { client.AddHook(gate) })
	installCtx, stopInstall := context.WithTimeout(ctx, time.Second)
	server.Raise(server.RedisWithDeadline(installCtx, func(client server.RedisClient) error {
		client.AddHook(gate)
		return nil
	}))
	stopInstall()
	gate.enabled.Store(true)
	caller, cancel := context.WithCancel(ctx)
	defer cancel()
	release := sync.OnceFunc(func() { close(gate.release) })
	defer release()
	defer gate.enabled.Store(false)
	type outcome struct {
		result ContractExpiryRepairResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := RepairRedisContractExpiry(caller, request)
		done <- outcome{result: result, err: err}
	}()
	var got outcome
	blocked := false
	select {
	case got = <-done:
	case <-gate.entered:
		blocked = true
		cancel()
		release()
		select {
		case got = <-done:
		case <-ctx.Done():
			t.Fatal("scoped expiry did not join its canceled projection")
		}
	case <-ctx.Done():
		cancel()
		release()
		<-done
		t.Fatal("scoped expiry did not reach an outcome or projection boundary")
	}
	if blocked {
		t.Error("debit-backed Redis projection blocked scoped terminal observation")
	}
	if got.err != nil || len(got.result.Contracts) != len(request.ContractIds) {
		t.Fatal("scoped expiry did not complete its selected financial owners")
	}
	for _, entry := range got.result.Contracts {
		if entry.Status != "terminal" || !entry.ProofCommitted || entry.ObservedOutcome == nil ||
			*entry.ObservedOutcome != ContractOutcomeSettled {
			t.Fatal("scoped expiry lost a terminal observation behind optional work")
		}
	}
	return got.result
}

// One slow projection must not spend the next contract's shared model budget.
// Omitted callbacks model a process exit after the acknowledged outcomes. The
// durable worker must repair metadata, preserve the neighbor and debit once even
// when its first Redis release succeeds but the acknowledgement is lost.
func TestRedisExpiryRepairProjectionWaitDoesNotBlockLaterContracts(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newNetEscrowOrderingTestFixture(t, ctx)
		first := newRedisExpiryRepairTestContract(t, ctx, f, "positive_checkpoint")
		second := newRedisExpiryRepairTestContract(t, ctx, f, "source_zero")
		neighbor := createRedisAdmissionTest(ctx, f, 37)
		neighborBefore := readRedisExpiryRepairTestState(ctx, neighbor.ContractId)
		request := ContractExpiryRepairRequest{ExpectedPayerNetworkId: f.sourceNetworkId, ContractIds: []server.Id{first, second}, Apply: true}
		// Both sender finals already revoked their contracts' transport
		// permission; only the active neighbor holds the pair's contract hole.
		requireContractHoleCount(t, ctx, f.sourceId, f.destinationId, 1)
		repairRedisExpiryWithProjectionGate(t, ctx, request)
		requireContractHoleCount(t, ctx, f.sourceId, f.destinationId, 1)
		proof, snapshot := readContractExpiryTestSnapshot(t, ctx, first)
		if snapshot.ByteCount != 11 || snapshot.Expiry == nil || len(snapshot.Expiry.Reports) != 2 {
			t.Fatal("deferred projection changed the original usage proof")
		}
		requireRedisExpiryRepairTestCredit(t, ctx, f, 1000, 237)
		requireRedisExpiryClock(t, ctx, "11")
		requireLegacyProviderDurability(t, ctx, f, first, 14)
		server.Db(ctx, func(conn server.PgConn) {
			var durable, deferred bool
			server.Raise(conn.QueryRow(ctx, `SELECT
				(SELECT count(*)=2 AND bool_and(NOT applied) AND sum(debit_byte_count)=14 FROM transfer_debit_journal WHERE contract_id=ANY($1)),
				(SELECT count(*)=2 AND bool_and(NOT settled) FROM transfer_escrow WHERE contract_id=ANY($1))`, request.ContractIds).Scan(&durable, &deferred))
			if !durable || !deferred {
				t.Fatal("committed outcomes lost their durable debit obligations")
			}
		})
		releaseHook := &asyncDebitReleaseHook{key: redisContractReservationKeys(f.balanceId)[0], after: true}
		releaseHook.enabled.Store(true)
		asyncDebitInstallHook(ctx, releaseHook)
		_, _, _, err := flushTransferDebitBalance(ctx, f.balanceId)
		if err == nil || releaseHook.hits.Load() != 1 {
			t.Fatal("worker did not exercise the actual lost release acknowledgement")
		}
		credit, pending, applied := asyncDebitTestState(t, ctx, f.balanceId)
		if credit != 986 || pending != 0 || applied != 2 {
			t.Fatal("lost release acknowledgement discarded or repeated financial consumption")
		}
		releaseHook.enabled.Store(false)
		count, released, busy, err := flushTransferDebitBalance(ctx, f.balanceId)
		if err != nil || count != 0 || released != 2 || busy {
			t.Fatal("release recovery repeated the committed debit")
		}
		count, released, busy, err = flushTransferDebitBalance(ctx, f.balanceId)
		if err != nil || count != 0 || released != 0 || busy {
			t.Fatal("empty worker replay changed settled accounting")
		}
		requireRedisExpiryRepairTestCredit(t, ctx, f, 986, 37)
		server.Db(ctx, func(conn server.PgConn) {
			var earned ByteCount
			var reservations, debits int
			server.Raise(conn.QueryRow(ctx, `SELECT
				(SELECT COALESCE(sum(payout_byte_count),0)::bigint FROM transfer_escrow_sweep WHERE contract_id=ANY($1)),
				(SELECT count(*) FROM transfer_escrow WHERE contract_id=ANY($1)),
				(SELECT count(*) FROM transfer_debit_journal WHERE contract_id=ANY($1))`, request.ContractIds).Scan(&earned, &reservations, &debits))
			if earned != 14 || reservations != 0 || debits != 0 {
				t.Fatal("durable worker did not finish the omitted settlement", earned, reservations, debits)
			}
		})
		// The financial commit publishes no provider projection owner: the
		// sweep is the provider record (BILLING-SPLIT.md).
		server.Db(ctx, func(conn server.PgConn) {
			var owners int
			server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM pending_task WHERE run_once_key=$1`, task.RunOnce("legacy_provider_totals", first).String()).Scan(&owners))
			if owners != 0 {
				t.Fatal("financial commit published a provider projection owner", owners)
			}
		})
		requireLegacyProviderDurability(t, ctx, f, first, 14)
		requireRedisExpiryClock(t, ctx, "11")
		replay, err := RepairRedisContractExpiry(ctx, request)
		if err != nil {
			t.Fatal("terminal replay failed")
		}
		for _, entry := range replay.Contracts {
			if entry.Status != "terminal" || entry.ProofCommitted {
				t.Fatal("terminal replay rewrote proof or claimed another settlement")
			}
		}
		after, _ := readContractExpiryTestSnapshot(t, ctx, first)
		if !bytes.Equal(proof, after) || !bytes.Equal(neighborBefore, readRedisExpiryRepairTestState(ctx, neighbor.ContractId)) {
			t.Fatal("recovery changed retained usage or an active neighbor")
		}
		requireRedisExpiryClock(t, ctx, "11")
	})
}

// Already-final reports take the continuation's direct-settlement branch.
func TestRedisExpiryRepairFinalReportsDoNotWaitForProjection(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newNetEscrowOrderingTestFixture(t, ctx)
		id := newRedisExpiryRepairTestContract(t, ctx, f, "reportless")
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO contract_close(contract_id,party,used_transfer_byte_count,close_time,checkpoint)
				VALUES($1,'source',17,$2,false),($1,'destination',11,$2,false)`, id, server.NowUtc().Add(-time.Hour)))
		})
		// Final reports inserted directly publish nothing, so the open contract
		// still holds its pair's transport permission until the repair's
		// terminal claim publishes the removal.
		requireContractHoleCount(t, ctx, f.sourceId, f.destinationId, 1)
		repairRedisExpiryWithProjectionGate(t, ctx, ContractExpiryRepairRequest{
			ExpectedPayerNetworkId: f.sourceNetworkId, ContractIds: []server.Id{id}, Apply: true,
		})
		requireContractHoleCount(t, ctx, f.sourceId, f.destinationId, 0)
		requireRedisExpiryRepairTestCredit(t, ctx, f, 1000, 100)
		requireRedisExpiryClock(t, ctx, "11")
		_, _, _, err := flushTransferDebitBalance(ctx, f.balanceId)
		server.Raise(err)
		requireRedisExpiryRepairTestCredit(t, ctx, f, 986, 0)
		requireRedisExpiryClock(t, ctx, "11")
	})
}

func requireRedisExpiryClock(t testing.TB, ctx context.Context, expected string) {
	t.Helper()
	clock, ok := GetClock(ctx)
	if !ok || clock.TotalTransferByteCount != expected {
		t.Fatal("scoped expiry changed the existing clock increment or repeated it on recovery")
	}
}
