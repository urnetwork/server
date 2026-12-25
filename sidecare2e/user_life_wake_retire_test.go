//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/pushservice"
)

// Queued wakes reach the live phone after another device is revoked and a
// third signs itself out. The survivor's next EVS wake reaches the FCM cap,
// and its app can fetch the newer signed report on ordinary reopen. With chaos evs fails the first request of that reopen.
func TestE2eUserLife7HostedRetiredPhones(t *testing.T) {
	run := newUserVariantRun(t, "LIFE-7", "default")
	closing := newCaseClose(t, "LIFE-7", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  wake: {enabled: true}")
			closing.join(settings)
			settings.T3 = sidecart3.DefaultT3WorldSettings()
			settings.T3.Exchange = sidecart3.DefaultExchangeSettings()
			exchange := settings.T3.Exchange.Exchange
			// Give attached clients several pings per idle window, then let detached forwards and residents drain.
			exchange.ExchangePingTimeout = time.Second
			exchange.ExchangeResidentTtl = 5 * time.Second
			exchange.ForwardIdleTimeout = 5 * time.Second
			exchange.SidecarPublisher.LiveTimeout = 2 * time.Second
			exchange.SidecarPublisher.LiveRefreshInterval = 500 * time.Millisecond
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "sam-phone-retirement", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatal(err)
		}
		laptop := network.Owner()
		// before the phones, whose apps make one where none stands
		vault, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatal(err)
		}
		installPhone := func(name string) *userSdkPhone {
			t.Helper()
			phase, cancel := context.WithTimeout(ctx, 45*time.Second)
			defer cancel()
			t.Logf("opening and admitting the %s phone", name)
			phone := openUserSdkPhone(phase, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
			admitted := false
			defer func() {
				if !admitted {
					phone.close(t)
				}
			}()
			userFindAdmitPhone(phase, t, laptop, phone.app)
			admitted = true
			return phone
		}
		survivorApp := installPhone("surviving FCM")
		defer survivorApp.close(t)
		lostApp := installPhone("lost APNs")
		defer lostApp.close(t)
		departingApp := installPhone("departing APNs")
		defer departingApp.close(t)
		repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatal(err)
		}
		for _, phone := range []*userSdkPhone{survivorApp, lostApp, departingApp} {
			if _, err := phone.app.Core().ConfigFollower().Client().WaitFor(ctx, laptop.Follower().Client().Pin().GetVersion()); err != nil {
				t.Fatal(err)
			}
		}
		survivor := newUserLifeWakePhone(ctx, t, world, survivorApp, sdk.SidecarPushPlatformFcm, repoId, vault)
		lost := newUserLifeWakePhone(ctx, t, world, lostApp, sdk.SidecarPushPlatformApns, repoId, vault)
		departing := newUserLifeWakePhone(ctx, t, world, departingApp, sdk.SidecarPushPlatformApns, repoId, vault)
		if survivor.clientId == lost.clientId || survivor.clientId == departing.clientId || lost.clientId == departing.clientId {
			t.Fatal("the three wake registrations must belong to separate enrolled clients")
		}
		// The two APNs tokens share the vendor, while retaining independent queues.
		departing.vendor = lost.vendor
		sleeping := []*userLifeWakePhone{survivor, lost}
		expectLife7Unanswered(t, closing, laptop, survivor, lost, departing)
		for _, device := range sleeping {
			awaitPassiveVaultT3(t, ctx, "the awake "+device.platform+" phone's resident marker", func(ctx context.Context) (bool, error) {
				_, live, err := device.redis.Get(ctx, pushservice.HintLiveKey(device.clientId))
				return live, err
			})
		}
		for _, device := range sleeping {
			device.sleep(ctx, t)
			if err := device.phone.device.CloseAndWait(ctx); err != nil {
				t.Fatalf("close the sleeping %s client's device transport: %v", device.platform, err)
			}
		}
		for _, device := range sleeping {
			awaitPassiveVaultWithinT3(t, ctx, life7ResidentLimit, "the sleeping phone's resident marker to expire", func(ctx context.Context) (bool, error) {
				_, live, err := device.redis.Get(ctx, pushservice.HintLiveKey(device.clientId))
				return !live, err
			})
		}
		ownerEvs, err := laptop.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		repo := ownerEvs.Repo(repoId)
		signer := laptop.Sidecar().Identity().SidecarId
		// As on a running service, the consumer groups already exist when the
		// sender stops. Start this schedule at the current tail of each shard.
		settings := pushservice.DefaultWakeSenderSettings()
		for shard := range settings.Queue.ShardCount {
			if err := world.T3().Host().Redis.StreamGroupCreate(ctx, pushservice.WakeQueueKey(shard), settings.ConsumerGroup); err != nil {
				t.Fatal(err)
			}
		}
		const path = "reports/workshop.txt"
		const begins = "The workshop begins at nine."
		queuedFile := userLifeWakeWrite(ctx, t, repo, signer, path, begins)
		liveWake := userLifeRetirementQueued(ctx, t, survivor, repoId, queuedFile)
		lostWake := userLifeRetirementQueued(ctx, t, lost, repoId, queuedFile)
		departingWake := userLifeRetirementQueued(ctx, t, departing, repoId, queuedFile)
		// Keep the real sender stopped until all three queue rows exist and both
		// retirements have reached the durable token table and its projection.
		stopEffects := worldRunConfigLogEffects(world.T3().Context())
		defer stopEffects()
		revokedAt := userLifeRevokePhone(ctx, t, departingApp.app, lost.sidecarId)
		if err := departingApp.app.Core().Logout(ctx); err != nil {
			t.Fatalf("the SDK app's core could not complete its signed logout: %v", err)
		}
		awaitUserSdkState(ctx, t, departingApp.app, sidecar.SidecarStateUnenrolled, "")
		if departingApp.app.GetSidecarId() != nil {
			t.Fatal("the signed-out app still exposed its enrolled device")
		}
		config := laptop.Follower().Client()
		var signedOutAt uint64
		awaitPassiveVaultT3(t, ctx, "the laptop's verified revocation and self-removal entries", func(ctx context.Context) (bool, error) {
			if err := config.CatchUp(ctx); err != nil {
				return false, err
			}
			lostRow := config.State().Sidecar(lost.sidecarId)
			leftRow := config.State().Sidecar(departing.sidecarId)
			if lostRow == nil || lostRow.Row.GetRevokedAt() != revokedAt || leftRow == nil || leftRow.Row.GetRevokedAt() <= revokedAt {
				return false, nil
			}
			signedOutAt = leftRow.Row.GetRevokedAt()
			return true, nil
		})
		for _, phone := range []*userLifeWakePhone{lost, departing} {
			userLifeRetirementTokenGone(ctx, t, phone)
		}
		before := len(survivor.vendor.Submissions())
		sender := startUserLifeRetirementSender(ctx, t, world, survivor, lost, departing)
		defer sender.Close()
		for _, test := range []struct {
			phone    *userLifeWakePhone
			wake     *userLifeQueuedWake
			name     string
			allowAck bool
		}{
			{phone: lost, wake: lostWake, name: "revoked phone"},
			{phone: departing, wake: departingWake, name: "signed-out phone", allowAck: true},
		} {
			result := test.wake.awaitSettlement(ctx, t, test.phone, test.name)
			if !result.Acked || (result.Result != pushservice.WakeSettledNoToken && !(test.allowAck && result.Result == pushservice.WakeSettledAcked)) {
				t.Fatalf("the retired client's standing queue row settled as %+v", result)
			}
		}
		live := liveWake.awaitSettlement(ctx, t, survivor, "surviving phone")
		if !live.Acked || live.Result != pushservice.WakeSettledSent || live.Platform != survivor.platform {
			userLifeRetirementTrace(ctx, t, survivor, liveWake.queueKey, before)
			t.Fatalf("the same store change did not wake the surviving phone: %+v", live)
		}
		if len(lost.vendor.Submissions()) != 0 {
			t.Fatal("an APNs submission still addressed one of the retired phones")
		}
		if count := userLifeRetirementVendorCount(survivor, liveWake.version, before); count != 1 {
			t.Fatalf("the surviving FCM registration took %d submissions for the exact commit", count)
		}
		survivor.cursor = liveWake.hintId
		t.Log("the sender settled the already queued wakes after both signed retirements and sent the report only to the live registration")

		for _, version := range []uint64{revokedAt, signedOutAt} {
			teamWake := userLifeRetirementTeamQueued(ctx, t, survivor, version)
			if settled := teamWake.awaitSettlement(ctx, t, survivor, "survivor's retirement update"); !settled.Acked {
				t.Fatalf("retirement update %d stayed in the wake queue: %+v", version, settled)
			}
			survivor.cursor = teamWake.hintId
		}
		userLifeRetirementQuietHint(ctx, t, world, survivor)
		awaitPassiveVaultT3(t, ctx, "the short per-client window after the survivor's first delivery", func(ctx context.Context) (bool, error) {
			_, found, err := survivor.redis.HashGet(ctx, pushservice.WakeRateKey(survivor.clientId), "w")
			return !found, err
		})
		const updated = "The workshop now begins at ten."
		latest := userLifeWakeWrite(ctx, t, repo, signer, path, updated)
		capped := userLifeRetirementQueued(ctx, t, survivor, repoId, latest)
		if result := capped.awaitSettlement(ctx, t, survivor, "survivor's next wake"); !result.Acked || result.Result != pushservice.WakeSettledCapped {
			userLifeRetirementTrace(ctx, t, survivor, capped.queueKey, before)
			t.Fatalf("the second EVS wake should settle at the FCM cap: %+v", result)
		}
		if count := userLifeRetirementVendorCount(survivor, capped.version, before); count != 0 {
			t.Fatal("the capped wake reached the FCM vendor")
		}
		over := run.Disturb(t, world, 0, 1, sidecart3.T3ApiFault{Service: WorldBlockEvs, Status: run.faultStatus(1), Count: 1, Match: userAskedBy(sidecar.Id(survivor.clientId))})
		survivor.open(ctx, t)
		sdkRepoId, err := sdk.IdFromBytes(repoId.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		survivor.read(ctx, t, sdkRepoId, signer, path, updated, latest)
		over()
		t.Log("the quiet DNS hint queued no wake, and the survivor verified the newer report after its second EVS wake hit the real FCM cap")
		closing.expect(&caseNetwork{
			network: network.T3Network, client: config, reached: true,
			deviceNames: map[sidecar.Id]string{
				signer: "laptop", survivor.sidecarId: "surviving phone", lost.sidecarId: "lost phone", departing.sidecarId: "signed-out phone",
			},
			files: []*caseRepoFile{{repo: repo, path: path, versions: []*caseFileWrite{
				{deviceName: "laptop", byteCount: len(begins)}, {deviceName: "laptop", byteCount: len(updated)},
			}}},
			statements: []string{
				"repo_create(vault) by laptop", "sidecar_admit by laptop", "sidecar_admit by laptop", "sidecar_admit by laptop",
				"repo_create by laptop", "repo_grant by laptop", "sidecar_revoke by signed-out phone", "sidecar_revoke by signed-out phone",
			},
		})
		lifePlant(world, "surviving phone", "the report", updated)
		closing.finish(ctx, t)
		run.Complete()
	})
}

