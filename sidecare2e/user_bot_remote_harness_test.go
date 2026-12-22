//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// BOT-5 uses the desktop's native daemon, Harness and signed EVS approval
// channel. The in-process attach dispatcher stands in for the device remote
// accessor and the browser Worker. Each representative device has its own
// signed admission and approval view in the private hosted world.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userBot5AgentName = "dana-rehearsal"
	userBot5Path      = "AGENTS.md"
	userBot5Before    = "# Rehearsal\n"
	userBot5After     = "# Rehearsal\nUse the blue rehearsal checklist.\n"
	userBot5Prompt    = "Read the rehearsal plan."
	userBot5Steer     = "Save the blue rehearsal checklist note."
	userBot5Follow    = "Confirm the rehearsal note."
	userBot5Cap       = "Run the bounded rehearsal checklist."
	userBot5ToolId    = "write-rehearsal-note"
	userBot5TurnLimit = 4
	userBot5VaultPath = "fixtures/rehearsal.txt"
	userBot5VaultNote = "Dana's private fixture rehearsal note."
)

// Dana's phone and the browser representative control one open desktop run.
// The approval uses the SDK's signed vault channel while the phone link drops.
func TestE2eUserBot5(t *testing.T) {
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		model := newUserBotFileModel(t, nil)
		sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
		world, space := newUserSdkWorld(t)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()

		settings := DefaultWorldTeamSettings()
		settings.Name = "dana-bot5"
		settings.OwnerDeviceCount = 1
		settings.Tags = nil
		settings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			t.Fatal(err)
		}
		desktop := team.Owner.Devices()[0]
		core := desktop.Sidecar()
		if _, err := team.SaveAclPolicy(ctx, desktop, `{"evidenceDefault":["device"]}`); err != nil {
			t.Fatalf("configure the desktop's device approval policy: %v", err)
		}
		root := strings.TrimPrefix(team.Owner.Root, "Bearer ")
		phone := openUserSdkPhoneWithRoot(ctx, t, space, root, sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, desktop, phone.app)
		page := openUserSdkPhoneWithRoot(ctx, t, space, root, sdk.SidecarComponentEvs)
		defer page.close(t)
		if page.app.Core().Identity().SidecarId == phone.app.Core().Identity().SidecarId {
			t.Fatal("the phone and browser representative share an identity")
		}
		admitUserBot5Page(ctx, t, phone.app, page.app, team.Owner.MemberId)
		if err := desktop.Follower().Client().CatchUp(ctx); err != nil {
			t.Fatal(err)
		}

		vaultId, err := createWorldMemberVault(ctx, team.WorldNetwork)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := core.EvsClient().Repo(vaultId).Write(ctx, &sidecar.EvsWriteArgs{
			Path: userBot5VaultPath, Content: strings.NewReader(userBot5VaultNote), Size: int64(len(userBot5VaultNote)),
		}); err != nil {
			t.Fatalf("write the signed private vault witness: %v", err)
		}
		repo, err := team.CreateRepo(ctx, desktop, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := team.Grant(ctx, desktop, repo.RepoId(), team.Owner.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
			t.Fatal(err)
		}
		seed, err := repo.Write(ctx, &sidecar.EvsWriteArgs{
			Path: userBot5Path, Content: strings.NewReader(userBot5Before), Size: int64(len(userBot5Before)),
		})
		if err != nil || seed == nil {
			t.Fatalf("seed the shared rehearsal file: %v", err)
		}
		writer, err := core.Record()
		if err != nil {
			t.Fatal(err)
		}
		if err := writer.BindMemberReplica(desktop.Follower().Client(), core.EvsClient()); err != nil {
			t.Fatal(err)
		}
		if err := writer.PrepareDirectWrites(ctx); err != nil {
			t.Fatal(err)
		}
		gate, err := world.InstallApprovalGate(ctx, desktop)
		if err != nil {
			t.Fatal(err)
		}
		phoneRecord := userBot5ApprovalReplica(ctx, t, phone.app, desktop, vaultId)
		pageRecord := userBot5ApprovalReplica(ctx, t, page.app, desktop, vaultId)

		firstStall, followStall := scriptUserBot5Turns(t, model, repo.RepoId(), seed.PathVersion)
		defer firstStall.Release()
		defer followStall.Release()
		if err := core.SetInferLocalEngine(model); err != nil {
			t.Fatal(err)
		}
		harness, err := core.Harness()
		if err != nil {
			t.Fatal(err)
		}
		workspace := t.TempDir()
		harness.SetHost(userBotFileWorkspace(workspace))
		agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{
			Name: userBot5AgentName, Model: computetest.ScriptedModelDefaultName,
			Tools: []string{"read", sidecar.HarnessToolEvsWrite}, MaxTurnCount: userBot5TurnLimit,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer agent.Close()
		writeUserBot5WorkspaceNote(t, workspace)
		daemon := startUserBot5Daemon(ctx, t, desktop, agent)
		witness, err := daemon.dial(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer witness.Close()
		readUserBot5OwnDesktop(ctx, t, phone.app, desktop, agent.Name())

		// Both independent signed device sessions stay attached to the same desktop.
		phoneLink := requireUserBot5Attach(ctx, t, daemon, phone.app.Core())
		defer phoneLink.close(t)
		pageLink := requireUserBot5Attach(ctx, t, daemon, page.app.Core())
		defer pageLink.close(t)
		for _, link := range []*userBot5Attach{phoneLink, pageLink} {
			var listed []sidecar.HarnessAgentReply
			link.call(t, sidecar.HarnessRpcListAgents, nil, &listed)
			if len(listed) != 1 || listed[0].Name != agent.Name() || listed[0].Agent != agent.Id().String() ||
				listed[0].Run != agent.Run().Id().String() || listed[0].Created {
				t.Fatal("the attached views did not discover the existing desktop run")
			}
		}

		controlUserBot5Run(t, phoneLink, agent, sidecar.HarnessRpcPrompt, userBot5Prompt, sidecar.HarnessPromptStarted)
		waitUserBot5Stall(ctx, t, firstStall, "the first desktop model turn")
		controlUserBot5Run(t, phoneLink, agent, sidecar.HarnessRpcSteer, userBot5Steer, sidecar.HarnessPromptQueued)
		controlUserBot5Run(t, pageLink, agent, sidecar.HarnessRpcFollowUp, userBot5Follow, sidecar.HarnessPromptQueued)
		phoneRead := &userBot5Cursor{}
		pageRead := &userBot5Cursor{}
		phoneRead.take(t, phoneLink, agent)
		pageRead.take(t, pageLink, agent)
		if phoneRead.after == 0 || len(phoneRead.events) == 0 || phoneRead.after != pageRead.after {
			t.Fatal("both devices did not see the first desktop events")
		}
		droppedAt := phoneRead.after
		phoneLink.close(t)
		firstStall.Release()

		approvalId := awaitUserBot5DesktopApproval(ctx, t, daemon, witness, writer)
		rehearsal := readUserBot5File(ctx, t, repo)
		if rehearsal.info.Version != seed.PathVersion || rehearsal.body != userBot5Before {
			t.Fatal("the native tool changed the shared work before an approval")
		}
		// The live viewer sees normal run events while the private approval
		// comes from an independently bound signed record.
		pageRead.take(t, pageLink, agent)
		for _, record := range []*sidecar.SidecarRecord{phoneRecord, pageRecord} {
			if err := record.Reader().Sync(ctx, vaultId); err != nil {
				t.Fatalf("read the pending signed approval on an independent device: %v", err)
			}
		}
		approveUserBot5Change(ctx, t, phone.app, page.app, phoneRecord, pageRecord, writer, gate,
			agent, approvalId, repo.RepoId(), seed.PathVersion)
		waitUserBot5Stall(ctx, t, followStall, "the browser's queued follow-up")
		rehearsal = readUserBot5File(ctx, t, repo)
		if rehearsal.info.Version != seed.PathVersion+1 || rehearsal.body != userBot5After ||
			rehearsal.info.SignerSidecarId != core.Identity().SidecarId {
			t.Fatal("the approved effect was not one signed desktop write")
		}

		reconnected := requireUserBot5Attach(ctx, t, daemon, phone.app.Core())
		defer reconnected.close(t)
		phoneRead.take(t, reconnected, agent)
		if phoneRead.after <= droppedAt || !agent.Running() {
			t.Fatal("the phone did not resume past its saved cursor while the same desktop run was active")
		}
		controlUserBot5Run(t, reconnected, agent, sidecar.HarnessRpcAbort, "", sidecar.HarnessPromptAborted)
		if err := agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		total := readUserBot5DesktopEvents(ctx, t, daemon, witness)
		until := total.Next
		phoneRead.through(t, reconnected, agent, until)
		pageRead.through(t, pageLink, agent, until)
		assertUserBot5Replay(t, total.Events, phoneRead.events, pageRead.events)
		requireUserBot5Settlement(t, phoneRead.events, true, "")

		// The model keeps asking for a harmless read until the desktop's
		// configured turn cap stops it. Neither viewer selects its tools.
		controlUserBot5Run(t, pageLink, agent, sidecar.HarnessRpcPrompt, userBot5Cap, sidecar.HarnessPromptStarted)
		if err := agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		final := readUserBot5DesktopEvents(ctx, t, daemon, witness)
		before := len(pageRead.events)
		pageRead.through(t, pageLink, agent, final.Next)
		requireUserBot5Settlement(t, pageRead.events[before:], false, sidecar.HarnessStopMaxTurns)
		assertUserBot5Model(t, model, agent)
	})
}

