//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The phone beside PAR's desk: the person's own second device, the app in process, which shows the laptop's runs and
// answers their questions over device SSH. Both devices register their keys from their apps, the laptop serves its own
// endpoint, and the phone opens it from its own list of the person's devices. Only the overlay's TCP flow between the
// two is a pipe here; NET's cases carry one over the overlay.
package sidecare2e

import (
	"context"
	"encoding/json"
	"net"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// See the file header.
type userParPhone struct {
	*userSdkPhone
	ctx  context.Context
	desk *userParDesk
	view *sdk.SidecarHarness
	// the person's other device, whose runs the phone shows, and its name on the phone
	host   *userParMachine
	laptop string
}

// Enrolls the phone, admits it from the laptop, and opens the laptop's Harness on it.
func (self *userParDesk) openPhone(ctx context.Context, t testing.TB) *userParPhone {
	t.Helper()
	return self.openPhoneTo(ctx, t, self.laptop)
}

// Enrolls the phone, admits it from the laptop, and opens host's Harness on it, the laptop's or the enclave's.
func (self *userParDesk) openPhoneTo(ctx context.Context, t testing.TB, host *userParMachine) *userParPhone {
	t.Helper()
	phone := &userParPhone{ctx: ctx, desk: self, host: host, laptop: "device:" + host.core.Identity().SidecarId.String()}
	phone.userSdkPhone = openUserSdkPhone(ctx, t, self.space, self.network.NetworkId, self.network.OwnerUserId, sdk.SidecarComponentEvs)
	hearCaseApp(t, phone.app)
	userFindAdmitPhone(ctx, t, self.laptop.device, phone.app)
	view, err := phone.app.NewHarness(`{}`)
	if err != nil {
		t.Fatalf("open the Harness on the phone: %v", err)
	}
	phone.view = view
	cores := []*sidecar.Sidecar{host.core, phone.app.Core()}
	for index, app := range []*sdk.SidecarHarness{host.view, phone.view} {
		registerUserParKey(ctx, t, app, cores[index], cores)
	}
	phoneId, networkId := cores[1].Identity().SidecarId, cores[0].Identity().NetworkId
	endpoint, err := host.core.NewSshDeviceEndpoint(func(ctx context.Context, _ net.Conn) (sidecar.Id, sidecar.AclSubject, error) {
		return networkId, sidecar.AclSidecarSubject(phoneId), ctx.Err()
	})
	if err != nil {
		t.Fatalf("serve the laptop's Harness to the phone: %v", err)
	}
	phone.app.Core().UseDeviceSshDialForTest(t, func(dialCtx context.Context, _, deviceId sidecar.Id) (net.Conn, error) {
		if "device:"+deviceId.String() != phone.laptop {
			return nil, sidecar.ErrRemoteHarnessUnavailable
		}
		// both ends of an SSH handshake write first, which a net.Pipe never finishes
		caller, host, err := userBot5Stream(dialCtx)
		if err != nil {
			return nil, err
		}
		go endpoint.Serve(ctx, host)
		return caller, nil
	})
	phone.follow(t)
	if err := phone.view.Watch(phone.laptop, `{"level":"all"}`); err != nil {
		t.Fatalf("watch the laptop from the phone: %v", err)
	}
	return phone
}

// Registers a device's SSH key as its person does, from the app's review of it, and waits until each of cores knows it.
func registerUserParKey(ctx context.Context, t testing.TB, app *sdk.SidecarHarness, core *sidecar.Sidecar, cores []*sidecar.Sidecar) {
	t.Helper()
	encoded, err := app.PreviewRemoteKey()
	if err != nil {
		t.Fatalf("review the device's key: %v", err)
	}
	review := &sidecar.HarnessRemoteKeyPreview{}
	deviceId := core.Identity().SidecarId
	if err := json.Unmarshal([]byte(encoded), review); err != nil || review.Device != deviceId.String() || review.Purpose != "ssh" {
		t.Fatalf("the app reviews %s: %v", encoded, err)
	}
	if err := app.RegisterRemoteKey(review.Reference, true); err != nil {
		t.Fatalf("register the device's key: %v", err)
	}
	keys, err := core.SshDeviceKeys()
	if err != nil {
		t.Fatal(err)
	}
	signer, err := keys.Signer()
	if err != nil {
		t.Fatal(err)
	}
	for _, reader := range cores {
		awaitPassiveVaultT3(t, ctx, "each device to know the registered key", func(ctx context.Context) (bool, error) {
			client := reader.ConfigFollower().Client()
			if err := client.CatchUp(ctx); err != nil {
				return false, err
			}
			owner, live := sidecar.NewSshKeyRegistry(client).Sidecar(signer.PublicKey())
			return live && owner == deviceId, nil
		})
	}
}

// Opens the laptop on the phone, and so shows every run the laptop has open, those opened since included. The phone first
// reads the configuration the laptop stands at, since it opens nothing on one that moves meanwhile.
func (self *userParPhone) follow(t testing.TB) {
	t.Helper()
	version := self.host.core.ConfigFollower().Client().Pin().GetVersion()
	if _, err := self.app.Core().ConfigFollower().Client().WaitFor(self.ctx, version); err != nil {
		t.Fatalf("read the network's configuration on the phone: %v", err)
	}
	if err := self.view.Manage(self.laptop); err != nil {
		t.Fatalf("open the laptop's Harness from the phone: %v", err)
	}
}

// Closes the phone's view of the laptop, so its person no longer attends the runs from it.
func (self *userParPhone) leave() {
	self.view.Unmanage(self.laptop)
}

// Leaves what the phone follows, then closes it.
func (self *userParPhone) close(t testing.TB) {
	t.Helper()
	self.leave()
	self.userSdkPhone.close(t)
}

// The questions the phone shows for agent's run, oldest first: what its Needs you counts for the run.
func (self *userParPhone) questions(t testing.TB, agent *userParAgent) []*sidecar.HarnessQuestionRequest {
	t.Helper()
	encoded, err := self.view.PendingQuestions(agent.id, agent.Run().Id().String())
	if err != nil {
		t.Fatalf("read the questions on the phone: %v", err)
	}
	questions := []*sidecar.HarnessQuestionRequest{}
	if err := json.Unmarshal([]byte(encoded), &questions); err != nil {
		t.Fatal(err)
	}
	return questions
}

// Picks one of a question's choices on the phone.
func (self *userParPhone) answer(agent *userParAgent, request *sidecar.HarnessQuestionRequest, choice int) error {
	return answerUserParQuestion(self.view, agent, request, choice)
}

// Picks one of a question's choices in an app that shows it.
func answerUserParQuestion(app *sdk.SidecarHarness, agent *userParAgent, request *sidecar.HarnessQuestionRequest, choice int) error {
	encoded, err := json.Marshal(&sidecar.HarnessQuestionResponse{Id: request.Id, Answers: []sidecar.HarnessQuestionAnswer{{Question: 0, Choices: []int{choice}}}})
	if err != nil {
		return err
	}
	return app.RespondQuestion(agent.id, agent.Run().Id().String(), string(encoded))
}
