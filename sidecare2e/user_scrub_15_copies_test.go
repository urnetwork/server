//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// SCRUB-15's two copies that stock ur's terminal does not reach on its own: a run on Dana's plan, whose company sealed
// its reasoning, and a program she shared with its history before she redacted a word of it.
package sidecare2e

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// words no rule finds, so only Dana's redaction masks them
	userScrub15Phrase  = "orchard lantern"
	userScrub15Beside  = "hangs by the shelf's door."
	userScrub15Shelf   = "The orchard lantern hangs by the shelf's door."
	userScrub15Program = "shelf-note"
)

// With chaos the store goes away once after the redaction, and the vault reads again once it is back.
func outageUserScrub15(ctx context.Context, t testing.TB, world *World, record *sidecar.SidecarRecord, vaultId sidecar.Id, run *userVariantRun) {
	t.Helper()
	if !run.Chaos {
		return
	}
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatal(err)
	}
	awayCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := record.Reader().Sync(awayCtx, vaultId); err == nil {
		t.Fatal("the vault read with its store away")
	}
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatal(err)
	}
	awaitPassiveVaultT3(t, ctx, "the vault to read with its store back", func(ctx context.Context) (bool, error) {
		err := record.Reader().Sync(ctx, vaultId)
		return err == nil, err
	})
	run.AddFaults(1)
}

// Fails for each form of value that text holds.
func checkUserScrub15Absent(t testing.TB, what, value string, text []byte) {
	t.Helper()
	capture := sidecartest.NewPrivacyCapture()
	capture.Forbid("the redacted text", []byte(value))
	capture.Add(sidecartest.PrivacyClassExport, what, text)
	for _, finding := range capture.Scan() {
		t.Errorf("%s holds what Dana redacted: %s", what, finding)
	}
}

// A record export's text and every value in it that is written as base64 or hex, opened: a line carries a run's own
// words as bytes, in base64 in the body it sealed and in hex in the fields of one a redaction changed, so what it holds
// is not to be read off the line.
func openedUserScrub15Lines(t testing.TB, data []byte) string {
	t.Helper()
	opened := &strings.Builder{}
	var open func(value any)
	open = func(value any) {
		switch typed := value.(type) {
		case string:
			opened.WriteString(typed + "\n")
			for _, decode := range []func(string) ([]byte, error){base64.StdEncoding.DecodeString, hex.DecodeString} {
				if text, err := decode(typed); err == nil {
					opened.Write(append(text, '\n'))
				}
			}
		case []any:
			for _, item := range typed {
				open(item)
			}
		case map[string]any:
			for name, item := range typed {
				opened.WriteString(name + "\n")
				open(item)
			}
		}
	}
	for index, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var fields any
		if err := json.Unmarshal([]byte(line), &fields); err != nil {
			t.Fatalf("line %d of the export: %v", index+1, err)
		}
		open(fields)
	}
	return opened.String()
}

