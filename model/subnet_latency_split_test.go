// The latency split of a subnet's reliability (subnet_latency_split.go): the
// 1.5 times cutoff and its edge, the subnet's 1 preserved, the rule for a
// member without the subnet's signal, the 2 times flag, the signal a subnet
// compares by, the softmax, and the cap with its spill to the members left.
package model

import (
	"math"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

func subnetLatencySplitTestMillis(value float64) *float64 {
	return &value
}

func subnetLatencySplitTestUrl(millis ...float64) []subnetLatencySplitMember {
	members := []subnetLatencySplitMember{}
	for _, value := range millis {
		members = append(members, subnetLatencySplitMember{
			clientId:     server.NewId(),
			urlTcpMillis: subnetLatencySplitTestMillis(value),
		})
	}
	return members
}

func subnetLatencySplitTestNear(t *testing.T, name string, got float64, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-9*max(1, math.Abs(want)) {
		t.Fatalf("%s = %.12f, want %.12f", name, got, want)
	}
}

func subnetLatencySplitTestSum(values []float64) float64 {
	sum := float64(0)
	for _, value := range values {
		sum += value
	}
	return sum
}

func TestSubnetLatencySplitCutsOffAtOneAndAHalfTimesTheLowest(t *testing.T) {
	// 149 ms is 1.49 times the lowest and stays; 150 ms is 1.5 times and goes
	split := newSubnetLatencySplit(subnetLatencySplitTestUrl(100, 149, 150), DefaultSubnetLatencySplitSettings())
	if split.signal != SubnetLatencySignalUrlTcp {
		t.Fatalf("signal = %s, want %s", split.signal, SubnetLatencySignalUrlTcp)
	}
	if split.cutoff[0] || split.cutoff[1] || !split.cutoff[2] {
		t.Fatalf("cutoff = %v, want only the 1.5 times member", split.cutoff)
	}
	if split.shares[2] != 0 {
		t.Fatalf("the member at 1.5 times got share %f", split.shares[2])
	}
	raw := []float64{1, math.Exp(-4.9)}
	subnetLatencySplitTestNear(t, "lowest share", split.shares[0], raw[0]/(raw[0]+raw[1]))
	subnetLatencySplitTestNear(t, "1.49 times share", split.shares[1], raw[1]/(raw[0]+raw[1]))
}

func TestSubnetLatencySplitPreservesTheSubnetTotal(t *testing.T) {
	members := []subnetLatencySplitMember{
		{clientId: server.NewId(), urlTcpMillis: subnetLatencySplitTestMillis(220), capacityBytesPerSecond: 2e6, loadBytesPerSecond: 4e5},
		{clientId: server.NewId(), urlTcpMillis: subnetLatencySplitTestMillis(180), capacityBytesPerSecond: 3e5, loadBytesPerSecond: 9e5},
		{clientId: server.NewId(), urlTcpMillis: subnetLatencySplitTestMillis(400), capacityBytesPerSecond: 9e6, loadBytesPerSecond: 2e5},
		{clientId: server.NewId(), capacityBytesPerSecond: 1e6, loadBytesPerSecond: 1e5},
		{clientId: server.NewId(), urlTcpMillis: subnetLatencySplitTestMillis(185), loadBytesPerSecond: 3e5},
	}
	split := newSubnetLatencySplit(members, DefaultSubnetLatencySplitSettings())
	subnetLatencySplitTestNear(t, "subnet total", subnetLatencySplitTestSum(split.shares), 1)
	for i, share := range split.shares {
		if share < 0 {
			t.Fatalf("member %d has a negative share %f", i, share)
		}
	}
	if !split.cutoff[2] || split.shares[2] != 0 {
		t.Fatalf("the 400 ms member keeps share %f", split.shares[2])
	}
}

func TestSubnetLatencySplitWeighsAnUnmeasuredMemberAtTheLowestFactor(t *testing.T) {
	// the member without a URL time is not cut off, whatever its connect
	// latency, and weighs as the slowest member left: 140 ms
	members := subnetLatencySplitTestUrl(100, 110, 140, 160)
	members = append(members, subnetLatencySplitMember{
		clientId:      server.NewId(),
		connectMillis: subnetLatencySplitTestMillis(5),
	})
	split := newSubnetLatencySplit(members, DefaultSubnetLatencySplitSettings())
	if split.unmeasuredCount != 1 || split.cutoff[4] {
		t.Fatalf("unmeasured = %d, cut off = %t; want 1 and false", split.unmeasuredCount, split.cutoff[4])
	}
	if !split.cutoff[3] {
		t.Fatalf("the 160 ms member is 1.6 times the lowest and must be cut off")
	}
	raw := []float64{1, math.Exp(-1), math.Exp(-4), 0, math.Exp(-4)}
	sum := subnetLatencySplitTestSum(raw)
	for i := range raw {
		subnetLatencySplitTestNear(t, "share", split.shares[i], raw[i]/sum)
	}
	if split.shares[0] <= split.shares[4] {
		t.Fatalf("an unmeasured member outweighs the lowest latency member")
	}
}

func TestSubnetLatencySplitFlagsTwiceTheLowestAsRecursive(t *testing.T) {
	split := newSubnetLatencySplit(subnetLatencySplitTestUrl(100, 199, 200, 350), DefaultSubnetLatencySplitSettings())
	want := []bool{false, false, true, true}
	for i := range want {
		if split.recursive[i] != want[i] {
			t.Fatalf("recursive = %v, want %v", split.recursive, want)
		}
	}
	// flagged or not, every member at or over 1.5 times is cut off
	if split.cutoff[0] || !split.cutoff[1] || !split.cutoff[2] || !split.cutoff[3] {
		t.Fatalf("cutoff = %v", split.cutoff)
	}
	subnetLatencySplitTestNear(t, "lowest share", split.shares[0], 1)
}

func TestSubnetLatencySplitFloorsTheLowestLatency(t *testing.T) {
	// co-located devices at 1 and 2 ms are no "fundamental difference": the
	// ratios read a 10 ms floor, so the cutoff is at 15 ms
	members := []subnetLatencySplitMember{
		{clientId: server.NewId(), connectMillis: subnetLatencySplitTestMillis(1)},
		{clientId: server.NewId(), connectMillis: subnetLatencySplitTestMillis(2)},
		{clientId: server.NewId(), connectMillis: subnetLatencySplitTestMillis(14)},
		{clientId: server.NewId(), connectMillis: subnetLatencySplitTestMillis(15)},
	}
	split := newSubnetLatencySplit(members, DefaultSubnetLatencySplitSettings())
	if split.signal != SubnetLatencySignalConnectRtt {
		t.Fatalf("signal = %s, want %s", split.signal, SubnetLatencySignalConnectRtt)
	}
	if split.cutoff[0] || split.cutoff[1] || split.cutoff[2] || !split.cutoff[3] || split.recursive[1] {
		t.Fatalf("cutoff = %v, recursive = %v", split.cutoff, split.recursive)
	}
}

func TestSubnetLatencySplitFallsBackToTheConnectLatency(t *testing.T) {
	members := []subnetLatencySplitMember{
		{clientId: server.NewId(), urlTcpMillis: subnetLatencySplitTestMillis(300), connectMillis: subnetLatencySplitTestMillis(40)},
		{clientId: server.NewId(), connectMillis: subnetLatencySplitTestMillis(50)},
		{clientId: server.NewId()},
	}
	split := newSubnetLatencySplit(members, DefaultSubnetLatencySplitSettings())
	if split.signal != SubnetLatencySignalConnectRtt {
		t.Fatalf("signal = %s, want %s with one URL time", split.signal, SubnetLatencySignalConnectRtt)
	}
	raw := []float64{1, math.Exp(-1), math.Exp(-1)}
	sum := subnetLatencySplitTestSum(raw)
	for i := range raw {
		subnetLatencySplitTestNear(t, "share", split.shares[i], raw[i]/sum)
	}
}

func TestSubnetLatencySplitWithoutASignalIsOneOverK(t *testing.T) {
	members := []subnetLatencySplitMember{
		{clientId: server.NewId(), urlTcpMillis: subnetLatencySplitTestMillis(100)},
		{clientId: server.NewId()},
		{clientId: server.NewId(), connectMillis: subnetLatencySplitTestMillis(70)},
	}
	split := newSubnetLatencySplit(members, DefaultSubnetLatencySplitSettings())
	if split.signal != SubnetLatencySignalNone {
		t.Fatalf("signal = %s, want %s", split.signal, SubnetLatencySignalNone)
	}
	for i := range members {
		subnetLatencySplitTestNear(t, "share", split.shares[i], 1.0/3)
	}
}

func TestSubnetLatencySplitSingleMemberHoldsTheSubnet(t *testing.T) {
	split := newSubnetLatencySplit(subnetLatencySplitTestUrl(900), DefaultSubnetLatencySplitSettings())
	subnetLatencySplitTestNear(t, "share", split.shares[0], 1)
	if split.cutoff[0] || split.recursive[0] {
		t.Fatalf("a member alone is compared with nobody")
	}
}

func TestSubnetLatencySplitSoftmaxAtTheTemperature(t *testing.T) {
	split := newSubnetLatencySplit(subnetLatencySplitTestUrl(100, 110), DefaultSubnetLatencySplitSettings())
	fast := 1 / (1 + math.Exp(-1))
	subnetLatencySplitTestNear(t, "lowest share", split.shares[0], fast)
	subnetLatencySplitTestNear(t, "other share", split.shares[1], 1-fast)
}

func TestSubnetLatencySplitCapSpillsOnlyToTheMembersLeft(t *testing.T) {
	// the subnet carries 1e6 B/s. The lowest may take half its 4e5 B/s, a
	// share of 0.2; its excess goes to the 120 ms member, never to the cut
	// off 200 ms member that has room
	members := []subnetLatencySplitMember{
		{clientId: server.NewId(), urlTcpMillis: subnetLatencySplitTestMillis(100), capacityBytesPerSecond: 4e5, loadBytesPerSecond: 5e5},
		{clientId: server.NewId(), urlTcpMillis: subnetLatencySplitTestMillis(120), capacityBytesPerSecond: 1e8, loadBytesPerSecond: 3e5},
		{clientId: server.NewId(), urlTcpMillis: subnetLatencySplitTestMillis(200), capacityBytesPerSecond: 1e8, loadBytesPerSecond: 2e5},
	}
	split := newSubnetLatencySplit(members, DefaultSubnetLatencySplitSettings())
	if split.cappedCount != 1 || split.saturated {
		t.Fatalf("capped = %d, saturated = %t; want 1 and false", split.cappedCount, split.saturated)
	}
	subnetLatencySplitTestNear(t, "capped share", split.shares[0], 0.2)
	subnetLatencySplitTestNear(t, "spill share", split.shares[1], 0.8)
	subnetLatencySplitTestNear(t, "cut off share", split.shares[2], 0)
}

func TestSubnetLatencySplitKeepsWhatNoMemberHasRoomForWithTheMembersLeft(t *testing.T) {
	// 1e6 B/s of load against room for 1e5 + 2e5 among the members left: they
	// keep the rest by throughput, and the cut off member still gets nothing
	members := []subnetLatencySplitMember{
		{clientId: server.NewId(), urlTcpMillis: subnetLatencySplitTestMillis(100), capacityBytesPerSecond: 2e5, loadBytesPerSecond: 6e5},
		{clientId: server.NewId(), urlTcpMillis: subnetLatencySplitTestMillis(105), capacityBytesPerSecond: 4e5, loadBytesPerSecond: 3e5},
		{clientId: server.NewId(), urlTcpMillis: subnetLatencySplitTestMillis(500), capacityBytesPerSecond: 1e8, loadBytesPerSecond: 1e5},
	}
	split := newSubnetLatencySplit(members, DefaultSubnetLatencySplitSettings())
	if !split.saturated || split.cappedCount != 2 {
		t.Fatalf("saturated = %t, capped = %d; want true and 2", split.saturated, split.cappedCount)
	}
	leftover := 1 - 0.1 - 0.2
	subnetLatencySplitTestNear(t, "first share", split.shares[0], 0.1+leftover*2e5/6e5)
	subnetLatencySplitTestNear(t, "second share", split.shares[1], 0.2+leftover*4e5/6e5)
	subnetLatencySplitTestNear(t, "cut off share", split.shares[2], 0)
	subnetLatencySplitTestNear(t, "subnet total", subnetLatencySplitTestSum(split.shares), 1)
}

func TestSubnetLatencySplitMembersCarryTheBlockAndUrlReads(t *testing.T) {
	clientId := server.NewId()
	otherClientId := server.NewId()
	connectMillis := 33.0
	rows := []subnetLatencyBlockRow{
		{clientId: otherClientId, clientAddressHash: []byte{0x02}, byteCount: 0},
		{clientId: clientId, clientAddressHash: []byte{0x01}, byteCount: 6000, connectMillis: &connectMillis, capacityBytesPerSecond: 5e5},
		{clientId: otherClientId, clientAddressHash: []byte{0x01}, byteCount: 1200},
	}
	keys, subnetRows := subnetLatencySubnetRows(rows)
	if len(keys) != 2 || string(keys[0]) != string([]byte{0x01}) {
		t.Fatalf("subnets = %q, want two in hash order", keys)
	}
	members := subnetLatencySplitMembers(subnetRows[keys[0]], map[server.Id]float64{clientId: 140}, time.Minute)
	if len(members) != 2 {
		t.Fatalf("members = %d, want 2", len(members))
	}
	for _, member := range members {
		if member.clientId == clientId {
			if *member.urlTcpMillis != 140 || *member.connectMillis != 33 || member.capacityBytesPerSecond != 5e5 {
				t.Fatalf("member %+v", member)
			}
			subnetLatencySplitTestNear(t, "load", member.loadBytesPerSecond, 100)
		} else if member.urlTcpMillis != nil || member.connectMillis != nil {
			t.Fatalf("a member without reads has latencies")
		}
	}
}
