//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The devices of one person of the programs cases, on a network of their own: a desktop with their mail, their app, their
// terminal and the Harness their programs run on, and a phone, which alone approves. Every part is the product's own but
// the scripted models.
package sidecare2e

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// What a person's devices open with.
type programPersonArgs struct {
	World  *World
	Space  *sdk.NetworkSpace
	Engine *computetest.ScriptedModel
	// The network's name, and the one of the desktop's daemon, whose socket is in Directory.
	Name      string
	Instance  string
	Directory string
	// What the network's paid balance holds. Nil takes the world's own.
	Balance *WorldTlsSettings
	// The rest of the desktop's settings, before it opens.
	Device func(*sidecar.SidecarSettings)
	// The one message the network receives from the internet, through a device of its own, at an address beside the
	// person's other two. Nil receives none.
	Inbound *worldSmokeMailSettings
}

// The open devices. The mailbox is the person's own, at the address their programs mail to.
type programPerson struct {
	*programWorld
	network *WorldNetwork
	engine  *computetest.ScriptedModel
	// the address the message from the internet came to
	inbound string
}

// Opens a person's devices, and answers what closes them.
func openProgramPerson(ctx context.Context, t testing.TB, args *programPersonArgs) (*programPerson, func()) {
	t.Helper()
	closers := []func(){}
	closeAll := func() {
		for _, closer := range slices.Backward(closers) {
			closer()
		}
	}
	opened := false
	defer func() {
		if !opened {
			closeAll()
		}
	}()
	world, settings := args.World, defaultWorldSmokeMailSettings()
	deviceCount := 1
	if args.Inbound != nil {
		// one more, which receives the network's mail
		deviceCount = 2
	}
	network, err := world.AddNetwork(ctx, args.Name, deviceCount, func(_ string, settings *sidecar.SidecarSettings) {
		settings.Attest.FetchBaseUrls = nil
		if args.Device != nil {
			args.Device(settings)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	owner := network.Owner()
	core := owner.Sidecar()
	if err := worldAgeNetwork(ctx, network.NetworkId, settings.SenderNetworkAge); err != nil {
		t.Fatal(err)
	}
	if err := world.VerifyNetwork(ctx, network, false, args.Balance); err != nil {
		t.Fatal(err)
	}
	if _, err := world.SaveAclPolicy(ctx, network, owner, strings.TrimSuffix(worldAclPolicy(settings.AclGrants...), "}")+`, "evidenceDefault":["device"]}`); err != nil {
		t.Fatal(err)
	}
	person := &programPerson{network: network, engine: args.Engine}
	var mail *sidecar.MailClient
	if args.Inbound != nil {
		received := defaultWorldSmokeSettings()
		received.Mail = args.Inbound
		mailbox := worldSmokeMailInbound(t, world, received, network)
		mail, person.inbound = mailbox.Mail, mailbox.Address
	}
	aliasGate, err := world.InstallDeviceGate(ctx, owner, sidecar.SidecarActionAliasCreate)
	if err != nil {
		t.Fatal(err)
	}
	if mail == nil {
		if mail, err = world.StartMail(ctx, owner, false, settings.Mail); err != nil {
			t.Fatal(err)
		}
		if _, err := world.EnableMail(ctx, owner, mail, settings.Mail); err != nil {
			t.Fatal(err)
		}
	}
	addresses := []string{}
	for _, name := range []string{"desk", "company"} {
		row, err := mail.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: name})
		if err != nil || !row.Known || row.Address == "" {
			t.Fatalf("create the %s alias: %v", name, err)
		}
		addresses = append(addresses, row.Address)
	}
	// from here on every request waits on the desktop's own gate
	gate, stock := aliasGate.next.(*sidecar.ApprovalGate)
	if !stock || gate == nil {
		t.Fatal("the desktop lost its own gate")
	}
	closers = append(closers, core.InstallGate(gate))
	repo, ok := worldMemberMailboxId(owner)
	if !ok {
		t.Fatal("the person has no mailbox")
	}
	phone := openUserSdkPhone(ctx, t, args.Space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs, sdk.SidecarComponentMail)
	closers = append(closers, func() { phone.close(t) })
	userFindAdmitPhone(ctx, t, owner, phone.app)
	vault, err := createWorldMemberVault(ctx, network)
	if err != nil {
		t.Fatal(err)
	}
	awaitWorldRepoKeys(t, ctx, world, network, vault, repo)
	userProgramWrite(ctx, t, core.EvsClient().Repo(vault), userBot5VaultPath, []byte(userBot5VaultNote))
	desk := &userReviewDesk{
		userReviewMailbox: &userReviewMailbox{world: world, directory: args.Directory, app: phone.app, model: args.Engine, sender: addresses[0], vault: vault, gate: gate,
			mailbox: &worldSmokeMailbox{Network: network, Reader: owner, Address: addresses[1], Mail: mail, MailboxId: repo}},
		writer: userProgramWriter(ctx, t, owner), answers: userBot5ApprovalReplica(ctx, t, phone.app, owner, vault), harness: userProgramHarness(t, core, args.Engine),
	}
	desk.terminal = newUserReviewTerminal(t, ctx, args.Directory, args.Instance, core)
	desk.terminal.confirm(t, ctx, "Turn off independent review for unattended runs?", "y", "harness", "reviewer", "none", "--default")
	person.programWorld = &programWorld{userReviewDesk: desk, core: core, events: make(chan *sidecar.HarnessEvent, 1024)}
	closers = append(closers, desk.harness.Subscribe(func(event *sidecar.HarnessEvent) {
		switch event.Type {
		case sidecar.HarnessEventToolExecutionEnd, sidecar.HarnessEventCallParked, sidecar.HarnessEventCallResumed, sidecar.HarnessEventAgentSettled:
			select {
			case person.events <- event:
			case <-ctx.Done():
			}
		}
	}))
	opened = true
	return person, closeAll
}

// The page of program as the person's app shows it.
func (self *programPerson) page(t testing.TB, program sidecar.Id) *sidecar.ProgramPage {
	t.Helper()
	raw, err := self.terminal.app.Programs().Show(program.String())
	return userReviewJson[sidecar.ProgramPage](t, raw, err)
}
