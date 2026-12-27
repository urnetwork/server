package connect

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server"
)

// A client that reconnects before each speed test finishes is sent no more
// than its limit over all of its connections. A test that finishes on any of
// them forgets the count.
func TestConnectionAnnounceBoundsUnfinishedSpeedTestsAcrossReconnects(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		const limit = 3
		ctx := context.Background()
		testCtx, testCancel := context.WithTimeout(ctx, 60*time.Second)
		defer testCancel()
		networkId, clientId := newSpeedPaceProviderForTest(ctx)
		withheld := connectionTestsCounter.WithLabelValues(connectionTestSpeed, connectionTestWithheld)
		connectOnce := func(clientId server.Id, networkId server.Id) (fixture *speedPaceAnnounceForTest, speedTest *SpeedTest) {
			t.Helper()
			withheldBefore := testutil.ToFloat64(withheld)
			fixture = startSpeedPaceAnnounceForTest(ctx, networkId, clientId, func(settings *ConnectionAnnounceSettings) {
				settings.MaxClientUnfinishedSpeedCount = limit
			})
			speedTest = fixture.takeSpeedTest(t, testCtx, func() bool {
				return withheldBefore < testutil.ToFloat64(withheld)
			})
			return
		}

		for i := range 2 * limit {
			fixture, speedTest := connectOnce(clientId, networkId)
			fixture.close()
			if sent := speedTest != nil; sent != (i < limit) {
				t.Fatalf("connection %d was sent a speed test = %t, want the first %d only", i, sent, limit)
			}
		}

		// another client has its own count
		otherNetworkId, otherClientId := newSpeedPaceProviderForTest(ctx)
		for i := range 2 * limit {
			fixture, speedTest := connectOnce(otherClientId, otherNetworkId)
			if speedTest == nil {
				fixture.close()
				t.Fatalf("connection %d of a client that finishes its tests was sent none", i)
			}
			finished := fixture.announce.ReceiveSpeed(&SpeedTest{TestId: speedTest.TestId, TotalByteCount: speedTest.TotalByteCount})
			// the second test follows, and ends with its connection
			second := fixture.takeSpeedTest(t, testCtx, nil)
			finished = finished && fixture.announce.ReceiveSpeed(&SpeedTest{TestId: second.TestId, TotalByteCount: second.TotalByteCount})
			fixture.close()
			if !finished {
				t.Fatalf("connection %d: a speed test's result did not count", i)
			}
		}
	})
}
