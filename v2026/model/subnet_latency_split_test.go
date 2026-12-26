// The latency split of a subnet's reliability (subnet_latency_split.go): the
// 1.5 times cutoff and its edge, the subnet's 1 preserved, a member with no
// latency cut, a member without the subnet's signal compared by the other, the
// 2 times flag, the signal a subnet compares by, the softmax, and the cap with
// its spill to the members left.
package model

import (
	"math"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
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

func TestSubnetLatencySplitCutsAMemberWithNoLatency(t *testing.T) {
	// "providers without latency checks should be cut" (owner): the member
	// with neither a URL probe time nor a connect latency gets nothing, and
	// the subnet's 1 goes to the measured members left
	members := subnetLatencySplitTestUrl(100, 120)
	members = append(members, subnetLatencySplitMember{clientId: server.NewId(), capacityBytesPerSecond: 1e9})
	split := newSubnetLatencySplit(members, DefaultSubnetLatencySplitSettings())
	if split.signal != SubnetLatencySignalUrlTcp || split.unmeasuredCount != 1 || !split.unmeasured[2] {
		t.Fatalf("signal %s, unmeasured %d %v; want %s and the third member", split.signal, split.unmeasuredCount, split.unmeasured, SubnetLatencySignalUrlTcp)
	}
	if split.cutoff[2] || split.recursive[2] {
		t.Fatalf("a member with no latency counts as cut off at 1.5 times")
	}
	if split.shares[2] != 0 {
		t.Fatalf("the member with no latency got share %f", split.shares[2])
	}
	raw := []float64{1, math.Exp(-2)}
	subnetLatencySplitTestNear(t, "lowest share", split.shares[0], raw[0]/(raw[0]+raw[1]))
	subnetLatencySplitTestNear(t, "other share", split.shares[1], raw[1]/(raw[0]+raw[1]))
	subnetLatencySplitTestNear(t, "subnet total", subnetLatencySplitTestSum(split.shares), 1)
}

func TestSubnetLatencySplitComparesAMemberWithoutTheSubnetSignalByTheOther(t *testing.T) {
	// a subnet compared by URL time: 100, 110, 140 and 160 ms, with connect
	// latencies of 20 to 23 ms. The members without a URL time have a connect
	// latency, a latency check, and are compared by it with the subnet's
	// lowest, 20 ms: 29 ms (1.45 times) is kept and weighs as the slowest URL
	// member kept, 140 ms; 30 ms (1.5 times) is cut off; 41 ms (2.05 times) is
	// cut off and flagged
	members := []subnetLatencySplitMember{}
	for i, millis := range []float64{100, 110, 140, 160} {
		members = append(members, subnetLatencySplitMember{
			clientId:      server.NewId(),
			urlTcpMillis:  subnetLatencySplitTestMillis(millis),
			connectMillis: subnetLatencySplitTestMillis(float64(20 + i)),
		})
	}
	for _, millis := range []float64{29, 30, 41} {
		members = append(members, subnetLatencySplitMember{
			clientId:      server.NewId(),
			connectMillis: subnetLatencySplitTestMillis(millis),
		})
	}
	split := newSubnetLatencySplit(members, DefaultSubnetLatencySplitSettings())
	if split.signal != SubnetLatencySignalUrlTcp || split.otherSignalCount != 3 || split.unmeasuredCount != 0 {
		t.Fatalf("signal %s, other signal %d, unmeasured %d; want %s, 3 and 0", split.signal, split.otherSignalCount, split.unmeasuredCount, SubnetLatencySignalUrlTcp)
	}
	wantCutoff := []bool{false, false, false, true, false, true, true}
	wantRecursive := []bool{false, false, false, false, false, false, true}
	for i := range members {
		if split.cutoff[i] != wantCutoff[i] || split.recursive[i] != wantRecursive[i] {
			t.Fatalf("cutoff %v recursive %v; want %v and %v", split.cutoff, split.recursive, wantCutoff, wantRecursive)
		}
	}
	if split.memberSignals[4] != SubnetLatencySignalConnectRtt || split.memberLowestMillis[4] != 20 || split.latencyMillis[4] != 29 {
		t.Fatalf("member 4 compared by %s at %f against %f", split.memberSignals[4], split.latencyMillis[4], split.memberLowestMillis[4])
	}
	if split.memberSignals[0] != SubnetLatencySignalUrlTcp || split.memberLowestMillis[0] != 100 {
		t.Fatalf("member 0 compared by %s against %f", split.memberSignals[0], split.memberLowestMillis[0])
	}
	raw := []float64{1, math.Exp(-1), math.Exp(-4), 0, math.Exp(-4), 0, 0}
	sum := subnetLatencySplitTestSum(raw)
	for i := range raw {
		subnetLatencySplitTestNear(t, "share", split.shares[i], raw[i]/sum)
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
	// one URL time is too few to compare by; the member with no latency is
	// cut
	members := []subnetLatencySplitMember{
		{clientId: server.NewId(), urlTcpMillis: subnetLatencySplitTestMillis(300), connectMillis: subnetLatencySplitTestMillis(40)},
		{clientId: server.NewId(), connectMillis: subnetLatencySplitTestMillis(50)},
		{clientId: server.NewId()},
	}
	split := newSubnetLatencySplit(members, DefaultSubnetLatencySplitSettings())
	if split.signal != SubnetLatencySignalConnectRtt {
		t.Fatalf("signal = %s, want %s with one URL time", split.signal, SubnetLatencySignalConnectRtt)
	}
	raw := []float64{1, math.Exp(-1), 0}
	sum := subnetLatencySplitTestSum(raw)
	for i := range raw {
		subnetLatencySplitTestNear(t, "share", split.shares[i], raw[i]/sum)
	}
}

func TestSubnetLatencySplitWithNoMemberMeasuredIsOneOverK(t *testing.T) {
	// nothing tells the members apart, and cutting them all would drop the
	// subnet's reliability
	members := []subnetLatencySplitMember{
		{clientId: server.NewId()},
		{clientId: server.NewId()},
		{clientId: server.NewId()},
	}
	split := newSubnetLatencySplit(members, DefaultSubnetLatencySplitSettings())
	if split.signal != SubnetLatencySignalNone || split.unmeasuredCount != 3 {
		t.Fatalf("signal = %s, unmeasured = %d; want %s and 3", split.signal, split.unmeasuredCount, SubnetLatencySignalNone)
	}
	for i := range members {
		subnetLatencySplitTestNear(t, "share", split.shares[i], 1.0/3)
	}
}

func TestSubnetLatencySplitOneMeasuredMemberTakesTheSubnet(t *testing.T) {
	// one connect latency: its member holds the subnet, the others have none
	members := []subnetLatencySplitMember{
		{clientId: server.NewId()},
		{clientId: server.NewId(), connectMillis: subnetLatencySplitTestMillis(70)},
		{clientId: server.NewId()},
	}
	split := newSubnetLatencySplit(members, DefaultSubnetLatencySplitSettings())
	if split.signal != SubnetLatencySignalConnectRtt || split.unmeasuredCount != 2 {
		t.Fatalf("signal = %s, unmeasured = %d; want %s and 2", split.signal, split.unmeasuredCount, SubnetLatencySignalConnectRtt)
	}
	for i, want := range []float64{0, 1, 0} {
		subnetLatencySplitTestNear(t, "share", split.shares[i], want)
	}

	// one URL time and one connect latency on different members: each is
	// the lowest of its signal, and the one compared by the other signal
	// weighs as the slowest of the subnet's
	members = []subnetLatencySplitMember{
		{clientId: server.NewId(), urlTcpMillis: subnetLatencySplitTestMillis(100)},
		{clientId: server.NewId()},
		{clientId: server.NewId(), connectMillis: subnetLatencySplitTestMillis(70)},
	}
	split = newSubnetLatencySplit(members, DefaultSubnetLatencySplitSettings())
	if split.signal != SubnetLatencySignalConnectRtt || split.otherSignalCount != 1 || split.unmeasuredCount != 1 {
		t.Fatalf("signal = %s, other signal %d, unmeasured %d", split.signal, split.otherSignalCount, split.unmeasuredCount)
	}
	for i, want := range []float64{0.5, 0, 0.5} {
		subnetLatencySplitTestNear(t, "share", split.shares[i], want)
	}

	// a member with a URL time alone, beside one with no latency
	members = []subnetLatencySplitMember{
		{clientId: server.NewId(), urlTcpMillis: subnetLatencySplitTestMillis(100)},
		{clientId: server.NewId()},
	}
	split = newSubnetLatencySplit(members, DefaultSubnetLatencySplitSettings())
	if split.signal != SubnetLatencySignalUrlTcp {
		t.Fatalf("signal = %s, want %s", split.signal, SubnetLatencySignalUrlTcp)
	}
	for i, want := range []float64{1, 0} {
		subnetLatencySplitTestNear(t, "share", split.shares[i], want)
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
