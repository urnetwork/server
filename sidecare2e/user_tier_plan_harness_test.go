//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// TIER-22's connected harness (INTEGRATION.md section 7.10): Sam attaches a Claude Code session to his Community network
// and one to his Pro network. Both plans keep their content on a device of his (entry 23), here a NAS on each network.
// Sam's phone reads what each session recorded there, and api, evs and gkm hold none of it.

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

const (
	userTierPlanNotePath   = "notes.txt"
	userTierPlanNoteBefore = "Initial notes\n"
	// How long a crowded host may take to start ur.
	userTierPlanHarnessStart = time.Minute
)

// TIER-22's connected harness: a Claude Code session works on Sam's Community network as on his Pro one, and goes on
// once that one is on Community too.
func TestE2eUserTier22Harness(t *testing.T) {
	requireUserSdkFixture(t)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	executable, err := filepath.EvalSymlinks(requireUserTierStorageCli(t))
	if err != nil || filepath.Base(executable) != "ur" {
		t.Fatalf("locate the fixture's ur: %s, %v", executable, err)
	}
	closing := newTierClose(t, "TIER-22", false)
	run := readUserTierStorageQualification(t, "TIER-22")
	e2eTestEnv().Run(t, func(t testing.TB) {
		runUserTier22Harness(t, closing, executable, git, run)
	})
	run.report(t)
}

// One of Sam's networks, with the harness attached at its laptop.
type userTierPlanHarness struct {
	*userVariantWorld
	privacy *userVariantPrivacy
	closing *caseClose
	laptop  *sidecar.Sidecar
	writer  *sidecar.SidecarRecord
	reader  *sidecar.RecordReader
	vaultId sidecar.Id
	harness *userRecordHarness
	// what the notes hold
	note string
}

// Sam's devices on network, and ur's install run at the laptop.
func newUserTierPlanHarness(ctx context.Context, t testing.TB, closing *caseClose, network *userVariantWorld, privacy *userVariantPrivacy, executable, git string) *userTierPlanHarness {
	t.Helper()
	settings := network.Settings
	settings.OpenApp = nil
	network.OpenDevices(ctx, t)
	settings.OpenApp = func(t testing.TB, laptop *userSdkPhone) *sdk.Sidecar {
		laptop.settings.HostClass = sdk.SidecarHostClassDesktop
		return openUserSdkApp(t, laptop)
	}
	laptop, phone := network.AddPhone(ctx, t).app.Core(), network.Phone.app.Core()

	memberId := network.Network.MemberId()
	// Sam's app makes his record vault as it opens, and his records go to that one, a member's earliest
	var vaultId sidecar.Id
	var key *sidecar.EvsRepoKey
	for _, device := range []*sidecar.Sidecar{phone, laptop} {
		name, config := "phone", device.ConfigFollower().Client()
		if device == laptop {
			name = "laptop"
		}
		awaitPassiveVaultT3(t, ctx, "Sam's record vault on the "+name, func(ctx context.Context) (bool, error) {
			if err := config.CatchUp(ctx); err != nil {
				return false, err
			}
			var ok bool
			vaultId, ok = sidecar.NewRecordAuthView(config.State()).Vault(memberId)
			return ok, nil
		})
		var held *sidecar.EvsRepoKey
		awaitPassiveVaultT3(t, ctx, "the vault's key on the "+name, func(ctx context.Context) (bool, error) {
			// a device asks for a key it does not hold when it names its own stream there
			_, err := device.EvsClient().Repo(vaultId).RefIdOf(ctx, sidecar.RecordStreamRefName(device.Identity().SidecarId))
			if err != nil && !errors.Is(err, sidecar.ErrGkmUnavailable) && !errors.Is(err, sidecar.ErrGkmKeyMissing) {
				return false, err
			}
			held = device.GkmHeldKey(vaultId, 1)
			return err == nil && held != nil, nil
		})
		if key != nil && (held.GroupId() != key.GroupId() || !bytes.Equal(held.Commitment(), key.Commitment())) {
			t.Fatal("Sam's laptop and phone hold different keys of his vault")
		}
		key = held
	}
	writer, err := laptop.Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.BindMemberReplica(laptop.ConfigFollower().Client(), laptop.EvsClient()); err != nil {
		t.Fatal(err)
	}
	if err := writer.PrepareDirectWrites(ctx); err != nil {
		t.Fatalf("prepare the laptop's record stream: %v", err)
	}
	record, err := phone.Record()
	if err != nil {
		t.Fatal(err)
	}

	project := newUserRestoreWorktree(ctx, t, git, map[string]string{userTierPlanNotePath: userTierPlanNoteBefore})
	device := sidecar.DefaultSidecarSettings()
	device.LocalSettings.FirstPort = 0
	harness := newUserRecordHarnessOn(ctx, t, executable, project, git, laptop, device)
	// ur holds each hook to its own bound and says when the daemon missed it, which fails the hook here; how fast this
	// host starts ur is no part of the case
	harness.startAllowance = userTierPlanHarnessStart
	harness.install(ctx, t)
	return &userTierPlanHarness{
		userVariantWorld: network, privacy: privacy, closing: closing, laptop: laptop, writer: writer, reader: record.Reader(), vaultId: vaultId,
		harness: harness, note: userTierPlanNoteBefore,
	}
}