// The phone signs the approval for the browser representative's new device.
func admitUserBot5Page(ctx context.Context, t testing.TB, phone, page *sdk.Sidecar, memberId sidecar.Id) {
	t.Helper()
	core := page.Core()
	identity := core.Identity()
	if identity == nil {
		t.Fatal("the browser representative did not enroll an identity")
	}
	// The SDK can report Online before its follower has verified and stored
	// the first-use genesis. The phone needs that anchor's safety number.
	var number string
	awaitPassiveVaultT3(t, ctx, "the browser representative's anchored safety number", func(context.Context) (bool, error) {
		got, err := core.SafetyNumber()
		if errors.Is(err, sidecar.ErrSidecarStoreAbsent) {
			if follower := core.ConfigFollower(); follower != nil {
				status := follower.Status()
				if status.State == sidecar.SidecarConfigFollowerRefused || status.State == sidecar.SidecarConfigFollowerClosed {
					return false, fmt.Errorf("the browser representative's config follower is %s (%s)", status.State, status.Reason)
				}
			}
			return false, nil
		}
		if err != nil {
			return false, err
		}
		current := core.Identity()
		if got == "" || current == nil || current.SidecarId != identity.SidecarId || current.NetworkId != identity.NetworkId ||
			!bytes.Equal(current.IdentityPublicKey, identity.IdentityPublicKey) {
			return false, errors.New("the browser representative did not produce a safety number for its enrolled identity")
		}
		number = got
		return true, nil
	})
	id, err := phone.Core().OpenAdmission(&sidecar.SidecarAdmissionRequest{
		SidecarId: identity.SidecarId, MemberId: memberId, IdentityPublicKey: identity.IdentityPublicKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	approvals := phone.GetApprovals()
	item := awaitUserRecordApprovalItem(ctx, t, approvals, id)
	if item.Kind != sdk.SidecarApprovalKindAdmission || item.SidecarId == nil || item.SidecarId.String() != identity.SidecarId.String() ||
		item.SafetyNumber != number || core.Admitted() {
		t.Fatal("the phone did not show the pending device and its matching safety number")
	}
	s12SdkResult(ctx, t, "approve Dana's compared second device on the phone", func(callback sdk.SidecarResultCallback) {
		approvals.Decide(item.ApprovalId, sdk.SidecarDecisionApprove, callback)
	})
	if _, err := core.ConfigFollower().WaitStanding(ctx); err != nil {
		t.Fatalf("the phone-approved device did not follow Dana's signed Team: %v", err)
	}
}

// Binds an enrolled device to the same signed vault and waits through its genuine generation delivery.
func userBot5ApprovalReplica(ctx context.Context, t testing.TB, app *sdk.Sidecar, desktop *sidecart3.T3Device, vaultId sidecar.Id) *sidecar.SidecarRecord {
	t.Helper()
	core := app.Core()
	client := core.ConfigFollower().Client()
	if _, err := client.WaitFor(ctx, desktop.Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatal(err)
	}
	evs := core.EvsClient()
	if evs == nil {
		t.Fatal("the enrolled SDK device has no verified EVS replica")
	}
	record, err := core.Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := record.BindMemberReplica(client, evs); err != nil {
		t.Fatal(err)
	}
	awaitPassiveVaultT3(t, ctx, "the hosted approval vault's signed generation", func(ctx context.Context) (bool, error) {
		var data bytes.Buffer
		info, err := evs.Repo(vaultId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: userBot5VaultPath, Fresh: true}, &data)
		if errors.Is(err, sidecar.ErrGkmUnavailable) || errors.Is(err, sidecar.ErrGkmKeyMissing) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if info == nil || info.SignerSidecarId != desktop.Sidecar().Identity().SidecarId || data.String() != userBot5VaultNote {
			return false, errors.New("the SDK device did not open the desktop's signed private vault witness")
		}
		return true, nil
	})
	return record
}

// A signed device listing and signed agent card identify the live desktop.
func readUserBot5OwnDesktop(ctx context.Context, t testing.TB, app *sdk.Sidecar, desktop *sidecart3.T3Device, agentName string) {
	t.Helper()
	core := desktop.Sidecar()
	desktopId := core.Identity().SidecarId
	registered, err := core.ResolveAgentId(agentName)
	if err != nil {
		t.Fatal(err)
	}
	// First registration may have just created the member-wide agents repo.
	// Wait for the desktop's signed position before opening any card.
	waitCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	desktopConfig := desktop.Follower().Client()
	if err := desktopConfig.CatchUp(waitCtx); err != nil {
		t.Fatalf("read the desktop's configuration after registering its agent: %v", err)
	}
	pin := desktopConfig.Pin()
	state, err := app.Core().ConfigFollower().Client().WaitFor(waitCtx, pin.GetVersion())
	if err != nil || state == nil || !state.OnChain(pin) {
		t.Fatalf("the phone did not verify the desktop's signed agent registration position %d: %v", pin.GetVersion(), err)
	}
	devices := app.GetApprovals().GetDevices()
	if devices == nil {
		t.Fatal("the phone did not open its signed device listing")
	}
	found := false
	for index := range devices.Len() {
		device := devices.Get(index)
		if device.SidecarId != nil && device.SidecarId.String() == desktopId.String() && device.State == sdk.SidecarDeviceLive {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("Dana's phone did not discover the admitted desktop")
	}
	client, err := app.Core().AgentsClient()
	if err != nil {
		t.Fatal(err)
	}
	awaitPassiveVaultT3(t, ctx, "the desktop's signed agent card", func(ctx context.Context) (bool, error) {
		view, err := client.Card(ctx, sidecar.AgentName(agentName))
		if errors.Is(err, sidecar.ErrAgentCardAbsent) || errors.Is(err, sidecar.ErrGkmUnavailable) || errors.Is(err, sidecar.ErrGkmKeyMissing) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if view == nil || view.Card == nil || string(view.Name) != agentName || view.WriterSidecarId != desktopId ||
			view.Card.SidecarId != desktopId || view.Card.AgentId != registered {
			return false, errors.New("the agent card belongs to a different desktop")
		}
		return true, nil
	})
}

// A local script pauses two turns so the fixture can steer, disconnect and abort them deterministically.
func scriptUserBot5Turns(t testing.TB, model *computetest.ScriptedModel, repoId sidecar.Id, version uint64) (*computetest.ScriptedStall, *computetest.ScriptedStall) {
	t.Helper()
	first, follow := computetest.NewScriptedStall(1), computetest.NewScriptedStall(1)
	payload, err := json.Marshal(map[string]any{"repo": repoId.String(), "path": userBot5Path, "content": userBot5After, "base_version": version})
	if err != nil {
		t.Fatal(err)
	}
	turns := []*computetest.ScriptedTurn{
		{Match: &computetest.ScriptedMatch{UserText: userBot5Prompt}, Text: []string{"Checking the note."}, Stall: first},
		{Match: &computetest.ScriptedMatch{UserText: userBot5Steer}, ToolCalls: []*computetest.ScriptedToolCall{{
			Id: userBot5ToolId, Name: sidecar.HarnessToolEvsWrite, Arguments: string(payload),
		}}},
		{Match: &computetest.ScriptedMatch{ToolCallId: userBot5ToolId, ToolResultText: "written"}, Text: []string{"The note is saved."}},
		{Match: &computetest.ScriptedMatch{UserText: userBot5Follow}, Text: []string{"Reviewing the saved note."}, Stall: follow},
	}
	for index := range userBot5TurnLimit {
		match := &computetest.ScriptedMatch{UserText: userBot5Cap}
		if index != 0 {
			match = &computetest.ScriptedMatch{ToolCallId: fmt.Sprintf("cap-read-%d", index-1), ToolResultText: "fixture checklist"}
		}
		turns = append(turns, &computetest.ScriptedTurn{Match: match, ToolCalls: []*computetest.ScriptedToolCall{{
			Id: fmt.Sprintf("cap-read-%d", index), Name: "read", Arguments: `{"path":"checklist.txt"}`,
		}}})
	}
	if err := model.Script(turns...); err != nil {
		t.Fatal(err)
	}
	return first, follow
}

// Seeds one harmless local file for the desktop's ordinary read tool.
func writeUserBot5WorkspaceNote(t testing.TB, directory string) {
	t.Helper()
	entries, err := os.ReadDir(directory)
	if err != nil || len(entries) != 1 || !entries[0].IsDir() {
		t.Fatalf("find the desktop's allocated agent workspace: %v", err)
	}
	if err := os.WriteFile(filepath.Join(directory, entries[0].Name(), "checklist.txt"), []byte("fixture checklist\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Waits for a particular scripted desktop turn to reach its pause.
func waitUserBot5Stall(ctx context.Context, t testing.TB, stall *computetest.ScriptedStall, label string) {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	select {
	case <-stall.Reached():
	case <-waitCtx.Done():
		t.Fatalf("%s did not reach its fixture pause: %v", label, waitCtx.Err())
	}
}

// One ordinary fresh EVS read of the fixture's shared file.
type userBot5File struct {
	info *sidecar.EvsFileInfo
	body string
}

func readUserBot5File(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo) userBot5File {
	t.Helper()
	var data bytes.Buffer
	info, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: userBot5Path, Fresh: true}, &data)
	if err != nil || info == nil {
		t.Fatalf("read the actual shared rehearsal file: %v", err)
	}
	return userBot5File{info: info, body: data.String()}
}

// The native daemon's Unix listener and enrolled desktop.
type userBot5Daemon struct {
	path    string
	desktop *sidecart3.T3Device
	agent   sidecar.HarnessAgent
	network string
}

// Installs the shipped Harness methods on the ordinary local daemon.
func startUserBot5Daemon(ctx context.Context, t testing.TB, desktop *sidecart3.T3Device, agent sidecar.HarnessAgent) *userBot5Daemon {
	t.Helper()
	home, err := os.MkdirTemp("/tmp", "ur-bot5-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(home); err != nil {
			t.Error(err)
		}
	})
	path := filepath.Join(home, "d.sock")
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: "bot5", Home: home, StateDirectory: home, Version: sidecar.Version, SocketPath: path,
		Local: sidecar.DefaultSidecarSettings().LocalSettings,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.AddSidecar(desktop.Sidecar().Identity().NetworkId, desktop.Sidecar()); err != nil {
		daemon.Close()
		t.Fatal(err)
	}
	for _, method := range sidecar.HarnessDaemonMethods() {
		if err := daemon.RegisterMethod(method); err != nil {
			daemon.Close()
			t.Fatal(err)
		}
	}
	finished := make(chan error, 1)
	go func() { finished <- daemon.Run() }()
	t.Cleanup(func() {
		daemon.Close()
		if err := <-finished; err != nil {
			t.Errorf("close the desktop Harness daemon: %v", err)
		}
	})
	return &userBot5Daemon{path: path, desktop: desktop, agent: agent, network: desktop.Sidecar().Identity().NetworkId.String()}
}

// Connects with the ordinary local daemon protocol over the private Unix socket.
func (self *userBot5Daemon) dial(ctx context.Context) (*sidecar.DaemonClient, error) {
	return sidecar.DialDaemon(ctx, self.path, &sidecar.DaemonHello{
		Version: sidecar.Version, Mode: sidecar.DaemonModeControl, Pid: int64(os.Getpid()),
	})
}

// The existing daemon event window is the authoritative source for both views.
func (self *userBot5Daemon) events(ctx context.Context, client *sidecar.DaemonClient, after uint64, wait time.Duration) (*sidecar.HarnessEventsReply, error) {
	var reply sidecar.HarnessEventsReply
	err := client.Call(ctx, sidecar.HarnessDaemonMethodEvents,
		&sidecar.HarnessEventsParams{Network: self.network, Agent: self.agent.Id().String(), After: after, WaitMs: wait.Milliseconds()}, true, &reply)
	return &reply, err
}

var errUserBot5OtherMember = errors.New("the device is not a consented device of this desktop's member")

// The fixture's transport ends here. The shipped verifier checks a fresh,
// session-bound origin using the key from the receiving desktop's signed log.
func userBot5AttachHeader(daemon *userBot5Daemon, peer *sidecar.Sidecar) (*sidecar.HarnessAttachHeader, error) {
	identity := peer.Identity()
	if identity == nil {
		return nil, sidecar.ErrSidecarNoIdentity
	}
	var exchangeHash [sha256.Size]byte
	if _, err := rand.Read(exchangeHash[:]); err != nil {
		return nil, err
	}
	desktopId := daemon.desktop.Sidecar().Identity().SidecarId
	statement, err := sidecar.NewHarnessAttachOrigin(&sidecar.HarnessAttachOriginArgs{
		NetworkId: identity.NetworkId, SidecarId: identity.SidecarId, DeviceSidecarId: desktopId, Mode: sidecar.HarnessAttachModeCarried,
		ExchangeHash: exchangeHash[:], Origin: sidecar.HarnessPersonOrigin(),
	})
	if err != nil {
		return nil, err
	}
	signed, err := peer.SignHarnessAttachOrigin(statement)
	if err != nil {
		return nil, err
	}
	state := daemon.desktop.Follower().VerifiedState()
	header, err := sidecar.VerifyHarnessAttachOrigin(signed, ed25519.PublicKey(state.IdentityKey(identity.SidecarId)), &sidecar.HarnessAttachExpect{
		NetworkId: daemon.desktop.Sidecar().Identity().NetworkId, SidecarId: identity.SidecarId, DeviceSidecarId: desktopId, ExchangeHash: exchangeHash[:],
	})
	if err != nil {
		return nil, err
	}
	row := state.SidecarRow(header.SidecarId)
	acl, err := state.Acl()
	if err != nil {
		return nil, err
	}
	memberId := daemon.desktop.MemberId
	if row == nil || row.GetRevokedAt() != 0 || len(row.GetTagIds()) != 0 || !bytes.Equal(row.GetMemberId(), memberId.Bytes()) ||
		!acl.ConsentedFor(header.SidecarId, memberId) || header.Origin == nil || header.Origin.Kind != sidecar.HarnessOriginPerson {
		return nil, errUserBot5OtherMember
	}
	return header, nil
}

// One fixture attachment, with a separate byte stream and local daemon session.
type userBot5Attach struct {
	codec *sidecar.HarnessRpcCodec
	done  chan error
	stop  func() bool
	once  sync.Once
}

// Runs the shipped codec at both ends of the in-process byte stream.
func openUserBot5Attach(ctx context.Context, daemon *userBot5Daemon, peer *sidecar.Sidecar) (*userBot5Attach, error) {
	header, err := userBot5AttachHeader(daemon, peer)
	if err != nil {
		return nil, err
	}
	left, right := sidecar.NewHarnessAttachPipe(header, nil)
	codec := sidecar.NewHarnessRpcCodec(left, sidecar.HarnessRpcCaller, nil)
	receiver := sidecar.NewHarnessRpcCodec(right, sidecar.HarnessRpcReceiver, nil)
	finished := make(chan error, 1)
	go func() { finished <- serveUserBot5Attach(ctx, daemon, receiver) }()
	cancelClose := context.AfterFunc(ctx, func() { codec.Close() })
	hello := sidecar.NewHarnessRpcHelloArgs(sidecar.HarnessRpcModeManage, sidecar.HarnessRpcHarnessUr)
	if _, err := codec.Hello(hello); err != nil {
		codec.Close()
		<-finished
		cancelClose()
		return nil, err
	}
	return &userBot5Attach{codec: codec, done: finished, stop: cancelClose}, nil
}

// Opens an attachment for a device whose genuine admission should stand.
func requireUserBot5Attach(ctx context.Context, t testing.TB, daemon *userBot5Daemon, peer *sidecar.Sidecar) *userBot5Attach {
	t.Helper()
	link, err := openUserBot5Attach(ctx, daemon, peer)
	if err != nil {
		t.Fatalf("open the admitted person's desktop attachment: %v", err)
	}
	return link
}

// Closes only this view. The desktop daemon owns the run.
func (self *userBot5Attach) close(t testing.TB) {
	t.Helper()
	self.once.Do(func() {
		self.codec.Close()
		if err := <-self.done; err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, sidecar.ErrHarnessRpcClosed) && !errors.Is(err, context.Canceled) {
			t.Errorf("the private attachment ended with a receiver error: %v", err)
		}
		self.stop()
	})
}

