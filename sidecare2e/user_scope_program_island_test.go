//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// SCOPE-10 on Community, where a person's program is on her own device alone. What the shared link shows is
// TestE2eUserScope10Share's: no evidence yet ties an island to a public host, so its link is kept and not served
// (QD-1984).
package sidecare2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	scope10DanaHost = "Dana's computer"
	// How long the two devices may take over the whole case.
	scope10IslandTimeout = 8 * time.Minute
)

// SCOPE-10 with each person's device an island of its own, Dana's a computer and Cleo's a phone. Dana prompts a program,
// changes it and shares it, without its history and with it: the sheets and the shares say that nobody can open the
// links yet, and nothing signs a visitor in to them. Cleo, on another network, imports the file Dana exported, reads it
// and trusts it, and its history stays in the file. No service holds a store of either, nor a word of the program.
func TestE2eUserScope10Island(t *testing.T) {
	qualification := qualifyUserReview(t, "SCOPE-10 island", 1)
	closing := newCaseClose(t, "SCOPE-10", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		worker, judge := computetest.ScriptedManifestModel("writer"), computetest.ScriptedManifestModel("grader")
		worker.Family, judge.Family = "synthetic-writer", "synthetic-grader"
		engine, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: []*sidecar.InferManifestModel{worker, judge}})
		if err != nil {
			t.Fatal(err)
		}
		sidecar.UseInferReleaseManifestForTest(t, engine.Manifest())
		settings := DefaultUserVariantSettings(userVariantIsland)
		home := newUserVariantBase(t, settings)
		ctx, cancel := home.World.StepContext(t.Context(), scope10IslandTimeout)
		defer cancel()
		dana := openScope10App(ctx, t, home, scope10DanaHost, engine)
		home.AllowPhoneApprovals(ctx, t)
		dana.host(ctx, t)
		// api hands its mail to the mailbox made last, so Cleo's waits until Dana has signed up
		away := &userVariantWorld{World: home.World, Space: home.Space, Settings: DefaultUserVariantSettings(userVariantIsland), Ingress: home.Ingress,
			Now: home.Now, binary: home.binary, mailbox: newUserStart1SignupMailbox(t)}
		cleo := openScope10App(ctx, t, away, scope10CleoPhone, engine)

		id := dana.prompt(ctx, t)
		dana.edit(ctx, t, id)
		// the definition alone needs no word of the run, so she shares it before her store has taken the history
		// Her island is her own computer: while api refuses every device, she shares, exports and approves as ever.
		refused := qualification.disturb(t, home.World, sidecart3.T3ApiFault{Status: http.StatusServiceUnavailable})
		definition := dana.shareFromIsland(ctx, t, id, false)
		path := filepath.Join(t.TempDir(), "stage.agentx")
		dana.exportInApp(ctx, t, id, path)
		whole := dana.shareFromIsland(ctx, t, id, true)
		refused()

		file, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		cleo.trust(ctx, t, cleo.importFile(ctx, t, path, scope10EditedAgents()), scope10EditedAgents())
		if engine.Remaining() != 0 {
			t.Fatalf("%d scripted turns were not asked for", engine.Remaining())
		}

		if calls := append(home.Ingress.Calls("", "evs", ""), home.Ingress.Calls("", "gkm", "")...); len(calls) != 0 {
			t.Fatalf("a Community network's program went to the hosted services: %+v", calls)
		}
		for _, world := range []*userVariantWorld{home, away} {
			if tip := world.HostedTip(ctx, t); tip != 0 {
				t.Fatalf("api holds a log to %d", tip)
			}
		}
		for name, text := range map[string]string{"a prompt": scope10Name, "an answer in the history": scope10LeadAnswer,
			"a program's instructions": scope10LeadInstructions, "a program's description": scope10Description} {
			privacy.Capture.Forbid(name, []byte(text))
		}
		privacy.Check(ctx, t)

		sayUserReview(dana.name, irevRuns, dana.terminal.shown(), scope10LeadAnswer)
		// her computer asked for each share and she approved it there, since it is all the devices she has
		approved := []tmplEntry{}
		for _, review := range []*sidecar.ProgramShareReview{definition, whole} {
			closing.Effects().Did(progShareEffect, review.ShareId)
			for _, kind := range []sidecar.RecordKind{sidecar.RecordKindApproval, sidecar.RecordKindApprovalDecision, sidecar.RecordKindApprovalUse} {
				approved = append(approved, tmplEntry{kind: kind, by: scope10DanaHost})
			}
		}
		closing.Effects().Read(progShareEffect, func(ctx context.Context) ([]string, error) {
			listed, err := dana.shares(ctx, t, id)
			ids := []string{}
			for _, share := range listed {
				ids = append(ids, share.ShareId)
			}
			return ids, err
		})
		digest := sha256.Sum256(file)
		closing.Effects().Did(scope10ImportEffect, hex.EncodeToString(digest[:]))
		closing.Effects().Read(scope10ImportEffect, cleo.importedFiles(t))
		tmplRecord(closing, "Dana's vault", dana.vault, map[sidecar.Id]string{dana.terminal.core.Identity().SidecarId: scope10DanaHost}, approved, dana.writer)
		tmplRecord(closing, "Cleo's vault", cleo.vault, nil, nil, cleo.writer)
		for kind, text := range map[string]string{"a prompt": scope10Name, "an answer in the history": scope10LeadAnswer,
			"a program's instructions": scope10LeadInstructions, "a program's description": scope10Description} {
			closing.Plant(closing.currentCapture(), kind, text)
		}
		closing.expect(
			&caseNetwork{network: home.Network, client: dana.terminal.core.ConfigFollower().Client(), community: true,
				deviceNames: map[sidecar.Id]string{dana.terminal.core.Identity().SidecarId: scope10DanaHost}, statements: []string{
					"key_register by " + scope10DanaHost,
					// the agent she names has a repo of its own (DESIGN-COMPUTE's agent repos, on by default)
					"repo_create(agents) by " + scope10DanaHost, "repo_create(agent) by " + scope10DanaHost,
				}},
			&caseNetwork{network: away.Network, client: cleo.terminal.core.ConfigFollower().Client(), community: true,
				deviceNames: map[sidecar.Id]string{cleo.terminal.core.Identity().SidecarId: scope10CleoPhone},
				unwritten:   "Cleo imports a file and trusts its program on her one phone, which her sealed vault keeps and no signed log"},
		)
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}

