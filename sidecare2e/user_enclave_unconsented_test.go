//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ENC-3: a device an Admin admitted in a member's name reaches neither the agents of the member's enclave nor a terminal
// there until the member consents to it (DESIGN 8.5, DESIGN-COMPUTE 7.10 and 12.5). Over the world of
// user_enclave_world_test.go, its person the Owner of a Team.
package sidecare2e

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// A tablet of Ben's that he admits as one of Dana's.
type userEncTablet struct {
	device  *sidecart3.T3Device
	enclave sidecar.Id
	relay   *userTeeRelay
	control *sidecar.HarnessRemoteControl
	// The key a changed client on the tablet registers for itself and calls with.
	signer ssh.Signer
}

// Registers a key by the tablet's own statement, which the tablet's ur would not send before the consent.
func (self *userEncTablet) registerKey(ctx context.Context, t testing.TB, team *WorldTeam, memberId sidecar.Id) uint64 {
	t.Helper()
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if self.signer, err = ssh.NewSignerFromKey(privateKey); err != nil {
		t.Fatal(err)
	}
	pin, err := team.FileStatement(ctx, self.device, bridge.SignedType_SIGNED_KEY_REGISTER, &protocol.KeyRegister{
		KeyId: sidecar.NewId().Bytes(), MemberId: memberId.Bytes(), Alg: bridge.KeyAlg_KEY_ALG_SSH_ED25519, PublicKey: publicKey,
		Purpose: bridge.KeyPurpose_KEY_PURPOSE_SSH, NotAfter: time.Now().Add(24 * time.Hour).UnixMilli(),
	})
	if err != nil {
		t.Fatalf("the tablet's changed client registers a key: %v", err)
	}
	return pin.GetVersion()
}

// Signs in to the enclave with that key, by a client that asks nothing of the tablet's own configuration. Answers
// whether the enclave showed its host key, so whether it was the enclave that judged the caller.
func (self *userEncTablet) signIn(ctx context.Context, t testing.TB, login string) (met bool, err error) {
	t.Helper()
	conn, err := self.relay.dial(ctx, sidecar.Id{}, self.enclave)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	client, channels, requests, err := ssh.NewClientConn(conn, "enclave", &ssh.ClientConfig{
		User: login, Auth: []ssh.AuthMethod{ssh.PublicKeys(self.signer)}, HostKeyCallback: func(string, net.Addr, ssh.PublicKey) error {
			met = true
			return nil
		},
	})
	if err != nil {
		return met, err
	}
	go ssh.DiscardRequests(requests)
	go func() {
		for channel := range channels {
			channel.Reject(ssh.Prohibited, "")
		}
	}()
	return met, client.Close()
}

// Asks the tablet's ur, as its person's screen does.
func (self *userEncTablet) ask(ctx context.Context, t testing.TB, operation, harness, view string, body any) (*sidecar.HarnessRemoteReply, error) {
	t.Helper()
	params := &sidecar.HarnessRemoteParams{
		Network: self.device.Sidecar().Identity().NetworkId.String(), Operation: operation, Harness: harness, View: view,
	}
	if body != nil {
		var err error
		if params.Body, err = json.Marshal(body); err != nil {
			t.Fatal(err)
		}
	}
	return self.control.Call(ctx, params)
}

// Opens a terminal in the enclave and answers what it wrote until its shell ended.
func (self *userEncTablet) shell(ctx context.Context, t testing.TB, name, typed string) string {
	t.Helper()
	shown, err := self.ask(ctx, t, "ssh_preview", "", "", map[string]any{"host": name, "user": "agent", "cols": 100, "rows": 40})
	if err != nil || shown.SshReview == nil {
		t.Fatalf("review a terminal in %s: %+v, %v", name, shown, err)
	}
	opened, err := self.ask(ctx, t, "ssh_open", "", "", &sidecar.HarnessRemoteKeyConfirmation{Reference: shown.SshReview.Reference, Confirmed: true})
	if err != nil {
		t.Fatalf("open a terminal in %s: %v", name, err)
	}
	if _, err := self.ask(ctx, t, "ssh_write", "", opened.View, map[string][]byte{"data": []byte(typed)}); err != nil {
		t.Fatalf("type in the terminal: %v", err)
	}
	output := strings.Builder{}
	awaitPassiveVaultT3(t, ctx, "the terminal's shell to end", func(step context.Context) (bool, error) {
		read, err := self.ask(step, t, "ssh_read", "", opened.View, nil)
		if err != nil || read.SshEvent == nil {
			return false, err
		}
		output.Write(read.SshEvent.Data)
		return read.SshEvent.Exit != nil, nil
	})
	return output.String()
}