// The fixture only dispatches the supported view and control methods. The
// normal daemon, rather than the attach client, decides their meaning.
func serveUserBot5Attach(ctx context.Context, daemon *userBot5Daemon, wire *sidecar.HarnessRpcCodec) error {
	defer wire.Close()
	client, err := daemon.dial(ctx)
	if err != nil {
		return err
	}
	defer client.Close()
	if _, err := wire.AcceptHello(sidecar.NewHarnessRpcHelloArgs(sidecar.HarnessRpcModeManage, sidecar.HarnessRpcHarnessUr)); err != nil {
		return err
	}
	for {
		command, err := wire.ReadCommand()
		if errors.Is(err, sidecar.ErrHarnessRpcRefused) {
			continue
		}
		if err != nil {
			return err
		}
		result, err := dispatchUserBot5Attach(ctx, daemon, client, wire, command)
		if err != nil {
			if err := wire.WriteResponse(sidecar.NewHarnessRpcFailure(command.Id, command.Type, err.Error())); err != nil {
				return err
			}
			continue
		}
		reply, err := sidecar.NewHarnessRpcSuccess(command.Id, command.Type, result)
		if err != nil {
			return err
		}
		if err := wire.WriteResponse(reply); err != nil {
			return err
		}
	}
}

// Translates the minimal hosted fixture view to existing native daemon calls.
func dispatchUserBot5Attach(ctx context.Context, daemon *userBot5Daemon, client *sidecar.DaemonClient,
	wire *sidecar.HarnessRpcCodec, command *sidecar.HarnessRpcCommand) (any, error) {
	agentId := daemon.agent.Id().String()
	if command.Origin == nil || command.Origin.Kind != sidecar.HarnessOriginPerson {
		return nil, sidecar.ErrHarnessPersonOnly
	}
	switch command.Type {
	case sidecar.HarnessRpcListAgents:
		var agent sidecar.HarnessAgentReply
		err := client.Call(ctx, sidecar.HarnessDaemonMethodAgent, &sidecar.HarnessAgentParams{Network: daemon.network, Agent: agentId}, true, &agent)
		return []sidecar.HarnessAgentReply{agent}, err
	case sidecar.HarnessRpcManageSubscribe:
		var after map[string]uint64
		if !command.Decode("from", &after) || len(after) != 1 {
			return nil, errors.New("the private viewer must give this agent's cursor")
		}
		cursor, ok := after[agentId]
		if !ok {
			return nil, sidecar.ErrHarnessAgentUnknown
		}
		reply, err := daemon.events(ctx, client, cursor, 0)
		if err != nil {
			return nil, err
		}
		for _, raw := range reply.Events {
			var event sidecar.HarnessEvent
			if err := json.Unmarshal(raw, &event); err != nil {
				return nil, err
			}
			if userBot5ApprovalEvent(&event) {
				continue
			}
			if err := wire.WriteEvent(&event); err != nil {
				return nil, err
			}
		}
		return userBot5CursorReply{Next: reply.Next, Gap: reply.Gap}, nil
	case sidecar.HarnessRpcPrompt, sidecar.HarnessRpcSteer, sidecar.HarnessRpcFollowUp, sidecar.HarnessRpcAbort:
		if command.Agent() != agentId {
			return nil, sidecar.ErrHarnessAgentUnknown
		}
		var prompt string
		if command.Type != sidecar.HarnessRpcAbort && !command.Decode("message", &prompt) {
			return nil, errors.New("the prompt names no message")
		}
		var reply sidecar.HarnessPromptReply
		err := client.Call(ctx, sidecar.HarnessDaemonMethodPrompt,
			&sidecar.HarnessPromptParams{Network: daemon.network, Agent: agentId, Mode: command.Type, Text: prompt}, true, &reply)
		return &reply, err
	default:
		return nil, sidecar.ErrHarnessRpcRefused
	}
}

