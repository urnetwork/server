//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// BW-7's enclave: the network's own mail indexer in an enclave, over ENC-4's studio (user_enclave_indexer_test.go). The
// Team of TestE2eUserBw7 has plain indexers, and a designation names an enclave where it names each of those by its
// device, so only a running enclave shows that a block set finds its incarnation. ENC-4's file says which seams of an
// enclave its world fills.

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Cleo blocks a sender from her phone, her one device that is on. The enclave that takes the studio's mail holds the
// block within seconds and refuses the sender, and once it runs again as another incarnation her phone has shared the
// set with that one, under a new key.
func TestE2eUserBw7Enclave(t *testing.T) {
	if bw6OnStore() {
		t.Skip("a Community network's enclave holds its store, and is its one receiver by that and not by a designation")
	}
	const name, blocked, welcome = "studio-mail", "ada", "noor"
	qualification := readUserToolQualification(t, "BW-7", userVariantHosted)
	settings := newUserEncSettings("studio")
	closing, reporter := newUserImportPartClose(t, "BW-7", settings)
	closing.leaveOut(userEncLetterMoney, sidecartest.CaseCheckMoney)
	settings.Timeout, settings.Shape = 9*time.Minute, "cpu-1"
	settings.ConfigureWorld = func(world *WorldSettings) {
		closing.join(world)
		world.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockMxedge, WorldBlockDns, WorldBlockDnsedge}
		world.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		bwZones(bw7Domain)(world)
	}
	settings.Guest = func(guest *sidecar.SidecarSettings) { guest.Enclave.IndexerTeamReceptionDelay = userEnc4ReceptionDelay }
	var studio *userEnc4Studio
	settings.Person = func(ctx context.Context, t testing.TB, world *computeLedgerWorld, configure func(string, *sidecar.SidecarSettings)) (*WorldNetwork, string) {
		opened, network, root := openUserEnc4Studio(ctx, t, world.World, configure)
		studio = opened
		world.awaitApiProjection(ctx, opened.ana)
		return network, root
	}
	settings.StartIndexer = func(ctx context.Context, room *enclaveRoom, joined *sidecar.EnclaveGuestJoined, address netip.Addr) (*sidecar.EnclaveDaemonIndexer, error) {
		running := room.guest.Sidecar()
		mail, err := studio.world.deviceMailSettings(room.guest.Name, true, studio.settings)
		if err != nil {
			return nil, err
		}
		if _, err := running.MailWith(mail); err != nil {
			return nil, err
		}
		return running.StartEnclaveIndexer(ctx, joined, address)
	}
	runUserEncWorld(t, settings, func(ctx context.Context, t testing.TB, world *userEncWorld) {
		desk, rooms, cleo := world.desk, world.enclaves.rooms, studio.cleo
		world.public.expectImportWindows(closing)
		studio.openMail(ctx, t, nil)
		home := openBw7StudioHome(ctx, t, world, studio)
		phone, mailboxId := home.Handset, cleo.alias.MailboxRepoId

		made := []*userImportRoom{}
		running := func(incarnation uint64) (sidecar.EnclaveLifecycleTarget, *enclaveRoom) {
			t.Helper()
			target := world.sponsor.requireRunningAs(ctx, world.file(ctx, t, name).EnclaveId, incarnation, true)
			room := rooms.of(target.SidecarId)
			if room == nil {
				t.Fatalf("incarnation %d of the indexer has no room\n%s", incarnation, rooms.describe())
			}
			own := world.madeRoom(room, target)
			made = append(made, own)
			world.expectRoomEnds(closing, own)
			studio.admitReceiver(ctx, t, target.SidecarId)
			return target, room
		}
		// One message of a sender's to Cleo, at the enclave's guest alone.
		send := func(guest *sidecar.Sidecar, sender string, subject string) *bw5Answer {
			t.Helper()
			key, err := guest.TlsDeviceKey()
			if err != nil {
				t.Fatal(err)
			}
			_, domain, _ := strings.Cut(cleo.alias.Address, "@")
			spki := key.SpkiSha256()
			dns, err := studio.world.AwaitMailDns(ctx, domain, [][]byte{spki[:]}, nil)
			if err != nil {
				t.Fatalf("the studio's MX for %q: %v", subject, err)
			}
			return sendBw5Mail(ctx, t, studio.world, dns, home.settings.Sender,
				newBw5Delivery(home.Domains.Get(t, bw7Domain), sender, "", cleo.alias.Address, subject, "What "+sender+" has to say."))
		}
		// Waits until the guest holds the set the phone wrote for its incarnation. The members' laptops, which may take the
		// studio's mail as well, are receivers beside it, and an incarnation that ended is none.
		loaded := func(what string, target sidecar.EnclaveLifecycleTarget, guest *sidecar.Sidecar, card string, ended ...sidecar.Id) *sidecar.MailBlockSetForTest {
			t.Helper()
			var publication *sidecar.MailBlockPublicationForTest
			home.await(ctx, t, "a block set for "+what, func() error {
				var err error
				if publication, err = phone.Mail(ctx, t).BlockPublicationForTest(ctx); err != nil {
					return err
				}
				if publication == nil || !slices.Contains(publication.Receivers, target.SidecarId) ||
					slices.ContainsFunc(ended, func(id sidecar.Id) bool { return slices.Contains(publication.Receivers, id) }) {
					return fmt.Errorf("it is %+v, not for %s", publication, target.SidecarId)
				}
				return nil
			})
			mail, err := guest.Mail()
			if err != nil {
				t.Fatal(err)
			}
			set, took := awaitBw5Set(ctx, t, what, mail, mailboxId, publication.Version)
			t.Logf("%s held set %d %s after the phone wrote it", what, set.Version, took)
			if bw7LoadTimeout < took {
				t.Errorf("%s took %s to load a new block set", what, took)
			}
			checkBw5Set(t, what, set, []string{card}, nil)
			return set
		}

		// The studio's Admin makes the indexer, and every member's computer is off.
		createBw7Enclave(t, world, name, settings.Shape)
		target, room := running(1)
		guest := room.guest.Sidecar()
		studio.closeLaptops(t)
		studio.send(ctx, t, guest, cleo, &userEnc4Letter{subject: "The dress rehearsal", body: "It moves to Thursday at seven."})
		if coverage := phone.app.GetMail().GetReceiverCoverage(); coverage != sdk.SidecarReceiverCoverageIndexer {
			t.Errorf("with the enclave receiving Cleo's phone reads her coverage as %q", coverage)
		}
		for _, sender := range []string{blocked, welcome} {
			if answer := send(guest, sender, sender+bw7MessageSuffix); !answer.taken() {
				t.Fatalf("mail of %s, whom nobody blocks, was answered %q", sender, answer.Reply)
			}
		}

		// 1.
		card := phone.BlockSenderOf(ctx, t, blocked+bw7MessageSuffix, "block")
		if want := "address:" + blocked + "@" + bw7Domain; card != want {
			t.Errorf("the block of %s has the key %s", blocked, card)
		}
		kept := loaded("the enclave", target, guest, card)
		if answer := send(guest, blocked, "Once more"); !answer.blocked() {
			t.Errorf("the enclave answered mail of %s %q", blocked, answer.Reply)
		}

		// Also: it runs again as another incarnation, with a disk of its own.
		if err := closing.Surprises().Expect("a service still tries to tell a device that has gone, the first incarnation among them, as the services stop",
			sidecartest.CaseSurpriseError, `\[tls\][0-9a-f-]{36} client c=false [0-9a-f-]{36} completeHandshake failed: context canceled$`, 0, 4); err != nil {
			t.Fatal(err)
		}
		if stopped := desk.cli.converse(ctx, []userFlAnswer{{question: "Stop " + name, reply: "y"}}, "enclave", "stop", name); stopped.err != nil {
			t.Fatalf("stop the indexer: %v\n%s", stopped.err, stopped.output)
		}
		world.sponsor.awaitState(ctx, target.EnclaveId, protocol.EnclaveState_ENCLAVE_STATE_STOPPED)
		<-room.done
		var started *userFlTerminal
		world.followLedger()
		world.makeOwn(func() {
			started = desk.cli.converse(ctx, []userFlAnswer{{question: "Request approval for this launch?", reply: "y"}}, "enclave", "start", name)
		})
		if started.err != nil || !strings.Contains(started.output, "incarnation 2 started") {
			t.Fatalf("start the indexer: %v\n%s\n%s", started.err, started.output, rooms.describe())
		}
		world.takeCards(t, userImportCreateCard)
		next, replaced := running(2)
		if next.EnclaveId != target.EnclaveId || next.SidecarId == target.SidecarId {
			t.Fatalf("the start gave %+v after %+v", next, target)
		}
		guest = replaced.guest.Sidecar()
		bw7CheckNothingShared(t, kept, loaded("the enclave's next incarnation", next, guest, card, target.SidecarId), nil)
		if answer := send(guest, blocked, "And again"); !answer.blocked() {
			t.Errorf("the next incarnation answered mail of %s %q", blocked, answer.Reply)
		}
		if answer := send(guest, welcome, "Still welcome"); !answer.taken() {
			t.Errorf("the next incarnation answered mail of %s, whom nobody blocks, %q", welcome, answer.Reply)
		}

		userEncShowed(closing, "Cleo's phone", "history", card, map[string]string{"blocked sender": card})
		world.finishClose(ctx, t, closing, made...)
		reporter.checked = true
		qualification.hold()
	})
}