// Dana's run on her Grok plan is sealed with the company's private reasoning, which goes back to that company alone. No
// export carries any of it, and none after her redaction carries the token.
func TestE2eUserScrub15Reasoning(t *testing.T) {
	requireLoopbackOnly(t, "SCRUB-15's plan")
	run := newUserVariantRun(t, "SCRUB-15", "default")
	runUserPlanCompute(t, "SCRUB-15", func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		companies := newUserReviewCompanies(t, world)
		companies.install(t, world, false)
		sidecar.UseInferReleaseManifestForTest(t, newUserBotFileModel(t, nil).Manifest())
		caller := world.addCallers(ctx, "dana-reasons", 1)[0]
		if err := caller.InstallOnDevice(); err != nil {
			t.Fatal(err)
		}
		running := caller.device.Sidecar()
		companies.connect(t, ctx, caller.EnrolledDirectInferTest, running)
		record := bindUserPay7Record(t, caller)
		vaultId, err := record.ResolveLog(sidecar.RecordLogNameVault)
		if err != nil {
			t.Fatal(err)
		}
		router, err := running.InferRouter()
		if err != nil {
			t.Fatal(err)
		}
		harness, agent := newUserDirectHarness(t, ctx, running, router, record.Writer())
		defer harness.UiBroker().AttachPerson(agent.Run().Id())()
		if err := agent.SetModel(userPlanGrokModel); err != nil {
			t.Fatalf("pick the plan's model: %v", err)
		}

		token := "ghp_" + strings.Join([]string{"Vq2Jt7Ls4Wm9", "Dh5Xc8Rn1Bk6", "Ey3Pz0Gu7Af2"}, "")
		const answer = "The staging desk answered."
		opaque, summary := "opaque-"+sidecar.NewId().String(), "Private summary of the staging desk."
		if err := companies.grok.Script(computetest.FakePlanTurn{Model: "judge", Reasoning: summary, EncryptedReasoning: opaque, TextDeltas: []string{answer},
			Usage: computetest.FakeInferenceUsage{InputTokens: 60, OutputTokens: 14, ReasoningTokens: 6}}); err != nil {
			t.Fatal(err)
		}
		userBot4Prompt(ctx, t, agent, "Try "+token+" on the staging desk.")
		if companies.grok.Remaining() != 0 {
			t.Fatal("the plan was not asked")
		}
		userBot4Flush(ctx, t, record)
		runId := agent.Run().Id()
		view, err := record.SessionReader().Open(ctx, vaultId, runId)
		if err != nil {
			t.Fatal(err)
		}
		sealed := ""
		for _, node := range view.Nodes {
			sealed += string(node.Body.GetItem())
			for _, part := range node.PartBytes {
				sealed += string(part)
			}
		}
		if !strings.Contains(sealed, `"sidecarPlanReasoning"`) {
			t.Fatal("the sealed run holds none of the plan's private reasoning, so there is nothing to leave out")
		}

		decided, err := running.RedactValue(ctx, []byte(token))
		if err != nil {
			t.Fatalf("redact the token: %v", err)
		}
		if len(decided.EntryIds) != 1 || !decided.HistoryRewritePending || len(decided.Exports) != 0 {
			t.Errorf("the redaction with no copy out says %+v", decided)
		}
		outageUserScrub15(ctx, t, world.World, record, vaultId, run)
		spool, err := running.Spool()
		if err != nil {
			t.Fatal(err)
		}
		// what `ur harness export` and `ur record export --bodies` have the daemon do
		pi, err := record.SessionPiExport().Export(ctx, &sidecar.SessionPiExportArgs{RunId: runId, Redactor: spool.Redactor(), Confirmed: true})
		if err != nil {
			t.Fatalf("export the run: %v", err)
		}
		whole, err := record.Export().Export(ctx, &sidecar.RecordExportArgs{LogId: vaultId, Bodies: true, Format: sidecar.RecordExportFormatJsonl, Redactor: spool.Redactor(), Confirmed: true})
		if err != nil {
			t.Fatalf("export the vault: %v", err)
		}
		lines, err := whole.WholeLines()
		if err != nil {
			t.Fatal(err)
		}
		exports := map[string]string{"the run's export": "", "the vault's export": ""}
		for _, line := range pi.Lines {
			exports["the run's export"] += string(line) + "\n"
		}
		for _, line := range lines {
			exports["the vault's export"] += string(line) + "\n"
		}
		for name, written := range exports {
			text := written + openedUserScrub15Lines(t, []byte(written))
			for what, value := range map[string]string{"the token": token, "the sealed reasoning": opaque, "its summary": summary} {
				checkUserScrub15Absent(t, name+", for "+what, value, []byte(text))
			}
			for _, field := range []string{"encrypted_reasoning", "encrypted_content", "sidecarPlanReasoning"} {
				if strings.Contains(text, field) {
					t.Errorf("%s names the private field %s", name, field)
				}
			}
			for what, kept := range map[string]string{"the marker": "[REDACTED:github-pat:", "the answer": answer} {
				if !strings.Contains(text, kept) {
					t.Errorf("%s lost %s", name, what)
				}
			}
		}
	})
	run.Complete()
}

// The run a program made on Dana's desktop, once its agent settled.
func runUserScrub15Program(ctx context.Context, t testing.TB, core *sidecar.Sidecar, harness *sidecar.Harness, writer *sidecar.SidecarRecord, program sidecar.Id) sidecar.Id {
	t.Helper()
	settled := make(chan struct{}, 1)
	defer harness.Subscribe(func(event *sidecar.HarnessEvent) {
		if event.Type == sidecar.HarnessEventAgentSettled {
			select {
			case settled <- struct{}{}:
			default:
			}
		}
	})()
	runs, err := core.ProgramRun()
	if err != nil {
		t.Fatal(err)
	}
	started, err := runs.Start(ctx, &sidecar.ProgramRunArgs{Program: program, Confirmed: true})
	if err != nil {
		t.Fatalf("run the program: %v", err)
	}
	select {
	case <-settled:
	case <-ctx.Done():
		t.Fatalf("the program's run did not settle: %v", ctx.Err())
	}
	if err := writer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	return started.Run
}

