//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The person's phone beside the laptop of DUE-6 to DUE-10. It reaches the
// laptop's Harness as shipped, over a device SSH session between their two
// registered keys. Only the overlay between them is a pipe here.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
)

// Dana's phone, which follows the laptop's runs.
type due6Phone struct {
	desk   *due6Desk
	phone  *userSdkPhone
	core   *sidecar.Sidecar
	record *sidecar.SidecarRecord
	view   *sdk.SidecarHarness
	// The laptop's Harness as the phone lists it.
	laptop string
	// The phone shows its runs' events, and so answers their questions.
	watching bool
}

// Enrolls the phone on the person's root session and the laptop's clock.
func openDue6Phone(ctx context.Context, t testing.TB, space *sdk.NetworkSpace, network *WorldNetwork, adjust func(*sidecar.SidecarSettings)) *userSdkPhone {
	t.Helper()
	root := session.NewByJwt(network.NetworkId, network.OwnerUserId, "dana", false, false).Testing_Sign()
	phone := openUserSdkPhoneWithApp(ctx, t, space, root, func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
		t.Helper()
		app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, nil, phone.settings, adjust)
		if err != nil {
			t.Fatalf("open the phone on the test clock: %v", err)
		}
		return app
	}, sdk.SidecarComponentEvs)
	userFindAdmitPhone(ctx, t, network.Owner(), phone.app)
	return phone
}

// Registers both devices' SSH keys as the person confirms them, and opens the
// laptop's Harness from the phone.
func (self *due6Desk) reachFrom(ctx context.Context, t testing.TB, phone *userSdkPhone) *due6Phone {
	t.Helper()
	core := phone.app.Core()
	reach := &due6Phone{desk: self, phone: phone, core: core, laptop: "device:" + self.core.Identity().SidecarId.String()}
	var err error
	if reach.view, err = phone.app.NewHarness(fmt.Sprintf(`{"workspace_directory":%q,"mobile":true}`, t.TempDir())); err != nil {
		t.Fatal(err)
	}
	cores := []*sidecar.Sidecar{self.core, core}
	for i, view := range []*sdk.SidecarHarness{self.view, reach.view} {
		registerUserParKey(ctx, t, view, cores[i], cores)
	}
	reach.record = prepareUserBotFileRecord(ctx, t, core)
	networkId, phoneId, laptopId := core.Identity().NetworkId, core.Identity().SidecarId, self.core.Identity().SidecarId
	endpoint, err := self.core.NewSshDeviceEndpoint(func(context.Context, net.Conn) (sidecar.Id, sidecar.AclSubject, error) {
		return networkId, sidecar.AclSidecarSubject(phoneId), nil
	})
	if err != nil {
		t.Fatalf("serve the laptop's Harness to its person's devices: %v", err)
	}
	serveCtx, stop := context.WithCancel(ctx)
	var sessions sync.WaitGroup
	t.Cleanup(func() {
		stop()
		sessions.Wait()
	})
	core.UseDeviceSshDialForTest(t, func(ctx context.Context, network, device sidecar.Id) (net.Conn, error) {
		if network != networkId || device != laptopId {
			return nil, fmt.Errorf("the overlay has no device %s", device)
		}
		// both ends of an SSH handshake write first, which a net.Pipe never finishes
		near, far, err := userBot5Stream(ctx)
		if err != nil {
			return nil, err
		}
		sessions.Go(func() {
			// the phone reads its own end's error, so this side's adds nothing
			_ = endpoint.Serve(serveCtx, far)
		})
		return near, nil
	})
	return reach
}

// Opens the laptop's runs on the phone, this one among them.
func (self *due6Phone) open(ctx context.Context, t testing.TB, run *due6Run) {
	t.Helper()
	refused, opened, listed := []error{}, false, ""
	defer func() {
		if !opened {
			t.Logf("the phone's list was refused with %v, and last read %s", refused, listed)
		}
	}()
	awaitPassiveVaultT3(t, ctx, "the laptop's Harness on the phone", func(context.Context) (bool, error) {
		raw, err := self.view.Harnesses(`{"live":true}`)
		if errors.Is(err, sidecar.ErrMemberTeamScopeRefused) {
			// a list read while the phone cannot confirm its own configuration is discarded, and the person refreshes it;
			// a refusal of the laptop's is not this error and fails the test
			refused = append(refused, err)
			return false, nil
		}
		if err != nil {
			return false, err
		}
		listed = raw
		list := &sidecar.RemoteHarnessList{}
		if err := json.Unmarshal([]byte(raw), list); err != nil {
			return false, err
		}
		for _, harness := range list.Harnesses {
			if harness.Id == self.laptop && harness.Live {
				return true, nil
			}
		}
		return false, nil
	})
	opened = true
	if err := self.view.Manage(self.laptop); err != nil {
		t.Fatalf("open the laptop's Harness on the phone: %v", err)
	}
	if !self.watching {
		if err := self.view.Watch(self.laptop, `{"level":"all"}`); err != nil {
			t.Fatalf("watch the laptop's runs from the phone: %v", err)
		}
		self.watching = true
	}
	if clock := self.clock(t, run); clock.Run != run.agent.Run().Id() {
		t.Fatalf("the phone reads run %s, not %s", clock.Run, run.agent.Run().Id())
	}
}