// Signs one person up and opens the app on their device, whose store is its own: a vault, its record and its models.
func openScope10App(ctx context.Context, t testing.TB, world *userVariantWorld, name string, engine *computetest.ScriptedModel) *scope10Desk {
	t.Helper()
	world.SignUp(ctx, t)
	world.OpenPhone(ctx, t)
	app := world.Phone.app
	core, memberId := app.Core(), world.Network.MemberId()
	// the app makes its member's vault by itself
	vaultId := awaitWorldMemberVault(ctx, t, core.ConfigFollower(), memberId)
	if err := s5Wait(ctx, func() error {
		_, err := core.EvsClient().Repo(vaultId).RefIdOf(ctx, sidecar.RecordStreamRefName(core.Identity().SidecarId))
		return err
	}); err != nil {
		t.Fatalf("wait for the vault's key on %s: %v", name, err)
	}
	writer := prepareUserBotFileRecord(ctx, t, core)
	if err := core.SetInferLocalEngine(engine); err != nil {
		t.Fatal(err)
	}
	view, err := app.NewHarness(userBot4Json(t, map[string]any{"workspace_directory": t.TempDir(), "mobile": name != scope10DanaHost}))
	if err != nil {
		t.Fatal(err)
	}
	terminal := &userReviewTerminal{core: core, app: app, view: view, events: make(chan *sidecar.HarnessEvent, 1024)}
	listener := view.AddListener(userModelHarnessListener(func(line string) {
		event := &sidecar.HarnessEvent{}
		if err := json.Unmarshal([]byte(line), event); err != nil {
			t.Errorf("the app's Harness event: %v", err)
			return
		}
		terminal.show(line)
		select {
		case terminal.events <- event:
		case <-ctx.Done():
		}
	}))
	t.Cleanup(listener.Close)
	return &scope10Desk{name: name, terminal: terminal, writer: writer, vault: vaultId, engine: engine}
}

