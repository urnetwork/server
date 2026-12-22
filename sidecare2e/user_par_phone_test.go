//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The phone beside PAR's desk: the person's own second device, the app in process, which shows the laptop's runs and
// answers their questions over device SSH. Both devices register their keys from their apps, the laptop serves its own
// endpoint, and the phone opens it from its own list of the person's devices. Only the overlay's TCP flow between the
// two is a pipe here; NET's cases carry one over the overlay.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"slices"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// See the file header.
type userParPhone struct {
	*userSdkPhone
	ctx    context.Context
	desk   *userParDesk
	view   *sdk.SidecarHarness
	laptop string
}

// Enrolls the phone, admits it from the laptop, and opens the laptop's Harness on it.
func (self *userParDesk) openPhone(ctx context.Context, t testing.TB) *userParPhone {
	t.Helper()
	phone := &userParPhone{ctx: ctx, desk: self, laptop: "device:" + self.laptop.core.Identity().SidecarId.String()}
	phone.userSdkPhone = openUserSdkPhone(ctx, t, self.space, self.network.NetworkId, self.network.OwnerUserId, sdk.SidecarComponentEvs)
	userFindAdmitPhone(ctx, t, self.laptop.device, phone.app)
	view, err := phone.app.NewHarness(`{}`)
	if err != nil {
		t.Fatalf("open the Harness on the phone: %v", err)
	}
	phone.view = view
	cores := []*sidecar.Sidecar{self.laptop.core, phone.app.Core()}
	for index, app := range []*sdk.SidecarHarness{self.laptop.view, phone.view} {
		registerUserParKey(ctx, t, app, cores[index], cores)
	}
	phoneId, networkId := cores[1].Identity().SidecarId, cores[0].Identity().NetworkId
	endpoint, err := self.laptop.core.NewSshDeviceEndpoint(func(ctx context.Context, _ net.Conn) (sidecar.Id, sidecar.AclSubject, error) {
		return networkId, sidecar.AclSidecarSubject(phoneId), ctx.Err()
	})
	if err != nil {
		t.Fatalf("serve the laptop's Harness to the phone: %v", err)
	}
	phone.app.Core().UseDeviceSshDialForTest(t, func(_ context.Context, _, deviceId sidecar.Id) (net.Conn, error) {
		if "device:"+deviceId.String() != phone.laptop {
			return nil, sidecar.ErrRemoteHarnessUnavailable
		}
		caller, host := net.Pipe()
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

// Opens the laptop from the phone's list once that shows it live, and so every run the laptop has open.
func (self *userParPhone) follow(t testing.TB) {
	t.Helper()
	awaitPassiveVaultT3(t, self.ctx, "the laptop's Harness in the phone's list", func(context.Context) (bool, error) {
		encoded, err := self.view.Harnesses(`{"live":true}`)
		if errors.Is(err, sidecar.ErrMemberTeamScopeRefused) {
			// the phone drops a list it read while it follows the network's configuration, and shows the next one
			return false, nil
		}
		if err != nil {
			return false, err
		}
		list := &sidecar.RemoteHarnessList{}
		if err := json.Unmarshal([]byte(encoded), list); err != nil {
			return false, err
		}
		return slices.ContainsFunc(list.Harnesses, func(row *sidecar.RemoteHarnessListEntry) bool { return row.Id == self.laptop && row.Live }), nil
	})
	if err := self.view.Manage(self.laptop); err != nil {
		t.Fatalf("open the laptop's Harness from the phone: %v", err)
	}
}

// Closes the phone's view of the laptop, so its person no longer attends the runs from it.
func (self *userParPhone) leave() {
	self.view.Unmanage(self.laptop)
}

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
