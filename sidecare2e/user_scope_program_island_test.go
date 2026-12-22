//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// SCOPE-10 on Community, where a person's program is on her own device alone. What the shared link shows is
// TestE2eUserScope10Share's: no evidence yet ties an island to a public host, so its link is kept and not served
// (QD-1984).
package sidecare2e

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	scope10DanaPhone = "Dana's phone"
	// How long the two phones may take over the whole case.
	scope10IslandTimeout = 8 * time.Minute
)

// SCOPE-10 with each person's phone an island of its own. Dana prompts a program, changes it and shares it: the sheet
// and the share say that nobody can open the link yet, and nothing signs a visitor in to it. Cleo, on another network,
// imports the file Dana exported, reads it and trusts it, and its history stays in the file. No service holds a store
// of either, nor a word of the program.
func TestE2eUserScope10Island(t *testing.T) {
	qualification := qualifyUserReview(t, "SCOPE-10 island", 3)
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
		dana := openScope10Phone(ctx, t, home, scope10DanaPhone, engine)
		home.AllowPhoneApprovals(ctx, t)
		// api hands its mail to the mailbox made last, so Cleo's waits until Dana has signed up
		away := &userVariantWorld{World: home.World, Space: home.Space, Settings: DefaultUserVariantSettings(userVariantIsland), Ingress: home.Ingress,
			Now: home.Now, binary: home.binary, mailbox: newUserStart1SignupMailbox(t)}
		cleo := openScope10Phone(ctx, t, away, scope10CleoPhone, engine)

		id := dana.prompt(ctx, t)
		dana.edit(ctx, t, id)
		qualification.checkpoint(t, home.World)

		path := filepath.Join(t.TempDir(), "stage.agentx")
		dana.exportOnPhone(ctx, t, id, path)
		dana.shareFromIsland(ctx, t, id)
		qualification.checkpoint(t, home.World)

		cleo.trust(ctx, t, cleo.importFile(ctx, t, path, scope10EditedAgents()), scope10EditedAgents())
		if engine.Remaining() != 0 {
			t.Fatalf("%d scripted turns were not asked for", engine.Remaining())
		}
		qualification.checkpoint(t, home.World)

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
		qualification.finish(t)
	})
}

// Signs one person up and opens their phone, whose store is its own: a vault, its record and the phone's models.
func openScope10Phone(ctx context.Context, t testing.TB, world *userVariantWorld, name string, engine *computetest.ScriptedModel) *scope10Desk {
	t.Helper()
	world.SignUp(ctx, t)
	world.OpenPhone(ctx, t)
	app := world.Phone.app
	core, memberId := app.Core(), world.Network.MemberId()
	vault, err := core.EvsClient().CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{
		Kind: protocol.RepoKind_REPO_KIND_VAULT, OwnerMemberId: &memberId, Confirmed: true,
	})
	if err != nil {
		t.Fatalf("make the vault of %s: %v", name, err)
	}
	if err := s5Wait(ctx, func() error {
		_, err := core.EvsClient().Repo(vault.RepoId()).RefIdOf(ctx, sidecar.RecordStreamRefName(core.Identity().SidecarId))
		return err
	}); err != nil {
		t.Fatalf("wait for the vault's key on %s: %v", name, err)
	}
	writer := prepareUserBotFileRecord(ctx, t, core)
	if err := core.SetInferLocalEngine(engine); err != nil {
		t.Fatal(err)
	}
	view, err := app.NewHarness(userBot4Json(t, map[string]any{"workspace_directory": t.TempDir(), "mobile": true}))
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
	return &scope10Desk{name: name, terminal: terminal, writer: writer, vault: vault.RepoId(), engine: engine}
}

// Dana prompts a new agent in her phone's app, which answers without a helper: one program at once, and her star a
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
func (self *scope10Desk) exportOnPhone(ctx context.Context, t testing.TB, id sidecar.Id, path string) {
	t.Helper()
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
func (self *scope10Desk) shareFromIsland(ctx context.Context, t testing.TB, id sidecar.Id) {
	t.Helper()
	programs := self.terminal.app.Programs()
	raw, err := programs.ReviewShare(id.String(), `{"history":true}`)
	review := userReviewJson[sidecar.ProgramShareReview](t, raw, err)
	host, path, ok := strings.Cut(strings.TrimPrefix(review.Link, "https://"), "/")
	if !ok || !strings.HasPrefix(host, "programs-") || path != review.ShareId || review.Name != scope10Name || !review.History || !slices.Equal(scope10SheetNames(review.Agents), scope10Names(scope10EditedAgents())) {
		t.Fatalf("the share sheet: %+v", review)
	}
	if review.Warning != sidecar.ProgramCommunityServingProofRequired || len(review.Serving) != 0 {
		t.Fatalf("the share sheet of an island warns %q and names %d serving devices", review.Warning, len(review.Serving))
	}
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
		self.terminal.app.GetApprovals().Decide(approvalId, sdk.SidecarDecisionApprove, callback)
	})
	var shared *sidecar.ProgramShareResult
	userRecoveryWait(ctx, t, "the approved share", func() (bool, error) {
		raw, err := programs.Share(review.ReviewId)
		shared = userReviewJson[sidecar.ProgramShareResult](t, raw, err)
		return shared.State == sidecar.ProgramShareStateShared, nil
	})
	if shared.Link != review.Link || shared.Warning != sidecar.ProgramCommunityServingProofRequired {
		t.Fatalf("the approved share: %+v", shared)
	}

	shares, err := self.terminal.core.ProgramShares()
	if err != nil {
		t.Fatal(err)
	}
	if err := self.writer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	listed, err := shares.Shares(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].ShareId != review.ShareId || !listed[0].History || listed[0].Warning != sidecar.ProgramCommunityServingProofRequired {
		t.Fatalf("Dana's shares: %+v", listed)
	}
	label, _, _ := strings.Cut(host, ".")
	if listed[0].Host != label || listed[0].AgentxSha256 != review.AgentxSha256 {
		t.Fatalf("Dana's share is of %s at %s, the sheet of %s at %s", listed[0].AgentxSha256, listed[0].Host, review.AgentxSha256, label)
	}
	if endpoint := oauth.CommunityEdgeEndpoint(label, 443); endpoint != nil {
		t.Fatalf("the sign-in gives a visitor of an unproved host the audience %v", endpoint.Audience)
	}
}
