// The shadow of the latency split (subnet_latency_shadow.go): the reliability
// it would allocate beside today's 1/k, what that does to the draw weights of
// the export's providers, and the export's scores left exactly as the shadow
// found them, so selection is unchanged.
package model

import (
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// Two location copies of four providers: three on one subnet, one alone.
func subnetLatencyShadowTestScores(clientIds []server.Id) map[server.Id]map[server.Id]*ClientScore {
	newScore := func(clientId server.Id, weight float32) *ClientScore {
		validUntil := time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC)
		return &ClientScore{
			ClientId:                     clientId,
			EgressValidUntil:             &validUntil,
			UrlProbeSuccessWeight:        0.9,
			ReliabilityWeight:            1.0 / 3,
			IndependentReliabilityWeight: 1,
			MinRelativeLatencyMillis:     40,
			HasLatencyTest:               true,
			MaxBytesPerSecond:            4 * Mib,
			HasSpeedTest:                 true,
			Online:                       true,
			Scores:                       map[string]int{RankModeQuality: 20, RankModeSpeed: 30},
			Tiers:                        map[string]int{RankModeQuality: 1, RankModeSpeed: 1},
			ScaledWeights:                map[string]float32{RankModeQuality: weight, RankModeSpeed: weight / 2},
			PassesMinimums:               map[string]bool{RankModeQuality: true, RankModeSpeed: true},
			LookbackClientScores:         map[int]*ClientScore{},
		}
	}
	locationClientScores := map[server.Id]map[server.Id]*ClientScore{}
	for range 2 {
		clientScores := map[server.Id]*ClientScore{}
		for i, clientId := range clientIds {
			weight := float32(1.0 / 3)
			if i == len(clientIds)-1 {
				weight = 1
			}
			clientScores[clientId] = newScore(clientId, weight)
		}
		locationClientScores[server.NewId()] = clientScores
	}
	return locationClientScores
}

// A copy of the scores by value, every map and pointer copied, for comparison.
func subnetLatencyShadowTestCopyScores(locationClientScores map[server.Id]map[server.Id]*ClientScore) map[server.Id]map[server.Id]ClientScore {
	copies := map[server.Id]map[server.Id]ClientScore{}
	for locationId, clientScores := range locationClientScores {
		copies[locationId] = map[server.Id]ClientScore{}
		for clientId, clientScore := range clientScores {
			c := *clientScore
			validUntil := *clientScore.EgressValidUntil
			c.EgressValidUntil = &validUntil
			c.Scores = map[string]int{}
			for k, v := range clientScore.Scores {
				c.Scores[k] = v
			}
			c.Tiers = map[string]int{}
			for k, v := range clientScore.Tiers {
				c.Tiers[k] = v
			}
			c.ScaledWeights = map[string]float32{}
			for k, v := range clientScore.ScaledWeights {
				c.ScaledWeights[k] = v
			}
			c.PassesMinimums = map[string]bool{}
			for k, v := range clientScore.PassesMinimums {
				c.PassesMinimums[k] = v
			}
			c.LookbackClientScores = map[int]*ClientScore{}
			copies[locationId][clientId] = c
		}
	}
	return copies
}

// The block rows of the providers: the first three on one hash, the last on
// its own.
func subnetLatencyShadowTestRows(clientIds []server.Id) []subnetLatencyBlockRow {
	shared := []byte{0x51}
	rows := []subnetLatencyBlockRow{}
	for i, clientId := range clientIds {
		hash := shared
		if i == len(clientIds)-1 {
			hash = []byte{0x52}
		}
		rows = append(rows, subnetLatencyBlockRow{
			clientId:               clientId,
			networkId:              server.NewId(),
			clientAddressHash:      hash,
			byteCount:              60_000,
			capacityBytesPerSecond: 1e8,
		})
	}
	return rows
}

func TestSubnetLatencyShadowLeavesTheExportScoresUnchanged(t *testing.T) {
	clientIds := []server.Id{server.NewId(), server.NewId(), server.NewId(), server.NewId()}
	locationClientScores := subnetLatencyShadowTestScores(clientIds)
	before := subnetLatencyShadowTestCopyScores(locationClientScores)
	urlTcpMillis := map[server.Id]float64{clientIds[0]: 100, clientIds[1]: 120, clientIds[2]: 230, clientIds[3]: 90}
	newSubnetLatencyShadowSummary(server.NowUtc(), 7, subnetLatencyShadowTestRows(clientIds), urlTcpMillis, locationClientScores, DefaultSubnetLatencyShadowSettings())
	after := subnetLatencyShadowTestCopyScores(locationClientScores)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("the shadow changed the export's scores, which the draws read:\nbefore %+v\nafter  %+v", before, after)
	}
}

