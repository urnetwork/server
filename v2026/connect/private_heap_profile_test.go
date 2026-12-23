package connect

import (
	"context"
	"testing"

	clientconnect "github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026/internal/privateheapprofile"
)

func TestPrivateHeapCompanionLifecycle(t *testing.T) {
	if privateHeapProfileCompanion(nil, nil).Available {
		t.Fatal("missing owners reported available")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	exchange := &Exchange{ctx: ctx}
	key := connectListenerKey{transport: connectListenerTransportH3, port: 443}
	handler := &ConnectHandler{ctx: ctx, exchange: exchange, listenerStates: map[connectListenerKey]bool{key: true}}
	s := privateHeapProfileCompanion(exchange, handler)
	if !s.Available || !s.ListenerReady || !s.ServingActive || s.SDKPayload != nil {
		t.Fatal("live owner or unavailable SDK qualifier lost")
	}
	handler.exchange = &Exchange{ctx: ctx}
	if privateHeapProfileCompanion(exchange, handler).Available {
		t.Fatal("unrelated handler joined")
	}
	handler.exchange = exchange
	handler.listenerStates[key] = false
	s = privateHeapProfileCompanion(exchange, handler)
	if s.ListenerReady || !s.ServingActive {
		t.Fatal("listener and lifecycle states conflated")
	}
	exchange.draining.Store(true)
	s = privateHeapProfileCompanion(exchange, handler)
	if !s.Available || s.ServingActive {
		t.Fatal("draining owner state")
	}
	exchange.draining.Store(false)
	handler.closing = true
	if privateHeapProfileCompanion(exchange, handler).ServingActive {
		t.Fatal("closing owner reported serving")
	}
	handler.closing = false
	cancel()
	if privateHeapProfileCompanion(exchange, handler).ServingActive {
		t.Fatal("canceled owner reported serving")
	}
}

func TestPrivateHeapCompanionPayloadConservation(t *testing.T) {
	ledger := &residentPayloadLedger{}
	exchange := &Exchange{ctx: context.Background(), payloadOwnerLedger: ledger}
	charge := residentPayloadCharge{messages: 2, logical: 200, backing: 512}
	ledger.update(residentPayloadForwardOutput, 7, charge, true)
	s := privateHeapProfileCompanion(exchange, nil).ResidentPayload
	if s == nil || !s.Enabled || !s.Complete || s.Stages[2].Stage != "forward_output" || s.Stages[2].Messages != 2 || s.Stages[2].BackingByteCharges != 512 || s.Stages[2].AdmittedTotal != 2 {
		t.Fatal("held ownership context")
	}
	ledger.shards[0].writers.Add(1)
	s = privateHeapProfileCompanion(exchange, nil).ResidentPayload
	ledger.shards[0].writers.Add(-1)
	if s == nil || !s.Enabled || s.Complete {
		t.Fatal("incomplete snapshot became authoritative")
	}
	for _, stage := range s.Stages {
		if stage.Messages != 0 || stage.BackingByteCharges != 0 || stage.AdmittedTotal != 0 || stage.Stage != "" {
			t.Fatal("incomplete ownership values retained")
		}
	}
	ledger.update(residentPayloadForwardOutput, 7, charge, false)
	s = privateHeapProfileCompanion(exchange, nil).ResidentPayload
	if !s.Complete || s.Stages[2].Messages != 0 || s.Stages[2].ReleasedTotal != 2 || s.Stages[2].BackingByteCharges != 0 {
		t.Fatal("final release missing")
	}
	exchange.payloadOwnerLedger = nil
	s = privateHeapProfileCompanion(exchange, nil).ResidentPayload
	if s == nil || s.Enabled || s.Complete {
		t.Fatal("disabled payload accounting represented as zero")
	}
}

// The companion reports every message pool class connect defines, in connect's
// order, and charges a shared root to its class once, until the last owner
// returns it. Connect's own list is the expected layout, so a class connect
// adds cannot leave the companion incomplete again.
func TestPrivateHeapCompanionPoolRootConservation(t *testing.T) {
	classes := clientconnect.GetMessagePoolClassStats()
	before := privateHeapProfileCompanion(nil, nil)
	if !before.PoolClassesComplete || len(before.PoolClasses) != len(classes) {
		t.Fatalf("pool class context unavailable: complete=%t classes=%d, connect defines %d", before.PoolClassesComplete, len(before.PoolClasses), len(classes))
	}
	for i, class := range classes {
		if before.PoolClasses[i].Size != class.Size {
			t.Fatalf("pool class layout: class %d is %d, connect defines %d", i, before.PoolClasses[i].Size, class.Size)
		}
	}
	for i, class := range classes {
		message := clientconnect.MessagePoolGet(class.Size)
		if clientconnect.MessagePoolRootByteCount(message) != clientconnect.ByteCount(class.Size) {
			t.Fatalf("a %d-byte message did not take its own class", class.Size)
		}
		shared := clientconnect.MessagePoolShareReadOnly(message)
		during := privateHeapProfileCompanion(nil, nil)
		if during.PoolClasses[i].Taken != before.PoolClasses[i].Taken+1 || during.PoolClasses[i].Returned != before.PoolClasses[i].Returned {
			t.Fatalf("class %d: shared pool root charged more than once", class.Size)
		}
		clientconnect.MessagePoolReturn(message)
		partial := privateHeapProfileCompanion(nil, nil)
		if partial.PoolClasses[i].Returned != before.PoolClasses[i].Returned {
			t.Fatalf("class %d: root returned while shared owner still holds it", class.Size)
		}
		clientconnect.MessagePoolReturn(shared)
		after := privateHeapProfileCompanion(nil, nil)
		if after.PoolClasses[i].Returned != before.PoolClasses[i].Returned+1 {
			t.Fatalf("class %d: final pool root return missing", class.Size)
		}
		before = after
	}
}

// The companion takes connect's class list as it comes: a class connect adds
// later is reported with the others, and only a missing, unsized or misordered
// class makes the sample incomplete, with no class values.
func TestPrivateHeapPoolClassesFollowConnectsList(t *testing.T) {
	stats := func(sizes ...int) []*clientconnect.MessagePoolClassStats {
		classes := make([]*clientconnect.MessagePoolClassStats, len(sizes))
		for i, size := range sizes {
			classes[i] = &clientconnect.MessagePoolClassStats{
				Size: size, Capacity: i + 1, Retained: i,
				Taken: uint64(10 * (i + 1)), Returned: uint64(9 * (i + 1)), Created: uint64(i + 2),
			}
		}
		return classes
	}
	// a sixth class, after the five connect defines today
	added := stats(256, 2048, 4096, 8192, 12288, 16384)
	poolClasses, complete := privateHeapPoolClasses(added)
	if !complete || len(poolClasses) != len(added) {
		t.Fatalf("an added class: complete=%t classes=%d, want %d", complete, len(poolClasses), len(added))
	}
	for i, class := range added {
		want := privateheapprofile.PoolClass{
			Size: class.Size, Capacity: class.Capacity, Retained: class.Retained,
			Taken: class.Taken, Returned: class.Returned, Created: class.Created,
		}
		if poolClasses[i] != want {
			t.Fatalf("class %d: %+v, want %+v", i, poolClasses[i], want)
		}
	}
	missing := stats(256, 2048, 4096)
	missing[1] = nil
	for _, classes := range [][]*clientconnect.MessagePoolClassStats{nil, missing, stats(256, 4096, 2048), stats(256, 256), stats(0, 256)} {
		if poolClasses, complete := privateHeapPoolClasses(classes); complete || poolClasses != nil {
			t.Fatalf("an incomplete class list was reported: %+v", poolClasses)
		}
	}
}

func TestPrivateHeapDefaultAndInvalidTarget(t *testing.T) {
	s, err := startPrivateHeapProfile(context.Background(), "", nil, nil)
	if err != nil || s != nil {
		t.Fatal("default touched runtime authority")
	}
	s, err = startPrivateHeapProfile(context.Background(), "by-us-fmt-5-edge-5/g1", nil, nil)
	if err == nil || s != nil {
		t.Fatal("invalid target accepted")
	}
}
