package model

// What the device limit's count takes for a provider, and how much it reads
// (countNetworkActiveDevices). These tests need the database, with synthetic
// names and ids.

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// A client without an install record is a provider only when it is from before
// the records, provides publicly now, and the server measured it as a provider.
// Each of the three alone, or two of them, is a device.
func TestDeviceLimitCountsAClientThatIsNoMeasuredProvider(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		old := testOldProviders(1)
		passing := old
		passing.outcomeCount = 1
		lastBefore := old
		lastBefore.createTime = providerInstallRecordsSince.Add(-time.Microsecond)
		firstAfter := old
		firstAfter.createTime = providerInstallRecordsSince
		notPublic := old
		notPublic.public = false
		notProbed := old
		notProbed.probed = false
		notMeasured := old
		notMeasured.outcomeCount = 0

		for i, c := range []struct {
			name        string
			clients     testRecordlessClients
			deviceCount int
		}{
			{name: "measured, failed", clients: old, deviceCount: 0},
			{name: "measured once", clients: passing, deviceCount: 0},
			{name: "created just before the records", clients: lastBefore, deviceCount: 0},
			{name: "created when the records began", clients: firstAfter, deviceCount: 1},
			{name: "measured, not public now", clients: notPublic, deviceCount: 1},
			{name: "public by its word, never probed", clients: notProbed, deviceCount: 1},
			{name: "public by its word, never measured", clients: notMeasured, deviceCount: 1},
		} {
			network := newDataCapTestNetworkWithoutEmbed(ctx, fmt.Sprintf("device-limit-count-%d", i))
			createTestRecordlessClients(ctx, network.networkId, c.clients)
			server.Db(ctx, func(conn server.PgConn) {
				if count := countNetworkActiveDevices(ctx, conn, network.networkId, 10, 10); count != c.deviceCount {
					t.Errorf("%s: %d devices, want %d", c.name, count, c.deviceCount)
				}
			})
			// GET /network/embed reports what the limit counts
			connect.AssertEqual(t, GetNetworkEmbed(ctx, network.networkId).ActiveClientCount, c.deviceCount)
		}
	})
}

// An Embed plan's allowance counts every installation without a record, as it
// did.
func TestEmbedAllowanceCountsProvidersWithoutInstallRecord(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(0, 0)()
		defer Testing_ClearNetworkClientLimitCache()

		network := newDataCapTestNetworkWithoutEmbed(ctx, "device-limit-embed")
		createTestRecordlessClients(ctx, network.networkId, testOldProviders(3))
		connect.AssertEqual(t, SetNetworkTopLevelClientLimit(ctx, network.networkId, 3), nil)
		connect.AssertEqual(t, GetNetworkEmbed(ctx, network.networkId).ActiveClientCount, 3)
		refused := provisionTopLevel(t, network)
		if refused.Error == nil || !refused.Error.ClientLimitExceeded {
			t.Fatalf("an installation past the allowance = %+v, want the refusal", refused.Error)
		}
	})
}

// One node of an EXPLAIN (ANALYZE, FORMAT JSON) plan.
type testPlanNode struct {
	NodeType      string  `json:"Node Type"`
	RelationName  string  `json:"Relation Name"`
	IndexName     string  `json:"Index Name"`
	ScanDirection string  `json:"Scan Direction"`
	ActualLoops   float64 `json:"Actual Loops"`
	ActualRows    float64 `json:"Actual Rows"`
	// a mean per loop, as Actual Rows
	RowsRemovedByFilter float64        `json:"Rows Removed by Filter"`
	Plans               []testPlanNode `json:"Plans"`
}

func (self *testPlanNode) walk(visit func(node *testPlanNode)) {
	visit(self)
	for i := range self.Plans {
		self.Plans[i].walk(visit)
	}
}

// Runs a query under EXPLAIN ANALYZE and the settings: how often it looked at
// provider_egress_probe_cycle, how many rows it read of network_client, the ones
// its filters dropped included, and its plan.
func testExplainDeviceQuery(t testing.TB, ctx context.Context, settings []string, sql string, args ...any) (evidenceCount int, clientCount int, root *testPlanNode) {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		evidenceCount, clientCount = 0, 0
		for _, setting := range settings {
			server.RaisePgResult(tx.Exec(ctx, setting))
		}
		var planJson []byte
		server.Raise(tx.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+sql, args...).Scan(&planJson))
		var plans []struct {
			Plan testPlanNode `json:"Plan"`
		}
		connect.AssertEqual(t, json.Unmarshal(planJson, &plans), nil)
		connect.AssertEqual(t, len(plans), 1)
		root = &plans[0].Plan
		root.walk(func(node *testPlanNode) {
			switch node.RelationName {
			case "provider_egress_probe_cycle":
				evidenceCount += int(node.ActualLoops)
			case "network_client":
				clientCount += int((node.ActualRows + node.RowsRemovedByFilter) * node.ActualLoops)
			}
		})
	})
	return
}

// The count looks up provider evidence for a bounded number of clients, however
// many the network has, and never fewer than the devices it is asked for.
func TestDeviceLimitReadsABoundedNumberOfClients(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := newDataCapTestNetworkWithoutEmbed(ctx, "device-limit-bounds")
		createTestRecordlessClients(ctx, network.networkId, testOldProviders(400))

		const examineLimit, evidenceLimit = 60, 25
		evidenceCount, _, _ := testExplainDeviceQuery(
			t, ctx, nil, countNetworkActiveDevicesSql,
			network.networkId, 5, examineLimit, evidenceLimit, ProvideModePublic, providerInstallRecordsSince,
		)
		connect.AssertEqual(t, evidenceCount, evidenceLimit)

		// with the network past both bounds the count is of what it looked at
		defer Testing_SetTopLevelClientEvidenceBudget(evidenceLimit)()
		defer Testing_SetTopLevelClientCountExamineBudget(examineLimit)()
		countDevices := func(networkId server.Id) (count int) {
			server.Db(ctx, func(conn server.PgConn) {
				count = countNetworkActiveDevices(ctx, conn, networkId, NetworkPeersMaxRecentClients, topLevelClientCountExamineBudget)
			})
			return
		}
		connect.AssertEqual(t, countDevices(network.networkId), 0)

		// neither bound is under what the caller asks for: a network of devices
		// alone is counted to the end whatever the bounds, and at an Embed
		// plan's allowance it is at its cap
		devices := newDataCapTestNetworkWithoutEmbed(ctx, "device-limit-devices")
		createTestRecordlessClients(ctx, devices.networkId, testRecordlessClients{
			count:      NetworkPeersMaxRecentClients,
			createTime: server.NowUtc(),
		})
		defer Testing_SetTopLevelClientEvidenceBudget(0)()
		defer Testing_SetTopLevelClientCountExamineBudget(0)()
		connect.AssertEqual(t, countDevices(devices.networkId), NetworkPeersMaxRecentClients)
		capReached := func() (reached bool) {
			server.Db(ctx, func(conn server.PgConn) {
				reached = networkTopLevelClientCapReached(ctx, conn, devices.networkId)
			})
			return
		}
		connect.AssertEqual(t, capReached(), false)
		connect.AssertEqual(t, SetNetworkTopLevelClientLimit(ctx, devices.networkId, NetworkPeersMaxRecentClients), nil)
		connect.AssertEqual(t, capReached(), true)
	})
}
