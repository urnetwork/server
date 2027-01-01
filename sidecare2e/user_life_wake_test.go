//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/pushservice"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Sam's two asleep apps lease the same hosted store and approval notices. The
// sender runs its real queue with loopback vendors. The fixture delivers an
// APNs callback by reopening the app and leaves the first FCM delivery missed.
func TestE2eUserLife7(t *testing.T) {
	qualification := readUserLife7Qualification(t)
	if qualification != nil {
		t.Cleanup(func() {
			if t.Failed() || t.Skipped() {
				return
			}
			wantFaults := 0
			if qualification.chaos {
				wantFaults = 1
			}
			if !qualification.verified || qualification.faults != wantFaults {
				t.Fatalf("LIFE-7 signed read verified=%t with %d EVS outages, want %d",
					qualification.verified, qualification.faults, wantFaults)
			}
			t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"LIFE-7","leg":"stack","variant":"default","seed":%q,"chaos":%t,"faults":%d}`,
				qualification.seed, qualification.chaos, qualification.faults)
		})
	}
	runUserLife7HostedWake(t, qualification, false)
}

// The earlier fixture timer expires before asynchronous dispatch reaches the real SDK.
func TestE2eLife7DelayedBackgroundGrant(t *testing.T) {
	runUserLife7HostedWake(t, nil, true)
}

func runUserLife7HostedWake(t *testing.T, qualification *userLife7Qualification, delayBackgroundDispatch bool) {
	t.Helper()
	closing := newCaseClose(t, "LIFE-7", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  wake: {enabled: true}")
			closing.join(settings)
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "sam-phone-wakes", 1, nil)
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
		apns := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer apns.close(t)
		userFindAdmitPhone(ctx, t, laptop, apns.app)
		fcm := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer fcm.close(t)
		userFindAdmitPhone(ctx, t, laptop, fcm.app)
		repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatal(err)
		}
		owner := laptop.Sidecar()
		ownerEvs, err := laptop.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		writer, err := owner.Record()
		if err != nil {
			t.Fatal(err)
		}
		if err := writer.BindMemberReplica(laptop.Follower().Client(), ownerEvs); err != nil {
			t.Fatal(err)
		}
		if err := writer.PrepareDirectWrites(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := world.InstallApprovalGate(ctx, laptop); err != nil {
			t.Fatal(err)
		}
		for _, app := range []*sdk.Sidecar{apns.app, fcm.app} {
			if _, err := app.Core().ConfigFollower().Client().WaitFor(ctx, laptop.Follower().Client().Pin().GetVersion()); err != nil {
				t.Fatal(err)
			}
		}
		sdkRepoId, err := sdk.IdFromBytes(repoId.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		apple := newUserLifeWakePhone(ctx, t, world, apns, sdk.SidecarPushPlatformApns, repoId, vault)
		android := newUserLifeWakePhone(ctx, t, world, fcm, sdk.SidecarPushPlatformFcm, repoId, vault)
		if apple.sidecarId == android.sidecarId || apple.clientId == android.clientId {
			t.Fatal("the two vendor tokens must be registered to distinct devices")
		}
		apple.sleep(ctx, t)
		android.sleep(ctx, t)
		wakeSender := startUserLifeWakeSender(ctx, t, world, apple, android)
		defer wakeSender.Close()

		const path = "reports/tomorrow.txt"
		const firstBody = "Sam's workshop starts at nine."
		repo := ownerEvs.Repo(repoId)
		first := userLifeWakeWrite(ctx, t, repo, owner.Identity().SidecarId, path, firstBody)
		apple.wait(ctx, t, repoId, first, 0)
		android.wait(ctx, t, repoId, first, 0)
		windowStarts := make(chan time.Time, 1)
		apple.openWithApp(ctx, t, func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
			t.Helper()
			app, err := sdk.NewSidecarLocalWithSearchWindowObserverForTest(t, phone.space, phone.keyStore, nil, phone.settings, windowStarts)
			if err != nil {
				t.Fatalf("open the SDK app with a background window observer: %v", err)
			}
			return app
		})
		apple.read(ctx, t, sdkRepoId, owner.Identity().SidecarId, path, firstBody, first)
		search := apple.phone.app.GetSearch()
		if search == nil {
			t.Fatal("the resumed SDK app did not expose background search")
		}
		search.SetConditions(true, true, false)
		search.SetForeground(false)
		finishGrantedBackgroundWindow := func() {
			const window = 5 * time.Second
			const callbackLimit = window + time.Second
			type windowReply struct {
				result      *sdk.SidecarResult
				err         error
				completedAt time.Time
			}
			replies := make(chan *windowReply, 1)
			var callbacks atomic.Int32
			t.Cleanup(func() {
				if count := callbacks.Load(); count != 1 && !t.Failed() {
					t.Errorf("LIFE-7 received %d SDK background callbacks, want 1", count)
				}
			})
			callback := s12SdkCallback(func(result *sdk.SidecarResult, err error) {
				completedAt := time.Now()
				if callbacks.Add(1) == 1 {
					replies <- &windowReply{result: result, err: err, completedAt: completedAt}
				}
			})

			requestedAt := time.Now()
			previousDeadline := requestedAt.Add(callbackLimit)
			if delayBackgroundDispatch {
				// Release the fixture's dispatcher when the old pre-dispatch wait expires.
				go func() {
					oldWait, cancel := context.WithDeadline(ctx, previousDeadline)
					defer cancel()
					<-oldWait.Done()
					if ctx.Err() == nil {
						search.RunBackgroundSync(window.Milliseconds(), callback)
					}
				}()
			} else {
				search.RunBackgroundSync(window.Milliseconds(), callback)
			}

			var grantedAt time.Time
			var reply *windowReply
			select {
			case grantedAt = <-windowStarts:
			case reply = <-replies:
				// A fast SDK callback can already be ready along with its clock sample.
				select {
				case grantedAt = <-windowStarts:
				default:
					t.Fatalf("LIFE-7 SDK returned before sampling a background grant: result=%+v, error=%v", reply.result, reply.err)
				}
			case <-ctx.Done():
				t.Fatalf("LIFE-7 SDK did not sample a background grant after %s: %v", time.Since(requestedAt), ctx.Err())
			}
			if delayBackgroundDispatch && grantedAt.Before(previousDeadline) {
				t.Fatal("LIFE-7 SDK sampled the grant before the previous fixture deadline expired")
			}
			if reply == nil {
				waitCtx, cancel := context.WithDeadline(ctx, grantedAt.Add(callbackLimit))
				defer cancel()
				select {
				case reply = <-replies:
				case <-waitCtx.Done():
					select {
					case reply = <-replies:
					default:
						t.Fatalf("LIFE-7 SDK reported no callback after %s of its background grant (limit %s, grant started after %s): %v",
							time.Since(grantedAt), callbackLimit, grantedAt.Sub(requestedAt), waitCtx.Err())
					}
				}
			}
			elapsed := reply.completedAt.Sub(grantedAt)
			if elapsed < 0 || callbackLimit < elapsed || reply.err != nil || reply.result == nil || !reply.result.Ok {
				t.Fatalf("LIFE-7 SDK background callback after %s (limit %s, grant started after %s): result=%+v, error=%v",
					elapsed, callbackLimit, grantedAt.Sub(requestedAt), reply.result, reply.err)
			}
			t.Logf("LIFE-7 SDK background grant: budget_ms=%d start_delay_ns=%d callback_ns=%d",
				window.Milliseconds(), grantedAt.Sub(requestedAt), elapsed)
		}
		finishGrantedBackgroundWindow()
		oldToken := apple.token
		apple.setToken(ctx, t, "fixture-life7-apns-replaced-"+sidecar.NewId().String())
		apple.lease(ctx, t, repoId, "reports")
		apple.awaitApprovalLease(ctx, t, vault)
		apple.sleep(ctx, t)
		t.Log("the same signed store commit woke both vendor registrations and the APNs app verified it")

		// Hold the notice while an older whole-vault lease, if present, can
		// finish the preceding record-stream delivery. The next wake is for a/.
		barriers := world.T3().Net().Barriers()
		const noticeBarrier = "approval.notice.before"
		if err := barriers.Arm(noticeBarrier, "", 0); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = barriers.Release(noticeBarrier) }()
		const alias = "workshop-notices"
		const summary = "Review a workshop sending address"
		request, err := sidecar.NewCanonicalAction(&protocol.CanonicalAction{
			Kind: uint32(sidecar.SidecarActionAliasCreate), Alias: alias,
		})
		if err != nil {
			t.Fatal(err)
		}
		action, err := sidecar.NewSidecarAction(request, sidecar.SidecarRiskNormal, sidecar.SidecarRiskNormal, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		action.Summary = summary
		action.Effect = userLifePendingEffect{}
		pending := &sidecar.ApprovalPendingError{}
		if err := owner.Authorize(ctx, action, nil); !errors.As(err, &pending) {
			t.Fatalf("the laptop did not file a pending approval: %v", err)
		}
		if err := flushCaseRecord(ctx, writer); err != nil {
			t.Fatal(err)
		}
		noticeDone := make(chan error, 1)
		go func() {
			_, err := writer.ApprovalNotices().Pass(ctx)
			noticeDone <- err
		}()
		if err := barriers.AwaitHeld(ctx, noticeBarrier, ""); err != nil {
			t.Fatal(err)
		}
		for _, phone := range []*userLifeWakePhone{apple, android} {
			phone.drainRecordHint(ctx, t, writer.Reader(), vault, owner.Identity().SidecarId)
		}
		awaitPassiveVaultT3(t, ctx, "the previous FCM EVS rate window to clear", func(ctx context.Context) (bool, error) {
			_, found, err := android.redis.HashGet(ctx, pushservice.WakeRateKey(android.clientId), "fcm:evs")
			return !found, err
		})
		appleBefore, androidBefore := len(apple.vendor.Submissions()), len(android.vendor.Submissions())
		if err := barriers.Release(noticeBarrier); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-noticeDone:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		notice := readUserRecordApprovalNotice(ctx, t, ownerEvs.Repo(vault), pending.ApprovalId)
		apple.wait(ctx, t, vault, notice, appleBefore)
		android.wait(ctx, t, vault, notice, androidBefore)
		for _, wake := range apple.vendor.Submissions()[appleBefore:] {
			if wake.Token == oldToken {
				t.Fatal("the old APNs token received the approval wake")
			}
		}
		apple.open(ctx, t)
		apple.showApproval(ctx, t, vault, notice, pending.ApprovalId, alias, summary)
		// No FCM payload was handed to the app. Its next ordinary open
		// independently reads the accumulated signed store and approval data.
		android.open(ctx, t)
		android.read(ctx, t, sdkRepoId, owner.Identity().SidecarId, path, firstBody, first)
		android.showApproval(ctx, t, vault, notice, pending.ApprovalId, alias, summary)
		t.Log("the replacement APNs registration received the approval and both SDK views recovered the one signed request")

		if qualification != nil {
			targets := [...]struct {
				name   string
				phone  *userLifeWakePhone
				repoId sidecar.Id
				file   *sidecar.EvsFileInfo
			}{
				{name: "apns-report", phone: apple, repoId: repoId, file: first},
				{name: "fcm-report", phone: android, repoId: repoId, file: first},
				{name: "fcm-approval", phone: android, repoId: vault, file: notice},
			}
			target := targets[qualification.selection%uint64(len(targets))]
			app := target.phone.phone.app
			core := app.Core()
			evs := core.EvsClient()
			if evs == nil {
				t.Fatal("the reopened phone has no EVS client for its verified file")
			}
			checkEnrollment := func() {
				t.Helper()
				identity := core.Identity()
				if target.phone.phone.app != app || app.Core() != core || core.EvsClient() != evs ||
					identity == nil || identity.SidecarId != target.phone.sidecarId || connect.Id(identity.ClientId) != target.phone.clientId {
					t.Fatalf("LIFE-7 %s changed the reopened phone's enrolled client", target.name)
				}
			}
			checkEnrollment()
			reader := evs.Repo(target.repoId)
			args := &sidecar.EvsReadArgs{
				Path: target.file.Path, RefId: &target.file.RefId, Fresh: true, MaxByteCount: 64 * 1024,
			}
			readExact := func() []byte {
				t.Helper()
				var received bytes.Buffer
				file, err := reader.ReadHead(ctx, args, &received)
				if err != nil || file == nil || file.RefId != target.file.RefId ||
					file.PushId != target.file.PushId || file.Version != target.file.Version ||
					file.CommitVersion != target.file.CommitVersion || file.SignerSidecarId != target.file.SignerSidecarId ||
					file.GitOid != target.file.GitOid {
					t.Fatalf("LIFE-7 %s did not verify the original signed file: %v", target.name, err)
				}
				return received.Bytes()
			}
			before := readExact()
			if qualification.chaos {
				evsBlock, gkmBlock := world.Block(WorldBlockEvs), world.Block(WorldBlockGkm)
				if evsBlock == nil || gkmBlock == nil || evsBlock.RunCount() != 1 || gkmBlock.RunCount() != 1 {
					t.Fatal("LIFE-7 requires the original private EVS and GKM runs")
				}
				if err := world.Stop(WorldBlockEvs); err != nil {
					t.Fatalf("stop the private EVS block: %v", err)
				}
				var received bytes.Buffer
				readCtx, cancelRead := context.WithTimeout(ctx, 20*time.Second)
				file, err := reader.ReadHead(readCtx, args, &received)
				cancelRead()
				refusal, ok := sidecar.EvsErrorOf(err)
				if file != nil || received.Len() != 0 || !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
					t.Fatalf("LIFE-7 %s did not see a retryable EVS 503 with zero bytes: %v", target.name, err)
				}
				if _, available := evsBlock.Status(); available || evsBlock.RunCount() != 1 {
					t.Fatal("the private EVS block changed during the selected read")
				}
				if err := world.Start(WorldBlockEvs); err != nil {
					t.Fatalf("start the private EVS block on the existing stores: %v", err)
				}
				if evsBlock.RunCount() != 2 || gkmBlock.RunCount() != 1 {
					t.Fatal("LIFE-7 expected one extra EVS run and the original GKM run")
				}
				if after := readExact(); !bytes.Equal(after, before) {
					t.Fatalf("LIFE-7 %s recovered different file bytes", target.name)
				}
				checkEnrollment()
				qualification.faults++
				t.Logf("LIFE-7 %s received EVS 503 with zero bytes and verified the same signed file after restart", target.name)
			} else {
				t.Logf("LIFE-7 %s verified the signed file", target.name)
			}
			qualification.verified = true
		}
		closing.expect(&caseNetwork{
			network: network.T3Network, client: laptop.Follower().Client(), reached: true,
			deviceNames: map[sidecar.Id]string{owner.Identity().SidecarId: "laptop", apple.sidecarId: "iphone", android.sidecarId: "android phone"},
			files:       []*caseRepoFile{{repo: repo, path: path, versions: []*caseFileWrite{{deviceName: "laptop", byteCount: len(firstBody)}}}},
			statements: []string{
				"repo_create(vault) by laptop", "sidecar_admit by laptop", "sidecar_admit by laptop", "repo_create by laptop", "repo_grant by laptop",
			},
		})
		lifePlant(world, "iphone", "the report", firstBody)
		lifePlant(world, "android phone", "the request", summary)
		closing.finish(ctx, t)
	})
}

// Stores the seed-selected signed read and its measured service interruption.
type userLife7Qualification struct {
	seed      string
	selection uint64
	chaos     bool
	faults    int
	verified  bool
}

// The stock default selector follows the private hosted fixture.
func readUserLife7Qualification(t *testing.T) *userLife7Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "default" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("LIFE-7 scheduling requires the default stack variant, an explicit chaos mode and a canonical decimal seed")
	}
	return &userLife7Qualification{seed: seedText, selection: seed, chaos: chaos == "1"}
}

type userLifeWakePhone struct {
	*userRecordApprovalWake
	phone     *userSdkPhone
	platform  string
	sidecarId sidecar.Id
	revision  int64
	// The approvals the app told its listeners of since it opened last.
	approvals *userLifeApprovalEvents
}

// The approval_pending events of one opened app.
type userLifeApprovalEvents struct {
	stateLock sync.Mutex
	counts    map[string]int
}

// Counts the notices of an approval that waits. Every other event is left alone.
func (self *userLifeApprovalEvents) SidecarEvent(event *sdk.SidecarEvent) {
	if event.Kind != string(sidecar.SidecarEventApprovalPending) || event.ApprovalId == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.counts[event.ApprovalId.String()] += 1
}

// How often the app was told that this approval waits.
func (self *userLifeApprovalEvents) count(approvalId sidecar.Id) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.counts[approvalId.String()]
}

func newUserLifeWakePhone(ctx context.Context, t testing.TB, world *World, phone *userSdkPhone, platform string,
	repoId, vault sidecar.Id) *userLifeWakePhone {
	t.Helper()
	host := world.T3().Host()
	identity := phone.app.Core().Identity()
	result := &userLifeWakePhone{
		userRecordApprovalWake: &userRecordApprovalWake{
			redis: host.Redis, clientId: connect.Id(identity.ClientId), settled: make(chan *pushservice.WakeSettled, 64),
			vendor: newCaseWakeVendor(world, platform),
		},
		phone: phone, platform: platform, sidecarId: identity.SidecarId,
	}
	result.lease(ctx, t, repoId, "reports")
	result.lease(ctx, t, vault, "a")
	result.setToken(ctx, t, "fixture-life7-"+platform+"-"+sidecar.NewId().String())
	if tail, found, err := pushservice.ReadHintTail(ctx, result.redis, result.clientId); err != nil {
		t.Fatal(err)
	} else if found {
		result.cursor = tail.Id
	}
	return result
}

func startUserLifeWakeSender(ctx context.Context, t testing.TB, world *World, phones ...*userLifeWakePhone) *pushservice.WakeSender {
	t.Helper()
	host := world.T3().Host()
	vendors := make([]pushservice.WakeVendor, 0, len(phones))
	for _, phone := range phones {
		vendors = append(vendors, phone.vendor)
	}
	settings := pushservice.DefaultWakeSenderSettings()
	settings.ReadBlock = 250 * time.Millisecond
	settings.ClientWindow = 100 * time.Millisecond
	settings.FcmWindow = 500 * time.Millisecond
	sender, err := pushservice.NewWakeSender(ctx, &pushservice.WakeSenderArgs{
		Redis: host.Redis, Vendors: vendors, Consumer: "life7-phones", Settings: settings, Clock: host.ClockOrReal(),
		Enabled: func() bool { return server.CurrentSidecarConfig().Wake() },
		Settled: func(settled *pushservice.WakeSettled) {
			for _, phone := range phones {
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

func (self *userLifeWakePhone) setToken(ctx context.Context, t testing.TB, token string) {
	t.Helper()
	s12SdkResult(ctx, t, "update the phone's wake registration", func(callback sdk.SidecarResultCallback) {
		self.phone.app.SetPushToken(self.platform, token, callback)
	})
	row, err := model.GetPushToken(ctx, server.Id(self.clientId))
	if err != nil || row == nil || row.Platform != self.platform || row.Token != token || row.Rev <= self.revision {
		t.Fatalf("the SDK's %s registration did not commit a newer token revision: %v", self.platform, err)
	}
	awaitPassiveVaultT3(t, ctx, "the current sender token projection", func(ctx context.Context) (bool, error) {
		cached, found, err := self.redis.Get(ctx, pushservice.HintTokenKey(self.clientId))
		return found && bytes.Equal(cached, pushservice.WakeTokenValue(self.platform, token)), err
	})
	self.token, self.revision = token, row.Rev
}

func (self *userLifeWakePhone) lease(ctx context.Context, t testing.TB, repoId sidecar.Id, path string) {
	t.Helper()
	evs := self.phone.app.Core().EvsClient()
	if evs == nil {
		t.Fatal("the app has no hosted EVS client for its wake lease")
	}
	if _, err := evs.Repo(repoId).Subscribe(ctx, &sidecar.EvsSubscribeArgs{RefName: sidecar.EvsMainRefName, Paths: []string{path}}); err != nil {
		t.Fatal(err)
	}
}

// Waits for a message to the phone after the first before that matches: the sender takes the window before it asks the
// vendor, so a notice can settle as part of a wake that is still on its way there.
func (self *userLifeWakePhone) awaitSubmission(ctx context.Context, t testing.TB, what string, before int, match func(wake *sidecartest.FakeWakeSubmission) bool) *sidecartest.FakeWakeSubmission {
	t.Helper()
	var submission *sidecartest.FakeWakeSubmission
	awaitPassiveVaultT3(t, ctx, what, func(context.Context) (bool, error) {
		wakes := self.vendor.Submissions()[before:]
		index := slices.IndexFunc(wakes, match)
		if 0 <= index {
			submission = wakes[index]
		}
		return 0 <= index, nil
	})
	return submission
}

func (self *userLifeWakePhone) sleep(ctx context.Context, t testing.TB) {
	t.Helper()
	if err := self.phone.app.CloseAndWait(ctx); err != nil {
		t.Fatalf("close the %s app while its leases stand: %v", self.platform, err)
	}
}

func (self *userLifeWakePhone) open(ctx context.Context, t testing.TB) {
	t.Helper()
	self.openWithApp(ctx, t, openUserSdkApp)
}

func (self *userLifeWakePhone) openWithApp(ctx context.Context, t testing.TB, openApp func(testing.TB, *userSdkPhone) *sdk.Sidecar) {
	t.Helper()
	self.phone.app = openApp(t, self.phone)
	self.approvals = &userLifeApprovalEvents{counts: map[string]int{}}
	listening := self.phone.app.AddEventListener(userSdkEventListener(self.approvals.SidecarEvent))
	t.Cleanup(listening.Close)
	s12SdkResult(ctx, t, "reopen the SDK phone", func(callback sdk.SidecarResultCallback) { self.phone.app.Unlock("", callback) })
	awaitUserSdkState(ctx, t, self.phone.app, sidecar.SidecarStateOnline, "")
	identity := self.phone.app.Core().Identity()
	if identity == nil || identity.SidecarId != self.sidecarId || connect.Id(identity.ClientId) != self.clientId {
		t.Fatal("reopening the app did not recover its original enrollment")
	}
	awaitPassiveVaultT3(t, ctx, "the reopened app's hosted EVS", func(context.Context) (bool, error) {
		return self.phone.app.Core().EvsClient() != nil && self.phone.app.GetEvs() != nil, nil
	})
}

func (self *userLifeWakePhone) wait(ctx context.Context, t testing.TB, repoId sidecar.Id, file *sidecar.EvsFileInfo, before int) {
	t.Helper()
	id, version := self.awaitTimedHint(ctx, t, repoId, "the sleeping phone's hint of the signed commit",
		userWakeHintTells(file.RefId, file.CommitVersion, file.Time))
	settled := self.awaitSettlement(ctx, t, id, version)
	if !settled.Acked || settled.Result != pushservice.WakeSettledSent || settled.Platform != self.platform {
		t.Fatalf("the actual %s queue entry settled as %+v", self.platform, settled)
	}
	wakes := self.vendor.Submissions()[before:]
	if len(wakes) != 1 || wakes[0].Token != self.token || wakes[0].Payload.TopicClass != "evs" || wakes[0].Payload.Version != version {
		t.Fatalf("the exact commit produced %d %s vendor submissions", len(wakes), self.platform)
	}
	var expected string
	if self.platform == sdk.SidecarPushPlatformApns {
		expected = fmt.Sprintf(`{"aps":{"content-available":1},"t":"evs","v":%d}`, version)
	} else {
		expected = fmt.Sprintf(`{"message":{"token":%q,"data":{"t":"evs","v":"%d"},"android":{"priority":"high"}}}`, self.token, version)
	}
	if string(wakes[0].Body) != expected {
		t.Fatalf("the %s body did not have precisely the class and version wake fields", self.platform)
	}
	self.cursor = id
}

func userLifeWakeWrite(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, signer sidecar.Id, path, body string) *sidecar.EvsFileInfo {
	t.Helper()
	ack, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(body), Size: int64(len(body))})
	if err != nil || ack == nil {
		t.Fatalf("write the hosted report: %v", err)
	}
	var read bytes.Buffer
	file, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true, MaxByteCount: 4096}, &read)
	if err != nil || file.PushId != ack.PushId || file.CommitVersion != ack.Version || file.SignerSidecarId != signer || read.String() != body {
		t.Fatalf("read the exact committed report at the laptop: %v", err)
	}
	return file
}

func (self *userLifeWakePhone) read(ctx context.Context, t testing.TB, repo *sdk.Id, signer sidecar.Id, path, body string, file *sidecar.EvsFileInfo) {
	t.Helper()
	read := userFindRead(ctx, t, self.phone.app.GetEvs(), repo, path, 0)
	if string(read.Data) != body || read.SignerSidecarId == nil || read.SignerSidecarId.String() != signer.String() || read.Version != int64(file.Version) {
		t.Fatalf("the reopened %s app did not verify the source's file and signer", self.platform)
	}
}

func (self *userLifeWakePhone) showApproval(ctx context.Context, t testing.TB, vault sidecar.Id,
	notice *sidecar.EvsFileInfo, approvalId sidecar.Id, alias, summary string) {
	t.Helper()
	core := self.phone.app.Core()
	reopened := readUserRecordApprovalNotice(ctx, t, core.EvsClient().Repo(vault), approvalId)
	if reopened.PushId != notice.PushId || reopened.CommitVersion != notice.CommitVersion || reopened.SignerSidecarId != notice.SignerSidecarId {
		t.Fatal("the reopened app verified a different signed approval notice")
	}
	// The app reads the request itself, tells its listeners once, and lists it.
	awaitPassiveVaultT3(t, ctx, "the reopened "+self.platform+" app's word of the request", func(context.Context) (bool, error) {
		return 0 < self.approvals.count(approvalId), nil
	})
	item := awaitUserRecordApprovalItem(ctx, t, self.phone.app.GetApprovals(), approvalId)
	if !strings.Contains(item.Text, alias) || !strings.Contains(item.Text, summary) {
		t.Fatal("the SDK displayed content other than the filed approval")
	}
	replay, err := core.ApprovalPhone().Resync(ctx)
	if err != nil || len(replay.Raised) != 0 || replay.NoticesIgnored != 0 || !slices.Contains(replay.Pending, approvalId) {
		t.Fatalf("a resync should keep the request pending without raising it again: %+v, %v", replay, err)
	}
	if count := self.approvals.count(approvalId); count != 1 {
		t.Fatalf("the app told of the one request %d times", count)
	}
}

// Waits until the open app itself leases the approval notices of vault, which evs keeps while the app is closed.
func (self *userLifeWakePhone) awaitApprovalLease(ctx context.Context, t testing.TB, vault sidecar.Id) {
	t.Helper()
	awaitPassiveVaultT3(t, ctx, "the "+self.platform+" app's own lease of its approval notices", func(ctx context.Context) (bool, error) {
		part := self.phone.app.Core().ApprovalPhone()
		if part == nil {
			return false, nil
		}
		resynced, err := part.Resync(ctx)
		return err == nil && resynced.LeasesOwed == 0 && slices.Contains(resynced.Leased, sidecar.ApprovalPhoneLease{RepoId: vault, Prefix: "a/"}), nil
	})
}

// This scenario files the request for review and leaves the effect pending.
type userLifePendingEffect struct{}

func (userLifePendingEffect) Run(context.Context, []byte) ([]byte, error) {
	return nil, errors.New("the review fixture unexpectedly spent its pending approval")
}