// Approval cards and outcomes use the independent signed channel.
func userBot5ApprovalEvent(event *sidecar.HarnessEvent) bool {
	return event.Type == sidecar.HarnessEventApprovalPending || event.Type == sidecar.HarnessEventApprovalResolved
}

// Sends one command over the fixture attachment and reads its matching acknowledgement.
func (self *userBot5Attach) call(t testing.TB, method string, fields map[string]any, result any) []*sidecar.HarnessEvent {
	t.Helper()
	id := sidecar.NewId().String()
	command := sidecar.NewHarnessRpcCommand(id, method)
	for key, value := range fields {
		if err := command.SetField(key, value); err != nil {
			t.Fatal(err)
		}
	}
	if err := self.codec.WriteCommand(nil, command); err != nil {
		t.Fatalf("send %s to the desktop: %v", method, err)
	}
	var events []*sidecar.HarnessEvent
	for {
		reply, event, err := self.codec.ReadRecord()
		if err != nil {
			t.Fatalf("read %s from the desktop: %v", method, err)
		}
		if event != nil {
			events = append(events, event)
			continue
		}
		if reply == nil || !reply.Success || reply.Id != id || reply.Command != method {
			t.Fatalf("the desktop did not acknowledge %s: %+v", method, reply)
		}
		if err := json.Unmarshal(reply.Data, result); err != nil {
			t.Fatalf("decode %s acknowledgement: %v", method, err)
		}
		return events
	}
}

