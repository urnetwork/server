// The goroutines of packet allowance refreshes (resident_contract_refreshers.go),
// under a virtual clock and a fake lease reader.
package connect

import (
	"bytes"
	"context"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The calling goroutine's id, from the first line of its stack: "goroutine N [".
func residentContractRefreshGoroutineId() uint64 {
	var stack [64]byte
	fields := bytes.Fields(stack[:runtime.Stack(stack[:], false)])
	id, err := strconv.ParseUint(string(fields[1]), 10, 64)
	if err != nil {
		panic(err)
	}
	return id
}

// A manager whose refreshes run on refreshers, as a resident's run on its
// exchange's.
func residentRefreshControl(t *testing.T, refreshers *residentContractRefreshers) (*residentContractManager, server.Id, server.Id) {
	t.Helper()
	manager, _, source, destination := residentReadControl(t)
	manager.refreshers = refreshers
	return manager, source, destination
}

// A pair that forwards for two minutes refreshes its lease seven times. The
// refreshes run on one goroutine, which keeps the stack the first one grew. A
// goroutine for each refresh grew seven.
func TestResidentContractRefreshesReuseOneGoroutine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		refreshers := newResidentContractRefreshers(ctx, 4)
		manager, source, destination := residentRefreshControl(t, refreshers)
		reader := newResidentLeaseWindowReader(time.Now().Add(time.Hour))
		forwardGoroutineId := residentContractRefreshGoroutineId()
		var refreshGoroutineIds []uint64
		manager.readContract = func(ctx context.Context, source, destination server.Id) residentContractAllowance {
			// one read at a time: synctest.Wait below ends each refresh before
			// the next packet
			if goroutineId := residentContractRefreshGoroutineId(); goroutineId != forwardGoroutineId {
				refreshGoroutineIds = append(refreshGoroutineIds, goroutineId)
			}
			return reader.read(ctx, source, destination)
		}
		for start := time.Now(); time.Since(start) < 2*time.Minute; time.Sleep(time.Second) {
			if !manager.HasActiveContract(source, destination) {
				t.Fatalf("open pair refused at %s", time.Since(start))
			}
			synctest.Wait()
		}
		if got := len(refreshGoroutineIds); got != 7 {
			t.Fatalf("two minutes of forwarding refreshed %d times, want 7", got)
		}
		slices.Sort(refreshGoroutineIds)
		if got := len(slices.Compact(refreshGoroutineIds)); got != 1 {
			t.Fatalf("7 refreshes, one at a time, ran on %d goroutines, want 1", got)
		}
		if err := manager.CloseAndWait(context.Background()); err != nil {
			t.Error(err)
		}
		cancel()
		refreshers.workers.Wait()
	})
}

// A refresh never waits for another one: with every goroutine held in a read,
// each further pair's refresh still starts at once. Afterwards only
// maxIdleCount goroutines wait, and they end with the exchange's context.
func TestResidentContractRefreshesNeverWaitAndIdleIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		const maxIdleCount = 2
		const pairCount = 8
		refreshers := newResidentContractRefreshers(ctx, maxIdleCount)
		started := make(chan struct{}, pairCount)
		release := make(chan struct{})
		for range pairCount {
			refreshers.start(func() {
				started <- struct{}{}
				<-release
			})
		}
		synctest.Wait()
		if got := len(started); got != pairCount {
			t.Fatalf("%d of %d refreshes started while the others were held", got, pairCount)
		}
		close(release)
		synctest.Wait()
		func() {
			refreshers.stateLock.Lock()
			defer refreshers.stateLock.Unlock()
			if refreshers.idleCount != maxIdleCount {
				t.Fatalf("%d goroutines wait after the refreshes, want %d", refreshers.idleCount, maxIdleCount)
			}
		}()
		cancel()
		refreshers.workers.Wait()
		if refreshers.idleCount != 0 {
			t.Fatalf("%d goroutines still wait after the exchange ended", refreshers.idleCount)
		}
	})
}

