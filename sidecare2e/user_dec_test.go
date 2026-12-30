//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DEC-6 (QD-1759, QD-2094): Dana's desktop holds a conversation and her phone reads who holds it, cannot take it while
// the hold lasts, and can once it has lapsed. Both are enrolled devices with the app's or the daemon's own Harness on a
// real local EVS store. Each Harness has a clock of the case's, by which its leases alone run, and the two clocks do
// not agree. No clock of a service or of a signed write moves, but that of evs's count of how long it has taken the
// network's writes, which goes on with the phone's: a taker compares its own wait with that.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	dec6ContinuedName = "dana-on-the-train"
	// how far the phone's clock is ahead of the desktop's: a taker never compares the two
	dec6ClockDistance = 9 * time.Minute
	dec6Conversation  = "a conversation"
)

// The system's clock, moved ahead as the case moves the phone's. Its timers run on real time.
type userDec6StoreClock struct {
	sidecar.RealClock
	ahead atomic.Int64
}

func (self *userDec6StoreClock) Now() time.Time {
	return self.RealClock.Now().Add(time.Duration(self.ahead.Load()))
}

func (self *userDec6StoreClock) advance(by time.Duration) {
	self.ahead.Add(int64(by))
}

// Puts a device's Harness on clock. It renews what it holds renewAfter into each term, and keeps it for the whole case, as while
// something works in the session: one that nothing works in is given up long before its term ends (DESIGN-COMPUTE 24.7).
func userDec6Harness(clock sidecar.Clock, renewAfter time.Duration) func(core *sidecar.SidecarSettings) {
	return func(core *sidecar.SidecarSettings) {
		if core.Harness == nil {
			core.Harness = sidecar.DefaultHarnessSettings()
		}
		core.Harness.SetClockForTest(clock)
		core.Harness.RetryCount = 1
		core.Harness.SessionClaimRenewAfter = renewAfter
		core.Harness.SessionClaimRestAfter = 24 * time.Hour
	}
}

// Dana's phone, signed in to her account, with its Harness on clock. Her desktop has not approved it yet.
func openUserDec6Phone(ctx context.Context, t testing.TB, space *sdk.NetworkSpace, network *WorldNetwork, clock sidecar.Clock) *userSdkPhone {
	t.Helper()
	root := session.NewByJwt(network.NetworkId, network.OwnerUserId, "dana", false, false).Testing_Sign()
	renewAfter := sidecar.DefaultHarnessSettings().SessionClaimRenewAfter
	return openUserSdkPhoneWithApp(ctx, t, space, root, func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
		t.Helper()
		app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, nil, phone.settings, userDec6Harness(clock, renewAfter))
		if err != nil {
			t.Fatalf("open the phone on the case's clock: %v", err)
		}
		hearCaseApp(t, app)
		return app
	}, sdk.SidecarComponentEvs)
}

// Dana's phone as it looks at the conversation her desktop holds.
type userDec6Phone struct {
	view *sdk.SidecarHarness
	spec *sidecar.SessionContinueSpec
	// the phone's own claim to exactly the desktop's run, which its app never makes: its Continue starts a new run
	rival *sidecar.SessionClaimFixture
	// what the phone names the desktop
	desktop string
	// the last refusal the person was shown
	refusal string
}

// The holders the phone's session list names for the desktop's conversation.
func (self *userDec6Phone) holders(t testing.TB) []string {
	t.Helper()
	sizes := userBot4Decode[sidecar.SessionSizes](t, func() (string, error) { return self.view.Runs("{}") })
	at := slices.IndexFunc(sizes.Runs, func(run *sidecar.SessionRunSize) bool { return run.RunId == self.spec.RunId })
	if at < 0 || !sizes.Runs[at].ClaimKnown {
		t.Fatalf("the phone's list does not know who holds the desktop's conversation, among %d", len(sizes.Runs))
	}
	return sizes.Runs[at].ClaimedBy
}

