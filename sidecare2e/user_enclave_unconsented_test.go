//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ENC-3: a device an Admin admitted in a member's name reaches neither the agents of the member's enclave and of her desk
// nor a terminal in the enclave until the member consents to it (DESIGN 8.5, DESIGN-COMPUTE 7.10 and 12.5). Over the
// world of user_enclave_world_test.go, its person the Owner of a Team.
package sidecare2e

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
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
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// A tablet of Ben's that he admits as one of Dana's.
type userEncTablet struct {
	device  *sidecart3.T3Device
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
	// signed at the pin of the app's own copy of the Team: the world holds no follower of this device
	signed, err := team.SignStatementAt(self.device, self.device.Sidecar().ConfigFollower().Client().Pin(),
		bridge.SignedType_SIGNED_KEY_REGISTER, &protocol.KeyRegister{
			KeyId: sidecar.NewId().Bytes(), MemberId: memberId.Bytes(), Alg: bridge.KeyAlg_KEY_ALG_SSH_ED25519, PublicKey: publicKey,
			Purpose: bridge.KeyPurpose_KEY_PURPOSE_SSH, NotAfter: time.Now().Add(24 * time.Hour).UnixMilli(),
		})
	if err != nil {
		t.Fatalf("the tablet's changed client signs a key: %v", err)
	}
	pin, err := team.PostStatement(ctx, self.device, signed)
	if err != nil {
		t.Fatalf("the tablet's changed client registers a key: %v", err)
	}
	if err := team.Sync(ctx, pin.GetVersion()); err != nil {
		t.Fatal(err)
	}
	return pin.GetVersion()
}