// Also. Dana shares a program with the history of its run, then redacts words of that run. The redaction names the share
// as it names an export, from the disclosure the share left, and the program's next export holds the words no more.
func TestE2eUserScrub15Program(t *testing.T) {
	run := newUserVariantRun(t, "SCRUB-15", "default")
	requireUserSdkFixture(t)
	if !inComputeTlsChild(t) {
		if !t.Failed() {
			run.ranInChild()
		}
		return
	}
	closing := closeTmpl(t, "SCRUB-15", defaultPebbleCaseCloseSettings("SCRUB-15"))
	closing.leaveOut("the case finds the share's one disclosure in the vault, and what is disclosed twice would be named twice", sidecartest.CaseCheckOnce)
	var engine *computetest.ScriptedModel
	models := func(t testing.TB) {
		t.Helper()
		model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: []*sidecar.InferManifestModel{computetest.ScriptedManifestModel("writer")},
			Turns: []*computetest.ScriptedTurn{{Match: &computetest.ScriptedMatch{Model: irevWorker}, Text: []string{userScrub15Shelf}, Usage: &sidecar.InferUsage{InputTokens: 60, OutputTokens: 12}}}})
		if err != nil {
			t.Fatal(err)
		}
		engine = model
		sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
	}
	withProgramShareWorldOn(t, models, func(t testing.TB, ctx context.Context, world *World, shares *programShareWorld) {
		// the edge and the certs worker each carry their own key at the dns API
		if err := closing.currentCapture().ExpectCredential("dns_internal_credential", sidecartest.PrivacyClassHandler, WorldBlockDns+" request head"); err != nil {
			t.Fatal(err)
		}
		core, writer, vaultId := shares.desktops[0].device.Sidecar(), shares.desk.writer, shares.desk.vault
		harness := userProgramHarness(t, core, engine)
		program := &sidecar.Program{Id: sidecar.NewId(), Kind: sidecar.ProgramKindPrompt, Name: userScrub15Program, Description: "Says where things hang", Entry: userScrub15Program, Trusted: true,
			Agents: []sidecar.ProgramAgent{{Role: "Writer", Spec: sidecar.HarnessAgentSpec{Name: userScrub15Program, Profile: sidecar.HarnessProfileLocal, Model: irevWorker,
				Instructions: "Say what hangs by the shelf.", Tools: []string{"read"}, SingleAttempt: true}}}}
		store, err := core.ProgramStore()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Put(ctx, &sidecar.ProgramPutArgs{Program: program, Source: sidecar.RecordSourceApprover, Confirmed: true}); err != nil {
			t.Fatal(err)
		}
		if err := writer.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		runId := runUserScrub15Program(ctx, t, core, harness, writer, program.Id)
		shareUserScrub15(ctx, t, core, shares, program.Id)

		// the share's own disclosure of the run
		disclosed := []sidecar.Id{}
		for _, entry := range userScrubEntries(ctx, t, writer.Reader(), vaultId, sidecar.RecordKindDisclosure) {
			body := &protocol.DisclosureBody{}
			if err := proto.Unmarshal(entry.Opened, body); err != nil {
				t.Fatal(err)
			}
			if body.GetAct() == sidecar.RecordDisclosureActExport && body.GetBodies() && string(body.GetRunId()) == string(runId[:]) {
				disclosed = append(disclosed, entry.EntryId)
			}
		}
		if len(disclosed) != 1 {
			t.Fatalf("the share left %d disclosures of its run, want one", len(disclosed))
		}

		directory := userReviewRuntimeDirectory(t)
		laptop := newUserReviewTerminal(t, ctx, directory, "laptop", core)
		laptop.serve(t, append(sidecar.RedactionsDaemonMethods(func(context.Context, *sidecar.DaemonCall) bool { return false }), sidecar.DaemonSidecarEnrollmentMethod()))
		jwt := session.NewByJwt(shares.network.NetworkId, shares.network.OwnerUserId, "dana", false, false).Testing_Sign()
		app := openUserScrubApp(ctx, t, shares.space.GetApi(), jwt, core, directory, "laptop")
		raw, err := app.Redactions().Preview([]byte(userScrub15Phrase))
		if err != nil {
			t.Fatalf("preview the redaction: %v", err)
		}
		preview := &sidecar.RedactionPreview{}
		if err := json.Unmarshal([]byte(raw), preview); err != nil {
			t.Fatal(err)
		}
		if len(preview.Exports) != 1 || preview.Exports[0].DisclosureId != disclosed[0] || preview.Exports[0].Act != sidecar.RecordDisclosureActExport ||
			preview.Exports[0].Format != sidecar.RecordExportFormatPi {
			t.Errorf("the preview names %+v, want the share's disclosure %s", preview.Exports, disclosed[0])
		}
		raw, err = app.Redactions().Redact([]byte(userScrub15Phrase))
		if err != nil {
			t.Fatalf("redact the words: %v", err)
		}
		decided := &sidecar.RedactionDecided{}
		if err := json.Unmarshal([]byte(raw), decided); err != nil {
			t.Fatal(err)
		}
		if len(decided.Exports) != 1 || decided.Exports[0].DisclosureId != disclosed[0] || !decided.HistoryRewritePending {
			t.Errorf("the redaction names %+v, want the share's disclosure %s", decided.Exports, disclosed[0])
		}
		if strings.Contains(raw, userScrub15Phrase) {
			t.Error("the redaction's result holds the words themselves")
		}
		outageUserScrub15(ctx, t, world, writer, vaultId, run)
		session := checkUserScrub15Archive(ctx, t, core, program.Id)
		if remaining := engine.Remaining(); remaining != 0 {
			t.Errorf("%d scripted turns were not asked for", remaining)
		}

		names := map[sidecar.Id]string{core.Identity().SidecarId: tmplLaptop, shares.desk.app.Core().Identity().SidecarId: tmplPhone}
		tmplRecord(closing, "Dana's vault", vaultId, names, tmplApproved, writer, shares.desk.answers)
		const words = "the words Dana redacted"
		closing.settings.Privacy.UnshownKindReasons[words] = "she types them, and every screen after shows their marker"
		closing.Plant(closing.currentCapture(), words, userScrub15Phrase)
		closing.Plant(closing.currentCapture(), "the words beside them", userScrub15Beside)
		closing.Screens().Showed(tmplLaptop, "the redaction's result", raw)
		closing.Screens().Says(tmplLaptop, "the redaction's result", disclosed[0].String())
		closing.Screens().Showed(tmplLaptop, "the exported session", session)
		closing.Screens().Says(tmplLaptop, "the exported session", userScrub15Beside)
		closing.finish(ctx, t)
		run.Complete()
	}, closing.join)
}