// Gives the island host its approval gate, as `ur daemon` does on a computer. A phone's app has none but for its own mail
// (QD-2025), so only a computer shares a program.
func (self *scope10Desk) host(ctx context.Context, t testing.TB) {
	t.Helper()
	core := self.terminal.core
	follower := core.ConfigFollower()
	engine, client := follower.StandingPolicy()
	if engine == nil {
		t.Fatalf("%s follows no configuration to gate its actions by", self.name)
	}
	gate, remove, err := core.InstallApprovalGateIfAbsent(&sidecar.ApprovalGateSources{Grants: engine, States: func() (sidecar.ApprovalStates, error) {
		return follower.ApprovalStates(client)
	}})
	if err != nil || gate == nil {
		t.Fatalf("install the approval gate of %s: %v", self.name, err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	var running sync.WaitGroup
	t.Cleanup(func() {
		cancel()
		running.Wait()
		remove()
	})
	if _, err := gate.Reconcile(ctx); err != nil {
		t.Fatalf("reconcile the approval gate of %s: %v", self.name, err)
	}
	running.Go(func() { gate.Inbox().Run(runCtx) })
}

// Dana prompts a new agent in her app, which answers without a helper: one program at once, and her star a
// version of its own.
func (self *scope10Desk) prompt(ctx context.Context, t testing.TB) sidecar.Id {
	t.Helper()
	if versions := self.versions(ctx, t); len(versions) != 0 {
		t.Fatalf("%s starts with %d programs", self.name, len(versions))
	}
	agentId, err := self.terminal.view.NewAgent(userBot4Json(t, map[string]any{"name": scope10Lead, "model": irevWorker, "tools": []string{"read"}}))
	if err != nil {
		t.Fatal(err)
	}
	agent := self.agent(t, scope10Lead)
	stall := computetest.NewScriptedStall(0)
	defer stall.Release()
	if err := self.engine.Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: irevWorker, AfterUserText: scope10Name}, Stall: stall,
		Text: []string{scope10LeadAnswer}, Usage: &sidecar.InferUsage{InputTokens: 60, OutputTokens: 12}}); err != nil {
		t.Fatal(err)
	}
	if err := self.terminal.view.Prompt(agentId, scope10Prompt); err != nil {
		t.Fatal(err)
	}
	select {
	case <-stall.Reached():
	case <-ctx.Done():
		t.Fatalf("the prompt never reached the model: %v", ctx.Err())
	}
	versions := self.versions(ctx, t)
	if len(versions) != 1 {
		t.Fatalf("the prompt started %d programs", len(versions))
	}
	started := versions[0]
	if program := started.Program; program.Kind != sidecar.ProgramKindPrompt || program.Name != scope10Name || program.Entry != scope10Lead ||
		!program.Trusted || started.Replaces != nil || started.Source != sidecar.RecordSourceObserved || len(program.Agents) != 1 {
		t.Fatalf("the program the prompt started: %+v, version %+v", program, started)
	}
	stall.Release()
	if turn := self.terminal.turn(t, ctx, agent); turn.reason != sidecar.HarnessStopEnded {
		t.Fatalf("the agent ended with %q: %s", turn.reason, turn.message)
	}
	id := started.Program.Id
	if err := self.terminal.app.Programs().Favorite(id.String(), true); err != nil {
		t.Fatalf("star the program in the app: %v", err)
	}
	starred := self.version(ctx, t, id)
	if starred.Replaces == nil || *starred.Replaces != started.EntryId || starred.Source == sidecar.RecordSourceObserved || !starred.Program.Favorite ||
		self.programEntryCount(ctx, t) != 2 {
		t.Fatalf("Dana's star left %+v, version %+v", starred.Program, starred)
	}
	return id
}

// Dana exports the program from the app with its history, which the sheet names before she agrees.
func (self *scope10Desk) exportInApp(ctx context.Context, t testing.TB, id sidecar.Id, path string) {
	t.Helper()
	// an island's history waits on its device until the first look at the room its store has
	userRecoveryWait(ctx, t, "the history of "+self.name+" in its own store", func() (bool, error) {
		if err := flushCaseRecord(ctx, self.writer); err != nil {
			return false, err
		}
		held, err := self.writer.HeldBodies(self.vault)
		return err == nil && len(held) == 0, err
	})
	programs := self.terminal.app.Programs()
	raw, err := programs.ReviewExport(id.String(), `{"history":true}`)
	review := userReviewJson[sidecar.ProgramExportReview](t, raw, err)
	if review.Name != scope10Name || !review.History || !slices.Equal(scope10SheetNames(review.Agents), scope10Names(scope10EditedAgents())) {
		t.Fatalf("the export sheet: %+v", review)
	}
	raw, err = programs.Export(review.ReviewId, path)
	written := userReviewJson[sidecar.ProgramExportResult](t, raw, err)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if written.Path != path || written.ByteCount != int64(len(data)) {
		t.Fatalf("the app says it wrote %+v, and the file holds %d bytes", written, len(data))
	}
	checkScope10History(t, data, scope10LeadAnswer)
}