// Holds the network's tier as the database has it.
func (self *userTierPlanHarness) checkTier(ctx context.Context, t testing.TB, want model.NetworkTier) {
	t.Helper()
	if tier := model.NetworkTierOfFresh(ctx, self.Network.NetworkId); tier != want {
		t.Fatalf("Sam's network is on %s, not %s", tier, want)
	}
}

// One session: Sam's prompt, an edit to his notes, and a note the model leaves through ur's MCP server. The phone opens
// all three from what the laptop signed.
func (self *userTierPlanHarness) session(ctx context.Context, t testing.TB, sessionId string, outage func(network *userTierPlanHarness)) {
	t.Helper()
	harness := self.harness
	prompt := "Update the notes. " + self.privacy.Canary(sessionId+" prompt")
	note := self.privacy.Canary(sessionId+" notes") + "\n"
	recall := "The notes are written. " + self.privacy.Canary(sessionId+" recall")
	harness.hook(ctx, t, sessionId, "SessionStart", map[string]any{"source": "startup", "model": "recorded-model"})
	harness.hook(ctx, t, sessionId, "UserPromptSubmit", map[string]any{"prompt": prompt})
	runId := harness.run(ctx, t, sessionId).RunId
	edit := map[string]any{"tool_name": "Write", "tool_use_id": "toolu_" + sessionId, "tool_input": map[string]any{
		"file_path": filepath.Join(harness.project, userTierPlanNotePath), "content": note,
	}}
	harness.hook(ctx, t, sessionId, "PreToolUse", edit)
	userRestoreWriteFile(t, harness.project, userTierPlanNotePath, note)
	harness.hook(ctx, t, sessionId, "PostToolUse", edit)
	outage(self)

	relay := harness.openRelay(ctx, t)
	defer relay.Close()
	var reply userRecordRecallReply
	readUserRecordMcp(ctx, t, relay, "record_append", map[string]any{"kind": "note", "text": recall}, &reply)
	noteId, err := sidecar.ParseId(reply.EntryId)
	if err != nil || reply.Log != sidecar.EvsKeyId(self.vaultId) {
		t.Fatalf("ur answered the model's note with %+v: %v", reply, err)
	}
	harness.hook(ctx, t, sessionId, "SessionEnd", map[string]any{"reason": "prompt_input_exit"})

	if err := self.writer.Flush(ctx); err != nil {
		t.Fatalf("keep the session on Sam's NAS: %v", err)
	}
	if err := self.reader.Sync(ctx, self.vaultId); err != nil {
		t.Fatalf("read the session on Sam's phone: %v", err)
	}
	// no secret is planted in these sessions, so the reader's scan looks for the harness's own token
	entries := readUserRecordRunEntries(t, self.reader.Entries(self.vaultId), runId, self.laptop.Identity().SidecarId, harness.telemetryToken)
	_, endSeq := checkUserRecordSessionEvents(t, entries, sessionId, "startup", prompt)
	checkUserRecordExactEdit(t, entries, userTierPlanNotePath, self.note, note)
	checkUserRecordClosedCoverage(t, entries, runId, endSeq, sidecar.RecordCoverageSourceHooks, "")
	index := slices.IndexFunc(entries, func(entry *sidecar.RecordReadEntry) bool { return entry.EntryId == noteId })
	body := &protocol.CoordinationBody{}
	if index < 0 || entries[index].Kind() != sidecar.RecordKindNote || proto.Unmarshal(entries[index].Body, body) != nil || body.GetText() != recall {
		t.Fatalf("Sam's phone does not show the model's note in the run: %d of %d entries", index, len(entries))
	}
	// the three above, as the phone opened them
	self.closing.Screens().Showed(self.Network.Name+"'s phone", sessionId, strings.Join([]string{prompt, note, body.GetText()}, "\n"))
	self.note = note
}