// What the phone offers for going on with the session elsewhere.
func (self *userDec6Phone) plan(t testing.TB) *sidecar.SessionContinuePlan {
	t.Helper()
	return userBot4Decode[sidecar.SessionContinuePlan](t, func() (string, error) { return self.view.ContinuePlan(userBot4Json(t, self.spec)) })
}

// The desktop holds the conversation now: the phone's list, its preview, its refused continue and its refused claim each
// name the desktop, and the phone starts nothing.
func (self *userDec6Phone) requireHeld(ctx context.Context, t testing.TB, when string) {
	t.Helper()
	if holders := self.holders(t); !slices.Equal(holders, []string{self.desktop}) {
		t.Errorf("%s the phone's list names %q as the holder, not %s", when, holders, self.desktop)
	}
	if plan := self.plan(t); !plan.Live || plan.HeldBy != self.desktop {
		t.Errorf("%s the phone's preview is live=%t, held by %q", when, plan.Live, plan.HeldBy)
	}
	runId, err := self.view.Continue(userBot4Json(t, self.spec))
	var held *sidecar.SessionClaimHeldError
	if runId != "" || !errors.Is(err, sidecar.ErrSessionContinueLive) || !errors.As(err, &held) || "device:"+held.Holder.String() != self.desktop {
		t.Fatalf("%s the phone's continue answered %q: %v", when, runId, err)
	}
	self.refusal = err.Error()
	held = nil
	if err := self.rival.Acquire(ctx); !errors.Is(err, sidecar.ErrSessionClaimHeld) || !errors.As(err, &held) ||
		!strings.Contains(err.Error(), self.desktop) {
		t.Fatalf("%s the phone's claim to the same run answered: %v", when, err)
	}
}

