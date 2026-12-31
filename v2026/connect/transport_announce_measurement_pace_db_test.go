// The repeats of a speed test through the announcement's own rounds. The test
// uses only seams that predate the pauses.
package connect

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
)

// A quiet provider's announcement with short sync rounds, whose tests a test
// takes from the pending channel in place of the transport's writer.
type speedPaceAnnounceForTest struct {
	announce *ConnectionAnnounce
	cancel   context.CancelFunc
	rounds   chan struct{}
}

func newSpeedPaceProviderForTest(ctx context.Context) (networkId server.Id, clientId server.Id) {
	networkId, clientId = server.NewId(), server.NewId()
	model.Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "", "")
	model.SetProvide(ctx, clientId, map[model.ProvideMode][]byte{
		model.ProvideModePublic: make([]byte, 32),
	})
	return
}

func startSpeedPaceAnnounceForTest(ctx context.Context, networkId server.Id, clientId server.Id, configure func(*ConnectionAnnounceSettings)) *speedPaceAnnounceForTest {
	announceCtx, cancel := context.WithCancel(ctx)
	fixture := &speedPaceAnnounceForTest{
		cancel: cancel,
		rounds: make(chan struct{}),
	}
	settings := DefaultConnectionAnnounceSettings()
	settings.SyncConnectionTimeout = 20 * time.Millisecond
	settings.SyntheticSpeedTimeout = 0
	// a client that provides waits for its first window to close
	settings.PassiveSpeedWindowDuration = 20 * time.Millisecond
	settings.LocationRetryTimeout = 0
	settings.verifySettingsForTest = func() (*model.VerifySettings, bool) {
		return nil, false
	}
	settings.reliabilityStatsRecordedForTest = func(server.Id, model.ClientReliabilityStats) {
		select {
		case fixture.rounds <- struct{}{}:
		case <-announceCtx.Done():
		}
	}
	if configure != nil {
		configure(settings)
	}
	fixture.announce = NewConnectionAnnounceWithIpFamily(
		controller.Testing_WithConnectionLocationWriter(
			announceCtx,
			func(context.Context, server.Id, string) error {
				return nil
			},
		),
		cancel,
		networkId,
		clientId,
		locationAnnounceClientAddress,
		0,
		"",
		server.NewId(),
		0,
		&TestConfig{MaxSpeedCount: 2, SpeedTotalByteCount: 512 * model.Kib},
		settings,
	)
	return fixture
}

func (self *speedPaceAnnounceForTest) awaitRound(t testing.TB, testCtx context.Context) {
	t.Helper()
	select {
	case <-self.rounds:
	case <-self.announce.done:
		t.Fatal("the announcement ended before recording a sync round")
	case <-testCtx.Done():
		t.Fatal("timed out waiting for a sync round")
	}
}

// The next speed test the announcement sends, while its rounds go on, or nil
// once stop reports true.
func (self *speedPaceAnnounceForTest) takeSpeedTest(t testing.TB, testCtx context.Context, stop func() bool) *SpeedTest {
	t.Helper()
	for {
		select {
		case speedTest := <-self.announce.PendingSpeedTest:
			if self.announce.SendSpeed(speedTest) {
				return speedTest
			}
		case <-self.rounds:
			if stop != nil && stop() {
				return nil
			}
		case <-self.announce.done:
			t.Fatal("the announcement ended before its speed test")
		case <-testCtx.Done():
			t.Fatal("timed out waiting for a speed test")
		}
	}
}

func (self *speedPaceAnnounceForTest) startedSpeedCount() uint32 {
	self.announce.stateLock.Lock()
	defer self.announce.stateLock.Unlock()
	return self.announce.speedTestId
}

// The client's whole echo of a speed test, a measurable time after the test
// went out.
func (self *speedPaceAnnounceForTest) answerSpeedTest(speedTest *SpeedTest) bool {
	func() {
		self.announce.stateLock.Lock()
		defer self.announce.stateLock.Unlock()
		self.announce.speedTestSendTime = time.Now().Add(-time.Second)
	}()
	return self.announce.ReceiveSpeed(&SpeedTest{TestId: speedTest.TestId, TotalByteCount: speedTest.TotalByteCount})
}

func (self *speedPaceAnnounceForTest) close() {
	self.cancel()
	self.announce.CloseAndWait()
}

// The sync rounds do not start another speed test while one waits for its
// result, and its late result counts.
func TestConnectionAnnounceRoundsKeepUnfinishedSpeedTest(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		testCtx, testCancel := context.WithTimeout(ctx, 60*time.Second)
		defer testCancel()
		networkId, clientId := newSpeedPaceProviderForTest(ctx)
		fixture := startSpeedPaceAnnounceForTest(ctx, networkId, clientId, nil)
		defer fixture.close()

		first := fixture.takeSpeedTest(t, testCtx, nil)
		for range 10 {
			fixture.awaitRound(t, testCtx)
		}
		if count := fixture.startedSpeedCount(); count != 1 {
			t.Fatalf("%d speed tests started over 10 sync rounds, want only the unfinished one", count)
		}

		if !fixture.answerSpeedTest(first) {
			t.Fatal("the late result of the speed test did not count")
		}
		second := fixture.takeSpeedTest(t, testCtx, nil)
		if !fixture.answerSpeedTest(second) {
			t.Fatal("the result of the second speed test did not count")
		}
		for range 10 {
			fixture.awaitRound(t, testCtx)
		}
		if count := fixture.startedSpeedCount(); count != 2 {
			t.Fatalf("%d speed tests started, want the 2 of one schedule", count)
		}
	})
}