// Uses the attach codec and checks the native daemon's action result.
func controlUserBot5Run(t testing.TB, link *userBot5Attach, agent sidecar.HarnessAgent, method, prompt, want string) {
	t.Helper()
	var reply sidecar.HarnessPromptReply
	if events := link.call(t, method, map[string]any{"agent": agent.Id().String(), "message": prompt}, &reply); len(events) != 0 ||
		reply.Disposition != want || reply.Untrusted {
		t.Fatalf("the admitted person's %s returned %+v, with %d out-of-band events", method, reply, len(events))
	}
}

// The next native sequence is independent of which approval events the view can carry.
type userBot5CursorReply struct {
	Next uint64 `json:"next"`
	Gap  bool   `json:"gap,omitempty"`
}

// The fixture's persistent view cursor across successive byte streams.
type userBot5Cursor struct {
	after  uint64
	events []*sidecar.HarnessEvent
}

// Reads precisely the events after this view's last native cursor.
func (self *userBot5Cursor) take(t testing.TB, link *userBot5Attach, agent sidecar.HarnessAgent) {
	t.Helper()
	id := agent.Id().String()
	var reply userBot5CursorReply
	events := link.call(t, sidecar.HarnessRpcManageSubscribe, map[string]any{"from": map[string]uint64{id: self.after}}, &reply)
	if reply.Gap || reply.Next < self.after {
		t.Fatalf("the desktop reported a replay gap or rewound the cursor from %d to %d", self.after, reply.Next)
	}
	last := self.after
	for _, event := range events {
		if event.Agent != id || event.Seq <= last || event.Seq > reply.Next || userBot5ApprovalEvent(event) {
			t.Fatalf("the attachment delivered an invalid event or repeated sequence %d after %d", event.Seq, last)
		}
		last = event.Seq
	}
	self.after = reply.Next
	self.events = append(self.events, events...)
}

