//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HOME-1 exercises a real desktop keychain and disk across the loss of hosted
// transport. The local file, Git bundle, and SMTP inbox are scenario fixtures
// until Community can host those components on its own authoritative store.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/smtp"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	smtpreceiver "github.com/emersion/go-smtp"
	moxdkim "github.com/mjl-/mox/dkim"
	moxdns "github.com/mjl-/mox/dns"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	userHome1Directory = "home1"
	userHome1Notes     = "field-notes.txt"
	userHome1Bundle    = "field-notes.bundle"
	userHome1Message   = "booking.eml"
	userHome1Sender    = "customer@sender.example"
	userHome1Recipient = "sam@home1.example"
)

// Checks the local data boundary of one Community desktop after its hosted transport is stopped.
func TestE2eUserHome1OfflineDisk(t *testing.T) {
	qualification := readUserHome1Qualification(t)
	if qualification != nil {
		t.Cleanup(func() {
			if t.Failed() || t.Skipped() {
				return
			}
			wantFaults := 0
			if qualification.chaos {
				wantFaults = 1
			}
			if !qualification.verified || qualification.faults != wantFaults {
				t.Fatalf("HOME-1 offline receipt verified=%t with %d local SMTP outages, want %d",
					qualification.verified, qualification.faults, wantFaults)
			}
			t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"HOME-1","leg":"stack","variant":"island","seed":%q,"chaos":%t,"faults":%d}`,
				qualification.seed, qualification.chaos, qualification.faults)
		})
	}
	requireUserSdkFixture(t)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal("the private HOME-1 fixture requires stock Git")
	}
	closing := newCaseClose(t, "HOME-1", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			// a network on Community, which keeps its store at home
			settings.T3.NetworkStore = sidecart3.T3WorldStoreLocal
			closing.join(settings)
		})
		// Community's rules at api, which are off by default: without them api looks for this network's log at every token
		defer model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{CommunityLocal: true})()
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network, err := world.T3().AddNetwork(ctx, "sam-island")
		if err != nil {
			t.Fatal(err)
		}
		if tier := model.NetworkTierOfFresh(ctx, network.NetworkId); tier != model.NetworkTierFree {
			t.Fatalf("Sam's personal network should be on Community, got %s", tier)
		}
		privateNet := world.T3().Net()
		capture := privateNet.Capture()
		passphrase := capture.CanaryText("home1 local passphrase")
		// T3 seeds the account and owner credential. The SDK performs client registration and enrollment.
		root := session.NewByJwt(network.NetworkId, network.OwnerUserId, "sam", false, false)
		laptop, parentId := openUserHome1Desktop(ctx, t, space, root.Testing_Sign(), passphrase)
		closeLaptop := sync.OnceFunc(func() { laptop.close(t) })
		defer closeLaptop()
		core := laptop.app.Core()
		identity := core.Identity()
		if identity == nil || identity.NetworkId != sidecar.Id(network.NetworkId) || core.Admitted() {
			t.Fatal("the desktop's client binding should exist before any hosted data admission")
		}
		checkUserHome1Account(ctx, t, root, parentId, identity)
		checkUserHome1HostedConfig(ctx, t, network.NetworkId)
		stores, err := sidecart3.CaptureStores(privateNet, nil)
		if err != nil {
			t.Fatal(err)
		}

		store := userHome1Files(t, core.LocalStore())
		notes := "Sam's field notes " + capture.CanaryText("home1 notes") + "\n"
		if err := writeUserHome1File(store, userHome1Notes, strings.NewReader(notes)); err != nil {
			t.Fatal(err)
		}
		bundle, commit := makeUserHome1GitBundle(ctx, t, git, notes)
		capture.Forbid("home1 Git commit", []byte(commit))
		if err := writeUserHome1File(store, userHome1Bundle, bytes.NewReader(bundle)); err != nil {
			t.Fatal(err)
		}
		mailBody := "Rehearsal room confirmed " + capture.CanaryText("home1 mail body")
		messageId := capture.CanaryText("home1 mail id") + "@sender.example"
		message := worldMailMessageBytes(userHome1Sender, userHome1Recipient, "Private booking", messageId, mailBody)
		receiveUserHome1Mail(ctx, t, store, message, "")
		prompt := "Summarize my field notes " + capture.CanaryText("home1 harness prompt")
		runId := saveUserHome1Run(ctx, t, core.LocalStore(), prompt)
		capture.Forbid("home1 run identity", runId.Bytes())
		markUserHome1Ciphertext(t, capture, laptop.settings.StateDir, identity.NetworkId, notes, mailBody)
		// the shared close, here while the laptop runs: what follows reaches its disk alone, with every service stopped
		capture.AddSource(func() []*sidecartest.PrivacyItem {
			log, err := closing.readServiceLog()
			if err != nil {
				t.Errorf("read the laptop's log: %v", err)
				return nil
			}
			return []*sidecartest.PrivacyItem{{Class: sidecartest.PrivacyClassLog, Name: "the laptop", Body: log}}
		})
		closing.Screens().Showed("laptop", "the passphrase typed", passphrase)
		closing.Screens().Showed("laptop", "the prompt", prompt)
		closeUserHome1Disk(ctx, t, closing, network, identity, store, map[string]string{"notes": strings.TrimSpace(notes), "mail": mailBody})

		closeLaptop()
		closing.readHeldStores("the laptop", laptop.settings.StateDir)
		space.Close()
		stopUserHome1HostedServices(ctx, t, world)
		instance := reopenUserHome1Disk(ctx, t, laptop.settings.StateDir, passphrase, identity)
		defer instance.Close()
		local := instance.Store(&identity.NetworkId)
		files := userHome1Files(t, local)
		if actual := readUserHome1File(t, files, userHome1Notes); string(actual) != notes {
			t.Fatal("the offline reader did not open the committed notes")
		}
		readUserHome1GitBundle(ctx, t, git, readUserHome1File(t, files, userHome1Bundle), commit, notes)
		parsed, err := sidecar.MailParseMessage(bytes.NewReader(readUserHome1File(t, files, userHome1Message)), nil)
		if err != nil || parsed == nil || parsed.MessageId != messageId || parsed.Subject != "Private booking" || strings.TrimSpace(parsed.Text) != mailBody {
			t.Fatalf("the offline mail parser did not open the accepted SMTP message: %v", err)
		}
		readUserHome1Run(ctx, t, local, runId, prompt)
		reportUserHome1Disk(t, files, laptop.settings.StateDir)

		checkUserHome1Account(ctx, t, root, parentId, identity)
		checkUserHome1HostedConfig(ctx, t, network.NetworkId)
		checkUserHome1HostedPayloads(t, capture, stores)
		t.Log("the independent reader reopened Sam's notes, exact Git commit, SMTP message and run spool from disk with no running client")

		if qualification != nil {
			// The offline transaction has only the unlocked disk and its own loopback receiver.
			world.Close()
			const offlineDirectory = "home1-offline-inbox"
			offlineFiles, err := local.Directory(offlineDirectory, offlineDirectory)
			if err != nil {
				t.Fatal(err)
			}
			if entries, err := offlineFiles.List(""); err != nil || len(entries) != 0 {
				t.Fatalf("open an empty offline inbox: %v", err)
			}

			const subject = "Offline rehearsal receipt"
			const signerDomain = "sender.example"
			const selector = "home1"
			offlineBody := "Offline delivery " + capture.CanaryText("home1 offline SMTP body")
			offlineMessageId := capture.CanaryText("home1 offline SMTP id") + "@" + signerDomain
			_, signingKey, err := ed25519.GenerateKey(nil)
			if err != nil {
				t.Fatal(err)
			}
			defer clear(signingKey)
			signer, err := sidecartest.NewMailDkimSigner(signerDomain, selector, sidecartest.MailDkimEd25519Sha256, signingKey)
			if err != nil {
				t.Fatal(err)
			}
			keyRecord := signer.KeyRecord()
			signed, err := signer.Sign(worldMailMessageBytes(userHome1Sender, userHome1Recipient, subject, offlineMessageId, offlineBody))
			if err != nil {
				t.Fatal(err)
			}
			interruption := ""
			if qualification.chaos {
				interruption = qualification.checkpoint
			}
			interrupted := receiveUserHome1Mail(ctx, t, offlineFiles, signed, interruption)
			instance.Close()

			reopened := reopenUserHome1Disk(ctx, t, laptop.settings.StateDir, passphrase, identity)
			defer reopened.Close()
			offlineFiles, err = reopened.Store(&identity.NetworkId).Directory(offlineDirectory, offlineDirectory)
			if err != nil {
				t.Fatal(err)
			}
			recovered := readUserHome1File(t, offlineFiles, userHome1Message)
			if !bytes.Equal(recovered, signed) {
				t.Fatal("the passphrase-only reader did not recover the exact accepted message")
			}
			parsed, err := sidecar.MailParseMessage(bytes.NewReader(recovered), nil)
			if err != nil || parsed == nil || parsed.MessageId != offlineMessageId || parsed.Subject != subject || strings.TrimSpace(parsed.Text) != offlineBody {
				t.Fatalf("the offline reader did not recover the signed receipt: %v", err)
			}
			resolver := moxdns.MockResolver{TXT: map[string][]string{sidecartest.MailDkimKeyName(selector, signerDomain) + ".": {keyRecord}}}
			results, err := moxdkim.Verify(ctx, slog.New(slog.DiscardHandler), resolver, false, func(*moxdkim.Sig) error { return nil },
				bytes.NewReader(recovered), false)
			if err != nil || len(results) != 1 || results[0].Status != moxdkim.StatusPass || results[0].Sig == nil ||
				results[0].Sig.Domain.ASCII != signerDomain || results[0].Sig.Selector.ASCII != selector {
				t.Fatalf("the offline receipt did not verify against its original sender key: %v", err)
			}
			qualification.verified = true
			if interrupted {
				qualification.faults++
				t.Logf("HOME-1 %s recovered the signed receipt after the loopback SMTP outage", qualification.checkpoint)
			} else {
				t.Logf("HOME-1 %s verified the signed offline receipt", qualification.checkpoint)
			}
		}
	})
}

const (
	userHome1AfterGreeting  = "after-greeting"
	userHome1AfterMailFrom  = "after-mail-from"
	userHome1AfterRecipient = "after-rcpt-to"
)

// Scheduled runs use the seed to select one stage of the loopback SMTP transaction.
type userHome1Qualification struct {
	seed       string
	checkpoint string
	chaos      bool
	faults     int
	verified   bool
}

// Ordinary direct replays use the original disk journey. Scheduling requires the complete stock selection.
func readUserHome1Qualification(t *testing.T) *userHome1Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "island" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("HOME-1 scheduling requires the island stack variant, an explicit chaos mode and a canonical decimal seed")
	}
	checkpoints := [...]string{userHome1AfterGreeting, userHome1AfterMailFrom, userHome1AfterRecipient}
	return &userHome1Qualification{seed: seedText, checkpoint: checkpoints[seed%uint64(len(checkpoints))], chaos: chaos == "1"}
}

// The private platform store remains locked during the SDK's automatic first unlock.
type userHome1PlatformKeyStore struct {
	s12SdkKeyStore
	available atomic.Bool
}

// Reports the platform lock without treating it as an absent secret.
func (self *userHome1PlatformKeyStore) GetSecret(name string) *sdk.SidecarSecret {
	if !self.available.Load() {
		return &sdk.SidecarSecret{Status: sdk.SidecarSecretLocked}
	}
	return self.s12SdkKeyStore.GetSecret(name)
}

// Preserves the locked store until the platform allows a write.
func (self *userHome1PlatformKeyStore) PutSecret(name, value string) int32 {
	if !self.available.Load() {
		return sdk.SidecarKeyStoreLocked
	}
	return self.s12SdkKeyStore.PutSecret(name, value)
}

// Preserves the locked store until the platform allows a deletion.
func (self *userHome1PlatformKeyStore) DeleteSecret(name string) int32 {
	if !self.available.Load() {
		return sdk.SidecarKeyStoreLocked
	}
	return self.s12SdkKeyStore.DeleteSecret(name)
}

// What the shared close reads of a laptop that keeps files on its own disk alone: each of them once, its words on that laptop,
// and nothing of its network on a server. No device of the network was ever admitted to a log.
func closeUserHome1Disk(ctx context.Context, t testing.TB, closing *caseClose, network *sidecart3.T3Network, identity *sidecar.SidecarIdentity,
	store sidecar.SidecarStore, words map[string]string,
) {
	t.Helper()
	const device = "laptop"
	effects, screens := closing.Effects(), closing.Screens()
	for _, path := range []string{userHome1Notes, userHome1Bundle, userHome1Message} {
		effects.Did("file on the laptop", path)
	}
	effects.Read("file on the laptop", func(context.Context) ([]string, error) {
		paths := []string{}
		entries, err := store.List("")
		for _, entry := range entries {
			paths = append(paths, entry.Name)
		}
		return paths, err
	})
	for kind, text := range words {
		closing.Plant(closing.currentCapture(), kind, text)
	}
	for kind, path := range map[string]string{"notes": userHome1Notes, "mail": userHome1Message} {
		screens.Showed(device, kind, string(readUserHome1File(t, store, path)))
		screens.Says(device, kind, words[kind])
	}
	closing.leaveOut("the laptop keeps its files on its own disk and no log of its network was ever begun", sidecartest.CaseCheckRecord)
	closing.keepsItsOwnStore(network, []sidecar.Id{identity.SidecarId})
	ledger := closing.transferLedger(network)
	ledger.MovesNothing(sidecar.QuotaMeterEvs+" "+network.Name, network.Name)
	closing.finish(ctx, t)
}

// Enrolls a single real desktop client on an empty OS-backed profile using the private SDK ingress.
func openUserHome1Desktop(ctx context.Context, t testing.TB, space *sdk.NetworkSpace, ownerJwt, passphrase string) (*userSdkPhone, server.Id) {
	t.Helper()
	api := space.GetApi()
	previous := api.GetByJwt()
	api.SetByJwt(ownerJwt)
	parent, err := api.AuthNetworkClientSyncWithContext(ctx, &sdk.AuthNetworkClientArgs{
		DeviceDescription: "Sam's laptop", DeviceSpec: "private HOME-1 desktop",
	})
	api.SetByJwt(previous)
	if err != nil || parent == nil || parent.Error != nil || parent.ClientId == nil || parent.ByClientJwt == "" {
		t.Fatalf("register Sam's desktop client: %v", err)
	}
	parentId, err := server.ParseId(parent.ClientId.String())
	if err != nil {
		t.Fatal(err)
	}
	settings := sdk.DefaultDeviceLocalSettings()
	settings.AllowProvider, settings.ProvideExtenderEnabled, settings.EnableRpc = false, false, false
	device, err := sdk.NewDeviceLocal(space, parent.ByClientJwt, "Sam's laptop", "private HOME-1 desktop", "home1", sdk.NewId(), settings)
	if err != nil {
		t.Fatal(err)
	}
	appSettings := sdk.DefaultSidecarSettings()
	appSettings.HostClass = sdk.SidecarHostClassDesktop
	appSettings.StateDir = t.TempDir()
	laptop := &userSdkPhone{device: device, settings: appSettings}
	ready := false
	defer func() {
		if !ready {
			laptop.close(t)
		}
	}()
	keyStore := &userHome1PlatformKeyStore{s12SdkKeyStore: s12SdkKeyStore{values: map[string]string{}}}
	laptop.app, err = sdk.NewSidecarLocal(space, keyStore, nil, appSettings)
	if err != nil {
		t.Fatalf("open Sam's desktop profile: %v", err)
	}
	hearCaseApp(t, laptop.app)
	if state := laptop.app.GetState(); state != string(sidecar.SidecarStateLocked) {
		t.Fatalf("the SDK's automatic unlock left a new desktop with state %q, want locked", state)
	}
	if _, err := os.Stat(filepath.Join(appSettings.StateDir, "unlock.wrap")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the SDK changed the unlock wrap while its platform store was locked")
	}
	// The first successful unlock creates both wraps, so the offline reader can open with the passphrase alone.
	keyStore.available.Store(true)
	s12SdkResult(ctx, t, "unlock Sam's disk", func(callback sdk.SidecarResultCallback) { laptop.app.Unlock(passphrase, callback) })
	awaitUserSdkState(ctx, t, laptop.app, sidecar.SidecarStateUnenrolled, "")
	s12SdkResult(ctx, t, "enroll Sam's desktop", func(callback sdk.SidecarResultCallback) { laptop.app.EnrollWithDevice(device, callback) })
	awaitUserSdkState(ctx, t, laptop.app, sidecar.SidecarStateOnline, "")
	ready = true
	return laptop, parentId
}

// Checks the real account, network and client's own identity binding without an EVS enrollment claim.
func checkUserHome1Account(ctx context.Context, t testing.TB, owner *session.ByJwt, parentId server.Id, identity *sidecar.SidecarIdentity) {
	t.Helper()
	networkId, clientId := server.Id(identity.NetworkId), server.Id(identity.ClientId)
	account := model.GetNetworkUser(ctx, owner.UserId)
	network := model.GetNetwork(&session.ClientSession{Ctx: ctx, ByJwt: owner})
	parent, client := model.GetNetworkClient(ctx, parentId), model.GetNetworkClient(ctx, clientId)
	binding := model.GetSidecarIdentityByClient(ctx, networkId, clientId)
	if account == nil || network == nil || network.NetworkId == nil || *network.NetworkId != networkId || network.AdminUserId == nil || *network.AdminUserId != owner.UserId ||
		parent == nil || client == nil || parentId == clientId || parent.NetworkId != networkId || client.NetworkId != networkId || binding == nil ||
		binding.NetworkId != networkId || binding.SidecarId != server.Id(identity.SidecarId) || !bytes.Equal(binding.IdentityPublicKey, identity.IdentityPublicKey) ||
		model.GetActiveTransferBalanceByteCount(ctx, networkId) <= 0 {
		t.Fatal("the hosted account, network and desktop client binding did not match")
	}
}

// Reads the private sequencer before and after the local work. This fixture deliberately files no hosted genesis.
func checkUserHome1HostedConfig(ctx context.Context, t testing.TB, networkId server.Id) {
	t.Helper()
	sequencer, err := model.CurrentConfigLogSequencer()
	if err != nil {
		t.Fatal(err)
	}
	read, err := sequencer.Read(ctx, networkId, 0)
	if err != nil || read == nil || len(read.SignedGenesis) != 0 || len(read.Entries) != 0 || len(read.Rows) != 0 || read.Tip != nil || read.More {
		t.Fatalf("the disk-only scenario's hosted config positions were not empty: %v", err)
	}
	head, err := model.GetNetworkAclHead(ctx, networkId)
	if err != nil || head != nil {
		t.Fatalf("a hosted ACL projection appeared for the disk-only fixture: %v", err)
	}
}

// Stops the hosted EVS and GKM blocks. The verifier probes each service origin from the test driver.
func stopUserHome1HostedServices(ctx context.Context, t testing.TB, world *World) {
	t.Helper()
	api := world.T3().Api()
	for _, service := range []string{WorldBlockEvs, WorldBlockGkm} {
		if err := world.Stop(service); err != nil {
			t.Fatal(err)
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, api.ServiceOrigin(service), nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := api.Transport().RoundTrip(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("the stopped %s service answered HTTP %d", service, response.StatusCode)
		}
	}
}

// Opens the same desktop disk through a fresh production keychain instance without a network client.
func reopenUserHome1Disk(ctx context.Context, t testing.TB, root, passphrase string, identity *sidecar.SidecarIdentity) *sidecar.SidecarInstance {
	t.Helper()
	backend, err := sidecar.NewSidecarOsBackend(root)
	if err != nil {
		t.Fatal(err)
	}
	instance, err := sidecar.NewSidecarInstance(ctx, &sidecar.SidecarInstanceArgs{
		Backend: backend, MachineId: sidecar.SidecarMachineId(), Settings: sidecar.DefaultSidecarSettings(),
	})
	if err != nil {
		t.Fatal(err)
	}
	ready := false
	defer func() {
		if !ready {
			instance.Close()
		}
	}()
	files := userHome1Files(t, instance.Store(&identity.NetworkId))
	locked, err := files.Open(userHome1Notes)
	if locked != nil {
		locked.Close()
	}
	if !errors.Is(err, sidecar.ErrSidecarStoreLocked) {
		t.Fatalf("the fresh reader did not enforce the locked keychain: %v", err)
	}
	if err := instance.Unlock(nil); !errors.Is(err, sidecar.ErrSidecarStoreLocked) {
		t.Fatalf("the offline disk did not retain a passphrase wrap: %v", err)
	}
	pass := []byte(passphrase)
	defer clear(pass)
	if err := instance.Unlock(pass); err != nil {
		t.Fatalf("unlock Sam's disk without a network client: %v", err)
	}
	records := instance.Networks()
	if len(records) != 1 || records[0].NetworkId != identity.NetworkId || records[0].SidecarId != identity.SidecarId || records[0].ClientId != identity.ClientId || records[0].ReplaceRequired {
		t.Fatal("the reopened disk did not retain the one enrolled desktop identity")
	}
	ready = true
	return instance
}

// Names the fixture files within the network's production sealed directory.
func userHome1Files(t testing.TB, local sidecar.SidecarStore) sidecar.SidecarStore {
	t.Helper()
	store, err := local.Directory(userHome1Directory, userHome1Directory)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

// Writes a file through the sealed store's durable commit point.
func writeUserHome1File(store sidecar.SidecarStore, name string, from io.Reader) error {
	writer, err := store.Create(name)
	if err != nil {
		return err
	}
	defer writer.Close()
	if _, err := io.Copy(writer, from); err != nil {
		return err
	}
	return writer.Commit()
}

// Reads the complete file so the sealed reader checks every chunk.
func readUserHome1File(t testing.TB, store sidecar.SidecarStore, name string) []byte {
	t.Helper()
	reader, err := store.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	value, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

// Pushes the commit to a disposable local Git remote and bundles the accepted branch for the sealed store.
func makeUserHome1GitBundle(ctx context.Context, t testing.TB, git, notes string) ([]byte, string) {
	t.Helper()
	directory := t.TempDir()
	defer os.RemoveAll(directory)
	work, bare := filepath.Join(directory, "writer"), filepath.Join(directory, "remote.git")
	runUserHome1Git(ctx, t, git, directory, "init", "-q", "--template=", "--initial-branch=main", work)
	runUserHome1Git(ctx, t, git, directory, "init", "-q", "--template=", "--bare", "--initial-branch=main", bare)
	if err := os.WriteFile(filepath.Join(work, userHome1Notes), []byte(notes), 0o600); err != nil {
		t.Fatal(err)
	}
	runUserHome1Git(ctx, t, git, work, "add", "--", userHome1Notes)
	runUserHome1Git(ctx, t, git, work, "commit", "-qm", "Save the field notes")
	commit := strings.TrimSpace(runUserHome1Git(ctx, t, git, work, "rev-parse", "HEAD"))
	runUserHome1Git(ctx, t, git, work, "push", "-q", bare, "HEAD:refs/heads/main")
	if actual := strings.TrimSpace(runUserHome1Git(ctx, t, git, bare, "rev-parse", "refs/heads/main")); actual == "" || actual != commit {
		t.Fatal("the local Git remote did not acknowledge the writer's exact commit")
	}
	path := filepath.Join(directory, userHome1Bundle)
	runUserHome1Git(ctx, t, git, bare, "bundle", "create", path, "refs/heads/main")
	bundle, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return bundle, commit
}

// Checks out the acknowledged bundle from scratch after the original worktree and remote are gone.
func readUserHome1GitBundle(ctx context.Context, t testing.TB, git string, bundle []byte, commit, notes string) {
	t.Helper()
	directory := t.TempDir()
	defer os.RemoveAll(directory)
	path := filepath.Join(directory, userHome1Bundle)
	if err := os.WriteFile(path, bundle, 0o600); err != nil {
		t.Fatal(err)
	}
	checkout := filepath.Join(directory, "reader")
	runUserHome1Git(ctx, t, git, directory, "clone", "-q", "--template=", "--branch=main", path, checkout)
	if actual := strings.TrimSpace(runUserHome1Git(ctx, t, git, checkout, "rev-parse", "HEAD")); actual != commit {
		t.Fatal("the offline Git checkout did not recover the acknowledged commit")
	}
	if actual := runUserHome1Git(ctx, t, git, checkout, "show", "HEAD:"+userHome1Notes); actual != notes {
		t.Fatal("the offline Git checkout did not recover the committed file")
	}
}

// Runs stock Git with disposable configuration and only its local file transport enabled.
func runUserHome1Git(ctx context.Context, t testing.TB, git, directory string, args ...string) string {
	t.Helper()
	command := exec.CommandContext(ctx, git, append([]string{"-c", "user.name=Sam", "-c", "user.email=sam@home1.example", "-c", "commit.gpgsign=false"}, args...)...)
	command.Dir = directory
	command.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_ALLOW_PROTOCOL=file", "GIT_TERMINAL_PROMPT=0"}
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err := command.Output()
	if err != nil {
		t.Fatalf("local Git %s: %v (%s)", args[0], err, stderr.String())
	}
	return string(output)
}

// The local SMTP fixture commits one recipient's raw message before acknowledging DATA.
type userHome1MailSession struct {
	store     sidecar.SidecarStore
	recipient string
}

// Accepts the fixture sender's envelope transaction.
func (*userHome1MailSession) Mail(string, *smtpreceiver.MailOptions) error { return nil }

// Accepts the single address bound to this inbox fixture.
func (self *userHome1MailSession) Rcpt(to string, _ *smtpreceiver.RcptOptions) error {
	if to != self.recipient {
		return errors.New("unknown fixture mailbox")
	}
	return nil
}

// Saves the submission through the production sealed store before the server acknowledges it.
func (self *userHome1MailSession) Data(message io.Reader) error {
	return writeUserHome1File(self.store, userHome1Message, message)
}

// The fixture keeps no envelope state between transactions.
func (*userHome1MailSession) Reset() {}

// There is no session state to release after QUIT.
func (*userHome1MailSession) Logout() error { return nil }

// Runs the local SMTP fixture. After a scheduled interruption it reopens the same
// loopback address and retries the one submission.
func receiveUserHome1Mail(ctx context.Context, t testing.TB, store sidecar.SidecarStore, message []byte, interruption string) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	attempt := func(listenAddr *net.TCPAddr, interruptAt string) *net.TCPAddr {
		// TCP retains net.ErrClosed when the server closes its end after QUIT.
		listener, err := net.ListenTCP("tcp4", listenAddr)
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		if err := listener.SetDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		boundAddr := listener.Addr().(*net.TCPAddr)
		dialer := &net.Dialer{}
		source, err := dialer.DialContext(ctx, "tcp4", boundAddr.String())
		if err != nil {
			t.Fatal(err)
		}
		defer source.Close()
		if err := source.SetDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		sink, err := listener.AcceptTCP()
		if err != nil {
			t.Fatal(err)
		}
		receiver := smtpreceiver.NewServer(smtpreceiver.BackendFunc(func(*smtpreceiver.Conn) (smtpreceiver.Session, error) {
			return &userHome1MailSession{store: store, recipient: userHome1Recipient}, nil
		}))
		receiver.Domain = "mx.home1.example"
		receiver.MaxMessageBytes = 64 * 1024
		done := make(chan struct{})
		var serveErr error
		go func() {
			defer close(done)
			serveErr = receiver.ServeConn(sink, smtpreceiver.ServeConnOptions{})
		}()
		closeReceiver := sync.OnceFunc(func() {
			sink.Close()
			receiver.Close()
			<-done
		})
		defer closeReceiver()
		stop := context.AfterFunc(ctx, func() { source.Close() })
		defer stop()
		client, err := smtp.NewClient(source, receiver.Domain)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()

		step := func(checkpoint string, command func() error) bool {
			if interruptAt != checkpoint {
				if err := command(); err != nil {
					t.Fatalf("local SMTP %s: %v", checkpoint, err)
				}
				return true
			}
			if err := listener.Close(); err != nil {
				t.Fatalf("close the owned loopback SMTP listener: %v", err)
			}
			closeReceiver()
			err := command()
			if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, unix.ECONNRESET) && !errors.Is(err, unix.EPIPE) {
				t.Fatalf("the SMTP session did not lose its connection %s: %v", checkpoint, err)
			}
			probe, err := dialer.DialContext(ctx, "tcp4", boundAddr.String())
			if probe != nil {
				probe.Close()
			}
			if !errors.Is(err, unix.ECONNREFUSED) {
				t.Fatalf("the withdrawn SMTP listener did not refuse a fresh connection: %v", err)
			}
			return false
		}
		var data io.WriteCloser
		if !step(userHome1AfterGreeting, func() error { return client.Mail(userHome1Sender) }) ||
			!step(userHome1AfterMailFrom, func() error { return client.Rcpt(userHome1Recipient) }) ||
			!step(userHome1AfterRecipient, func() error {
				var err error
				data, err = client.Data()
				return err
			}) {
			return boundAddr
		}
		if _, err := data.Write(message); err != nil {
			t.Fatal(err)
		}
		if err := data.Close(); err != nil {
			t.Fatalf("the private inbox did not accept the sealed SMTP delivery: %v", err)
		}
		if err := client.Quit(); err != nil {
			t.Fatalf("the private inbox did not acknowledge SMTP QUIT: %v", err)
		}
		select {
		case <-done:
			if serveErr != nil {
				t.Fatalf("the private SMTP session ended with an error: %v", serveErr)
			}
		case <-ctx.Done():
			t.Fatalf("the private SMTP session did not finish after QUIT: %v", ctx.Err())
		}
		t.Log("the private inbox accepted the sealed message and the SMTP session ended cleanly after QUIT")
		return nil
	}

	address := attempt(&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}, interruption)
	if address == nil {
		if interruption != "" {
			t.Fatalf("the SMTP transaction did not reach the selected interruption %s", interruption)
		}
		return false
	}
	reader, err := store.Open(userHome1Message)
	if reader != nil {
		reader.Close()
	}
	if !errors.Is(err, sidecar.ErrSidecarStoreAbsent) {
		t.Fatalf("the interrupted SMTP attempt left a visible receipt: %v", err)
	}
	t.Logf("HOME-1 %s lost the SMTP session and the loopback listener with no committed receipt", interruption)
	attempt(address, "")
	return true
}

// Seeds the shipped local recorder's run index and retry spool with one synthetic captured event.
func saveUserHome1Run(ctx context.Context, t testing.TB, local sidecar.SidecarStore, prompt string) sidecar.Id {
	t.Helper()
	settings := sidecar.DefaultSidecarSettings()
	runs, err := sidecar.NewRunStore(local, settings.Mcp, nil)
	if err != nil {
		t.Fatal(err)
	}
	runId := sidecar.NewId()
	if err := runs.Create(ctx, &sidecar.RunFile{RunId: runId, Harness: "codex", SessionIds: []string{"home1-field-notes"}}); err != nil {
		t.Fatal(err)
	}
	spool, err := sidecar.NewSpool(local, settings.Ingest)
	if err != nil {
		t.Fatal(err)
	}
	wire, err := proto.Marshal(&protocol.ContextBody{Prompts: []string{prompt}})
	if err != nil {
		t.Fatal(err)
	}
	if err := spool.Append(&sidecar.SpoolRecord{Kind: sidecar.SpoolRecordCapture, RunId: runId, Bytes: wire}); err != nil {
		t.Fatal(err)
	}
	return runId
}

// Reopens the run and consumes the fixture's single capture through a new offline spool reader.
func readUserHome1Run(ctx context.Context, t testing.TB, local sidecar.SidecarStore, runId sidecar.Id, prompt string) {
	t.Helper()
	settings := sidecar.DefaultSidecarSettings()
	runs, err := sidecar.NewRunStore(local, settings.Mcp, nil)
	if err != nil {
		t.Fatal(err)
	}
	run, err := runs.Get(runId)
	if err != nil || run == nil || run.Harness != "codex" || !slices.Equal(run.SessionIds, []string{"home1-field-notes"}) {
		t.Fatalf("the offline recorder did not open the saved run: %v", err)
	}
	spool, err := sidecar.NewSpool(local, settings.Ingest)
	if err != nil || spool.ByteCount() == 0 {
		t.Fatalf("the offline local capture spool was empty: %v", err)
	}
	count := 0
	if err := spool.Drain(ctx, func(_ sidecar.SpoolRecordId, record *sidecar.SpoolRecord) error {
		captured := &protocol.ContextBody{}
		if record.Kind != sidecar.SpoolRecordCapture || record.RunId != runId || proto.Unmarshal(record.Bytes, captured) != nil || !slices.Equal(captured.GetPrompts(), []string{prompt}) {
			return errors.New("the reopened run did not retain the exact captured prompt")
		}
		count++
		return nil
	}); err != nil || count != 1 {
		t.Fatalf("the offline reader must open one exact capture, got %d: %v", count, err)
	}
}

// Registers sample ciphertext from the real disk files and checks their raw data holds no plaintext marker.
func markUserHome1Ciphertext(t testing.TB, capture *sidecartest.PrivacyCapture, root string, networkId sidecar.Id, notes, mail string) {
	t.Helper()
	for _, name := range []string{userHome1Notes, userHome1Bundle, userHome1Message} {
		sealed, err := os.ReadFile(filepath.Join(root, "net", networkId.String(), userHome1Directory, name))
		const sampleSize = 32
		if err != nil || len(sealed) < 2*sampleSize || !bytes.HasPrefix(sealed, []byte("URSF")) || bytes.Contains(sealed, []byte(notes)) || bytes.Contains(sealed, []byte(mail)) {
			t.Fatalf("the local fixture's %s did not have the expected sealed disk bytes: %v", name, err)
		}
		start := (len(sealed) - sampleSize) / 2
		capture.Forbid("home1 disk ciphertext "+name, sealed[start:start+sampleSize])
	}
}

// Measures the regular files and volume directly. No Storage status surface is supplied by this fixture.
func reportUserHome1Disk(t testing.TB, files sidecar.SidecarStore, root string) {
	t.Helper()
	entries, err := files.List("")
	if err != nil || len(entries) != 3 {
		t.Fatalf("the reopened fixture has %d sealed files, want three: %v", len(entries), err)
	}
	var byteCount int64
	for _, entry := range entries {
		byteCount += entry.ByteCount
	}
	var volume unix.Statfs_t
	if err := unix.Statfs(root, &volume); err != nil || volume.Bavail == 0 || byteCount <= 0 {
		t.Fatalf("measure the fixture's sealed bytes and available disk space: %v", err)
	}
	t.Logf("the fixture files occupy %d bytes on a volume with %d available bytes", byteCount, uint64(volume.Bavail)*uint64(volume.Bsize))
}

// Scans the hosted capture for the scenario's named private markers and sample ciphertext.
func checkUserHome1HostedPayloads(t testing.TB, capture *sidecartest.PrivacyCapture, stores *sidecart3.CaptureStoresReport) {
	t.Helper()
	for _, finding := range capture.Scan() {
		storeItem := finding.Class == sidecartest.PrivacyClassObject || finding.Class == sidecartest.PrivacyClassRedis || finding.Class == sidecartest.PrivacyClassPostgres
		if strings.HasPrefix(finding.Needle, "home1 ") || (storeItem && finding.NeedleKind == "refused") {
			t.Fatalf("a local payload was found or the privacy capture could not read a source in %s", finding.Class)
		}
	}
	objects, keys, rows := stores.Counts()
	if keys == 0 || rows == 0 || len(stores.Errors()) != 0 {
		t.Fatal("the private hosted stores did not provide a complete observation of this fixture")
	}
	t.Logf("the hosted scan read %d objects, %d Redis keys and %d Postgres rows without finding the fixture's local payloads", objects, keys, rows)
}
