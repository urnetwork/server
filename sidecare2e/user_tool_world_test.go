//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The world a TOOL case runs in: the hosted services with the compute ledger,
// the public internet beyond volunteers' exits, and one person with a desk and
// a phone.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// What a case sets of the TOOL world.
type userToolWorldSettings struct {
	// The person's network name.
	Name string
	// The case a further test belongs to, whose last run on the desk the phone
	// then reads. Empty for a case's own test, which reads its session itself.
	Case string
	// The case whose shared close (INTEGRATION.md 10.3) the world opens before anything else and ends after run. Empty
	// for a case that joins a close of its own in ConfigureWorld, or makes none.
	Close string
	// The person's enrolled computers. The desk is the first.
	ComputerCount int
	// Turns on the network's mail, which a computer behind the desk's receives and
	// the phone reads.
	Mail bool
	// Grants the network's policy has beside its mail's, in the one save: another waits out the minute of a network's saves.
	MailGrants []string
	Timeout    time.Duration
	// Nil takes one exit.
	Public *userPublicNetSettings
	// Adjusts the hosted services before they start.
	ConfigureWorld func(*WorldSettings)
	// Adjusts each computer before it enrolls, after the ledger's own.
	ConfigureComputer func(name string, settings *sidecar.SidecarSettings)
	// Opens the person where they are a member of a team: the network as their own
	// computers follow it, and the credential their phone signs in with. Nil makes
	// them the owner of a network of their own.
	Person func(ctx context.Context, t testing.TB, world *computeLedgerWorld, configure func(string, *sidecar.SidecarSettings)) (*WorldNetwork, string)
	// Starts the compute block. Nil starts the ledger's own.
	StartCompute func(ctx context.Context, t testing.TB, world *computeLedgerWorld, public *userPublicNet)
	// The components the phone's app runs.
	PhoneComponents []string
	// What the phone is to the person's connected services: which of a service's clients it signs in with. Empty leaves
	// it the desktop this system is.
	PhonePlatform sidecar.DeviceSealPlatform
	// Opens the phone's app, nil for openUserSdkApp. PhonePlatform takes its place.
	OpenPhone func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar
	// What signs for the person's presence on their phone; nil for a phone with no such check.
	Presence sdk.SidecarPresenceSigner
	// What the desk's daemon answers beyond every desk's methods.
	DeskMethods func(device *sidecart3.T3Device) []*sidecar.DaemonMethod
	// The local models the release's manifest lists. Nil takes the scripted model's own.
	Models []*sidecar.InferManifestModel
}

// Makes the vault of the person whose computer the network's first is, and answers the one that stands. Their phone, let
// in a moment before, files one by itself, and of two the earlier in the network's log is the person's, which every
// device then records to (sidecar/record_vault.go).
func createUserToolVault(ctx context.Context, network *WorldNetwork) (sidecar.Id, error) {
	if _, err := createWorldMemberVault(ctx, network); err != nil {
		return sidecar.Id{}, err
	}
	owner := network.Owner()
	config := owner.Follower().Client()
	if err := config.CatchUp(ctx); err != nil {
		return sidecar.Id{}, err
	}
	vaultId, ok := sidecar.NewRecordAuthView(config.State()).Vault(owner.MemberId)
	if !ok {
		return sidecar.Id{}, errors.New("the network's log names no vault of the person's")
	}
	return vaultId, nil
}

// What a case runs with unless it says otherwise.
func defaultUserToolWorldSettings() *userToolWorldSettings {
	return &userToolWorldSettings{
		Name:            "dana-tool",
		ComputerCount:   1,
		Timeout:         5 * time.Minute,
		PhoneComponents: []string{sdk.SidecarComponentEvs},
	}
}

// The TOOL cases' world: compute's own, with the person's desk and phone in it.
type userToolWorld struct {
	*computeLedgerWorld
	space       *sdk.NetworkSpace
	public      *userPublicNet
	network     *WorldNetwork
	vaultId     sidecar.Id
	desk        *userToolDesk
	phone       *userSdkPhone
	phoneRecord *sidecar.SidecarRecord
	// nil where the case turned on none
	mail *userToolMail
	// nil where settings.Close is empty
	closing *userToolClose
	// nil where settings.Case is empty, and for a run no schedule started
	qualification *userToolQualification
}