// Continues through a known native cursor without waiting for a discarded event.
func (self *userBot5Cursor) through(t testing.TB, link *userBot5Attach, agent sidecar.HarnessAgent, until uint64) {
	t.Helper()
	for self.after < until {
		prior := self.after
		self.take(t, link, agent)
		if self.after <= prior {
			t.Fatalf("the attachment stopped at %d before the known desktop cursor %d", prior, until)
		}
	}
	if self.after != until {
		t.Fatalf("wanted replay through desktop cursor %d, reached %d", until, self.after)
	}
}

// Uses the actual local daemon view to collect the whole available event window.
func readUserBot5DesktopEvents(ctx context.Context, t testing.TB, daemon *userBot5Daemon, client *sidecar.DaemonClient) *sidecar.HarnessEventsReply {
	t.Helper()
	all := &sidecar.HarnessEventsReply{}
	for {
		next, err := daemon.events(ctx, client, all.Next, 0)
		if err != nil || next.Gap {
			t.Fatalf("read the desktop's native event window after %d: %v", all.Next, err)
		}
		if len(next.Events) == 0 {
			return all
		}
		if next.Next <= all.Next {
			t.Fatalf("desktop event window did not move past %d", all.Next)
		}
		all.Next = next.Next
		all.Events = append(all.Events, next.Events...)
	}
}

