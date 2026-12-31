package model

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

func TestClientCloseKeyEvents(t *testing.T) {
	clientId := server.NewId()

	removedChannel := "__keyspace@0__:" + clientRemovedKey(clientId)
	closeChannel := "__keyspace@0__:" + clientCloseKey(clientId)
	if parsed, ok := ParseClientCloseKeyEvent(closeChannel); !ok || parsed != clientId {
		t.Fatalf("close channel parsed to %s %t", parsed, ok)
	}

	// the parser accepts only its own suffix
	if _, ok := ParseClientCloseKeyEvent(removedChannel); ok {
		t.Fatal("close parser accepted a removed channel")
	}
	if _, ok := ParseClientCloseKeyEvent("__keyspace@0__:" + clientStreamHopsKey(clientId)); ok {
		t.Fatal("close parser accepted a stream hops channel")
	}
	if _, ok := ParseClientCloseKeyEvent("__keyspace@0__:{not-an-id}c_close"); ok {
		t.Fatal("close parser accepted a malformed id")
	}

	if ClientCloseKeyEventPattern(3) != "__keyspace@3__:{*}c_close" {
		t.Fatalf("close pattern %s", ClientCloseKeyEventPattern(3))
	}
}

func TestClientCloseRequestsAreTakenOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		clientId := server.NewId()
		contractIds := []server.Id{server.NewId(), server.NewId()}
		peerId := server.NewId()

		AddClientCloseRequests(ctx, clientId, contractIds, []server.Id{peerId})
		// a repeated request is one request
		AddClientCloseRequests(ctx, clientId, contractIds[:1], nil)

		var ttl time.Duration
		server.Redis(ctx, func(r server.RedisClient) {
			var err error
			ttl, err = r.PTTL(ctx, clientCloseKey(clientId)).Result()
			server.Raise(err)
		})
		if ttl <= 0 || ClientCloseTtl < ttl {
			t.Fatalf("close requests ttl %s, want (0, %s]", ttl, ClientCloseTtl)
		}

		requests := TakeClientCloseRequests(ctx, clientId, 1024)
		if !sameIds(requests.ContractIds, contractIds) || !sameIds(requests.PeerIds, []server.Id{peerId}) {
			t.Fatalf("took %d contracts and %d peers, want 2 and 1", len(requests.ContractIds), len(requests.PeerIds))
		}
		if again := TakeClientCloseRequests(ctx, clientId, 1024); !again.Empty() {
			t.Fatalf("a second take found %d contracts and %d peers", len(again.ContractIds), len(again.PeerIds))
		}

		// the limit bounds one take
		AddClientCloseRequests(ctx, clientId, contractIds, nil)
		if first := TakeClientCloseRequests(ctx, clientId, 1); len(first.ContractIds) != 1 {
			t.Fatalf("a take of 1 took %d", len(first.ContractIds))
		}
		if rest := TakeClientCloseRequests(ctx, clientId, 1024); len(rest.ContractIds) != 1 {
			t.Fatalf("the rest was %d", len(rest.ContractIds))
		}
	})
}