// The case ran in a process of its own, which passed: its own report fails unless it completed, with a fault under chaos
// and none without.
func (self *userVariantRun) ranInChild() {
	self.Complete()
	if self.Chaos {
		self.AddFaults(1)
	}
}

// Shares the program with its history: Dana's review on the desktop, and her approval on the phone.
func shareUserScrub15(ctx context.Context, t testing.TB, core *sidecar.Sidecar, shares *programShareWorld, program sidecar.Id) {
	t.Helper()
	programs, err := core.ProgramShares()
	if err != nil {
		t.Fatal(err)
	}
	review, err := programs.Review(ctx, &sidecar.ProgramShareArgs{ProgramId: program, History: true}, true)
	if err != nil {
		t.Fatalf("review the share: %v", err)
	}
	if !review.History {
		t.Fatalf("the share sheet leaves the history out: %+v", review)
	}
	pending, err := programs.Share(ctx, review.ReviewId, true)
	if err != nil || pending.State != sidecar.ProgramShareStatePending || pending.ApprovalId == nil {
		t.Fatalf("the share did not wait for Dana: %+v, %v", pending, err)
	}
	if err := shares.desk.writer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := shares.desk.writer.ApprovalNotices().Pass(ctx); err != nil {
		t.Fatal(err)
	}
	shares.desk.decide(ctx, t, *pending.ApprovalId, sidecar.SidecarActionProgramShare, sidecar.Id{}, sdk.SidecarDecisionApprove)
	shared, err := programs.Share(ctx, review.ReviewId, true)
	if err != nil || shared.State != sidecar.ProgramShareStateShared {
		t.Fatalf("the approved share: %+v, %v", shared, err)
	}
	if err := shares.desk.writer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
}

// The program's export with its history, after the redaction: a session, which it answers, and none of the redacted words
// in any file.
func checkUserScrub15Archive(ctx context.Context, t testing.TB, core *sidecar.Sidecar, program sidecar.Id) string {
	t.Helper()
	exports, err := core.ProgramExport()
	if err != nil {
		t.Fatal(err)
	}
	review, err := exports.Review(ctx, &sidecar.ProgramExportArgs{ProgramId: program, History: true}, true)
	if err != nil {
		t.Fatalf("review the export after the redaction: %v", err)
	}
	path := filepath.Join(t.TempDir(), "program.agentx")
	if _, err := exports.ExportFile(ctx, review.ReviewId, path, true); err != nil {
		t.Fatalf("export after the redaction: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	members, err := computetest.ReadProgramArchive(data)
	if err != nil {
		t.Fatal(err)
	}
	sessions, session := 0, ""
	for _, member := range members {
		checkUserScrub15Absent(t, member.Header.Name, userScrub15Phrase, member.Data)
		if strings.HasPrefix(member.Header.Name, "sessions/") {
			sessions++
			session = string(member.Data)
			if !strings.Contains(session, userScrub15Beside) {
				t.Errorf("%s lost the words beside the redacted ones", member.Header.Name)
			}
		}
	}
	if sessions != 1 {
		t.Errorf("the export carries %d sessions, want the one run's", sessions)
	}
	return session
}
