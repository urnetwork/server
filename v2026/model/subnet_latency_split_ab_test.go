// The latency split applied to stored reliability (subnet_latency_split_ab.go):
// the treated half by the hash's first bit until the date in the code and every
// subnet from it, shares stored in parts per billion that sum to exactly a
// billion, the drain's shares for the treated half only, and the validity rule
// the drain reads as the SQL rule does.
package model

import (
	"math"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

func TestSubnetLatencySplitArmIsTheHashsFirstBitUntilTheDate(t *testing.T) {
	before := subnetLatencySplitEverySubnetFrom.Add(-time.Minute)
	if arm := subnetLatencySplitArm([]byte{0x80, 0x00}, before); arm != subnetLatencySplitArmTreated {
		t.Fatalf("a hash with its first bit set is %s, want treated", arm)
	}
	if arm := subnetLatencySplitArm([]byte{0x7f, 0xff}, before); arm != subnetLatencySplitArmControl {
		t.Fatalf("a hash without its first bit is %s, want control", arm)
	}
	for _, hash := range [][]byte{{0x80}, {0x7f}, {}} {
		if arm := subnetLatencySplitArm(hash, subnetLatencySplitEverySubnetFrom); arm != subnetLatencySplitArmTreated {
			t.Fatalf("from the date every subnet is treated: %x is %s", hash, arm)
		}
	}
}

func TestSubnetLatencySharePpbsSumToABillion(t *testing.T) {
	cases := []struct {
		shares []float64
		want   []int64
	}{
		{shares: []float64{1.0 / 3, 1.0 / 3, 1.0 / 3}, want: []int64{333333334, 333333333, 333333333}},
		{shares: []float64{0.2, 0.8, 0}, want: []int64{200000000, 800000000, 0}},
		{shares: []float64{1}, want: []int64{1000000000}},
		{shares: []float64{0, 1.0 / 7, 6.0 / 7}, want: []int64{0, 142857143, 857142857}},
	}
	for _, c := range cases {
		got := subnetLatencySharePpbs(c.shares)
		sum := int64(0)
		for i := range got {
			sum += got[i]
			if got[i] != c.want[i] {
				t.Fatalf("ppbs(%v) = %v, want %v", c.shares, got, c.want)
			}
		}
		if sum != subnetLatencyShareScale {
			t.Fatalf("ppbs(%v) sum to %d, want a billion", c.shares, sum)
		}
	}
}

func TestSubnetLatencySplitDrainSharesSplitTheTreatedHalfOnly(t *testing.T) {
	treated := []byte{0x81, 0x01}
	control := []byte{0x01, 0x01}
	quiet := []byte{0x82, 0x02}
	clientIds := []server.Id{}
	for range 7 {
		clientIds = append(clientIds, server.NewId())
	}
	rows := []subnetLatencyDrainRow{
		{clientId: clientIds[0], clientAddressHash: treated},
		{clientId: clientIds[1], clientAddressHash: treated},
		{clientId: clientIds[2], clientAddressHash: treated},
		{clientId: clientIds[3], clientAddressHash: control},
		{clientId: clientIds[4], clientAddressHash: control},
		{clientId: clientIds[5], clientAddressHash: quiet},
		{clientId: clientIds[6], clientAddressHash: quiet},
	}
	snapshot := &subnetLatencySplitSnapshot{
		readAt: server.NowUtc(),
		urlTcpMillis: map[server.Id]float64{
			clientIds[0]: 100, clientIds[1]: 110, clientIds[2]: 150,
			clientIds[3]: 100, clientIds[4]: 300,
		},
		connections: map[subnetLatencyConnectionKey]subnetLatencyConnection{},
	}
	blockTime := subnetLatencySplitEverySubnetFrom.Add(-time.Hour)
	sharePpbs, outcome := subnetLatencySplitDrainShares(rows, blockTime, snapshot, DefaultSubnetLatencySplitSettings())
	if len(sharePpbs) != 3 {
		t.Fatalf("shares %v, want the treated subnet's three rows only", sharePpbs)
	}
	if sharePpbs[2] != 0 {
		t.Fatalf("the member at 1.5 times stores %d, want 0", sharePpbs[2])
	}
	if sharePpbs[0]+sharePpbs[1]+sharePpbs[2] != subnetLatencyShareScale || sharePpbs[1] >= sharePpbs[0] {
		t.Fatalf("treated shares %v", sharePpbs)
	}
	if outcome.splitSubnets[subnetLatencySplitArmTreated] != 1 || outcome.signalSubnets[subnetLatencySplitArmTreated] != 1 ||
		outcome.sharedRows[subnetLatencySplitArmTreated] != 3 || outcome.cutoffRows[subnetLatencySplitArmTreated] != 1 {
		t.Fatalf("outcome %+v", outcome)
	}
}

func TestSubnetLatencySplitDrainSharesWithoutASnapshotStoreNone(t *testing.T) {
	rows := []subnetLatencyDrainRow{
		{clientId: server.NewId(), clientAddressHash: []byte{0x90}},
		{clientId: server.NewId(), clientAddressHash: []byte{0x90}},
	}
	sharePpbs, _ := subnetLatencySplitDrainShares(rows, subnetLatencySplitEverySubnetFrom, nil, DefaultSubnetLatencySplitSettings())
	if len(sharePpbs) != 0 {
		t.Fatalf("a block without a snapshot stored shares %v", sharePpbs)
	}
}

func TestSubnetLatencyRowValidMatchesTheSqlRule(t *testing.T) {
	valid := [clientReliabilityCounterCount]int64{}
	valid[reliabilityCounterConnectionEstablished] = 1
	valid[reliabilityCounterProvideEnabled] = 1
	valid[reliabilityCounterReceiveMessage] = 1
	valid[reliabilityCounterConnectionNew] = ReliabilityAllowDisconnectCountPerBlock
	if !subnetLatencyRowValid(&valid) {
		t.Fatalf("a row the SQL rule takes is invalid")
	}
	for _, c := range []struct {
		counter int
		value   int64
	}{
		{counter: reliabilityCounterConnectionNew, value: ReliabilityAllowDisconnectCountPerBlock + 1},
		{counter: reliabilityCounterConnectionEstablished, value: 0},
		{counter: reliabilityCounterProvideEnabled, value: 0},
		{counter: reliabilityCounterProvideChanged, value: 1},
		{counter: reliabilityCounterReceiveMessage, value: 0},
	} {
		counters := valid
		counters[c.counter] = c.value
		if subnetLatencyRowValid(&counters) {
			t.Fatalf("counter %d at %d is valid, the SQL rule refuses it", c.counter, c.value)
		}
	}
}

func TestSubnetLatencyArmsCompareTheStoredAllocation(t *testing.T) {
	blockNumber := reliabilityBlockNumber(subnetLatencySplitEverySubnetFrom.Add(-time.Hour))
	treated := []byte{0x81, 0x01}
	control := []byte{0x01, 0x01}
	clientIds := []server.Id{server.NewId(), server.NewId(), server.NewId(), server.NewId()}
	high, low := int64(800_000_000), int64(200_000_000)
	rows := []subnetLatencyBlockRow{
		{clientId: clientIds[0], clientAddressHash: treated, storedSharePpb: &high, byteCount: 60e6, capacityBytesPerSecond: 5e5},
		{clientId: clientIds[1], clientAddressHash: treated, storedSharePpb: &low},
		{clientId: clientIds[2], clientAddressHash: control},
		{clientId: clientIds[3], clientAddressHash: control},
	}
	urlTcpMillis := map[server.Id]float64{clientIds[0]: 100, clientIds[1]: 120, clientIds[2]: 100, clientIds[3]: 300}
	okCounts := map[server.Id]int64{clientIds[0]: 9, clientIds[1]: 5, clientIds[2]: 10, clientIds[3]: 0}
	totalCounts := map[server.Id]int64{clientIds[0]: 10, clientIds[1]: 10, clientIds[2]: 10, clientIds[3]: 10}
	arms := newSubnetLatencyArms(blockNumber, rows, urlTcpMillis, okCounts, totalCounts, DefaultSubnetLatencySplitSettings())

	near := func(name string, got float64, want float64) {
		t.Helper()
		if math.Abs(got-want) > 1e-9 {
			t.Fatalf("%s = %f, want %f", name, got, want)
		}
	}
	treatedArm, controlArm := arms[subnetLatencySplitArmTreated], arms[subnetLatencySplitArmControl]
	if treatedArm.sharedSubnets != 1 || controlArm.sharedSubnets != 1 {
		t.Fatalf("subnets treated %d control %d", treatedArm.sharedSubnets, controlArm.sharedSubnets)
	}
	near("treated effective providers", treatedArm.effectiveProviders, 1/(0.64+0.04))
	near("control effective providers", controlArm.effectiveProviders, 2)
	near("treated latency", treatedArm.latencySums[SubnetLatencySignalUrlTcp]/treatedArm.latencyWeights[SubnetLatencySignalUrlTcp], 0.8*100+0.2*120)
	near("control latency", controlArm.latencySums[SubnetLatencySignalUrlTcp]/controlArm.latencyWeights[SubnetLatencySignalUrlTcp], 200)
	near("treated success", treatedArm.successSum/treatedArm.successWeight, 0.8*0.9+0.2*0.5)
	near("control success", controlArm.successSum/controlArm.successWeight, 0.5)
	// 60 MB in a 60 s block is 1e6 B/s, over the 5e5 B/s measured
	if treatedArm.overCapacity != 1 || controlArm.overCapacity != 0 {
		t.Fatalf("over capacity treated %d control %d", treatedArm.overCapacity, controlArm.overCapacity)
	}
}

func TestSubnetLatencySplitDrainSharesCountTheUnmeasuredApart(t *testing.T) {
	// a treated subnet: 100 and 110 ms by URL time, 160 ms cut off at 1.5
	// times, and a provider with no latency, cut as unmeasured
	treated := []byte{0x83, 0x03}
	clientIds := []server.Id{}
	for range 4 {
		clientIds = append(clientIds, server.NewId())
	}
	rows := []subnetLatencyDrainRow{}
	for _, clientId := range clientIds {
		rows = append(rows, subnetLatencyDrainRow{clientId: clientId, clientAddressHash: treated})
	}
	snapshot := &subnetLatencySplitSnapshot{
		readAt:       server.NowUtc(),
		urlTcpMillis: map[server.Id]float64{clientIds[0]: 100, clientIds[1]: 110, clientIds[2]: 160},
		connections:  map[subnetLatencyConnectionKey]subnetLatencyConnection{},
	}
	sharePpbs, outcome := subnetLatencySplitDrainShares(rows, subnetLatencySplitEverySubnetFrom.Add(-time.Hour), snapshot, DefaultSubnetLatencySplitSettings())
	if len(sharePpbs) != 4 || sharePpbs[2] != 0 || sharePpbs[3] != 0 || sharePpbs[0]+sharePpbs[1] != subnetLatencyShareScale {
		t.Fatalf("shares %v", sharePpbs)
	}
	if outcome.sharedRows[subnetLatencySplitArmTreated] != 4 || outcome.cutoffRows[subnetLatencySplitArmTreated] != 1 || outcome.unmeasuredRows[subnetLatencySplitArmTreated] != 1 {
		t.Fatalf("outcome %+v", outcome)
	}
}