// DEC-6.
func TestE2eUserDec6(t *testing.T) {
	qualification := qualifyUserReview(t, "DEC-6", 2)
	closing := newCaseClose(t, "DEC-6", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		term := sidecar.DefaultHarnessSettings().SessionClaimDuration
		renew := term - time.Second
		start := time.Now()
		desktopClock, phoneClock := sidecartest.NewFakeClock(start), sidecartest.NewFakeClock(start.Add(dec6ClockDistance))
		desktopModel := newUserBot4Model(t, false, userBot4Turn(bot4DeskModel, bot4FirstPrompt, bot4FirstAnswer))
		sidecar.UseInferReleaseManifestForTest(t, desktopModel.Manifest())
		storeClock := &userDec6StoreClock{}
		phoneAdvance := func(by time.Duration) {
			storeClock.advance(by)
			phoneClock.Advance(by)
		}
		world, space := newUserSdkWorld(t, closing.join, func(settings *WorldSettings) { settings.EvsQuotaClock = storeClock })
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "dana-lease", 1, func(_ string, settings *sidecar.SidecarSettings) {
			userDec6Harness(desktopClock, renew)(settings)
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatal(err)
		}
		desktop := network.Owner()
		core := desktop.Sidecar()
		phone := openUserDec6Phone(ctx, t, space, network, phoneClock)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, desktop, phone.app)
		phoneCore := phone.app.Core()
		desktopId, phoneId := core.Identity().SidecarId, phoneCore.Identity().SidecarId
		vaultId := awaitWorldMemberVault(ctx, t, desktop.Follower(), desktop.MemberId)
		awaitWorldRepoKeys(t, ctx, world, network, vaultId)
		record := prepareUserBotFileRecord(ctx, t, core)
		if _, err := phoneCore.ConfigFollower().Client().WaitFor(ctx, desktop.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatal(err)
		}
		vaultKey, err := desktop.Gkm.CurrentRepoKey(ctx, vaultId)
		if err != nil {
			t.Fatal(err)
		}
		userBot4AwaitVaultGeneration(ctx, t, phoneCore, phoneId, vaultId, vaultKey)
		phoneRecord := prepareUserBotFileRecord(ctx, t, phoneCore)

		// 1. Dana starts a conversation at her desk. Her phone reads who holds it, and is refused by that name.
		harness := userBot4Harness(t, core, desktopModel)
		// the store has the desktop's hold and the desktop hears nothing of it: it is the holder, and no other device is
		held := qualification.disturb(t, world, userLostPush(1, vaultId))
		agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: "dana-at-desk", Model: bot4DeskModel})
		if err != nil {
			t.Fatal(err)
		}
		defer agent.Close()
		userBot4Prompt(ctx, t, agent, bot4FirstPrompt)
		userBot4Flush(ctx, t, record)
		held()
		runId := agent.Run().Id()
		phoneModel := newUserBot4Model(t, true, userBot4Turn(bot4PhoneModel, bot4ContinuePrompt, bot4ContinueReply))
		phoneHarness := userBot4Harness(t, phoneCore, phoneModel)
		rival, err := sidecar.NewSessionClaimFixture(phoneCore, phoneClock, vaultId, runId)
		if err != nil {
			t.Fatal(err)
		}
		train := &userDec6Phone{
			view: userBot4PhoneView(t, phone.app), rival: rival, desktop: "device:" + desktopId.String(),
			spec: &sidecar.SessionContinueSpec{RunId: runId, Name: dec6ContinuedName, Model: bot4PhoneModel},
		}
		// the phone's replica has the conversation before the case counts by the phone's clock
		awaitPassiveVaultT3(t, ctx, "the desktop's conversation in the phone's list", func(context.Context) (bool, error) {
			sizes := userBot4Decode[sidecar.SessionSizes](t, func() (string, error) { return train.view.Runs("{}") })
			return len(sizes.Runs) == 1 && sizes.Runs[0].RunId == runId && sizes.Runs[0].ClaimKnown, nil
		})
		train.requireHeld(ctx, t, "at the start")
		claimed := userDecStoredClaim(t, ctx, world, phoneCore, core.Identity(), vaultId, runId)
		view, calls := userBot4Rebuild(ctx, t, phoneRecord, vaultId, runId, desktopId, bot4DeskModel, 1)
		userBot4AnswerNode(t, view, bot4FirstAnswer)
		userBot4CallContains(t, calls[0], []string{bot4FirstPrompt}, nil)

		// 2. The desktop renews a second before its term ends, and is still the holder a second after it.
		if err := desktopClock.AwaitDeadline(ctx, start.Add(renew)); err != nil {
			t.Fatalf("the desktop set no renewal: %v", err)
		}
		// as the first hold: the store has the renewal, and the desktop must find that out before its term ends
		landed := qualification.disturb(t, world, userLostPush(1, vaultId))
		desktopClock.Advance(renew)
		// the next renewal is set once the store has taken this one
		if err := desktopClock.AwaitDeadline(ctx, start.Add(2*renew)); err != nil {
			t.Fatalf("the desktop's renewal did not land: %v", err)
		}
		landed()
		desktopClock.Advance(2 * time.Second)
		phoneAdvance(term + time.Second)
		train.requireHeld(ctx, t, "past the first deadline")
		renewed := userDecStoredClaim(t, ctx, world, phoneCore, core.Identity(), vaultId, runId)
		if renewed <= claimed {
			t.Errorf("the renewal left the stored claim at version %d, from %d", renewed, claimed)
		}
		if open, ok := harness.Agent(agent.Id()); !ok || open.Run().Id() != runId {
			t.Error("the renewed conversation closed on the desktop")
		}

		// 3. The desktop falls asleep: its clock stops, and no renewal comes. The phone waits a full term of its own.
		phoneAdvance(term - time.Second)
		train.requireHeld(ctx, t, "a second before the lapse")
		phoneAdvance(2 * time.Second)
		if holders := train.holders(t); len(holders) != 0 {
			t.Fatalf("a lapsed hold still names %q", holders)
		}
		if plan := train.plan(t); plan.Live || plan.HeldBy != "" || plan.LiveUnknown != "" {
			t.Fatalf("the phone's preview of a lapsed hold: %+v", plan)
		}
		continuedText, err := train.view.Continue(userBot4Json(t, train.spec))
		if err != nil {
			t.Fatalf("continue the conversation once the desktop's hold lapsed: %v", err)
		}
		continuedId, err := sidecar.ParseId(continuedText)
		if err != nil || continuedId == runId || continuedId == (sidecar.Id{}) {
			t.Fatalf("the phone goes on in run %q", continuedText)
		}
		// the phone took the desktop's run to go on from it, and gives that one up behind the new run (DESIGN-COMPUTE 7.10):
		// it is free to claim as well, and a claim alone reopens nothing of the desktop's daemon
		userRecoveryWait(ctx, t, "the phone to pass on the run it went on from", func() (bool, error) {
			return len(train.holders(t)) == 0, nil
		})
		if err := rival.Acquire(ctx); err != nil {
			t.Fatalf("claim the lapsed run from the phone: %v", err)
		}
		defer rival.Release()
		if holders := train.holders(t); !slices.Equal(holders, []string{"device:" + phoneId.String()}) {
			t.Fatalf("after the phone's claim its list names %q", holders)
		}
		phoneAgents := func() []sidecar.HarnessAgent {
			return slices.DeleteFunc(phoneHarness.Agents(), func(each sidecar.HarnessAgent) bool { return each.Run().Id() != runId })
		}
		if reopened, err := phoneHarness.Reopen(ctx); err != nil || len(reopened) != 0 || len(phoneAgents()) != 0 {
			t.Fatalf("with the claim alone the phone reopened %d agents, %d of them on the desktop's run: %v", len(reopened), len(phoneAgents()), err)
		}
		// what Dana does next she does in the phone's run
		continued := phoneHarness.Agents()
		if len(continued) != 1 || continued[0].Run().Id() != continuedId {
			t.Fatalf("the phone has %d agents, not the one it continued", len(continued))
		}
		defer continued[0].Close()
		if err := train.view.Prompt(continued[0].Id().String(), bot4ContinuePrompt); err != nil {
			t.Fatal(err)
		}
		userBot4Idle(ctx, t, continued[0])
		userBot4Flush(ctx, t, phoneRecord)
		userBot4ModelCalls(t, "the continued conversation", phoneModel, 1)

		// the desktop wakes: its hold is over, it runs nothing in the conversation, and its close gives up only its own. A
		// prompt that comes before it has asked who has the conversation now waits for that and reaches no model (QD-2094),
		// and then the desktop names the phone and closes its agent.
		left := make(chan sidecar.Id, 1)
		defer agent.Subscribe(func(event *sidecar.HarnessEvent) {
			if device := (sidecar.Id{}); event.Type == sidecar.HarnessEventSessionLeft && event.Decode("device", &device) {
				left <- device
			}
		})()
		desktopClock.Advance(2 * term)
		if err := agent.Prompt(ctx, bot4SecondPrompt, nil); err != nil && !errors.Is(err, sidecar.ErrSessionClaimUnavailable) &&
			!errors.Is(err, sidecar.ErrHarnessAgentClosed) {
			t.Errorf("the woken desktop's prompt in a conversation it no longer holds: %v", err)
		}
		select {
		case device := <-left:
			if device != phoneId {
				t.Errorf("the woken desktop says that %s has the conversation, not the phone %s", device, phoneId)
			}
		case <-ctx.Done():
			t.Fatalf("the woken desktop never said that the conversation went on elsewhere: %v", ctx.Err())
		}
		// that is its agent's last word, so from then on a prompt is refused
		if err := agent.Prompt(ctx, bot4SecondPrompt, nil); !errors.Is(err, sidecar.ErrSessionClaimUnavailable) && !errors.Is(err, sidecar.ErrHarnessAgentClosed) {
			t.Errorf("the woken desktop took a prompt in a conversation it no longer holds: %v", err)
		}
		agent.Close()
		userBot4ModelCalls(t, "the desktop", desktopModel, 1)
		if holders := train.holders(t); !slices.Equal(holders, []string{"device:" + phoneId.String()}) {
			t.Errorf("the desktop's stale release left the holder at %q", holders)
		}
		rival.Release()
		if holders := train.holders(t); len(holders) != 0 {
			t.Errorf("the phone's own release left the holder at %q", holders)
		}

		capture := world.T3().Net().Capture()
		for kind, text := range map[string]string{"desk prompt": bot4FirstPrompt, "desk answer": bot4FirstAnswer, "train prompt": bot4ContinuePrompt} {
			closing.Plant(capture, kind, text)
		}
		screens := closing.Screens()
		_, trainCalls := userBot4Rebuild(ctx, t, phoneRecord, vaultId, continuedId, phoneId, bot4PhoneModel, 1)
		shown := &strings.Builder{}
		for _, message := range trainCalls[0].Request.Messages {
			shown.WriteString(message.Text() + "\n")
		}
		screens.Showed("phone", "the continued conversation", shown.String())
		screens.Says("phone", "the continued conversation", bot4FirstPrompt, bot4FirstAnswer, bot4ContinuePrompt)
		screens.Showed("phone", "the refused continue", train.refusal)
		screens.SaysError("phone", "the refused continue", train.desktop, "continue once it is idle")
		effects := closing.Effects()
		effects.Did(dec6Conversation, runId.String())
		effects.Did(dec6Conversation, continuedId.String())
		effects.Read(dec6Conversation, func(context.Context) ([]string, error) {
			listed, err := train.view.Runs("{}")
			if err != nil {
				return nil, err
			}
			sizes, ids := &sidecar.SessionSizes{}, []string{}
			if err := json.Unmarshal([]byte(listed), sizes); err != nil {
				return nil, err
			}
			for _, run := range sizes.Runs {
				ids = append(ids, run.RunId.String())
			}
			return ids, nil
		})
		closing.expect(&caseNetwork{
			network: network.T3Network, client: desktop.Follower().Client(),
			deviceNames: map[sidecar.Id]string{desktopId: "desktop", phoneId: "phone"},
			draws:       map[string]int64{sidecar.QuotaMeterEvs: 1},
			// each device's agent has a repo of its own, and Dana's first agent one more that lists them (DESIGN-COMPUTE §20.4)
			statements: []string{
				"sidecar_admit by desktop", "repo_create(vault) by phone",
				"repo_create(agents) by desktop", "repo_create(agent) by desktop", "repo_create(agent) by phone",
			},
		})
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}