// Cleo's home in the studio: her phone, whose app and mail are a Block Wizard case's.
func openBw7StudioHome(ctx context.Context, t testing.TB, world *userEncWorld, studio *userEnc4Studio) *bwHome {
	t.Helper()
	cleo := studio.cleo
	settings := defaultBwHomeSettings(userVariantHosted, bw7Domain)
	// the notice a Team's enclave gives before it receives, as long as the enclave's own guest takes it for
	settings.AdjustCore = func(name string, core *sidecar.SidecarSettings) {
		core.Enclave.IndexerTeamReceptionDelay = userEnc4ReceptionDelay
	}
	home := &bwHome{settings: settings, Domains: serveBwDomains(t, studio.world, settings.Sender, settings.Domains...), userVariantWorld: &userVariantWorld{
		World: studio.world, Space: world.space, Network: studio.T3Network, Credential: strings.TrimPrefix(cleo.member.Root, "Bearer "), Owner: studio.owner,
	}}
	home.Handset = home.openApp(ctx, t, "phone", sdk.SidecarHostClassIos, false)
	home.Phone = home.Handset.userSdkPhone
	userFindAdmitPhone(ctx, t, cleo.laptop, home.Handset.app)
	vault, err := cleo.laptop.Sidecar().EvsClient().CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{
		Kind: protocol.RepoKind_REPO_KIND_VAULT, OwnerMemberId: &cleo.member.MemberId, Confirmed: true,
	})
	if err != nil {
		t.Fatalf("create Cleo's vault: %v", err)
	}
	if _, err := worldKeysAwaitGeneration(ctx, cleo.laptop, vault.RepoId(), 1, defaultWorldKeysSettings()); err != nil {
		t.Fatal(err)
	}
	if _, err := home.Handset.app.Core().ConfigFollower().Client().WaitFor(ctx, cleo.laptop.Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatal(err)
	}
	home.Handset.takeActs(ctx, t)
	home.Handset.Mail(ctx, t)
	awaitUserMailShopSdkMail(t, ctx, home.Handset.app.Core())
	return home
}

// The studio's Admin makes its mail indexer in her app, once she has read who runs it.
func createBw7Enclave(t testing.TB, world *userEncWorld, name string, shape string) {
	t.Helper()
	app := world.desk.app.Enclaves()
	world.source.offerIndexer(2)
	spec, err := json.Marshal(&sidecar.EnclaveLaunchSpec{Name: name, Shape: shape, Provider: sidecar.EnclaveProviderCathedral, Role: "indexer"})
	if err != nil {
		t.Fatal(err)
	}
	plan := func() string {
		t.Helper()
		shown, err := app.LaunchPlan(string(spec))
		if err != nil {
			t.Fatalf("Ana reviews the indexer: %v", err)
		}
		return shown
	}
	plan()
	world.readsNotice(t, userEnc4Notice)
	reviewed := plan()
	world.followLedger()
	world.makeOwn(func() { _, err = app.Create(reviewed) })
	if err != nil {
		t.Fatalf("Ana creates the indexer: %v\n%s", err, world.enclaves.rooms.describe())
	}
	world.takeCards(t, userImportCreateCard)
}