// A refresh that raises ends alone: its goroutine serves the next one.
func TestResidentContractRefreshRaiseKeepsItsGoroutine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		refreshers := newResidentContractRefreshers(ctx, 1)
		var goroutineIds []uint64
		refreshers.start(func() {
			goroutineIds = append(goroutineIds, residentContractRefreshGoroutineId())
			panic(context.Canceled)
		})
		synctest.Wait()
		refreshers.start(func() {
			goroutineIds = append(goroutineIds, residentContractRefreshGoroutineId())
		})
		synctest.Wait()
		if len(goroutineIds) != 2 || goroutineIds[0] != goroutineIds[1] {
			t.Fatalf("a refresh after a raise ran on goroutines %v, want the same one twice", goroutineIds)
		}
		cancel()
		refreshers.workers.Wait()
	})
}

// A refresh its manager counted still runs once the exchange closed, so the
// manager's join ends.
func TestResidentContractRefreshRunsAfterTheExchangeClosed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		refreshers := newResidentContractRefreshers(ctx, 4)
		refreshers.closeWorkers()
		cancel()
		var refreshes sync.WaitGroup
		refreshes.Add(1)
		refreshers.start(refreshes.Done)
		refreshes.Wait()
		// nothing was admitted after the close
		refreshers.workers.Wait()
	})
}

// Every resident refreshes on its exchange's goroutines, and the exchange's
// join after its close waits for a refresh in flight.
func TestExchangeResidentsShareContractRefreshers(t *testing.T) {
	ctx, cancel := context.WithTimeout(server.WithoutPostgres(context.Background()), 20*time.Second)
	defer cancel()
	exchange := newResidentConstructionExchange(ctx)
	defer exchange.Close()
	exchange.contractRefreshers = newResidentContractRefreshers(exchange.ctx, exchange.settings.ContractRefreshMaxIdleCount)
	exchange.residentProfileForTest = func(context.Context, server.Id) (server.Id, bool, model.NetworkPeerCategory, *model.NetworkPeer, bool) {
		return server.Id{}, false, model.NetworkPeerCategory(0), nil, false
	}
	for range 2 {
		resident := NewResident(ctx, exchange, server.NewId(), server.NewId(), server.NewId())
		defer func() {
			if err := resident.CloseAndWait(ctx); err != nil {
				t.Error(err)
			}
		}()
		if resident.residentContractManager.refreshers != exchange.contractRefreshers {
			t.Fatal("a resident does not refresh on its exchange's goroutines")
		}
	}
	started, release := make(chan struct{}), make(chan struct{})
	exchange.contractRefreshers.start(func() {
		close(started)
		<-release
	})
	<-started
	exchange.Close()
	heldCtx, heldCancel := context.WithTimeout(ctx, 200*time.Millisecond)
	idle := exchange.WaitForIdle(heldCtx)
	heldCancel()
	close(release)
	if idle {
		t.Fatal("the exchange's join returned with a refresh in flight")
	}
	if !exchange.WaitForIdle(ctx) {
		t.Fatal("the exchange's join did not return after its last refresh")
	}
}

// An exchange makes its refreshers with the settings' idle bound.
func TestExchangeMakesContractRefreshers(t *testing.T) {
	settings := DefaultExchangeSettings()
	settings.KeyEventDelivery.Enabled = false
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	exchange := NewExchange(ctx, "synthetic", "connect", "synthetic", nil, nil, settings)
	defer exchange.Close()
	if exchange.contractRefreshers == nil {
		t.Fatal("the exchange made no refreshers")
	}
	if got := exchange.contractRefreshers.maxIdleCount; got <= 0 || got != settings.ContractRefreshMaxIdleCount {
		t.Fatalf("the exchange keeps %d goroutines for the next refresh, want the settings' %d, above 0", got, settings.ContractRefreshMaxIdleCount)
	}
}