// Runs a case in its world, which closes behind it.
func runUserToolWorld(t *testing.T, settings *userToolWorldSettings, run func(ctx context.Context, t testing.TB, world *userToolWorld)) {
	t.Helper()
	requireUserSdkFixture(t)
	var qualification *userToolQualification
	if settings.Case != "" {
		qualification = readUserToolQualification(t, settings.Case)
	}
	var closing *userToolClose
	if settings.Close != "" {
		closing = openUserToolClose(t, settings.Close)
	}
	executable := userToolDeskExecutable(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		manifest, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: settings.Models})
		if err != nil {
			t.Fatal(err)
		}
		sidecar.UseInferReleaseManifestForTest(t, manifest.Manifest())
		self := &userToolWorld{public: newUserPublicNet(t, settings.Public), closing: closing, qualification: qualification}
		configure := []func(*WorldSettings){self.public.configureWorld, func(world *WorldSettings) {
			configureComputeLedgerWorld(world, "")
			// what evs has yet to purge as it stops, over a minute's wait, is nothing a case here reads
			world.EvsPurgeDrainTimeout = time.Second
		}}
		computerCount, phoneComponents := settings.ComputerCount, settings.PhoneComponents
		if settings.Mail {
			computerCount = max(2, computerCount)
			phoneComponents = append(slices.Clone(phoneComponents), sdk.SidecarComponentMail)
			configure = append(configure, func(world *WorldSettings) {
				world.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockMxedge, WorldBlockDns, WorldBlockDnsedge}
			})
		}
		if settings.ConfigureWorld != nil {
			configure = append(configure, settings.ConfigureWorld)
		}
		if closing != nil {
			configure = append(configure, closing.join)
		}
		base, space := newUserSdkWorld(t, configure...)
		defer base.Close()
		defer space.Close()
		self.space = space
		self.computeLedgerWorld = attachComputeLedgerWorld(t, base)
		ctx, cancel := base.StepContext(t.Context(), settings.Timeout)
		defer cancel()
		self.public.start(ctx, base)
		defer self.public.close()
		if closing != nil {
			self.public.expectImportWindows(closing.caseClose)
		}
		if settings.StartCompute != nil {
			settings.StartCompute(ctx, t, self.computeLedgerWorld, self.public)
		} else if err := base.Start(worldBlockComputeLedger); err != nil {
			t.Fatal(err)
		}

		configureComputer := func(name string, device *sidecar.SidecarSettings) {
			self.configureDevice(name, device)
			device.Attest.FetchBaseUrls = nil
			if settings.ConfigureComputer != nil {
				settings.ConfigureComputer(name, device)
			}
		}
		root := ""
		if settings.Person != nil {
			self.network, root = settings.Person(ctx, t, self.computeLedgerWorld, configureComputer)
		} else {
			self.network = self.addNetwork(ctx, settings.Name, computerCount, configureComputer)
		}
		computer := self.network.Owner()
		if settings.Mail {
			self.mail = openUserToolMail(ctx, t, self.computeLedgerWorld, self.network, settings.MailGrants...)
		}
		if root == "" {
			root = userSdkOwnerRoot(self.network.NetworkId, self.network.OwnerUserId)
		}
		openApp := openUserSdkApp
		if settings.OpenPhone != nil {
			openApp = settings.OpenPhone
		}
		if settings.PhonePlatform != "" {
			openApp = openUserSdkAppOn(settings.PhonePlatform)
		}
		if settings.Presence != nil {
			open := openApp
			openApp = func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
				phone.presence = settings.Presence
				return open(t, phone)
			}
		}
		self.phone = openUserSdkPhoneWithApp(ctx, t, space, root, openApp, phoneComponents...)
		defer self.phone.close(t)
		userFindAdmitPhone(ctx, t, computer, self.phone.app)
		if self.vaultId, err = createUserToolVault(ctx, self.network); err != nil {
			t.Fatalf("create the member's vault: %v", err)
		}
		awaitWorldRepoKeys(t, ctx, base, self.network, self.vaultId)
		phoneCore := self.phone.app.Core()
		if _, err := phoneCore.ConfigFollower().Client().WaitFor(ctx, computer.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatalf("follow the vault on the phone: %v", err)
		}
		// a team member's phone is sealed the vault's key by their computer, some time after it follows the vault
		awaitPassiveVaultT3(t, ctx, "the phone to hold the vault's key", func(context.Context) (bool, error) {
			return phoneCore.GkmRepoKeyHeld(self.vaultId), nil
		})
		if settings.Person != nil {
			self.phoneRecord = awaitUserToolTeamRecord(ctx, t, phoneCore)
		} else {
			self.phoneRecord = prepareUserBotFileRecord(ctx, t, phoneCore)
		}
		if self.mail != nil {
			self.mail.phone = self.phone.app
			awaitUserMailShopSdkMail(t, ctx, phoneCore)
		}
		for _, core := range []*sidecar.Sidecar{computer.Sidecar(), phoneCore} {
			self.public.awaitPolicy(ctx, core)
		}
		methods := []*sidecar.DaemonMethod{}
		if settings.DeskMethods != nil {
			methods = settings.DeskMethods(computer)
		}
		self.desk = openUserToolDesk(ctx, t, base, computer, executable, methods...)
		if closing != nil {
			closing.begin(ctx, t, self, settings.Mail)
		}
		run(ctx, t, self)
		self.desk.model.check(t)
		if settings.Case != "" {
			self.readLastRun(ctx, t, qualification)
			qualification.hold()
		}
		if closing != nil {
			closing.end(ctx, t)
		}
	})
}