// See INTEGRATION.md, ENC-3. Without a policy document the implicit rule stands, which lets a member's own devices into
// their enclaves.
func TestE2eUserEnc3Unconsented(t *testing.T) {
	qualification := newUserVariantRun(t, "ENC-3", "default")
	closing := newCaseClose(t, "ENC-3", nil)
	mate := &merge16Mate{adminOf: "enc3-unconsented"}
	settings := newUserEncSettings(mate.adminOf)
	settings.ConfigureWorld = closing.join
	settings.Timeout, settings.Person = 8*time.Minute, mate.open
	runUserEncWorld(t, settings, func(ctx context.Context, t testing.TB, world *userEncWorld) {
		const name, agentName = "saffron-bench", "builder"
		world.public.expectImportWindows(closing)
		team, dana := mate.team, world.network.MemberId()
		room, _ := world.create(ctx, t, name, false)
		world.expectRoomEnds(closing, room)
		world.requireHostKey(ctx, t, room)
		guest := room.room.guest.Sidecar()
		startAttachAgent(ctx, t, guest, room.model.ScriptedModel, sidecar.HarnessProfileEnclave, agentName)

		// Ben, an Admin, admits his own tablet as one of Dana's. Each of her devices warns her of it.
		if err := closing.Surprises().Expect("Dana's desk and phone warn of a device under her name that none of hers signed (DESIGN.md 5.6)",
			sidecartest.CaseSurpriseAlarm, "^"+string(sidecar.SidecarEventAdmissionAlarm)+`\b`, 2, 2); err != nil {
			t.Fatal(err)
		}
		enrolled, err := team.EnrollMemberDevices(ctx, mate.ben, 1, "ben-tablet")
		if err != nil {
			t.Fatal(err)
		}
		tablet := &userEncTablet{device: enrolled[0], enclave: room.at().SidecarId}
		if err := team.admitBy(ctx, mate.laptop, tablet.device, dana, 0); err != nil {
			t.Fatal(err)
		}
		if err := team.Follow(ctx, enrolled); err != nil {
			t.Fatal(err)
		}
		core := tablet.device.Sidecar()
		tabletId := core.Identity().SidecarId
		tablet.relay = world.reach(ctx, t, room, core)
		tablet.control = core.NewHarnessRemoteControl(ctx)
		defer tablet.control.Close()
		consents := func() bool {
			t.Helper()
			acl, err := guest.ConfigFollower().Client().State().Acl()
			if err != nil {
				t.Fatal(err)
			}
			return acl.Consented(tabletId)
		}

		// Its own ur says what it waits for, before it asks anything of the enclave.
		const list, manage, terminal = "the list of her agents", "her enclave's agents", "a terminal in her enclave"
		asked := map[string]func() error{
			list: func() error {
				_, err := core.RemoteHarnessSnapshot(ctx, name, true)
				return err
			},
			manage: func() error {
				_, err := tablet.ask(ctx, t, "manage", "enclave:"+name, "", struct{}{})
				return err
			},
			"her desk's agents": func() error {
				_, err := tablet.ask(ctx, t, "manage", "device:"+world.desk.core.Identity().SidecarId.String(), "", struct{}{})
				return err
			},
			terminal: func() error {
				_, err := tablet.ask(ctx, t, "ssh_preview", "", "", map[string]any{"host": name, "user": "agent", "cols": 100, "rows": 40})
				return err
			},
		}
		for what, call := range asked {
			err := call()
			if err == nil || !strings.Contains(err.Error(), sidecar.ErrDeviceUnconsented.Error()) {
				t.Errorf("the tablet asks for %s and is told %v", what, err)
				continue
			}
			closing.Screens().Showed("ben's tablet", what, err.Error())
			closing.Screens().SaysError("ben's tablet", what, "has not confirmed it as theirs", "approve it under Approvals")
		}
		if count := tablet.relay.count(); count != 0 {
			t.Errorf("the tablet called the enclave %d times before Dana consented", count)
		}

		// A changed client asks the enclave itself, which refuses it at the sign-in.
		version := tablet.registerKey(ctx, t, team, dana)
		if _, err := guest.ConfigFollower().Client().WaitFor(ctx, version); err != nil {
			t.Fatal(err)
		}
		if consents() {
			t.Fatal("the enclave reads the tablet as consented to")
		}
		for _, login := range []string{"agent", "root"} {
			if met, err := tablet.signIn(ctx, t, login); !met || err == nil || !strings.Contains(err.Error(), "unable to authenticate") {
				t.Errorf("the tablet signs in to Dana's enclave as %s: %v, met it %t", login, err, met)
			}
		}

		// Dana reads the warning on her phone and says that the tablet is hers.
		newCasePerson(closing, "dana", nil).approve(ctx, t, "dana's phone", world.phone.app, &casePersonCard{
			Kind: sdk.SidecarApprovalKindAdmissionAlarm, Reads: []string{tabletId.String()},
		})
		awaitPassiveVaultT3(t, ctx, "Dana's consent at the enclave", func(context.Context) (bool, error) { return consents(), nil })
		if _, err := core.ConfigFollower().Client().WaitFor(ctx, guest.ConfigFollower().Client().Pin().GetVersion()); err != nil {
			t.Fatal(err)
		}
		if met, err := tablet.signIn(ctx, t, "agent"); !met || err != nil {
			t.Errorf("the tablet Dana consented to signs in to her enclave: %v, met it %t", err, met)
		}

		// The same tablet now does what it was refused, by its own key.
		par15RegisterSsh(t, ctx, core)
		listed, err := core.RemoteHarnessSnapshot(ctx, name, true)
		shows := func(agents []sidecar.HarnessManageAgent) bool {
			return slices.ContainsFunc(agents, func(agent sidecar.HarnessManageAgent) bool { return agent.Name == agentName })
		}
		if err != nil || !slices.ContainsFunc(listed.Harnesses, func(row *sidecar.RemoteHarnessListEntry) bool { return row.Live && shows(row.Agents) }) {
			t.Errorf("the tablet lists Dana's enclave as %+v, %v, relayed %s", listed, err, tablet.relay.told())
		}
		managed, err := tablet.ask(ctx, t, "manage", "enclave:"+name, "", struct{}{})
		if err != nil || !shows(managed.Agents) {
			t.Fatalf("the tablet manages Dana's enclave: %+v, %v, relayed %s", managed, err, tablet.relay.told())
		}
		output := tablet.shell(ctx, t, name, "echo orchid-$((40+2))\nexit\n")
		if !strings.Contains(output, "orchid-42") {
			t.Errorf("the tablet's terminal in Dana's enclave wrote %q", output)
		}
		userEncShowed(closing, "tablet", "ur ssh", fmt.Sprintf("%s: %s", name, output), map[string]string{"enclave's name": name})
		world.finishClose(ctx, t, closing, room)
		qualification.Complete()
	})
}
