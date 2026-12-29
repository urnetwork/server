// The kept slot of a failed provider, from the connection's side: the end of a
// connection that held a normal slot keeps it (model.KeepProviderIntentSlot),
// and the provider that returns is served while another one is not.
package connect

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Only the end of a connection whose last observed state held a normal slot
// keeps it, once, in the connection's address group and connect group, and on
// a context that outlives the connection's.
func TestProviderIntentCheckKeepsAHeldNormalSlot(t *testing.T) {
	normal := &model.ProviderIntentState{Status: model.ProviderIntentStatusNormal}
	for _, c := range []struct {
		name   string
		states []*model.ProviderIntentState
		keep   bool
	}{
		{name: "never started"},
		{name: "normal slot", states: []*model.ProviderIntentState{normal}, keep: true},
		{name: "pending", states: []*model.ProviderIntentState{{Status: model.ProviderIntentStatusPending}}},
		{name: "qualified", states: []*model.ProviderIntentState{{Status: model.ProviderIntentStatusQualified}}},
		{name: "exempt in the address group", states: []*model.ProviderIntentState{{Status: model.ProviderIntentStatusNormal, GroupExempt: true}}},
		{name: "over the limit after a slot", states: []*model.ProviderIntentState{normal, {Status: model.ProviderIntentStatusOverLimit}}},
		{name: "a new trial after a slot", states: []*model.ProviderIntentState{normal, {Status: model.ProviderIntentStatusPending}}},
		{name: "a slot after a trial", states: []*model.ProviderIntentState{{Status: model.ProviderIntentStatusPending}, normal}, keep: true},
	} {
		ctx, cancel := context.WithCancel(context.Background())
		store := &testingProviderIntentStore{enforcedValue: true}
		check := newTestingProviderIntentCheck(ctx, store)
		check.settings.ConnectGroup = "g1"
		check.addressGroup = "a1"
		for _, state := range c.states {
			check.decide(state)
		}
		cancel()
		check.Close()
		check.Close()
		if !c.keep {
			if len(store.keepGroups) != 0 {
				t.Errorf("%s: kept %v", c.name, store.keepGroups)
			}
			continue
		}
		if len(store.keepGroups) != 1 {
			t.Errorf("%s: kept %d times", c.name, len(store.keepGroups))
			continue
		}
		connect.AssertEqual(t, store.keepGroups[0], [2]string{"a1", "g1"})
		connect.AssertEqual(t, store.keepContextErrs[0], nil)
	}
}

// Through H1: a failed provider holds its network's one normal slot and
// disconnects. While its slot is kept another failed provider gets the client
// limit exceeded close, and the first one is served when it returns.
func TestConnectFailedProviderFindsItsKeptSlot(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer model.Testing_SetEnforceConcurrentClients(true)()
		defer model.Testing_SetConcurrentClientsLimit(1, 1)()
		if _, err := model.SetProviderSlotKeepControl(ctx, testingProviderIntentConnectGroup, 100); err != nil {
			t.Fatal(err)
		}
		defer model.RemoveProviderSlotKeepControl(context.Background())
		testServer := newProviderIntentTestServer(t, ctx)
		holderId, holderByJwt := testServer.createFailedProvider()
		_, otherByJwt := testServer.createFailedProvider()

		requireServed := func(byJwt string, clientAddress string) (close func()) {
			ws := testServer.dialH1From(t, byJwt, clientAddress)
			closed, err := testingReadH1FirstMessage(ws)
			if err != nil {
				t.Fatalf("the connection from %s ended without a message: %s", clientAddress, err)
			}
			connect.AssertEqual(t, closed, false)
			return func() { ws.Close() }
		}

		requireServed(holderByJwt, "192.0.2.1:40000")()
		for endTime := time.Now().Add(30 * time.Second); !model.Testing_ProviderIntentSlotKept(ctx, testServer.networkId, holderId); {
			if endTime.Before(time.Now()) {
				t.Fatal("the end of the connection kept no slot")
			}
			time.Sleep(20 * time.Millisecond)
		}

		otherWs := testServer.dialH1From(t, otherByJwt, "192.0.2.9:40000")
		testingReadClientLimitExceededControl(t, otherWs)
		testingRequireClientLimitExceededCloseText(t, otherWs, clientLimitExceededProviderCloseText)

		requireServed(holderByJwt, "192.0.2.1:40001")

		// the overrides are restored only after the connections that read them
		testServer.closeAndWaitForIdle(t)
	})
}
