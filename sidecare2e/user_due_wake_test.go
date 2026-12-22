//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Dana's phone asleep in her pocket while a run on her laptop delivers: what
// Api summons it with, what its vendor is sent and what it finds on waking.
package sidecare2e

import (
	"context"
	"fmt"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/pushservice"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The phone with its app closed, its push token registered and its vendor watched.
type dueSleeper struct {
	*userLifeWakePhone
	stack  *dueStack
	sender *pushservice.WakeSender
}

// Closes the phone's app and starts the service that wakes it.
func (self *dueStack) sleepPhone(ctx context.Context, t testing.TB) (*dueSleeper, func()) {
	t.Helper()
	host := self.world.T3().Host()
	identity := self.phone.Core().Identity()
	phone := &userLifeWakePhone{
		userRecordApprovalWake: &userRecordApprovalWake{
			redis: host.Redis, clientId: connect.Id(identity.ClientId), settled: make(chan *pushservice.WakeSettled, 64),
			vendor: sidecartest.NewFakeWakeVendor(sdk.SidecarPushPlatformApns, host.ClockOrReal()),
		},
		phone: self.device, platform: sdk.SidecarPushPlatformApns, sidecarId: identity.SidecarId,
	}
	phone.setToken(ctx, t, "fixture-due-"+sidecar.NewId().String())
	phone.sleep(ctx, t)
	sleeper := &dueSleeper{userLifeWakePhone: phone, stack: self, sender: startUserLifeWakeSender(ctx, t, self.world, phone)}
	return sleeper, func() { sleeper.sender.Close() }
}

// The versions of the summonses Api wrote for the phone. A summons is a hint on the core topic with nothing in it.
func (self *dueSleeper) summonses(ctx context.Context, t testing.TB) []uint64 {
	t.Helper()
	entries, err := self.redis.StreamRange(ctx, pushservice.HintStreamKey(self.clientId), "", 1024)
	if err != nil {
		t.Fatal(err)
	}
	var versions []uint64
	for _, entry := range entries {
		hint, err := pushservice.ParseHintEntry(entry)
		if err != nil {
			t.Fatal(err)
		}
		if hint.GetTopic() == sidecar.PushTopicCore && hint.GetKind() == 0 && len(hint.GetHint()) == 0 {
			versions = append(versions, hint.GetVersion())
		}
	}
	return versions
}

// Waits until the phone's vendor took the one summons, whose body holds a class and a version and no word of the run.
func (self *dueSleeper) awaitSummons(ctx context.Context, t testing.TB) {
	t.Helper()
	for settled := (*pushservice.WakeSettled)(nil); settled == nil || settled.TopicClass != sidecar.PushTopicCore; {
		select {
		case settled = <-self.settled:
		case <-ctx.Done():
			t.Fatalf("the phone was not woken: %v", ctx.Err())
		}
		if settled.TopicClass == sidecar.PushTopicCore && settled.Result != pushservice.WakeSettledSent {
			t.Fatalf("the phone's wake settled as %+v", settled)
		}
	}
	self.wantSummons(ctx, t)
}

// Fails unless the phone was summoned once and its vendor was sent that one wake and no other.
func (self *dueSleeper) wantSummons(ctx context.Context, t testing.TB) {
	t.Helper()
	versions, wakes := self.summonses(ctx, t), self.vendor.Submissions()
	if len(versions) != 1 || len(wakes) != 1 {
		t.Fatalf("Api summoned the phone %d times and its vendor was sent %d wakes, want one", len(versions), len(wakes))
	}
	want := fmt.Sprintf(`{"aps":{"content-available":1},"t":%q,"v":%d}`, sidecar.PushTopicCore, versions[0])
	if string(wakes[0].Body) != want || wakes[0].Token != self.token {
		t.Fatalf("the vendor was sent %q, want %q", wakes[0].Body, want)
	}
}

// Fails where anything woke the phone.
func (self *dueSleeper) wantNone(ctx context.Context, t testing.TB) {
	t.Helper()
	if versions, wakes := self.summonses(ctx, t), self.vendor.Submissions(); len(versions) != 0 || len(wakes) != 0 {
		t.Fatalf("Api summoned the phone %d times and its vendor was sent %d wakes, want none", len(versions), len(wakes))
	}
}

// Opens the phone's app again, as its person or its wake does.
func (self *dueSleeper) wake(ctx context.Context, t testing.TB) {
	t.Helper()
	self.openWithApp(ctx, t, self.stack.openPhone)
	self.stack.phone = self.phone.app
	core := self.phone.app.Core()
	if _, err := core.ConfigFollower().Client().WaitFor(ctx, self.stack.laptop.Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatalf("follow Dana's vault on the woken phone: %v", err)
	}
	self.stack.phoneRecord = prepareUserBotFileRecord(ctx, t, core)
}

// What the woken phone finds of the run in Dana's vault, with nothing published since the summons.
func (self *dueSleeper) read(ctx context.Context, t testing.TB, agent *dueAgent) *sidecar.SessionRunView {
	t.Helper()
	var view *sidecar.SessionRunView
	awaitPassiveVaultT3(t, ctx, "the run on the woken phone", func(ctx context.Context) (bool, error) {
		opened, err := self.stack.phoneRecord.SessionReader().Open(ctx, self.stack.vaultId, agent.agent.Run().Id())
		view = opened
		return err == nil && opened != nil, nil
	})
	return view
}