// Registers the phone's push token. Returns how often Api has summoned the phone since, each time with nothing of a run.
func (self *due6Phone) wakes(ctx context.Context, t testing.TB) func() int {
	t.Helper()
	identity := self.core.Identity()
	registered := &userLifeWakePhone{
		userRecordApprovalWake: &userRecordApprovalWake{redis: self.desk.world.T3().Host().Redis, clientId: connect.Id(identity.ClientId)},
		phone:                  self.phone, platform: sdk.SidecarPushPlatformApns, sidecarId: identity.SidecarId,
	}
	registered.setToken(ctx, t, "fixture-due-"+sidecar.NewId().String())
	sleeper := &dueSleeper{userLifeWakePhone: registered}
	return func() int { return len(sleeper.summonses(ctx, t)) }
}

// The run's clock as the phone shows it.
func (self *due6Phone) clock(t testing.TB, run *due6Run) *sidecar.HarnessDeadline {
	t.Helper()
	raw, err := self.view.Deadline(run.agentId)
	if err != nil {
		t.Fatalf("read %s's deadline on the phone: %v", run.name, err)
	}
	clock := &sidecar.HarnessDeadline{}
	if err := json.Unmarshal([]byte(raw), clock); err != nil {
		t.Fatal(err)
	}
	return clock
}

// The run's card as the phone shows it.
func (self *due6Phone) card(t testing.TB, run *due6Run) *sidecar.HarnessRunCard {
	t.Helper()
	raw, err := self.view.RunCard(run.agentId)
	if err != nil {
		t.Fatalf("read %s's card on the phone: %v", run.name, err)
	}
	card := &sidecar.HarnessRunCard{}
	if err := json.Unmarshal([]byte(raw), card); err != nil {
		t.Fatal(err)
	}
	thrShowed(thrClosePhone, dueCardView, strings.Join(card.Lines(), "\n"))
	return card
}

// Taps one of the card's deadline actions, bound to the clock the card shows.
func (self *due6Phone) tap(t testing.TB, run *due6Run, change sidecar.HarnessDeadlineChange) *sidecar.HarnessDeadline {
	t.Helper()
	shown := self.card(t, run)
	change.Revision = shown.Clock.Revision
	raw, err := json.Marshal(change)
	if err != nil {
		t.Fatal(err)
	}
	moved, err := self.view.ChangeDeadline(run.agentId, shown.Clock.Run.String(), string(raw))
	if err != nil {
		t.Fatalf("change %s's deadline on the phone: %v", run.name, err)
	}
	clock := &sidecar.HarnessDeadline{}
	if err := json.Unmarshal([]byte(moved), clock); err != nil {
		t.Fatal(err)
	}
	return clock
}

// The questions the run's agent has open, as the phone shows them.
func (self *due6Phone) questions(t testing.TB, run *due6Run) []*sidecar.HarnessQuestionRequest {
	t.Helper()
	raw, err := self.view.PendingQuestions(run.agentId, run.agent.Run().Id().String())
	if err != nil {
		t.Fatalf("read %s's questions on the phone: %v", run.name, err)
	}
	pending := []*sidecar.HarnessQuestionRequest{}
	if err := json.Unmarshal([]byte(raw), &pending); err != nil {
		t.Fatal(err)
	}
	thrShowed(thrClosePhone, dueQuestionView, raw)
	return pending
}

// Taps choice on the run's one open question.
func (self *due6Phone) answer(t testing.TB, run *due6Run, choice int) {
	t.Helper()
	pending := self.questions(t, run)
	if len(pending) != 1 {
		t.Fatalf("the phone shows %d questions of %s", len(pending), run.name)
	}
	raw, err := json.Marshal(&sidecar.HarnessQuestionResponse{Id: pending[0].Id,
		Answers: []sidecar.HarnessQuestionAnswer{{Question: 0, Choices: []int{choice}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := self.view.RespondQuestion(run.agentId, run.agent.Run().Id().String(), string(raw)); err != nil {
		t.Fatalf("answer %s on the phone: %v", run.name, err)
	}
}

// The approval of the laptop's held call, once the phone shows it.
func (self *due6Phone) approval(ctx context.Context, t testing.TB, id sidecar.Id) *sdk.SidecarApprovalItem {
	t.Helper()
	if err := flushCaseRecord(ctx, self.desk.record); err != nil {
		t.Fatalf("publish the laptop's request: %v", err)
	}
	shown := awaitUserRecordApprovalItem(ctx, t, self.phone.app.GetApprovals(), id)
	if shown.Channel != "device" || shown.Uses != 1 {
		t.Fatalf("the phone shows the request for %d uses on channel %q", shown.Uses, shown.Channel)
	}
	thrShowed(thrClosePhone, due26CardView, shown.Text)
	return shown
}

// Approves the laptop's held call on the phone, and brings the signed answer to the laptop.
func (self *due6Phone) approve(ctx context.Context, t testing.TB, id sidecar.Id) {
	t.Helper()
	shown := self.approval(ctx, t, id)
	s12SdkResult(ctx, t, "approve the laptop's call", func(callback sdk.SidecarResultCallback) {
		userDecideShown(self.phone.app.GetApprovals(), shown, sdk.SidecarDecisionApprove, callback)
	})
	if err := flushCaseRecord(ctx, self.record); err != nil {
		t.Fatalf("publish the phone's answer: %v", err)
	}
	if err := self.desk.gate.Inbox().Poll(ctx); err != nil {
		t.Fatalf("read the phone's answer on the laptop: %v", err)
	}
	decided, err := self.desk.record.Approvals().Decision(ctx, id)
	if err != nil || decided == nil {
		t.Fatalf("the laptop holds no answer of the phone's: %v", err)
	}
}

// The time as the person's devices write it.
func due6Time(at time.Time) string { return at.Local().Format("3:04 pm") }
