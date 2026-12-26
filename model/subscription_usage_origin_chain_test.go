// Every contract of a chain serves the endpoint whose plain contract began it,
// so the other endpoint is the one its usage credits.
package model

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// Closes a contract of the pair with one final report of used bytes from each
// side, and returns the providers its settled usage credits.
func settledUsageChainTestCredits(t testing.TB, ctx context.Context, clients escrowSelectionTestClients, contractId server.Id, used ByteCount) map[server.Id]ByteCount {
	t.Helper()
	for _, clientId := range []server.Id{clients.payerId, clients.providerId} {
		if err := CloseContract(ctx, contractId, clientId, used, false); err != nil {
			t.Fatalf("close %s: %v", contractId, err)
		}
	}
	var outcome *string
	var data []byte
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT outcome::text, provider_usage FROM transfer_contract WHERE contract_id=$1`, contractId).Scan(&outcome, &data))
	})
	if outcome == nil || *outcome != string(ContractOutcomeSettled) {
		t.Fatalf("contract %s has outcome %v, want it settled", contractId, outcome)
	}
	snapshot, err := decodeContractUsageSnapshot(data)
	if err != nil {
		t.Fatal(err)
	}
	credits := map[server.Id]ByteCount{}
	for _, provider := range snapshot.Providers {
		credits[provider.ClientId] = provider.ByteCount
	}
	return credits
}

// A client opens a forward contract, its provider the return companion, and
// the client the reply carrier that answers the companion. All three serve the
// client, so each credits the provider with its bytes, and the epoch's usage
// lists the provider alone, before the extender amendment and under it, with
// nothing in the extender pool. The same holds for each way a contract is
// inserted: with a Redis reservation, on the ledger alone and without escrow.
func TestReplyCarrierUsageCreditsTheServingClient(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := WithProviderWorkSessionSource(t.Context(), nil)
		start := server.NowUtc().Add(-time.Minute)
		want := map[server.Id]int64{}
		type createPlain func(context.Context, server.Id, server.Id, server.Id, server.Id, ByteCount) (*TransferEscrow, error)
		type createCompanion func(context.Context, server.Id, server.Id, server.Id, server.Id, ByteCount, time.Duration) (*TransferEscrow, error)
		for _, way := range []struct {
			name      string
			escrowed  bool
			plain     createPlain
			companion createCompanion
		}{
			{name: "redis escrow", escrowed: true, plain: CreateTransferEscrow, companion: CreateCompanionTransferEscrow},
			{name: "ledger escrow", escrowed: true, plain: createTransferEscrow, companion: createCompanionTransferEscrow},
			{name: "zero escrow", plain: CreateZeroEscrowContract, companion: CreateZeroEscrowCompanionContract},
		} {
			clients := newEscrowSelectionTestClients(t, ctx)
			addContractPayoutTestBalance(ctx, clients.payerNetworkId, 8192)
			created := func(name string, escrow *TransferEscrow, err error) server.Id {
				if err != nil {
					t.Fatalf("%s, %s: %v", way.name, name, err)
				}
				return escrow.ContractId
			}
			forward, err := way.plain(ctx, clients.payerNetworkId, clients.payerId, clients.providerNetworkId, clients.providerId, 1024)
			forwardId := created("forward", forward, err)
			back, err := way.companion(ctx, clients.providerNetworkId, clients.providerId, clients.payerNetworkId, clients.payerId, 1024, time.Hour)
			returnId := created("return companion", back, err)
			carrier, err := way.companion(ctx, clients.payerNetworkId, clients.payerId, clients.providerNetworkId, clients.providerId, 1024, time.Hour)
			carrierId := created("reply carrier", carrier, err)
			if state := readZeroEscrowTestState(t, ctx, carrierId); state.companionContractId == nil || *state.companionContractId != returnId {
				t.Fatalf("%s: the reply carrier answers %v, want the return companion %s", way.name, state.companionContractId, returnId)
			}
			for _, contract := range []struct {
				name       string
				contractId server.Id
				used       ByteCount
			}{
				{name: "forward", contractId: forwardId, used: 100},
				{name: "return companion", contractId: returnId, used: 1000},
				{name: "reply carrier", contractId: carrierId, used: 10},
			} {
				credits := settledUsageChainTestCredits(t, ctx, clients, contract.contractId, contract.used)
				if !maps.Equal(credits, map[server.Id]ByteCount{clients.providerId: contract.used}) {
					t.Errorf("%s, %s: usage credits %v, want the provider %s with %d (the client is %s)",
						way.name, contract.name, credits, clients.providerId, contract.used, clients.payerId)
				}
				if way.escrowed {
					// the money of the same contract goes to the provider's network
					amounts := contractPayoutTestAmounts(t, ctx, contract.contractId)
					if len(amounts) != 1 || amounts[clients.providerNetworkId].byteCount != contract.used {
						t.Errorf("%s, %s: payouts %v, want the provider's network with %d bytes", way.name, contract.name, amounts, contract.used)
					}
				}
			}
			want[clients.providerId] = 1110
		}

		end := server.NowUtc().Add(time.Minute)
		usages, err := GetStEpochProviderUsageAtEpoch(ctx, 7, start, end)
		if err != nil {
			t.Fatal(err)
		}
		if got := stAmendedDbUsages(usages); !maps.Equal(got, want) {
			t.Errorf("the epoch's usage is %v, want %v", got, want)
		}
		amended, pool, err := GetStEpochAmendedUsageAtEpoch(ctx, 8, start, end, StExtenderAmendment{FirstEpoch: 8}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := stAmendedDbUsages(amended); !maps.Equal(got, want) {
			t.Errorf("the amended epoch's usage is %v, want %v", got, want)
		}
		if pool.PooledBytes() != 0 {
			t.Errorf("the extender pool holds %d bytes, want none", pool.PooledBytes())
		}
	})
}

// A return companion whose only origin left is a reply carrier still serves
// the client: the origin alternates sides along the chain, whatever its depth.
func TestCompanionOfAReplyCarrierServesTheSameClient(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := WithProviderWorkSessionSource(t.Context(), nil)
		clients := newEscrowSelectionTestClients(t, ctx)
		forward, err := CreateZeroEscrowContract(ctx, clients.payerNetworkId, clients.payerId, clients.providerNetworkId, clients.providerId, 1024)
		requireZeroEscrowTestResult(t, ctx, forward, err, 1024)
		back, err := CreateZeroEscrowCompanionContract(ctx, clients.providerNetworkId, clients.providerId, clients.payerNetworkId, clients.payerId, 1024, time.Hour)
		requireZeroEscrowTestResult(t, ctx, back, err, 1024)
		carrier, err := CreateZeroEscrowCompanionContract(ctx, clients.payerNetworkId, clients.payerId, clients.providerNetworkId, clients.providerId, 1024, time.Hour)
		requireZeroEscrowTestResult(t, ctx, carrier, err, 1024)
		settledUsageChainTestCredits(t, ctx, clients, forward.ContractId, 1)

		// a linger that ends in the future finds no closed contract
		next, err := CreateZeroEscrowCompanionContract(ctx, clients.providerNetworkId, clients.providerId, clients.payerNetworkId, clients.payerId, 1024, -time.Hour)
		requireZeroEscrowTestResult(t, ctx, next, err, 1024)
		if next.CompanionContractId == nil || *next.CompanionContractId != carrier.ContractId {
			t.Fatalf("the next return companion answers %v, want the reply carrier %s", next.CompanionContractId, carrier.ContractId)
		}
		for _, contract := range []struct {
			name         string
			contractId   server.Id
			wantIsSource bool
		}{
			{name: "return companion", contractId: back.ContractId, wantIsSource: false},
			{name: "reply carrier", contractId: carrier.ContractId, wantIsSource: true},
			{name: "next return companion", contractId: next.ContractId, wantIsSource: false},
		} {
			isSource := readZeroEscrowTestState(t, ctx, contract.contractId).usageOriginIsSource
			if isSource == nil {
				t.Errorf("%s: no usage origin, want source %t", contract.name, contract.wantIsSource)
			} else if *isSource != contract.wantIsSource {
				t.Errorf("%s: usage origin is source %t, want %t", contract.name, *isSource, contract.wantIsSource)
			}
		}
	})
}

// A reply carrier may have recorded the serving client as its usage origin.
// Between two networks its payer tells the origin, so a return companion that
// answers it still serves the client. In one network, where the payer is on
// both sides, the recorded origin decides.
func TestCompanionTakesTheOriginFromThePayingSide(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := WithProviderWorkSessionSource(t.Context(), nil)
		// a linger that ends in the future finds no closed contract
		const openOnly = -time.Hour
		requireCompanion := func(name string, escrow *TransferEscrow, err error, anchorId server.Id, wantIsSource bool) {
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if escrow.CompanionContractId == nil || *escrow.CompanionContractId != anchorId {
				t.Fatalf("%s: it answers %v, want %s", name, escrow.CompanionContractId, anchorId)
			}
			isSource := readZeroEscrowTestState(t, ctx, escrow.ContractId).usageOriginIsSource
			if isSource == nil {
				t.Errorf("%s: no usage origin, want source %t", name, wantIsSource)
			} else if *isSource != wantIsSource {
				t.Errorf("%s: usage origin is source %t, want %t", name, *isSource, wantIsSource)
			}
		}
		for _, way := range []struct {
			name      string
			companion func(context.Context, server.Id, server.Id, server.Id, server.Id, ByteCount, time.Duration) (*TransferEscrow, error)
		}{
			{name: "redis escrow", companion: CreateCompanionTransferEscrow},
			{name: "ledger escrow", companion: createCompanionTransferEscrow},
			{name: "zero escrow", companion: CreateZeroEscrowCompanionContract},
		} {
			clients := newEscrowSelectionTestClients(t, ctx)
			addContractPayoutTestBalance(ctx, clients.payerNetworkId, 8192)
			forward, err := CreateTransferEscrow(ctx, clients.payerNetworkId, clients.payerId, clients.providerNetworkId, clients.providerId, 1024)
			if err != nil {
				t.Fatalf("%s: %v", way.name, err)
			}
			back, err := CreateCompanionTransferEscrow(ctx, clients.providerNetworkId, clients.providerId, clients.payerNetworkId, clients.payerId, 1024, time.Hour)
			requireCompanion(way.name+", return companion", back, err, forward.ContractId, false)
			carrier, err := CreateCompanionTransferEscrow(ctx, clients.payerNetworkId, clients.payerId, clients.providerNetworkId, clients.providerId, 1024, time.Hour)
			requireCompanion(way.name+", reply carrier", carrier, err, back.ContractId, true)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET usage_origin_is_source=false WHERE contract_id=$1`, carrier.ContractId))
			})
			settledUsageChainTestCredits(t, ctx, clients, forward.ContractId, 1)

			next, err := way.companion(ctx, clients.providerNetworkId, clients.providerId, clients.payerNetworkId, clients.payerId, 1024, openOnly)
			requireCompanion(way.name+", next return companion", next, err, carrier.ContractId, false)
			credits := settledUsageChainTestCredits(t, ctx, clients, next.ContractId, 1000)
			if !maps.Equal(credits, map[server.Id]ByteCount{clients.providerId: 1000}) {
				t.Errorf("%s, next return companion: usage credits %v, want the provider %s with 1000", way.name, credits, clients.providerId)
			}
		}

		clients := newEscrowSelectionTestClients(t, ctx)
		networkId, consumerId, providerId := clients.payerNetworkId, clients.payerId, server.NewId()
		Testing_CreateDevice(ctx, networkId, server.NewId(), providerId, "", "")
		addContractPayoutTestBalance(ctx, networkId, 8192)
		reply, err := CreateTransferEscrow(WithContractUsageOrigin(ctx, false), networkId, providerId, networkId, consumerId, 1024)
		if err != nil {
			t.Fatal(err)
		}
		companion, err := CreateCompanionTransferEscrow(ctx, networkId, consumerId, networkId, providerId, 1024, time.Hour)
		requireCompanion("one network, companion", companion, err, reply.ContractId, true)
	})
}
