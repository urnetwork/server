//go:build sidecar_pending

// Agent usage through the real compute operation journal and its settlement.

package model

import (
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	sidecarmodel "github.com/urnetwork/sidecar/model"
)

// Two keys in one network, a retry, a void and an actual charge below its
// estimate. Only the provider's outcome is simulated.
func TestAgentComputeOperationUsage(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		network, user := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, network, "spendwork", user)
		owner := session.Testing_CreateClientSession(ctx, session.NewByJwt(network, user, "spendwork", false, false))
		env, err := core.NewEnv(&sidecar.ServiceHost{}, &core.Grants{Db: true})
		server.Raise(err)
		settings := sidecarmodel.DefaultComputeLedgerSettings()
		at := server.NowUtc()
		maximum := UsdToNanoCents(5)
		actual := UsdToNanoCents(2)
		for _, kind := range []sidecarmodel.ComputeChargeKind{sidecarmodel.ComputeChargeKindInference, sidecarmodel.ComputeChargeKindWebSearch} {
			key, err := CreateApiKey(&CreateApiKeyArgs{Name: kind.String(), Agent: &AgentKeyPolicyArgs{SpendCapDayUsd: agentKeyDbTestFloat(5)}}, owner)
			if err != nil || key == nil || key.Error != nil {
				tb.Fatal("no key")
			}
			client := server.NewId()
			server.Tx(ctx, func(tx server.PgTx) {
				recordApiKeyClientInTx(ctx, tx, key.Id, network, client)
			})
			charged := sidecarmodel.WithComputeAgentClient(ctx, client)
			op := &sidecarmodel.ComputeOp{
				NetworkId: network, OpKey: server.NewId(), SidecarId: server.NewId(), SubjectRef: server.NewId(),
				Kind: kind, Provider: 1, State: sidecarmodel.ComputeOpStateOpen,
				HoldNanoUsd: maximum, ReserveNanoUsd: maximum, StartTime: at,
			}
			inserted, _, err := sidecarmodel.ComputeOpInsertOpen(env, charged, settings, op)
			if err != nil || !inserted {
				tb.Fatalf("admission: %v", err)
			}
			connect.AssertEqual(tb, CheckAgentKeySpend(ctx, network, key.Id, 1), AgentKeyRefusalSpendCap)
			extra := *op
			extra.OpKey = server.NewId()
			_, _, err = sidecarmodel.ComputeOpInsertOpen(env, charged, settings, &extra)
			if !errors.Is(err, sidecarmodel.ErrComputeAgentBudget) {
				tb.Errorf("second admission: %v", err)
			}
			// A worker resumes settlement with no original caller on its context.
			outcome := &sidecarmodel.ComputeOpOutcome{AmountNanoUsd: actual, EndTime: at.Add(time.Second), SettleTime: at.Add(time.Second)}
			if kind == sidecarmodel.ComputeChargeKindWebSearch {
				outcome.Units.Searches = 1
			}
			for attempt := range 2 {
				result, err := sidecarmodel.ComputeOpSettle(env, ctx, settings, network, op.OpKey, false, outcome)
				if err != nil || result.Moved != (attempt == 0) {
					tb.Fatalf("settlement attempt %d: %v", attempt, err)
				}
			}
			connect.AssertEqual(tb, CheckAgentKeySpend(ctx, network, key.Id, maximum-actual), AgentKeyRefusalNone)
			connect.AssertEqual(tb, CheckAgentKeySpend(ctx, network, key.Id, maximum-actual+1), AgentKeyRefusalSpendCap)
			extra.OpKey = server.NewId()
			extra.HoldNanoUsd = maximum - actual
			extra.ReserveNanoUsd = extra.HoldNanoUsd
			_, _, err = sidecarmodel.ComputeOpInsertOpen(env, charged, settings, &extra)
			server.Raise(err)
			_, err = sidecarmodel.ComputeOpVoid(env, ctx, network, extra.OpKey)
			server.Raise(err)
			connect.AssertEqual(tb, CheckAgentKeySpend(ctx, network, key.Id, maximum-actual), AgentKeyRefusalNone)
			read, err := GetApiKeyUsage(&GetApiKeyUsageArgs{}, agentKeyDbTestKeySession(ctx, network, user, key.Id))
			if err != nil || len(read.Days) != 1 {
				tb.Fatalf("key usage missing for %v", kind)
			}
			day := read.Days[0]
			connect.AssertEqual(tb, day.ChargeUsd, 2.0)
			connect.AssertEqual(tb, day.ModelCalls+day.Searches, int64(1))
			connect.AssertEqual(tb, day.Searches, outcome.Units.Searches)
			refund := *op
			refund.OpKey, refund.SubjectRef = server.NewId(), op.OpKey
			refund.HoldNanoUsd, refund.ReserveNanoUsd = 0, 0
			refund.State = sidecarmodel.ComputeOpStateSettled
			refund.Outcome = &sidecarmodel.ComputeOpOutcome{AmountNanoUsd: -actual, EndTime: at, SettleTime: at}
			for range 2 {
				_, _, err = sidecarmodel.ComputeOpInsertSettled(env, ctx, settings, &refund)
				server.Raise(err)
			}
			connect.AssertEqual(tb, getAgentKeySpent(ctx, network, key.Id, at).dayNanoUsd, int64(0))
			read, err = GetApiKeyUsage(&GetApiKeyUsageArgs{}, agentKeyDbTestKeySession(ctx, network, user, key.Id))
			server.Raise(err)
			connect.AssertEqual(tb, read.Days[0].ModelCalls+read.Days[0].Searches, int64(1))
		}
		all, err := GetApiKeyUsage(&GetApiKeyUsageArgs{}, owner)
		server.Raise(err)
		connect.AssertEqual(tb, len(all.Days), 2)
		ReapApiKeyUsage(ctx, at.Add(ApiKeyUsageRetention+24*time.Hour), 100)
		all, err = GetApiKeyUsage(&GetApiKeyUsageArgs{}, owner)
		server.Raise(err)
		connect.AssertEqual(tb, len(all.Days), 0)
	})
}