type userLifeRevokePlanCallback func(*sdk.SidecarRevokePlan, error)

func (self userLifeRevokePlanCallback) Result(plan *sdk.SidecarRevokePlan, err error) {
	self(plan, err)
}

func userLifeRevokePhone(ctx context.Context, t testing.TB, app *sdk.Sidecar, lostSidecarId sidecar.Id) uint64 {
	t.Helper()
	result := askUserLifeRevocation(ctx, t, app, lostSidecarId)
	position, err := strconv.ParseUint(result.Value, 10, 64)
	if err != nil || position == 0 {
		t.Fatalf("the SDK did not return the committed revocation position: %v", err)
	}
	return position
}

// userLifeRevokePhone's act with what the app says of it once it is decided.
func askUserLifeRevocation(ctx context.Context, t testing.TB, app *sdk.Sidecar, lostSidecarId sidecar.Id) *sdk.SidecarResult {
	t.Helper()
	id, err := sdk.IdFromBytes(lostSidecarId.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	approvals := app.GetApprovals()
	if approvals == nil {
		t.Fatal("Sam's enrolled app did not expose device approvals")
	}
	type preview struct {
		plan *sdk.SidecarRevokePlan
		err  error
	}
	previews := make(chan preview, 1)
	approvals.PreviewRevokeDevice(id, sdk.SidecarRevokeLost, 0, 0, userLifeRevokePlanCallback(func(plan *sdk.SidecarRevokePlan, err error) {
		previews <- preview{plan: plan, err: err}
	}))
	var plan *sdk.SidecarRevokePlan
	select {
	case result := <-previews:
		plan = result.plan
		if result.err != nil || plan == nil || plan.Code != "" || plan.PlanId == nil || plan.SidecarId == nil ||
			plan.SidecarId.String() != id.String() || plan.Reason != sdk.SidecarRevokeLost || plan.Presence || plan.Signatures != 1 {
			t.Fatalf("SDK preview of the lost phone's single-signature revocation: %+v, %v", plan, result.err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	type outcome struct {
		result *sdk.SidecarResult
		err    error
	}
	results := make(chan outcome, 1)
	approvals.RevokeDevice(plan.PlanId, nil, s12SdkCallback(func(result *sdk.SidecarResult, err error) {
		results <- outcome{result: result, err: err}
	}))
	select {
	case answer := <-results:
		if answer.err != nil || answer.result == nil || !answer.result.Ok {
			t.Fatalf("the SDK did not sign and commit the displayed revocation: %+v, %v", answer.result, answer.err)
		}
		return answer.result
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		return nil
	}
}

type userLifeQueuedWake struct {
	hintId   string
	version  uint64
	queueKey string
	entryId  string
	// when its notice was written, by the queue
	hintMs int64
}

func userLifeRetirementQueued(ctx context.Context, t testing.TB, phone *userLifeWakePhone, repoId sidecar.Id, file *sidecar.EvsFileInfo) *userLifeQueuedWake {
	t.Helper()
	id, version := phone.awaitTimedHint(ctx, t, repoId, "the actual report hint", userWakeHintTells(file.RefId, file.CommitVersion, file.Time))
	return userLifeRetirementQueueRow(ctx, t, phone, id, "evs", version)
}

// Finds the ordinary team hint for a committed retirement and its durable wake on the survivor's shard.
func userLifeRetirementTeamQueued(ctx context.Context, t testing.TB, phone *userLifeWakePhone, version uint64) *userLifeQueuedWake {
	t.Helper()
	var hintId string
	awaitPassiveVaultT3(t, ctx, "the committed retirement's team hint", func(ctx context.Context) (bool, error) {
		hints, err := phone.redis.StreamRange(ctx, pushservice.HintStreamKey(phone.clientId), phone.cursor, 128)
		if err != nil {
			return false, err
		}
		for _, entry := range hints {
			hint, err := pushservice.ParseHintEntry(entry)
			if err != nil {
				return false, err
			}
			if hint.GetTopic() == sidecar.PushTopicTeam && hint.GetVersion() == version {
				hintId = entry.Id
				return true, nil
			}
		}
		return false, nil
	})
	return userLifeRetirementQueueRow(ctx, t, phone, hintId, sidecar.PushTopicTeam, version)
}

// Matches the queue entry by the persisted client hint, topic class and version.
func userLifeRetirementQueueRow(ctx context.Context, t testing.TB, phone *userLifeWakePhone, hintId, topicClass string, version uint64) *userLifeQueuedWake {
	t.Helper()
	shard := pushservice.WakeQueueShard(phone.clientId, pushservice.DefaultWakeQueueSettings().ShardCount)
	queued := &userLifeQueuedWake{hintId: hintId, version: version, queueKey: pushservice.WakeQueueKey(shard)}
	awaitPassiveVaultT3(t, ctx, "the durable row for the targeted wake", func(ctx context.Context) (bool, error) {
		entries, err := phone.redis.StreamRange(ctx, queued.queueKey, "", 128)
		if err != nil {
			return false, err
		}
		for _, entry := range entries {
			wake, err := pushservice.ParseWakeEntry(entry)
			if err != nil {
				return false, err
			}
			if wake.ClientId == phone.clientId && wake.StreamId == hintId && wake.Version == version && wake.TopicClass == topicClass {
				queued.entryId, queued.hintMs = entry.Id, wake.HintMs
				return true, nil
			}
		}
		return false, nil
	})
	return queued
}

func (self *userLifeQueuedWake) awaitSettlement(ctx context.Context, t testing.TB, phone *userLifeWakePhone, name string) *pushservice.WakeSettled {
	t.Helper()
	wakeCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	for {
		select {
		case settled := <-phone.settled:
			if settled.StreamKey == self.queueKey && settled.EntryId == self.entryId {
				return settled
			}
			t.Logf("the %s's entry %s/%s of topic %s settled as %s", name, settled.StreamKey, settled.EntryId, settled.TopicClass, settled.Result)
		case <-wakeCtx.Done():
			userLifeRetirementTrace(ctx, t, phone, self.queueKey, 0)
			server.Redis(ctx, func(redis server.RedisClient) {
				group := pushservice.DefaultWakeSenderSettings().ConsumerGroup
				pending, err := redis.Do(ctx, "XPENDING", self.queueKey, group, "-", "+", 16).Result()
				t.Logf("the queue's entries read and not acknowledged, each with who read it: %v, %v", pending, err)
				consumers, err := redis.Do(ctx, "XINFO", "CONSUMERS", self.queueKey, group).Result()
				t.Logf("who reads the queue: %v, %v", consumers, err)
			})
			t.Fatalf("waiting for the %s's durable queue entry %s/%s: %v", name, self.queueKey, self.entryId, wakeCtx.Err())
			return nil
		}
	}
}

func userLifeRetirementTokenGone(ctx context.Context, t testing.TB, phone *userLifeWakePhone) {
	t.Helper()
	awaitPassiveVaultT3(t, ctx, "a newer token tombstone in Postgres and Redis", func(ctx context.Context) (bool, error) {
		row, err := model.GetPushToken(ctx, server.Id(phone.clientId))
		if err != nil || row == nil || !row.Tombstone() || row.Rev <= phone.revision {
			return false, err
		}
		_, tokenFound, err := phone.redis.Get(ctx, pushservice.HintTokenKey(phone.clientId))
		if err != nil || tokenFound {
			return false, err
		}
		revision, found, err := phone.redis.Get(ctx, pushservice.WakeTokenRevisionKey(phone.clientId))
		return found && string(revision) == strconv.FormatInt(row.Rev, 10), err
	})
}

func startUserLifeRetirementSender(ctx context.Context, t testing.TB, world *World, survivor, lost, departing *userLifeWakePhone) *pushservice.WakeSender {
	t.Helper()
	host := world.T3().Host()
	settings := pushservice.DefaultWakeSenderSettings()
	settings.ReadBlock = 250 * time.Millisecond
	settings.SendConcurrency = 1
	settings.ClientWindow = 100 * time.Millisecond
	settings.MaxAge = 3 * time.Minute
	settings.FcmWindow = 2 * time.Minute
	settings.FcmWindowMaxCount = 1
	sender, err := pushservice.NewWakeSender(ctx, &pushservice.WakeSenderArgs{
		Redis: host.Redis, Vendors: []pushservice.WakeVendor{survivor.vendor, lost.vendor}, Consumer: "life7-retirement",
		Settings: settings, Clock: host.ClockOrReal(), Enabled: func() bool { return server.CurrentSidecarConfig().Wake() },
		Settled: func(settled *pushservice.WakeSettled) {
			for _, phone := range []*userLifeWakePhone{survivor, lost, departing} {
				if settled.ClientId == phone.clientId {
					select {
					case phone.settled <- settled:
					default:
					}
				}
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return sender
}

// Records the retained order and actual vendor work for an unexpected settlement.
func userLifeRetirementTrace(ctx context.Context, t testing.TB, phone *userLifeWakePhone, queueKey string, before int) {
	t.Helper()
	entries, err := phone.redis.StreamRange(ctx, queueKey, "", 128)
	if err != nil {
		t.Logf("read the wake queue for diagnosis: %v", err)
		return
	}
	for _, entry := range entries {
		if wake, err := pushservice.ParseWakeEntry(entry); err == nil && wake.ClientId == phone.clientId {
			t.Logf("queue row %s, topic %s version %d, hint time %d, due %d", entry.Id, wake.TopicClass, wake.Version, wake.HintMs, wake.DueMs)
		}
	}
	for _, wake := range phone.vendor.Submissions()[before:] {
		t.Logf("vendor received topic %s version %d at %d", wake.Payload.TopicClass, wake.Payload.Version, wake.At.UnixMilli())
	}
}

func userLifeRetirementVendorCount(phone *userLifeWakePhone, version uint64, before int) int {
	count := 0
	for _, wake := range phone.vendor.Submissions()[before:] {
		if wake.Token == phone.token && wake.Payload.TopicClass == "evs" && wake.Payload.Version == version {
			count++
		}
	}
	return count
}

// Supply an ordinary quiet topic at its service producer boundary. The real
// hint writer returns after classifying it for the same live registration.
func userLifeRetirementQuietHint(ctx context.Context, t testing.TB, world *World, survivor *userLifeWakePhone) {
	t.Helper()
	host := world.T3().Host()
	wake, err := pushservice.NewWakeEnqueuer(host.Redis, nil, host.ClockOrReal(), func() bool { return server.CurrentSidecarConfig().Wake() }, nil)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := pushservice.NewWakingHintWriter(host.Redis, nil, nil, nil, wake)
	if err != nil {
		t.Fatal(err)
	}
	result, err := writer.HintClient(ctx, survivor.clientId, &sidecar.ClientHint{
		Topic: sidecar.PushTopicDns, Version: 1, Kind: uint32(protocol.MessageType_DNS_ZONE_CHANGED),
	})
	if err != nil || result == nil || result.StreamId == "" || result.Wake != pushservice.WakeEnqueueNone ||
		!bytes.Equal(result.Token, pushservice.WakeTokenValue(survivor.platform, survivor.token)) {
		t.Fatalf("the quiet topic did not persist without a wake for its registered phone: %v", err)
	}
	shard := pushservice.WakeQueueShard(survivor.clientId, pushservice.DefaultWakeQueueSettings().ShardCount)
	entries, err := survivor.redis.StreamRange(ctx, pushservice.WakeQueueKey(shard), "", 128)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		queued, err := pushservice.ParseWakeEntry(entry)
		if err != nil {
			t.Fatal(err)
		}
		if queued.ClientId == survivor.clientId && queued.StreamId == result.StreamId {
			t.Fatal("the quiet hint left a row on the survivor's wake shard")
		}
	}
}