// Compare an authorized device's file with precisely the push and segment
// an observer sees in the test store. Never print the path or private nonce.
func userDecStoredClaim(t testing.TB, ctx context.Context, world *World, reader *sidecar.Sidecar, signer *sidecar.SidecarIdentity, vault, run sidecar.Id) uint64 {
	t.Helper()
	path := "session-claims/" + run.String()
	var clear bytes.Buffer
	info, err := reader.EvsClient().Repo(vault).ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true, NoWait: true, MaxByteCount: 1024}, &clear)
	var claim struct {
		Lease  sidecar.Id
		Holder sidecar.Id
		Run    sidecar.Id
	}
	if err != nil || info == nil || info.Version == 0 || info.SignerSidecarId != signer.SidecarId ||
		json.Unmarshal(clear.Bytes(), &claim) != nil || claim.Lease == (sidecar.Id{}) || claim.Run != run || claim.Holder != signer.SidecarId {
		t.Fatal("the authorized observer could not verify the sealed claim")
	}
	host := world.T3().Host()
	first, err := host.Blobs.FirstCluster()
	if err != nil {
		t.Fatal(err)
	}
	place, err := sidecar.ReadEvsRepoPlace(ctx, first, vault)
	if err != nil {
		t.Fatal(err)
	}
	cluster, err := host.Blobs.Cluster(place.ClusterId)
	if err != nil {
		t.Fatal(err)
	}
	settings := evsservice.DefaultEvsSettings()
	settings.InstanceFormat = sidecar.EvsRepoFormat2
	heads := evsservice.NewHeadStore(host.ClockOrReal(), nil, nil, settings, sidecar.NewNoopLogger())
	head, err := heads.ReadCluster(ctx, cluster, vault, info.RefId)
	if err != nil {
		t.Fatal(err)
	}
	window, err := evsservice.EvsHeadWindow(head.Head)
	start := evsservice.EvsHeadWindowFirstVersion(head.Head)
	if err != nil || info.CommitVersion < start || info.CommitVersion-start >= uint64(len(window)) {
		t.Fatal("the verified claim push is absent from the store window")
	}
	item := window[info.CommitVersion-start]
	cache := evsservice.NewRecordCache(settings)
	record, err := evsservice.ReadRecord(ctx, cache, cluster, item.Place)
	if err != nil || record.RepoId != vault || record.RefId != info.RefId || record.PushId != info.PushId ||
		record.Type != protocol.EvsBatchRecordType_EVS_BATCH_PUSH || record.SignerSidecarId != signer.SidecarId {
		t.Fatal("the store did not return the signed claim push")
	}
	raw, ok := cache.Get(cluster.ClusterId(), item.Place)
	if !ok || len(raw) == 0 {
		t.Fatal("missing original store bytes")
	}
	for _, hidden := range [][]byte{clear.Bytes(), []byte(path), []byte(run.String()), run.Bytes(), claim.Lease.Bytes(), []byte(claim.Lease.String()), []byte("duration_ms")} {
		if bytes.Contains(raw, hidden) {
			t.Fatal("unsealed lease material at the store")
		}
	}
	_, tail, err := sidecar.ParseEvsBatchRecordFormat2(raw)
	if err != nil || tail == nil {
		t.Fatal("missing sealed segment tail")
	}
	parts, err := tail.StagedSegments()
	if err != nil || len(parts) != 1 {
		t.Fatal("the short versionless claim requires one staged segment")
	}
	segment, err := sidecar.EvsStagedSegmentOf(parts[0], vault, info.PushId)
	if err != nil {
		t.Fatal(err)
	}
	signed, body, err := sidecar.ParseEvsPushRecordBody(record.Body)
	if err != nil || !item.Names(info.PushId, sidecar.EvsStatementSha256(signed)) {
		t.Fatal("wrong push in the storage window")
	}
	statement, err := sidecar.ParseEvsStatementFormat2(signed)
	if err != nil || statement.Verify(signer.IdentityPublicKey) != nil {
		t.Fatal("invalid signed storage proof")
	}
	payload, err := sidecar.EvsCheckStoredPayload(statement, body)
	if err != nil {
		t.Fatal(err)
	}
	files := 0
	for _, change := range payload.Changes {
		if !change.WritesEntry() {
			continue
		}
		entry := &protocol.EvsEntryVersion{}
		if err := proto.Unmarshal(change.EntryVersion, entry); err != nil {
			t.Fatal(err)
		}
		if protocol.EvsEntryKind(entry.GetKind()) == protocol.EvsEntryKind_EVS_ENTRY_FILE {
			files++
			chain := entry.GetChain()
			if entry.GetVersion() != info.Version || !bytes.Equal(entry.GetPushId(), info.PushId.Bytes()) ||
				len(entry.GetSealedFields()) == 0 || len(chain) != 1 || !chain[0].GetStaged() ||
				protocol.EvsLocatorKind(chain[0].GetKind()) != protocol.EvsLocatorKind_EVS_LOCATOR_VERSIONLESS_SEGMENT ||
				!bytes.Equal(chain[0].GetId(), segment.Id[:]) {
				t.Fatal("stored file did not name the verified sealed segment")
			}
		}
	}
	if files != 1 {
		t.Fatal("expected one claim file")
	}
	return info.Version
}
