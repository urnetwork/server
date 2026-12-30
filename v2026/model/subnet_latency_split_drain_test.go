// The latency split applied to stored reliability (subnet_latency_split_drain.go):
// shares stored in parts per billion that sum to exactly a billion, the
// drain's shares for every shared subnet with a measured provider, the
// providers it counts apart, and the validity rule the drain reads as the SQL
// rule does.
package model

import (
	"testing"

	"github.com/urnetwork/server/v2026"
)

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

func TestSubnetLatencySplitDrainSharesSplitEverySharedSubnet(t *testing.T) {
	near := []byte{0x81, 0x01}
	far := []byte{0x01, 0x01}
	quiet := []byte{0x82, 0x02}
	alone := []byte{0x03, 0x03}
	clientIds := []server.Id{}
	for range 8 {
		clientIds = append(clientIds, server.NewId())
	}
	rows := []subnetLatencyDrainRow{
		{clientId: clientIds[0], clientAddressHash: near},
		{clientId: clientIds[1], clientAddressHash: near},
		{clientId: clientIds[2], clientAddressHash: near},
		{clientId: clientIds[3], clientAddressHash: far},
		{clientId: clientIds[4], clientAddressHash: far},
		{clientId: clientIds[5], clientAddressHash: quiet},
		{clientId: clientIds[6], clientAddressHash: quiet},
		{clientId: clientIds[7], clientAddressHash: alone},
	}
	snapshot := &subnetLatencySplitSnapshot{
		readAt: server.NowUtc(),
		urlTcpMillis: map[server.Id]float64{
			clientIds[0]: 100, clientIds[1]: 110, clientIds[2]: 150,
			clientIds[3]: 100, clientIds[4]: 300, clientIds[7]: 100,
		},
		connections: map[subnetLatencyConnectionKey]subnetLatencyConnection{},
	}
	sharePpbs, outcome := subnetLatencySplitDrainShares(rows, snapshot, DefaultSubnetLatencySplitSettings())
	if len(sharePpbs) != 5 {
		t.Fatalf("shares %v, want the five rows of the two measured shared subnets", sharePpbs)
	}
	if sharePpbs[2] != 0 {
		t.Fatalf("the member at 1.5 times stores %d, want 0", sharePpbs[2])
	}
	if sharePpbs[0]+sharePpbs[1]+sharePpbs[2] != subnetLatencyShareScale || sharePpbs[1] >= sharePpbs[0] {
		t.Fatalf("near shares %v", sharePpbs)
	}
	if sharePpbs[3] != subnetLatencyShareScale || sharePpbs[4] != 0 {
		t.Fatalf("far shares %v, want all with the nearer", sharePpbs)
	}
	want := subnetLatencyDrainOutcome{sharedRows: 5, cutoffRows: 2, recursiveRows: 1, recursiveSubnets: 1, splitSubnets: 2, noSignalSubnets: 1}
	if *outcome != want {
		t.Fatalf("outcome %+v, want %+v", *outcome, want)
	}
}

func TestSubnetLatencySplitDrainSharesWithoutASnapshotStoreNone(t *testing.T) {
	rows := []subnetLatencyDrainRow{
		{clientId: server.NewId(), clientAddressHash: []byte{0x90}},
		{clientId: server.NewId(), clientAddressHash: []byte{0x90}},
	}
	sharePpbs, _ := subnetLatencySplitDrainShares(rows, nil, DefaultSubnetLatencySplitSettings())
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

func TestSubnetLatencySplitDrainSharesCountTheUnmeasuredApart(t *testing.T) {
	// a subnet: 100 and 110 ms by URL time, 160 ms cut off at 1.5
	// times, and a provider with no latency, cut as unmeasured
	hash := []byte{0x83, 0x03}
	clientIds := []server.Id{}
	for range 4 {
		clientIds = append(clientIds, server.NewId())
	}
	rows := []subnetLatencyDrainRow{}
	for _, clientId := range clientIds {
		rows = append(rows, subnetLatencyDrainRow{clientId: clientId, clientAddressHash: hash})
	}
	snapshot := &subnetLatencySplitSnapshot{
		readAt:       server.NowUtc(),
		urlTcpMillis: map[server.Id]float64{clientIds[0]: 100, clientIds[1]: 110, clientIds[2]: 160},
		connections:  map[subnetLatencyConnectionKey]subnetLatencyConnection{},
	}
	sharePpbs, outcome := subnetLatencySplitDrainShares(rows, snapshot, DefaultSubnetLatencySplitSettings())
	if len(sharePpbs) != 4 || sharePpbs[2] != 0 || sharePpbs[3] != 0 || sharePpbs[0]+sharePpbs[1] != subnetLatencyShareScale {
		t.Fatalf("shares %v", sharePpbs)
	}
	want := subnetLatencyDrainOutcome{sharedRows: 4, cutoffRows: 1, unmeasuredRows: 1, splitSubnets: 1}
	if *outcome != want {
		t.Fatalf("outcome %+v, want %+v", *outcome, want)
	}
}