// The platform session is over before most intervals are charged. A worker
// can still find the account key on a replacement and a new client's work
// uses that client's own allowance.
func TestAgentComputeEnclaveUsage(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		network, user := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, network, "enclavetime", user)
		owner := session.Testing_CreateClientSession(ctx, session.NewByJwt(network, user, "enclavetime", false, false))
		env, err := core.NewEnv(&sidecar.ServiceHost{}, &core.Grants{Db: true})
		server.Raise(err)
		settings := sidecarmodel.DefaultComputeLedgerSettings()
		newKey := func(name string) server.Id {
			key, err := CreateApiKey(&CreateApiKeyArgs{Name: name, Agent: &AgentKeyPolicyArgs{SpendCapDayUsd: agentKeyDbTestFloat(5)}}, owner)
			if err != nil || key == nil || key.Error != nil {
				tb.Fatal("no launch key")
			}
			return key.Id
		}
		launch := newKey("launch")
		caller := newKey("caller")
		client := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) { recordApiKeyClientInTx(ctx, tx, caller, network, client) })
		store := computeservice.NewMcpEnclaveStore(env)
		at := server.NowUtc()
		row, created, err := store.Claim(WithAgentEnclaveOwner(ctx, network, launch, true), &computeservice.McpEnclaveRow{
			NetworkId: network, EnclaveId: server.NewId(), SidecarId: server.NewId(), Incarnation: 1, AgentOnly: true, CreateTime: at, LastSessionTime: at,
		})
		if err != nil || !created {
			tb.Fatalf("claim %v", err)
		}
		usd := UsdToNanoCents(1)
		interval := func(enclave, device server.Id) *sidecarmodel.ComputeOp {
			return &sidecarmodel.ComputeOp{
				NetworkId: network, OpKey: server.NewId(), SubjectRef: enclave, EnclaveId: &enclave, SidecarId: device,
				Kind: sidecarmodel.ComputeChargeKindEnclaveRun, Provider: 1, State: sidecarmodel.ComputeOpStateOpen, HoldNanoUsd: usd, ReserveNanoUsd: usd, StartTime: at,
			}
		}
		first := interval(row.EnclaveId, row.SidecarId)
		row, err = store.Update(ctx, network, func(current *computeservice.McpEnclaveRow) error {
			current.SuccessorEnclaveId, current.SuccessorSidecarId = server.NewId(), server.NewId()
			return nil
		})
		server.Raise(err)
		second := interval(row.SuccessorEnclaveId, row.SuccessorSidecarId)
		for _, op := range []*sidecarmodel.ComputeOp{first, second} {
			opened, _, err := sidecarmodel.ComputeOpInsertOpen(env, ctx, settings, op)
			if err != nil || !opened {
				tb.Fatalf("interval admission %v", err)
			}
			outcome := &sidecarmodel.ComputeOpOutcome{AmountNanoUsd: usd, EndTime: at.Add(time.Minute), SettleTime: at.Add(time.Minute)}
			outcome.Units.Seconds = 60
			for range 2 {
				_, err = sidecarmodel.ComputeOpSettle(env, ctx, settings, network, op.OpKey, false, outcome)
				server.Raise(err)
			}
		}
		// The work uses the successor's sidecar. A verified client takes
		// precedence over the key that pays for that sidecar's time.
		work := &sidecarmodel.ComputeOp{
			NetworkId: network, OpKey: server.NewId(), SubjectRef: server.NewId(), SidecarId: row.SuccessorSidecarId,
			Kind: sidecarmodel.ComputeChargeKindInference, Provider: 1, State: sidecarmodel.ComputeOpStateOpen, HoldNanoUsd: usd, ReserveNanoUsd: usd, StartTime: at,
		}
		_, _, err = sidecarmodel.ComputeOpInsertOpen(env, sidecarmodel.WithComputeAgentClient(ctx, client), settings, work)
		server.Raise(err)
		_, err = sidecarmodel.ComputeOpSettle(env, ctx, settings, network, work.OpKey, false, &sidecarmodel.ComputeOpOutcome{
			AmountNanoUsd: usd, EndTime: at.Add(time.Second), SettleTime: at.Add(time.Second),
		})
		server.Raise(err)
		usage, err := GetApiKeyUsage(&GetApiKeyUsageArgs{}, agentKeyDbTestKeySession(ctx, network, user, launch))
		if err != nil || len(usage.Days) != 1 {
			tb.Fatal("missing interval usage")
		}
		connect.AssertEqual(tb, usage.Days[0].EnclaveHours, 120.0/3600)
		connect.AssertEqual(tb, usage.Days[0].ChargeUsd, 2.0)
		connect.AssertEqual(tb, getAgentKeySpent(ctx, network, caller, at).dayNanoUsd, usd)
		_, err = RevokeApiKey(&RevokeApiKeyArgs{ApiKeyId: launch}, owner)
		server.Raise(err)
		_, _, err = sidecarmodel.ComputeOpInsertOpen(env, ctx, settings, interval(row.SuccessorEnclaveId, row.SuccessorSidecarId))
		if !errors.Is(err, sidecarmodel.ErrComputeAgentBudget) {
			tb.Fatalf("revoked interval %v", err)
		}
		// The sweeper must leave live accounts alone.
		settingsCleanup := DefaultDeletedNetworkCleanupSettings()
		removed := RemoveDeletedNetworksRows(ctx, []server.Id{network}, settingsCleanup)
		connect.AssertEqual(tb, removed["agent_enclave_owner"], int64(0))
		connect.AssertEqual(tb, removed["agent_spend"], int64(0))
		if outcome := RemoveNetworkWithRemovals(ctx, network, &user, &RemoveNetworkStoreSnapshot{},
			func(tx server.PgTx, scheduled *DeletedNetwork, users map[string]bool) {}).Outcome; outcome != RemoveNetworkRemoved {
			tb.Fatalf("could not remove the test network: %v", outcome)
		}
		removed = RemoveDeletedNetworksRows(ctx, []server.Id{network}, settingsCleanup)
		connect.AssertEqual(tb, removed["agent_enclave_owner"], int64(2))
		connect.AssertEqual(tb, removed["agent_spend"], int64(3))
	})
}