// Signs in to a machine of Dana's with that key, by a client that asks nothing of the tablet's own configuration.
// Answers whether the machine showed its host key, so whether it was the one that judged the caller.
func (self *userEncTablet) signIn(ctx context.Context, dial sidecar.SshDeviceDial, targetId sidecar.Id, login string) (met bool, err error) {
	conn, err := dial(ctx, self.device.Sidecar().Identity().NetworkId, targetId)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	client, channels, requests, err := ssh.NewClientConn(conn, targetId.String(), &ssh.ClientConfig{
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
func (self *userEncTablet) ask(ctx context.Context, t testing.TB, operation, harness string, body any) (*sidecar.HarnessRemoteReply, error) {
	t.Helper()
	params := &sidecar.HarnessRemoteParams{
		Network: self.device.Sidecar().Identity().NetworkId.String(), Operation: operation, Harness: harness,
	}
	if body != nil {
		var err error
		if params.Body, err = json.Marshal(body); err != nil {
			t.Fatal(err)
		}
	}
	return self.control.Call(ctx, params)
}

// See INTEGRATION.md, ENC-3. The Team's policy lets a member's own devices into their enclave, and the rule every
// network has lets them attach to each other.
func TestE2eUserEnc3Unconsented(t *testing.T) {
	qualification := newUserVariantRun(t, "ENC-3", "default")
	closing := newCaseClose(t, "ENC-3", nil)
	mate := &merge16Mate{adminOf: "enc3-unconsented"}
	settings := newUserEncSettings(mate.adminOf)
	settings.ConfigureWorld = closing.join
	settings.Timeout, settings.Person, settings.Measured = 8*time.Minute, mate.open, newUserTeeEnclaves(t)
	runUserEncWorld(t, settings, func(ctx context.Context, t testing.TB, world *userEncWorld) {
		const name, agentName = "saffron-bench", "builder"
		world.public.expectImportWindows(closing)
		team, dana := mate.team, world.network.MemberId()
		client := world.registerAgents(ctx, t)
		room, _ := world.create(ctx, t, name, false, "--egress=auto")
		world.expectRoomEnds(closing, room)
		world.openEdge(ctx, t, room)
		world.measure(ctx, t, room)
		world.requireHostKey(ctx, t, room)
		guest := room.room.guest.Sidecar()
		startAttachAgent(ctx, t, guest, room.model.ScriptedModel, sidecar.HarnessProfileEnclave, agentName)
		world.awaitEnclaveAgent(ctx, t, client, room, agentName)

		// her desk serves her own devices beside it
		par15RegisterSsh(t, ctx, world.desk.core)
		desk := newUserBot5Link(ctx, t, world.desk.core)

		// Ben, an Admin, admits his own tablet as one of Dana's. Each of her devices warns her of it.
		if err := closing.Surprises().Expect("Dana's desk and phone warn of a device under her name that none of hers signed (DESIGN.md 5.6)",
			sidecartest.CaseSurpriseAlarm, "^"+string(sidecar.SidecarEventAdmissionAlarm)+`\b`, 2, 2); err != nil {
			t.Fatal(err)
		}
		enrolled, err := team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Root: mate.ben.Root, MemberId: mate.ben.MemberId, Count: 1,
			Name: "ben-tablet", Settings: mate.computer})
		if err != nil {
			t.Fatal(err)
		}
		tablet := &userEncTablet{device: enrolled[0]}
		if err := team.admitBy(ctx, mate.laptop, tablet.device, dana, 0); err != nil {
			t.Fatal(err)
		}
		core := tablet.device.Sidecar()
		tabletId := core.Identity().SidecarId
		tablet.relay = world.reach(ctx, t, room, core)
		// the person's screen is an app's, and an app follows the Team's log by opening its copy of the Team, which it
		// does before it shows anything of theirs
		anchor, err := team.WorldNetwork.Owner().Sidecar().Anchor()
		if err != nil {
			t.Fatal(err)
		}
		if err := core.TrustFirstUse(anchor.GenesisSha256); err != nil {
			t.Fatal(err)
		}
		replica, err := core.OpenMemberReplica(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer replica.Close()
		log := team.WorldNetwork.Owner().Follower().Client()
		if err := log.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		// the copy's follower has a client only once it stands
		standing, err := core.ConfigFollower().WaitStanding(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := standing.WaitFor(ctx, log.Pin().GetVersion()); err != nil {
			t.Fatal(err)
		}
		tablet.control = core.NewHarnessRemoteControl(ctx)
		defer tablet.control.Close()
		consented := func(at *sidecar.Sidecar) bool {
			t.Helper()
			acl, err := at.ConfigFollower().Client().State().Acl()
			if err != nil {
				t.Fatal(err)
			}
			return acl.Consented(tabletId)
		}
		machines := map[string]struct {
			core *sidecar.Sidecar
			dial sidecar.SshDeviceDial
		}{"enclave": {core: guest, dial: tablet.relay.dial}, "desk": {core: world.desk.core, dial: desk.dial(tabletId)}}

		// Its own ur says what it waits for, before it asks anything of the enclave.
		const list, manage, terminal = "the list of her agents", "her enclave's agents", "a terminal in her enclave"
		asked := map[string]func() error{
			list: func() error {
				_, err := core.RemoteHarnessSnapshot(ctx, name, true)
				return err
			},
			manage: func() error {
				_, err := tablet.ask(ctx, t, "manage", "enclave:"+name, struct{}{})
				return err
			},
			"her desk's agents": func() error {
				_, err := tablet.ask(ctx, t, "manage", "device:"+world.desk.core.Identity().SidecarId.String(), struct{}{})
				return err
			},
			terminal: func() error {
				_, err := tablet.ask(ctx, t, "ssh_preview", "", map[string]any{"host": name, "user": "agent", "cols": 100, "rows": 40})
				return err
			},
			// what an agent's read over MCP is judged by, and refused with these words
			"her model settings": func() error {
				_, err := core.ModelsKey(ctx)
				return err
			},
		}
		if !core.DeviceUnconsented() {
			t.Error("the tablet's status names no approval it waits for")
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

		// A changed client asks her machines themselves, which refuse it at the sign-in.
		version := tablet.registerKey(ctx, t, team, dana)
		for name, machine := range machines {
			if _, err := machine.core.ConfigFollower().Client().WaitFor(ctx, version); err != nil {
				t.Fatal(err)
			}
			if consented(machine.core) {
				t.Fatalf("Dana's %s reads the tablet as consented to", name)
			}
			for _, login := range []string{"agent", "root"} {
				met, err := tablet.signIn(ctx, machine.dial, machine.core.Identity().SidecarId, login)
				if !met || err == nil || !strings.Contains(err.Error(), "unable to authenticate") {
					t.Errorf("the tablet signs in to Dana's %s as %s: %v, met it %t", name, login, err, met)
				}
			}
		}

		userEncRestartVaults(t, world.World, qualification)
		// Dana holds the warning on her phone against the number the tablet shows, and says that the tablet is hers.
		number, err := core.SafetyNumber()
		if err != nil || number == "" {
			t.Fatalf("the tablet's safety number: %q, %v", number, err)
		}
		newCasePerson(closing, "dana", nil).approve(ctx, t, "dana's phone", world.phone.app, &casePersonCard{
			Kind: sdk.SidecarApprovalKindAdmissionAlarm, Reads: []string{tabletId.String(), number},
		})
		closing.Screens().Says("dana's phone", "approval", number)
		for name, machine := range machines {
			awaitPassiveVaultT3(t, ctx, "Dana's consent at her "+name, func(context.Context) (bool, error) { return consented(machine.core), nil })
			if met, err := tablet.signIn(ctx, machine.dial, machine.core.Identity().SidecarId, "agent"); !met || err != nil {
				t.Errorf("the tablet Dana consented to signs in to her %s: %v, met it %t", name, err, met)
			}
		}
		awaitPassiveVaultT3(t, ctx, "Dana's consent at the tablet", func(context.Context) (bool, error) { return consented(core), nil })
		if core.DeviceUnconsented() {
			t.Error("the tablet's status still names the approval Dana gave")
		}
		if err := s5Wait(ctx, func() error {
			_, err := core.ModelsKey(ctx)
			return err
		}); err != nil {
			t.Errorf("the tablet reads Dana's model settings once she consented: %v", err)
		}

		// The same tablet, its ur open and its own key registered, now does what it was refused.
		tower := openUserToolDesk(ctx, t, world.World, tablet.device, world.desk.cli.executable)
		openUserEncCommands(t, tower)
		par15RegisterSsh(t, ctx, core)
		world.public.awaitPolicy(ctx, core)
		settings.Measured.reachVendors(t, core)
		// it does no remote work of its own, so it holds no compute policy until it attaches to an enclave
		policy, err := world.compute.fakePolicy.NewDevice(&computetest.FakePolicyDeviceArgs{Sources: []sidecar.ComputePolicySource{world.compute.tickets}})
		if err != nil {
			t.Fatal(err)
		}
		if err := sidecar.InstallComputePolicyForTest(core, policy.Store, policy.Gate); err != nil {
			t.Fatal(err)
		}
		if held, err := policy.Gate.PolicyCurrent(); !errors.Is(err, sidecar.ErrComputePolicyNotCurrent) {
			t.Errorf("the tablet holds a compute policy before its first attach: %+v, %v", held, err)
		}
		if listed := tower.mustRun(ctx, "harness", "ls", "--enclave="+name, "--live"); !strings.Contains(listed, agentName) {
			t.Errorf("the tablet lists Dana's enclave as\n%s\nrelayed %s", listed, tablet.relay.told())
		}
		managed, err := tablet.ask(ctx, t, "manage", "enclave:"+name, struct{}{})
		if err != nil || !slices.ContainsFunc(managed.Agents, func(agent sidecar.HarnessManageAgent) bool { return agent.Name == agentName }) {
			t.Errorf("the tablet manages Dana's enclave: %+v, %v, relayed %s", managed, err, tablet.relay.told())
			file := world.file(ctx, t, name)
			settings.Measured.verify(ctx, t, "the tablet", core, room, file.Incarnation(room.at().Incarnation).Bootstrap)
		}
		command := tower.cli.converse(ctx, []userFlAnswer{userScope4Connect()}, "ssh", name, "echo orchid-$((40+2))")
		if command.err != nil || !strings.Contains(command.output, "orchid-42") {
			t.Errorf("the tablet's command in Dana's enclave: %v\n%s", command.err, command.output)
		}
		userEncShowed(closing, "tablet", "ur ssh", command.output, map[string]string{"enclave's name": name})
		world.finishClose(ctx, t, closing, room)
		qualification.Complete()
	})
}