// The record of a Team member's new device, once it can write each of its logs, whose keys reach it one after another.
func awaitUserToolTeamRecord(ctx context.Context, t testing.TB, core *sidecar.Sidecar) *sidecar.SidecarRecord {
	t.Helper()
	record := userBot4Record(t, core)
	if err := record.BindMemberReplica(core.ConfigFollower().Client(), core.EvsClient()); err != nil {
		t.Fatalf("bind the device's signed Record replica: %v", err)
	}
	awaitPassiveVaultT3(t, ctx, "the keys of the Team's logs on the device", func(step context.Context) (bool, error) {
		err := record.PrepareDirectWrites(step)
		if errors.Is(err, sidecar.ErrGkmUnavailable) || errors.Is(err, sidecar.ErrGkmKeyMissing) {
			return false, nil
		}
		return err == nil, err
	})
	return record
}

// Reads the desk's last run on the phone up to the agent's last answer, once
// the hosted store is back where a chaos run cut it.
func (self *userToolWorld) readLastRun(ctx context.Context, t testing.TB, qualification *userToolQualification) {
	t.Helper()
	last := self.desk.last
	if last == nil || last.answer == "" {
		t.Fatal("no agent of the desk's answered, so the phone has no run to read")
	}
	if err := self.desk.record.Flush(ctx); err != nil {
		t.Fatalf("publish the session: %v", err)
	}
	reader, runId := self.phoneRecord.SessionReader(), last.agent.Run().Id()
	qualification.interruptRead(ctx, t, self.World, reader, self.vaultId, runId)
	awaitPassiveVaultT3(t, ctx, "the phone to read what "+last.agent.Name()+" answered", func(step context.Context) (bool, error) {
		entries, err := readUserToolSession(step, reader, self.vaultId, runId)
		return slices.ContainsFunc(entries, func(entry *userToolEntry) bool {
			return entry.message.Role() == sidecar.HarnessPiRoleAssistant && strings.Contains(entry.message.Text(), last.answer)
		}), err
	})
}

