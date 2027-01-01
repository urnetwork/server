package socketshost

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
)

// Read the real model through the socket block's internal client with the API's projection cold, empty and reserved, for a
// network whose log our servers hold: one that keeps its own is answered without its labels
// (handlers.TestSocketsDecideMailAndNamesOfANetworkThatKeepsItsOwnLog).
func TestSocketBlockRequiresKnownScopeLabels(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "scope-"+networkId.String(), server.NewId())
		holdListenFactsTestLog(t, ctx, networkId)
		var labels []string
		known := false
		t.Cleanup(model.SetDnsScopeLabelSource(func(_ context.Context, id server.Id) ([]string, bool) {
			return labels, known && id == networkId
		}))
		client, bearer, _ := listenFactsClient(t, nil)
		deps := &HostDeps{}
		if err := deps.SetGateApiSources("https://api.example", bearer, client, DefaultHostSettings().ListenFactsMaxByteCount); err != nil {
			t.Fatal(err)
		}
		facts, err := deps.TlsListenFacts.ListenFacts(ctx, connect.Id(networkId))
		if facts != nil || err == nil || !strings.Contains(err.Error(), "HTTP 503") {
			t.Fatalf("cold scope projection returned %+v, %v", facts, err)
		}
		known = true
		facts, err = deps.TlsListenFacts.ListenFacts(ctx, connect.Id(networkId))
		if err != nil || facts == nil || facts.ScopeLabelsLocal || len(facts.ScopeLabels) != 0 {
			t.Fatalf("known empty scope set returned %+v, %v", facts, err)
		}
		labels = []string{"sales"}
		facts, err = deps.TlsListenFacts.ListenFacts(ctx, connect.Id(networkId))
		if err != nil || facts == nil || facts.ScopeLabelsLocal || !slices.Equal(facts.ScopeLabels, labels) ||
			sidecar.ScreenHost("sales", &sidecar.ScreenFacts{ScopeLabels: facts.ScopeLabels}) != sidecar.ScreenVerdictDeny {
			t.Fatalf("reserved scope label returned %+v, %v", facts, err)
		}
	})
}

// Our servers hold the network's log whatever its plan. A binary with no mark of that hosts every Pro network's log, so
// there the network has a Pro balance, and an entry 0 at api.
func holdListenFactsTestLog(t testing.TB, ctx context.Context, networkId server.Id) {
	t.Helper()
	if server.SidecarMg2Linked() {
		if err := model.Testing_HoldNetworkLog(ctx, networkId); err != nil {
			t.Fatal(err)
		}
		return
	}
	now := server.NowUtc()
	model.AddTransferBalance(ctx, &model.TransferBalance{
		NetworkId:             networkId,
		StartTime:             now.Add(-time.Hour),
		EndTime:               now.Add(30 * 24 * time.Hour),
		StartBalanceByteCount: 1024,
		BalanceByteCount:      1024,
		Pro:                   true,
	})
	t.Cleanup(model.Testing_SetNetworkLogHasGenesis(func(context.Context, server.Id) (bool, error) { return true, nil }))
}