// Sam buys Pro, which keeps its storage on his own devices as Community does, and Community's rules with it: his first
// device may enroll on Pro (the owner, 2026-12-22).
func buyUserTierPlanPro(ctx context.Context, t testing.TB, network *userVariantWorld) {
	t.Helper()
	networkId := network.Network.NetworkId
	if err := network.World.VerifyNetwork(ctx, &WorldNetwork{T3Network: network.Network}, true, nil); err != nil {
		t.Fatal(err)
	}
	model.Testing_ExpireNetworkTierCache(ctx, networkId)
	if plan := model.GetNetworkStoragePlan(ctx, networkId); plan.Tier != model.NetworkTierPro || plan.Hosted || plan.OnCredits {
		t.Fatalf("Sam's Pro network stores as %+v", plan)
	}
}

// See the file's comment.
func runUserTier22Harness(t testing.TB, closing *caseClose, executable, git string, run *userTierStorageQualification) {
	t.Helper()
	privacy := newUserVariantPrivacy(t)
	settings := DefaultUserVariantSettings(userVariantStore)
	settings.Laptop = false
	home := newUserVariantBase(t, settings)
	ctx, cancel := home.World.StepContext(t.Context(), 9*time.Minute)
	defer cancel()
	home.SignUp(ctx, t)
	community := newUserTierPlanHarness(ctx, t, closing, home, privacy, executable, git)

	// Sam's second network, on the same services
	second := *home
	second.Phone, second.Nas, second.mailbox = nil, nil, newUserStart1SignupMailbox(t)
	second.SignUp(ctx, t)
	buyUserTierPlanPro(ctx, t, &second)
	pro := newUserTierPlanHarness(ctx, t, closing, &second, privacy, executable, git)
	community.checkTier(ctx, t, model.NetworkTierFree)
	pro.checkTier(ctx, t, model.NetworkTierPro)

	// In a chaos run, the NAS restarts under each session.
	outage := func(network *userTierPlanHarness) {
		if run == nil || !run.chaos {
			return
		}
		network.Nas.Stop()
		network.Nas.Start(ctx, t)
		network.Nas.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
		run.faults++
	}
	community.session(ctx, t, "sam-home-session", outage)
	pro.session(ctx, t, "sam-pro-session", outage)

	// Sam's Pro ends, and the pass past its fourteen days of grace leaves his harness as it was
	now := server.NowUtc()
	if err := worldEndQuotaProBalance(ctx, pro.Network.NetworkId, now.Add(-20*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if result, err := model.ApplyNetworkDowngrades(ctx, now, nil); err != nil || result.ErrorCount != 0 {
		t.Fatalf("apply Sam's step down to Community: %+v, %v", result, err)
	}
	pro.checkTier(ctx, t, model.NetworkTierFree)
	pro.session(ctx, t, "sam-pro-after", outage)

	for _, network := range []*userTierPlanHarness{community, pro} {
		if tip := network.HostedTip(ctx, t); tip != 0 {
			t.Fatalf("api holds a log to %d of a network Sam's NAS keeps", tip)
		}
		closing.keepsItsOwnStore(network.Network, []sidecar.Id{
			network.Nas.Binding.SidecarId, network.laptop.Identity().SidecarId, network.Phone.app.Core().Identity().SidecarId,
		}, network.vaultId)
	}
	if held := append(home.Ingress.Calls("", "evs", ""), home.Ingress.Calls("", "gkm", "")...); len(held) != 0 {
		t.Fatalf("the hosted store took %d requests of networks Sam's NAS keep", len(held))
	}
	privacy.Check(ctx, t)
	closing.finish(ctx, t)
}