// Decides on the phone what the desk's agent asked.
func (self *userToolWorld) decide(ctx context.Context, agent sidecar.HarnessAgent, parked *sidecar.HarnessParkedCall, verdict string,
	check func(*sdk.SidecarApprovalItem, *userToolAsked)) *userToolTurn {
	return self.desk.decideOnPhone(ctx, agent, self.phone.app, self.phoneRecord, parked, verdict, check)
}

// Fails where a private value stands anywhere the hosted services keep or
// pass it: their requests, logs, metrics, objects, Redis and rows.
func (self *userToolWorld) requirePrivate(t testing.TB, values map[string]string) {
	t.Helper()
	self.requirePrivateBut(t, values, nil, func(*sidecartest.PrivacyFinding) bool { return false })
}

// As requirePrivate, reading tables too, and taking what allowed takes.
func (self *userToolWorld) requirePrivateBut(t testing.TB, values map[string]string, tables []string, allowed func(*sidecartest.PrivacyFinding) bool) {
	t.Helper()
	capture := self.T3().Net().Capture()
	for name, value := range values {
		capture.Forbid(name, []byte(value))
	}
	// the two keys a service keeps for itself, each in the one Redis key its design gives it: a listener's lease key
	// (DESIGN D-SOCK-23) and the mail edges' daily key (§2.8 mx-1)
	for kind, row := range map[string]string{"socket_ticket_lease_key": "redis {sg_", "K_mxc_day": "redis {vhk}mx:"} {
		if err := capture.ExpectCredential(kind, sidecartest.PrivacyClassRedis, row); err != nil {
			t.Fatal(err)
		}
	}
	settings := sidecart3.DefaultCaptureStoresSettings()
	settings.ExtraPostgresTables = append(settings.ExtraPostgresTables, tables...)
	stores, err := sidecart3.CaptureStores(self.T3().Net(), settings)
	if err != nil {
		t.Fatal(err)
	}
	for _, finding := range capture.Scan() {
		if !allowed(finding) {
			t.Errorf("the hosted side held %s in %s as %s: %s", finding.Needle, finding.Class, finding.Form, finding.Source)
			// the newest lines of a device's log say which of them it was
			for _, line := range self.SidecarLogLines(strings.TrimPrefix(finding.Source, "sidecar ")) {
				if value := values[finding.Needle]; value != "" && strings.Contains(line, value) {
					t.Logf("%s logged: %s", finding.Source, line)
				}
			}
		}
	}
	objects, redisKeys, rows := stores.Counts()
	if objects == 0 || redisKeys == 0 || rows == 0 || len(stores.Errors()) != 0 {
		t.Fatalf("the privacy scan read %d objects, %d Redis keys and %d rows: %v", objects, redisKeys, rows, stores.Errors())
	}
}

// One message of a signed session, with the node that holds it.
type userToolEntry struct {
	node    *sidecar.SessionReadNode
	message *sidecar.HarnessPiMessage
}

// The messages of a signed session as reader's device reads them now, nil
// where the session or its key has not reached it.
func readUserToolSession(ctx context.Context, reader *sidecar.SessionReader, vaultId, runId sidecar.Id) ([]*userToolEntry, error) {
	view, err := reader.Open(ctx, vaultId, runId)
	if err != nil {
		if errors.Is(err, sidecar.ErrSessionRunUnknown) || errors.Is(err, sidecar.ErrGkmKeyMissing) || churnLoadTransient(err) != "" {
			return nil, nil
		}
		return nil, err
	}
	entries := []*userToolEntry{}
	for _, node := range view.Nodes {
		if node.Body == nil {
			continue
		}
		if node.Invalid != nil {
			return nil, node.Invalid
		}
		if len(node.Body.GetSameAs()) != 0 {
			continue
		}
		item, err := sidecar.SessionItemRestore(node.Body.GetItem(), node.Body.GetParts(), node.PartBytes)
		if err != nil {
			return nil, err
		}
		var entry sidecar.HarnessPiEntry
		if err := json.Unmarshal(item, &entry); err != nil {
			return nil, err
		}
		if message := entry.Message(); message != nil {
			entries = append(entries, &userToolEntry{node: node, message: message})
		}
	}
	return entries, nil
}
