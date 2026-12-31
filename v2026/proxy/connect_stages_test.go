// The stage recorder on its own (connect_stages.go): which marks count, and
// what a CONNECT pays for it. The dial callbacks' tests are in
// connect_stages_dial_test.go.
package proxy

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// The stages of a setup, each in milliseconds, in their order.
func connectStagesTestMillis(stages *proxyConnectStages, setup time.Duration) [proxyConnectStageCount]int64 {
	stageMillis := [proxyConnectStageCount]int64{}
	for stage, stageTime := range stages.divide(setup) {
		stageMillis[stage] = stageTime.Milliseconds()
	}
	return stageMillis
}

// The first mark of a stage counts: the tunnel starts a tcp attempt for each
// address and each race of a dial, and the client writes again and again. The
// stages always add up to the setup, also where a mark is missing, comes after
// a later one's, or comes after the first byte.
func TestProxyConnectStagesAddUpToTheSetup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mark := func(marks ...[2]int) *proxyConnectStages {
			start := time.Now()
			stages := newProxyConnectStages(start)
			for _, mark := range marks {
				time.Sleep(time.Until(start.Add(time.Duration(mark[1]) * time.Millisecond)))
				stages.end(mark[0])
			}
			return stages
		}
		for _, test := range []struct {
			name        string
			stages      *proxyConnectStages
			stageMillis [proxyConnectStageCount]int64
		}{
			{"each stage", mark([2]int{proxyConnectStageOpen, 100}, [2]int{proxyConnectStageExitWait, 300}, [2]int{proxyConnectStageLookup, 600}, [2]int{proxyConnectStageConnect, 1000}, [2]int{proxyConnectStageClient, 1500}),
				[proxyConnectStageCount]int64{100, 200, 300, 400, 500, 1500}},
			{"a second attempt and more client bytes", mark([2]int{proxyConnectStageLookup, 100}, [2]int{proxyConnectStageLookup, 700}, [2]int{proxyConnectStageConnect, 900}, [2]int{proxyConnectStageClient, 1000}, [2]int{proxyConnectStageClient, 1400}),
				[proxyConnectStageCount]int64{0, 0, 100, 800, 100, 2000}},
			{"no mark", mark(), [proxyConnectStageCount]int64{0, 0, 0, 0, 3000, 0}},
			{"no tcp attempt reported", mark([2]int{proxyConnectStageOpen, 100}, [2]int{proxyConnectStageExitWait, 200}, [2]int{proxyConnectStageConnect, 900}, [2]int{proxyConnectStageClient, 1000}),
				[proxyConnectStageCount]int64{100, 100, 0, 700, 100, 2000}},
			{"a losing attempt after the connection", mark([2]int{proxyConnectStageConnect, 500}, [2]int{proxyConnectStageLookup, 800}, [2]int{proxyConnectStageClient, 1000}),
				[proxyConnectStageCount]int64{0, 0, 800, 0, 200, 2000}},
			{"the client's bytes after the first byte", mark([2]int{proxyConnectStageConnect, 1000}, [2]int{proxyConnectStageClient, 4000}),
				[proxyConnectStageCount]int64{0, 0, 0, 1000, 2000, 0}},
		} {
			stageMillis := connectStagesTestMillis(test.stages, 3*time.Second)
			if stageMillis != test.stageMillis {
				t.Errorf("%s: the stages are %v ms, want %v", test.name, stageMillis, test.stageMillis)
			}
			sum := int64(0)
			for _, millis := range stageMillis {
				sum += millis
			}
			if sum != 3000 {
				t.Errorf("%s: the stages add up to %d ms, want 3000", test.name, sum)
			}
		}
	})
}

// All that the stages add to one CONNECT, a slow one: its recorder, its dial
// context, its marks and its observations.
func BenchmarkProxyConnectStages(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		stages := newProxyConnectStages(time.Now())
		stages.end(proxyConnectStageOpen)
		stages.end(proxyConnectStageExitWait)
		stages.dialContext(context.Background())
		stages.end(proxyConnectStageLookup)
		stages.end(proxyConnectStageConnect)
		stages.end(proxyConnectStageClient)
		stages.observe("http", 3*time.Second)
	}
}

// What the stages add to each later write of an established connection.
func BenchmarkProxyConnectStagesLaterWrite(b *testing.B) {
	firstByte := &proxyConnectFirstByte{stages: newProxyConnectStages(time.Now())}
	firstByte.clientBytes()
	b.ReportAllocs()
	for b.Loop() {
		firstByte.clientBytes()
	}
}