// Verifies byte-identical native visible events and cursor order on both devices.
func assertUserBot5Replay(t testing.TB, native []json.RawMessage, views ...[]*sidecar.HarnessEvent) {
	t.Helper()
	var want [][]byte
	approvals := 0
	for _, raw := range native {
		var event sidecar.HarnessEvent
		if err := json.Unmarshal(raw, &event); err != nil {
			t.Fatal(err)
		}
		if userBot5ApprovalEvent(&event) {
			approvals++
			continue
		}
		canonical, err := event.Json()
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, canonical)
	}
	if len(want) == 0 || approvals == 0 {
		t.Fatal("the desktop lacked either visible events or its separate approval records")
	}
	for index, events := range views {
		if len(events) != len(want) {
			t.Fatalf("view %d read %d visible events, desktop has %d", index, len(events), len(want))
		}
		for n, event := range events {
			canonical, err := event.Json()
			if err != nil || !bytes.Equal(canonical, want[n]) {
				t.Fatalf("view %d differed at native sequence %d: %v", index, event.Seq, err)
			}
		}
	}
}

// Finds the real Harness event on the local daemon, then flushes the signed gate request.
func awaitUserBot5DesktopApproval(ctx context.Context, t testing.TB, daemon *userBot5Daemon, client *sidecar.DaemonClient,
	record *sidecar.SidecarRecord) sidecar.Id {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var after uint64
	for waitCtx.Err() == nil {
		batch, err := daemon.events(waitCtx, client, after, 250*time.Millisecond)
		if err != nil || batch.Gap {
			t.Fatalf("read the native approval event: %v", err)
		}
		after = batch.Next
		for _, raw := range batch.Events {
			var event sidecar.HarnessEvent
			if err := json.Unmarshal(raw, &event); err != nil {
				t.Fatal(err)
			}
			if event.Type != sidecar.HarnessEventApprovalPending {
				continue
			}
			var text string
			if !event.Decode("approvalId", &text) {
				t.Fatal("the desktop reported an approval without an identifier")
			}
			id, err := sidecar.ParseId(text)
			if err != nil {
				t.Fatal(err)
			}
			if err := record.Flush(ctx); err != nil {
				t.Fatalf("publish the desktop's signed approval request: %v", err)
			}
			return id
		}
	}
	t.Fatalf("the run did not ask for the actual shared-file approval: %v", waitCtx.Err())
	return sidecar.Id{}
}

