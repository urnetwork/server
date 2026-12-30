package model

// A close committed on a context with a revocation listener tells it after the
// real Redis event removed the member (CPUOPT20.md §1). Creates and bare
// contexts tell nobody.

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// Records each revocation with the pair's membership Redis holds at that time.
type contractHoleRevocationRecorder struct {
	lock    sync.Mutex
	members []int64
}

func (self *contractHoleRevocationRecorder) listener(ctx context.Context, t testing.TB, source, destination server.Id) ContractHoleRevocationListener {
	return func(sourceClientId, destinationClientId server.Id) {
		if NewUnorderedTransferPair(sourceClientId, destinationClientId) != NewUnorderedTransferPair(source, destination) {
			t.Errorf("revocation named another pair")
		}
		var members int64
		server.Redis(ctx, func(client server.RedisClient) {
			var err error
			members, err = client.ZCard(ctx, contractHoleKeys(source, destination)[1]).Result()
			server.Raise(err)
		})
		self.lock.Lock()
		defer self.lock.Unlock()
		self.members = append(self.members, members)
	}
}

func (self *contractHoleRevocationRecorder) heard() []int64 {
	self.lock.Lock()
	defer self.lock.Unlock()
	return slices.Clone(self.members)
}

// Both of connect control's close paths, the legacy and the identified
// report, tell the listener after the member left Redis.
func TestContractHoleLocalCloseNotifiesAfterRedisRemoval(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newNetEscrowOrderingTestFixture(t, ctx)
		recorder := &contractHoleRevocationRecorder{}
		listenerCtx := WithContractHoleRevocationListener(ctx, recorder.listener(ctx, t, f.sourceId, f.destinationId))
		var contractIds []server.Id
		for range 3 {
			contractId, err := CreateContractNoEscrow(listenerCtx, f.sourceNetworkId, f.sourceId, f.destinationNetworkId, f.destinationId, 100)
			server.Raise(err)
			contractIds = append(contractIds, contractId)
		}
		requireContractHoleCount(t, ctx, f.sourceId, f.destinationId, 3)
		if heard := recorder.heard(); len(heard) != 0 {
			t.Fatalf("creates told the revocation listener: %v", heard)
		}

		_, err := CloseClientContractUsage(listenerCtx, contractIds[0], f.sourceId, 0, false)
		server.Raise(err)
		heard := recorder.heard()
		if len(heard) == 0 {
			t.Fatal("a legacy close did not tell the revocation listener")
		}
		for _, members := range heard {
			if members != 2 {
				t.Fatalf("the listener ran with %d members, want 2 after the close's removal", members)
			}
		}

		_, err = CloseContractWithReportUsage(listenerCtx, ContractCloseReport{
			ReportId: server.NewId(), ContractId: contractIds[1], ClientId: f.destinationId,
		})
		server.Raise(err)
		next := recorder.heard()
		if len(next) == len(heard) {
			t.Fatal("an identified report close did not tell the revocation listener")
		}
		for _, members := range next[len(heard):] {
			if members != 1 {
				t.Fatalf("the listener ran with %d members, want 1 after the close's removal", members)
			}
		}

		_, err = CloseClientContractUsage(ctx, contractIds[2], f.sourceId, 0, false)
		server.Raise(err)
		requireContractHoleCount(t, ctx, f.sourceId, f.destinationId, 0)
		if got := recorder.heard(); len(got) != len(next) {
			t.Fatal("a close on a bare context told the listener")
		}
	})
}
