//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/protocol"
)

// Only the fixture writer's EVS client reads this offset. Its waits retain real durations.
type userDay4EvsClock struct {
	sidecar.RealClock
	offsetNanos atomic.Int64
}

func (self *userDay4EvsClock) Now() time.Time {
	return self.RealClock.Now().Add(time.Duration(self.offsetNanos.Load()))
}

// One authorized writer's fast clock holds back its write. An independent reader verifies the old head and recovery.
func TestE2eUserDay4HostedClockDriftRecovery(t *testing.T) {
	interfaces, err := net.Interfaces()
	if err != nil || len(interfaces) != 1 || interfaces[0].Flags&net.FlagLoopback == 0 || interfaces[0].Flags&net.FlagUp == 0 {
		t.Fatalf("the hosted clock fixture needs an isolated, up loopback interface: %v", err)
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.NetworkCount = 0
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()
		network, err := world.AddNetwork(ctx, "day4-clock-witness", 2, nil)
		if err != nil {
			t.Fatal(err)
		}
		writer, reader := network.Owner(), network.Clients[1]
		repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatal(err)
		}
		for _, device := range []*sidecart3.T3Device{writer, reader} {
			if _, err := worldKeysAwaitGeneration(ctx, device, repoId, 1, defaultWorldKeysSettings()); err != nil {
				t.Fatalf("%s did not receive the fixture repo key: %v", device.Name, err)
			}
		}
		clock := &userDay4EvsClock{}
		writerEvs := userDay4ClockWriter(t, writer, clock)
		defer writerEvs.Close()
		repo := writerEvs.Repo(repoId)
		const path = "clock/rehearsal.txt"
		const original = "The rehearsal file before the clock drift.\n"
		const recovered = "The rehearsal file after the local clock was corrected.\n"
		baseline, err := writeUserDay4ClockContent(ctx, repo, path, []byte(original))
		if err != nil || baseline == nil || baseline.PushId == (sidecar.Id{}) {
			t.Fatalf("the normal-clock baseline did not commit: %v", err)
		}

		checkUserDay4ClockDrift(ctx, t, clock, repo, reader, &evsConcurrencyCommit{
			path: path, writer: writer, content: []byte(original), pushId: baseline.PushId,
			version: baseline.Version, pathVersion: baseline.PathVersion,
		}, baseline.Version, []byte(recovered))
	})
}

func writeUserDay4ClockContent(ctx context.Context, repo *sidecar.EvsRepo, path string, content []byte) (*sidecar.EvsWriteResult, error) {
	attempt, stop := context.WithTimeout(ctx, 20*time.Second)
	defer stop()
	return repo.Write(attempt, &sidecar.EvsWriteArgs{Path: path, Content: bytes.NewReader(content), Size: int64(len(content))})
}