// The sender's final settles a contract whose receiver checkpointed at least
// its count, and asks a receiver that has counted less, or has not reported,
// for its final (CLIENTCLOSE.md section 3).
func TestSourceFinalAsksDestinationToClose(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newNetEscrowOrderingTestFixture(t, ctx)
		const byteCount = ByteCount(11)

		newContract := func() server.Id {
			escrow, posts := createNetEscrowOrderingTestContract(ctx, f, 40)
			server.RunPosts(ctx, posts...)
			return escrow.ContractId
		}
		report := func(contractId server.Id, clientId server.Id, used ByteCount, checkpoint bool) {
			if _, err := CloseContractWithReport(ctx, ContractCloseReport{ReportId: server.NewId(), ContractId: contractId, ClientId: clientId, AckedByteCount: used, Checkpoint: checkpoint}); err != nil {
				t.Fatal(err)
			}
		}
		takeDestination := func() *ClientCloseRequests {
			return TakeClientCloseRequests(ctx, f.destinationId, 1024)
		}
		settledDestination := func(contractId server.Id) (final bool, used ByteCount, settled bool) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT NOT checkpoint, used_transfer_byte_count,
					(SELECT outcome IS NOT NULL FROM transfer_contract WHERE contract_id=$1)
					FROM contract_close WHERE contract_id=$1 AND party=$2`, contractId, ContractPartyDestination).Scan(&final, &used, &settled))
			})
			return
		}

		// the receiver checkpointed at its sequence exit; the sender's final
		// settles the contract with the checkpoint's count and asks nothing
		checkpointed := newContract()
		report(checkpointed, f.destinationId, byteCount, true)
		report(checkpointed, f.sourceId, byteCount, false)
		if final, used, settled := settledDestination(checkpointed); !final || used != byteCount || !settled {
			t.Fatalf("sender's final after the receiver's checkpoint: final=%t bytes=%d settled=%t, want a settled final of %d bytes", final, used, settled, byteCount)
		}
		if requests := takeDestination(); !requests.Empty() {
			t.Fatal("a settled contract asked the receiver to close")
		}
		if requests := TakeClientCloseRequests(ctx, f.sourceId, 1024); !requests.Empty() {
			t.Fatal("the sender was asked to close its own final")
		}

		// a receiver that counted less than the final has a report to make and is
		// asked for its final, however much is missing
		for _, senderByteCount := range []ByteCount{2, AcceptableTransfersByteDifference + 1, AcceptableTransfersByteDifference + 2} {
			behind := newContract()
			report(behind, f.destinationId, 1, true)
			report(behind, f.sourceId, senderByteCount, false)
			if final, _, settled := settledDestination(behind); final || settled {
				t.Fatalf("a final of %d bytes above the receiver's checkpoint settled", senderByteCount)
			}
			if requests := takeDestination(); !slices.Equal(requests.ContractIds, []server.Id{behind}) || len(requests.PeerIds) != 0 {
				t.Fatalf("a receiver below a final of %d bytes was asked to close %d contracts and %d peers, want the contract", senderByteCount, len(requests.ContractIds), len(requests.PeerIds))
			}
		}

		// one that counted more than the tolerance above the final has none
		// missing: the contract is left to the expiry sweep
		ahead := newContract()
		report(ahead, f.destinationId, AcceptableTransfersByteDifference+2, true)
		report(ahead, f.sourceId, 1, false)
		if final, _, settled := settledDestination(ahead); final || settled {
			t.Fatal("counts beyond the tolerance settled")
		}
		if requests := takeDestination(); !requests.Empty() {
			t.Fatal("a receiver above the final was asked to close")
		}

		// a receiver that has no report yet is asked for its final
		unreported := newContract()
		report(unreported, f.sourceId, byteCount, false)
		if requests := takeDestination(); !slices.Equal(requests.ContractIds, []server.Id{unreported}) || len(requests.PeerIds) != 0 {
			t.Fatalf("an unreported receiver was asked to close %d contracts and %d peers, want the contract", len(requests.ContractIds), len(requests.PeerIds))
		}
		// its zero final settles the contract on reports
		report(unreported, f.destinationId, 0, false)
		if final, _, settled := settledDestination(unreported); !final || !settled {
			t.Fatal("the receiver's zero final did not settle the contract")
		}

		// a receiver that already sent its final is not asked
		final := newContract()
		report(final, f.destinationId, byteCount, false)
		report(final, f.sourceId, byteCount, false)
		if requests := takeDestination(); !requests.Empty() {
			t.Fatal("a receiver that already sent its final was asked to close")
		}

		// a sender checkpoint asks nothing
		senderCheckpoint := newContract()
		report(senderCheckpoint, f.sourceId, byteCount, true)
		if requests := takeDestination(); !requests.Empty() {
			t.Fatal("a sender checkpoint asked the receiver to close")
		}

		// a repeated sender final asks nothing more
		repeated := newContract()
		repeatedReport := ContractCloseReport{ReportId: server.NewId(), ContractId: repeated, ClientId: f.sourceId, AckedByteCount: byteCount}
		if _, err := CloseContractWithReport(ctx, repeatedReport); err != nil {
			t.Fatal(err)
		}
		takeDestination()
		if _, err := CloseContractWithReport(ctx, repeatedReport); err != nil {
			t.Fatal(err)
		}
		if requests := takeDestination(); !requests.Empty() {
			t.Fatal("a retried sender final asked the receiver again")
		}

		// the legacy id-less report path asks the same, and settles the same
		legacy := newContract()
		if err := CloseContract(ctx, legacy, f.sourceId, byteCount, false); err != nil {
			t.Fatal(err)
		}
		if requests := takeDestination(); !slices.Equal(requests.ContractIds, []server.Id{legacy}) {
			t.Fatalf("a legacy sender final asked the receiver to close %d contracts, want 1", len(requests.ContractIds))
		}
		legacyCheckpointed := newContract()
		if err := CloseContract(ctx, legacyCheckpointed, f.destinationId, byteCount, true); err != nil {
			t.Fatal(err)
		}
		if err := CloseContract(ctx, legacyCheckpointed, f.sourceId, byteCount, false); err != nil {
			t.Fatal(err)
		}
		if final, used, settled := settledDestination(legacyCheckpointed); !final || used != byteCount || !settled {
			t.Fatal("a legacy sender final after the receiver's checkpoint did not settle")
		}
	})
}

// An api removal sets the client's removed flag and asks each counterparty to
// close its open contracts and sequences with the client (CLIENTCLOSE.md
// section 4).
func TestRemoveNetworkClientAsksCounterpartiesToClose(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newNetEscrowOrderingTestFixture(t, ctx)

		open, posts := createNetEscrowOrderingTestContract(ctx, f, 40)
		server.RunPosts(ctx, posts...)
		settled, posts := createNetEscrowOrderingTestContract(ctx, f, 40)
		server.RunPosts(ctx, posts...)
		for _, clientId := range []server.Id{f.sourceId, f.destinationId} {
			if _, err := CloseContractWithReport(ctx, ContractCloseReport{ReportId: server.NewId(), ContractId: settled.ContractId, ClientId: clientId, AckedByteCount: 1}); err != nil {
				t.Fatal(err)
			}
		}
		TakeClientCloseRequests(ctx, f.destinationId, 1024)

		if IsClientRemoved(ctx, f.sourceId) {
			t.Fatal("an active client is flagged removed")
		}
		ownerSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId: f.sourceNetworkId,
			UserId:    server.NewId(),
		})
		result, err := RemoveNetworkClient(&RemoveNetworkClientArgs{ClientId: f.sourceId}, ownerSession)
		if err != nil || result == nil || result.Error != nil {
			t.Fatalf("remove client: %v", err)
		}
		if !IsClientRemoved(ctx, f.sourceId) {
			t.Fatal("the removed client is not flagged removed")
		}
		if IsClientRemoved(ctx, f.destinationId) {
			t.Fatal("the counterparty is flagged removed")
		}

		// the open contract's read runs off the request path
		var requests *ClientCloseRequests
		deadline := time.Now().Add(10 * time.Second)
		for {
			requests = TakeClientCloseRequests(ctx, f.destinationId, 1024)
			if !requests.Empty() || time.Now().After(deadline) {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(50 * time.Millisecond):
			}
		}
		if !slices.Equal(requests.ContractIds, []server.Id{open.ContractId}) || !slices.Equal(requests.PeerIds, []server.Id{f.sourceId}) {
			t.Fatalf("the counterparty was asked to close %d contracts and %d peers, want the open contract and the removed client", len(requests.ContractIds), len(requests.PeerIds))
		}
	})
}

// A process that may have missed events checks the flag directly.
func TestClientsRemovedFlag(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		removed := server.NewId()
		kept := server.NewId()
		SetClientsRemoved(ctx, []server.Id{removed})
		if !IsClientRemoved(ctx, removed) || IsClientRemoved(ctx, kept) {
			t.Fatal("removed flag mismatch")
		}
		var ttl time.Duration
		server.Redis(ctx, func(r server.RedisClient) {
			var err error
			ttl, err = r.PTTL(ctx, clientRemovedKey(removed)).Result()
			server.Raise(err)
		})
		if flagTtl := DefaultClientRemovedSendSettings().FlagTtl; ttl <= 0 || flagTtl < ttl {
			t.Fatalf("removed flag ttl %s, want (0, %s]", ttl, flagTtl)
		}
	})
}

func sameIds(a []server.Id, b []server.Id) bool {
	a = slices.Clone(a)
	b = slices.Clone(b)
	slices.SortFunc(a, func(x server.Id, y server.Id) int { return x.Cmp(y) })
	slices.SortFunc(b, func(x server.Id, y server.Id) int { return x.Cmp(y) })
	return slices.Equal(a, b)
}