// Both SDK replicas verify the same device-only request. The browser
// representative decides with its ordinary SDK approval path.
func approveUserBot5Change(ctx context.Context, t testing.TB, phone, page *sdk.Sidecar,
	phoneRecord, pageRecord, writer *sidecar.SidecarRecord, gate *sidecar.ApprovalGate,
	agent sidecar.HarnessAgent, approvalId, repoId sidecar.Id, baseVersion uint64) {
	t.Helper()
	phoneItem := awaitUserRecordApprovalItem(ctx, t, phone.GetApprovals(), approvalId)
	pageItem := awaitUserRecordApprovalItem(ctx, t, page.GetApprovals(), approvalId)
	if phoneItem.Kind != sdk.SidecarApprovalKindRequest || phoneItem.Channel != "device" || phoneItem.Uses != 1 ||
		!strings.Contains(phoneItem.Text, userBot5Path) || pageItem.Kind != phoneItem.Kind || pageItem.Channel != phoneItem.Channel ||
		pageItem.Text != phoneItem.Text || pageItem.Uses != phoneItem.Uses {
		t.Fatal("the two authorized devices did not show the same exact one-use approval")
	}
	expected := sha256.Sum256([]byte(userBot5After))
	var pending []*sidecar.StoredApprovalRequest
	for _, record := range []*sidecar.SidecarRecord{phoneRecord, pageRecord} {
		items, err := record.Approvals().Pending(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range items {
			if item.Request == nil || item.Request.ApprovalId() != approvalId {
				continue
			}
			action := item.Request.Action.Action
			if item.Refused != nil || action.GetKind() != uint32(sidecar.SidecarActionAgentConfigWrite) ||
				!bytes.Equal(action.GetRepoId(), repoId.Bytes()) || action.GetPath() != userBot5Path ||
				action.GetBaseVersion() != baseVersion || !bytes.Equal(action.GetContentSha256(), expected[:]) ||
				!bytes.Equal(item.Request.Request.GetRunId(), agent.Run().Id().Bytes()) {
				t.Fatal("the independent SDK reader found a request for a different effect or run")
			}
			pending = append(pending, item.Request)
		}
	}
	if len(pending) != 2 || !bytes.Equal(pending[0].Bytes, pending[1].Bytes) {
		t.Fatal("the two devices read different signed approvals")
	}
	s12SdkResult(ctx, t, "sign the shared rehearsal note approval in the browser representative", func(callback sdk.SidecarResultCallback) {
		page.GetApprovals().Decide(pageItem.ApprovalId, sdk.SidecarDecisionApprove, callback)
	})
	if err := pageRecord.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	decision, err := writer.Approvals().Decision(ctx, approvalId)
	pageId := page.Core().Identity().SidecarId
	if err != nil || decision == nil || !decision.Binds(pending[0]) || !bytes.Equal(decision.Signed.GetSignerId(), pageId.Bytes()) ||
		decision.Decision.GetUses() != 1 || decision.Decision.GetChannel() != uint32(protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE) {
		t.Fatalf("the native requester could not verify the browser representative's signed device decision: %v", err)
	}
	if err := gate.Inbox().Poll(ctx); err != nil {
		t.Fatal(err)
	}
}

// The latest native settlement confirms either the requested abort or the desktop turn cap.
func requireUserBot5Settlement(t testing.TB, events []*sidecar.HarnessEvent, wantAbort bool, wantReason string) {
	t.Helper()
	for index := len(events) - 1; index >= 0; index-- {
		event := events[index]
		if event.Type != sidecar.HarnessEventAgentSettled {
			continue
		}
		var aborted bool
		var reason string
		event.Decode("stopReason", &reason)
		if !event.Decode("aborted", &aborted) || aborted != wantAbort || (wantReason != "" && reason != wantReason) {
			t.Fatalf("the desktop settled with aborted=%t and reason %q", aborted, reason)
		}
		return
	}
	t.Fatal("the attached view missed the desktop's settlement")
}

// Verifies the actual requests sent to the desktop's script used its
// existing run, tool list, and turn limit throughout.
func assertUserBot5Model(t testing.TB, model *computetest.ScriptedModel, agent sidecar.HarnessAgent) {
	t.Helper()
	calls := model.Calls()
	if len(calls) != 4+userBot5TurnLimit || model.Remaining() != 0 {
		t.Fatalf("the desktop took %d turns, leaving %d scripted turns", len(calls), model.Remaining())
	}
	for index, call := range calls {
		request := call.Request
		if call.Turn != index || request == nil || request.RunId == nil || *request.RunId != agent.Run().Id() ||
			request.AgentId == nil || *request.AgentId != agent.Id() || len(request.Tools) != 2 {
			t.Fatalf("model turn %d changed the desktop's run or tool set", index)
		}
		names := []string{request.Tools[0].Name, request.Tools[1].Name}
		slices.Sort(names)
		if !slices.Equal(names, []string{sidecar.HarnessToolEvsWrite, "read"}) {
			t.Fatalf("model turn %d was given tools outside the desktop's list", index)
		}
	}
}