func TestSubnetLatencyShadowComparesTheSplitsAndTheirDrawWeights(t *testing.T) {
	clientIds := []server.Id{server.NewId(), server.NewId(), server.NewId(), server.NewId()}
	locationClientScores := subnetLatencyShadowTestScores(clientIds)
	// 230 ms is 2.3 times the lowest: cut off and flagged
	urlTcpMillis := map[server.Id]float64{clientIds[0]: 100, clientIds[1]: 120, clientIds[2]: 230, clientIds[3]: 90}
	summary := newSubnetLatencyShadowSummary(server.NowUtc(), 7, subnetLatencyShadowTestRows(clientIds), urlTcpMillis, locationClientScores, DefaultSubnetLatencyShadowSettings())
	if summary.sharedSubnets != 1 || summary.singleSubnets != 1 || summary.sharedMembers != 3 {
		t.Fatalf("subnets shared %d single %d members %d", summary.sharedSubnets, summary.singleSubnets, summary.sharedMembers)
	}
	if summary.signalSubnets[SubnetLatencySignalUrlTcp] != 1 {
		t.Fatalf("url subnets = %d, want 1", summary.signalSubnets[SubnetLatencySignalUrlTcp])
	}
	if summary.cutoffMembers != 1 || summary.cutoffSubnets != 1 || summary.recursiveMember != 1 || summary.recursiveSubnet != 1 {
		t.Fatalf("cut off %d in %d, recursive %d in %d", summary.cutoffMembers, summary.cutoffSubnets, summary.recursiveMember, summary.recursiveSubnet)
	}
	if summary.signalCutoffMembers[SubnetLatencySignalUrlTcp] != 1 || summary.signalRecursiveSubnet[SubnetLatencySignalUrlTcp] != 1 || summary.signalCutoffMembers[SubnetLatencySignalConnectRtt] != 0 {
		t.Fatalf("by signal: cut off %v, recursive subnets %v", summary.signalCutoffMembers, summary.signalRecursiveSubnet)
	}
	if len(summary.recursiveList) != 1 || summary.recursiveList[0].ClientId != clientIds[2] || math.Abs(summary.recursiveList[0].Ratio-2.3) > 1e-9 {
		t.Fatalf("recursive list %+v", summary.recursiveList)
	}

	// the shared subnet's 1: today a third each, now the two kept members
	// by exp(-2)
	fast := 1 / (1 + math.Exp(-2))
	subnetLatencySplitTestNear(t, "current effective providers", summary.effectiveDevices[subnetLatencySplitCurrent], 3)
	subnetLatencySplitTestNear(t, "shadow effective providers", summary.effectiveDevices[subnetLatencySplitShadow], 1/(fast*fast+(1-fast)*(1-fast)))
	moved := (math.Abs(fast-1.0/3) + math.Abs(1-fast-1.0/3) + 1.0/3) / 2
	subnetLatencySplitTestNear(t, "moved fraction", summary.movedFraction(), moved)
	subnetLatencySplitTestNear(t, "current latency", summary.expectedLatencyMillis(subnetLatencySplitCurrent, SubnetLatencySignalUrlTcp), (100+120+230)/3.0)
	subnetLatencySplitTestNear(t, "shadow latency", summary.expectedLatencyMillis(subnetLatencySplitShadow, SubnetLatencySignalUrlTcp), fast*100+(1-fast)*120)

	// draw weights follow each provider's reliability: the cut off provider
	// loses its weight, and the subnet's total in the pool is kept because
	// its members' other factors are equal
	quality := summary.draws[RankModeQuality]
	if quality.members != 4 || quality.zeroedMembers != 1 {
		t.Fatalf("quality members %d zeroed %d", quality.members, quality.zeroedMembers)
	}
	// draw weights are float32, so these compare at its precision
	near32 := func(name string, got float64, want float64) {
		t.Helper()
		if math.Abs(got-want) > 1e-6*max(1, math.Abs(want)) {
			t.Fatalf("%s = %.9f, want %.9f", name, got, want)
		}
	}
	near32("quality weight ratio", quality.shadowWeight/quality.currentWeight, 1)
	near32("quality moved", quality.movedWeight/quality.currentWeight, moved/2)
}

func TestSubnetLatencyShadowKeepsAProviderAbsentFromTheBlock(t *testing.T) {
	clientIds := []server.Id{server.NewId(), server.NewId(), server.NewId(), server.NewId()}
	locationClientScores := subnetLatencyShadowTestScores(clientIds)
	summary := newSubnetLatencyShadowSummary(server.NowUtc(), 7, nil, map[server.Id]float64{}, locationClientScores, DefaultSubnetLatencyShadowSettings())
	for _, mode := range subnetLatencyShadowModes {
		draw := summary.draws[mode]
		if draw.members != 4 || draw.zeroedMembers != 0 || draw.movedWeight != 0 {
			t.Fatalf("%s: members %d zeroed %d moved %f", mode, draw.members, draw.zeroedMembers, draw.movedWeight)
		}
	}
}