// Verifies the repo head and the writer's file independently at each phase. Other writers can have committed after
// this file's baseline, so the expected ref head is separate from the baseline file's commit version.
func checkUserDay4ClockDrift(ctx context.Context, t testing.TB, clock *userDay4EvsClock, repo *sidecar.EvsRepo,
	reader *sidecart3.T3Device, baseline *evsConcurrencyCommit, headVersion uint64, recovered []byte) *evsConcurrencyCommit {
	t.Helper()
	writerIdentity, readerIdentity := baseline.writer.Sidecar().Identity(), reader.Sidecar().Identity()
	if writerIdentity == nil || readerIdentity == nil || writerIdentity.SidecarId == readerIdentity.SidecarId {
		t.Fatal("the hosted clock fixture needs two independent enrolled devices")
	}
	readerEvs, err := reader.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	peer := readerEvs.Repo(repo.RepoId())
	read := func(phase string, expected *evsConcurrencyCommit, expectedHead uint64) *sidecar.EvsFileInfo {
		t.Helper()
		attempt, stop := context.WithTimeout(ctx, 20*time.Second)
		defer stop()
		var content bytes.Buffer
		file, err := peer.ReadHead(attempt, &sidecar.EvsReadArgs{Path: expected.path, Fresh: true}, &content)
		if err != nil || file == nil || file.PushId != expected.pushId || file.CommitVersion != expected.version ||
			file.HeadVersion != expectedHead || file.Version != expected.pathVersion || file.Path != expected.path ||
			file.SignerSidecarId != writerIdentity.SidecarId || file.ClientId != writerIdentity.ClientId || !bytes.Equal(content.Bytes(), expected.content) {
			t.Fatalf("the independent reader did not verify the expected signed file head %s: %v", phase, err)
		}
		return file
	}

	before := read("before the drift", baseline, headVersion)
	bounds := evsservice.DefaultEvsSettings()
	offset := max(bounds.PushTimeBound, bounds.SealTimeBound) + 2*time.Minute
	clock.offsetNanos.Store(int64(offset))
	defer clock.offsetNanos.Store(0)
	failed, err := writeUserDay4ClockContent(ctx, repo, baseline.path, recovered)
	refusal, ok := sidecar.EvsErrorOf(err)
	if failed != nil || !ok || refusal.Status != http.StatusTooManyRequests ||
		refusal.Code != protocol.EvsRefusalCode_EVS_REFUSAL_TIME_AHEAD || refusal.PushId == nil || *refusal.PushId == (sidecar.Id{}) ||
		refusal.Recorded || refusal.OutcomeUnknown || refusal.RetryAfter <= 0 {
		t.Fatalf("the drifted authorized write did not receive the stock TIME_AHEAD refusal: %v", err)
	}
	unchanged := read("after the refusal", baseline, headVersion)
	if unchanged.RefId != before.RefId || !unchanged.Time.Equal(before.Time) {
		t.Fatal("the clock refusal changed the signed ref or file time")
	}
	t.Log("The independent reader verified the same signed head after EVS refused the drifted write as TIME_AHEAD.")

	clock.offsetNanos.Store(0)
	started := clock.Now().Truncate(time.Millisecond)
	landed, err := writeUserDay4ClockContent(ctx, repo, baseline.path, recovered)
	finished := clock.Now()
	if err != nil || landed == nil || landed.PushId == (sidecar.Id{}) || landed.PushId == *refusal.PushId || landed.PushId == baseline.pushId ||
		landed.Version != headVersion+1 || landed.PathVersion <= baseline.pathVersion {
		t.Fatalf("the corrected device did not commit one new signed file version: %v", err)
	}
	commit := &evsConcurrencyCommit{
		path: baseline.path, writer: baseline.writer, content: recovered, pushId: landed.PushId,
		version: landed.Version, pathVersion: landed.PathVersion,
	}
	file := read("after clock correction", commit, commit.version)
	if file.RefId != before.RefId || file.Time.Before(started) || file.Time.After(finished) {
		t.Fatal("the recovered file's ref or signed time did not match the corrected write")
	}
	t.Log("The independent reader verified the same writer's next signed head after its EVS clock was corrected.")
	return commit
}

// Reuses the enrolled device's stock sign, token, auth and key paths. A separate sealed directory keeps the probe's pins separate.
func userDay4ClockWriter(t testing.TB, device *sidecart3.T3Device, clock sidecar.Clock) *sidecar.EvsClient {
	t.Helper()
	running := device.Sidecar()
	args, err := running.EvsClientArgs(device.Gkm, func() sidecar.GkmAuthView {
		if state := device.Follower().VerifiedState(); state != nil {
			return state
		}
		return nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	args.Store, err = args.Store.Directory("day4-clock-witness", "evs")
	if err != nil {
		t.Fatal(err)
	}
	args.Clock = clock
	settings := *args.Settings
	// Observe the stock refusal promptly on this probe while preserving the client's same-push retry.
	settings.PushRetryCount = 1
	settings.PushRetryMaxWait = 10 * time.Millisecond
	args.Settings = &settings
	client, err := sidecar.NewEvsClient(args)
	if err != nil {
		t.Fatal(err)
	}
	running.BindEvsFormat2(client)
	client.EnablePrefixRules(running.EvsPrefixRulesArgs())
	return client
}