// Dana shares the program from her island and approves it there. Her share is kept with the link it will always have,
// and the sheet, the answer and her list say why the link opens for nobody: no evidence ties this device's store to
// that host. The sign-in of a visitor to it is given to nobody either.
func (self *scope10Desk) shareFromIsland(ctx context.Context, t testing.TB, id sidecar.Id, history bool) *sidecar.ProgramShareReview {
	t.Helper()
	programs := self.terminal.app.Programs()
	head := func() uint64 { return self.terminal.core.ConfigFollower().Client().Pin().GetVersion() }
	reviewed := head()
	raw, err := programs.ReviewShare(id.String(), userBot4Json(t, map[string]any{"history": history}))
	review := userReviewJson[sidecar.ProgramShareReview](t, raw, err)
	host, path, ok := strings.Cut(strings.TrimPrefix(review.Link, "https://"), "/")
	if !ok || !strings.HasPrefix(host, "programs-") || path != review.ShareId || review.Name != scope10Name || review.History != history || !slices.Equal(scope10SheetNames(review.Agents), scope10Names(scope10EditedAgents())) {
		t.Fatalf("the share sheet: %+v", review)
	}
	if review.Warning != sidecar.ProgramCommunityServingProofRequired || len(review.Serving) != 0 {
		t.Fatalf("the share sheet of an island warns %q and names %d serving devices", review.Warning, len(review.Serving))
	}
	sayUserReview(self.name, "the share sheet", raw, scope10Name, scope10Description, string(sidecar.ProgramCommunityServingProofRequired))
	raw, err = programs.Share(review.ReviewId)
	pending := userReviewJson[sidecar.ProgramShareResult](t, raw, err)
	if pending.State != sidecar.ProgramShareStatePending || pending.ApprovalId == nil {
		t.Fatalf("the share did not wait for Dana: %+v", pending)
	}
	awaitUserStart1Approval(ctx, t, self.terminal.app, pending.ApprovalId.String())
	approvalId, err := sdk.ParseId(pending.ApprovalId.String())
	if err != nil {
		t.Fatal(err)
	}
	userVariantResult(ctx, t, "approve the share", func(callback sdk.SidecarResultCallback) {
		decideListedApproval(self.terminal.app.GetApprovals(), approvalId, sdk.SidecarDecisionApprove, callback)
	})
	var shared *sidecar.ProgramShareResult
	userRecoveryWait(ctx, t, "the approved share", func() (bool, error) {
		raw, err := programs.Share(review.ReviewId)
		if err != nil {
			t.Fatalf("the approved share, reviewed under the configuration %d and written under %d: %v", reviewed, head(), err)
		}
		shared = userReviewJson[sidecar.ProgramShareResult](t, raw, err)
		return shared.State == sidecar.ProgramShareStateShared, nil
	})
	if shared.Link != review.Link || shared.Warning != sidecar.ProgramCommunityServingProofRequired {
		t.Fatalf("the approved share: %+v", shared)
	}

	listed, err := self.shares(ctx, t, id)
	if err != nil {
		t.Fatal(err)
	}
	at := slices.IndexFunc(listed, func(share *sidecar.ProgramShareView) bool { return share.ShareId == review.ShareId })
	if at < 0 || listed[at].History != history || listed[at].Warning != sidecar.ProgramCommunityServingProofRequired {
		t.Fatalf("Dana's shares have no %s as she shared it: %+v", review.ShareId, listed)
	}
	label, _, _ := strings.Cut(host, ".")
	if listed[at].Host != label || listed[at].AgentxSha256 != review.AgentxSha256 {
		t.Fatalf("Dana's share is of %s at %s, the sheet of %s at %s", listed[at].AgentxSha256, listed[at].Host, review.AgentxSha256, label)
	}
	if endpoint := oauth.CommunityEdgeEndpoint(label, 443); endpoint != nil {
		t.Fatalf("the sign-in gives a visitor of an unproved host the audience %v", endpoint.Audience)
	}
	return review
}

// The shares of one program as its person's device lists them, once what it saved is pushed.
func (self *scope10Desk) shares(ctx context.Context, t testing.TB, id sidecar.Id) ([]*sidecar.ProgramShareView, error) {
	t.Helper()
	shares, err := self.terminal.core.ProgramShares()
	if err != nil {
		return nil, err
	}
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		return nil, err
	}
	return shares.Shares(ctx, id)
}
