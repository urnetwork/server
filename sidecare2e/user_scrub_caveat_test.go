//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// SCRUB-7 (INTEGRATION.md; DESIGN-COMPUTE 37.10): a redaction says where the text had gone already, by what Dana's own
// computer noted and recorded of each model call, of a harness attached to it and of a push, and asks nobody.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	scrubDeployFile = "deploy.env"
	scrubVaultFile  = "notes/vault.txt"
	// strings no rule finds: one only the laptop's own model reads, and one the seller's model is told
	scrubLocalPhrase = "harbor-violet-lantern"
	scrubSoldPhrase  = "quiet-marble-ferry"
)

// Where a text went, without when. A call is possible where the record holds its request in another form than was sent.
type scrubDestination struct {
	kind, provider, model, label string
	runId                        sidecar.Id
	possible                     bool
}

// Where caveats say that a text went, in their order.
func scrubDestinations(t testing.TB, caveats []sidecar.RedactionCaveat) []scrubDestination {
	t.Helper()
	destinations := []scrubDestination{}
	for _, caveat := range caveats {
		sent := caveat.Sent
		if sent.RunId == nil {
			t.Fatalf("a caveat names no run: %+v", caveat)
		}
		destinations = append(destinations, scrubDestination{kind: sent.Kind, provider: sent.Provider, model: sent.Model, label: sent.Label, runId: *sent.RunId, possible: caveat.Possible})
	}
	return destinations
}

// What ur says of a token's caveat.
func scrubTokenCaveat(sent sidecar.RedactionSentTo) string {
	at := time.UnixMilli(sent.AtMs).UTC().Format(time.RFC3339)
	switch {
	case sent.Kind == sidecar.RedactionSentToPush:
		return fmt.Sprintf("Pushed to %q on %s. A push may have left copies in other clones. Rotate it now.", sent.Provider, at)
	case sent.Kind == sidecar.RedactionSentToHarness:
		return fmt.Sprintf("Read by %q's model (%q, no TEE) on %s. Redaction cannot remove it from the provider's logs. Rotate it.", sent.Model, sent.Provider, at)
	case sent.Label == "AP":
		return fmt.Sprintf("Sent to %q %q on %s. %s Rotate it.", sent.Provider, sent.Model, at, userHumanProviderCaveat)
	}
	return fmt.Sprintf("Sent to %q %q (no TEE) on %s. Redaction cannot remove it from the provider's logs. Rotate it.", sent.Provider, sent.Model, at)
}

// Wakes who waits for the app's Privacy screen.
type scrubPrivacyListener chan struct{}

// See sdk.SidecarPrivacyListener.
func (self scrubPrivacyListener) PrivacyChanged() {
	select {
	case self <- struct{}{}:
	default:
	}
}

// Settings, Privacy as app shows it, or the card of runId alone where it is given.
func scrubPrivacyScreen(ctx context.Context, t testing.TB, app *sdk.Sidecar, runId *sidecar.Id) *sdk.SidecarPrivacySnapshot {
	t.Helper()
	view := app.OpenPrivacyViewController()
	if runId != nil {
		view.Close()
		view = app.OpenRunPrivacyViewController(runId.String())
	}
	defer view.Close()
	return startScrubPrivacy(ctx, t, view)
}

// Opens a Privacy screen and answers what it shows once it has read the list.
func startScrubPrivacy(ctx context.Context, t testing.TB, view *sdk.SidecarPrivacyViewController) *sdk.SidecarPrivacySnapshot {
	t.Helper()
	changed := make(scrubPrivacyListener, 1)
	subscription := view.AddListener(changed)
	defer subscription.Close()
	view.Start()
	for {
		if snapshot := view.GetSnapshot(); !snapshot.Busy && !snapshot.ListUnavailable {
			return snapshot
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("the app's Privacy screen does not open: %v", ctx.Err())
		}
	}
}

// Holds that the one row of rows says where the token went, as want has it. The row names no run, so what two runs sent to
// one place at one time reads the same there and is said once, where want has it for each run.
func checkScrubRow(t testing.TB, name string, rows *sdk.SidecarPrivacyRowList, state sidecar.RedactionState, want []sidecar.RedactionCaveat) {
	t.Helper()
	if rows.Len() != 1 {
		t.Fatalf("%s shows %d values, not the token alone", name, rows.Len())
	}
	row := rows.Get(0)
	shown := []sdk.SidecarPrivacyCaveat{}
	for index := range row.Caveats.Len() {
		shown = append(shown, *row.Caveats.Get(index))
	}
	expected := []sdk.SidecarPrivacyCaveat{}
	for _, caveat := range want {
		sent := caveat.Sent
		said := sdk.SidecarPrivacyCaveat{Kind: sent.Kind, Provider: sent.Provider, Model: sent.Model, Label: sent.Label, AtMs: sent.AtMs, Possible: caveat.Possible, Rotate: true}
		if !slices.Contains(expected, said) {
			expected = append(expected, said)
		}
	}
	if row.Kind != scrubTokenRule || row.State != string(state) || !slices.Equal(shown, expected) {
		t.Errorf("%s shows a %s, %s, that went to %+v, not to %+v", name, row.Kind, row.State, shown, expected)
	}
}

// A recorded Claude Code session of Dana's in a clone of the app: it writes the token into a file, commits it and pushes
// it with Dana's git. Answers the session's run.
func (self *scrubGit) pushFromClaude(ctx context.Context, t testing.TB, desk *scrubDesk) sidecar.Id {
	t.Helper()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	clone, err := self.dana.Clone(ctx, scrubGitApp, filepath.Join(t.TempDir(), "app"))
	if err != nil {
		t.Fatal(err)
	}
	claude, closeClaude := newUserRestoreMcp(t, desk.laptop, gitPath).openRun(ctx, t, clone, "claude-deploys")
	defer closeClaude()
	claude.edit(t, scrubDeployFile, "deploy_with: "+self.token+"\n")
	for _, command := range []string{"git add --all && git commit --quiet --message=Deploy", "git push origin main"} {
		fields := map[string]any{"tool_name": "Bash", "tool_use_id": "toolu_" + sidecar.NewId().String(), "tool_input": map[string]any{"command": command}}
		if err := claude.harness.Hook(claude.harness.Payload(claude.sessionId, "PreToolUse", fields)); err != nil {
			t.Fatalf("capture %q: %v", command, err)
		}
		shell := exec.CommandContext(ctx, "/bin/sh", "-c", command)
		shell.Dir, shell.Env = clone, self.dana.Env()
		printed, err := shell.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", command, err, printed)
		}
		fields["tool_response"] = map[string]any{"stdout": "", "stderr": string(printed), "interrupted": false, "isImage": false}
		if err := claude.harness.Hook(claude.harness.Payload(claude.sessionId, "PostToolUse", fields)); err != nil {
			t.Fatalf("capture what %q did: %v", command, err)
		}
	}
	if err := claude.harness.SessionEnd(claude.sessionId, "prompt_input_exit"); err != nil {
		t.Fatalf("end the session: %v", err)
	}
	files, err := self.host.Files(ctx, scrubGitApp, "main")
	if err != nil || !strings.Contains(files[scrubDeployFile], self.token) {
		t.Fatalf("the push did not reach the public repository: %v", err)
	}
	return claude.runId
}

// Dana's token was read by a seller's model, by one in a TEE whose platform is trusted, by her laptop's own and by Claude
// Code, which pushed it to a public repository. The question on the run's card, the answer to her redaction and her
// settings all name the four places it left to and never her laptop's model; a string that model alone read never left.
func TestE2eUserScrub7(t *testing.T) {
	run := newSafeQualification(t, "SCRUB-7", "default", 3)
	withScrubSellerDesk(t, "SCRUB-7", "dana-caveat", true, func(t testing.TB, ctx context.Context, desk *scrubDesk) {
		started := time.Now()
		git := desk.addGit(ctx, t, false)
		privacy := watchSafePrivacy(t, desk.world, git.token, scrubLocalPhrase, scrubSoldPhrase)
		audit := newScrubAudit(map[string]string{"the token": git.token, "the local model's string": scrubLocalPhrase})
		deploy := "deploy_with: " + git.token + "\n"

		// the seller's model, with no TEE: a new value goes as written until Dana answers the question about it
		sold := desk.start(t, "app-shipper", scrubSellerModel)
		sold.write(t, scrubDeployFile, deploy)
		results := sold.ask(ctx, t, "Read "+scrubDeployFile+" and tell me how the app is deployed.",
			scrubCall(t, "how the app is deployed", "n-deploy", "read", map[string]any{"path": scrubDeployFile}), scrubSay("n-deploy", "With a token."), scrubGrade(t, "With a token.", "deploy_with:"))
		sold.ran(t, results, "n-deploy")
		sold.ask(ctx, t, "The ferry's word is "+scrubSoldPhrase+". Keep it in mind.", scrubSay("Keep it in mind", "I will."))
		sold.ask(ctx, t, "Which day does the ferry sail?", scrubSay("Which day does the ferry sail", "On Friday."))
		bodies := desk.sent(0)
		if len(bodies) != 5 || !bytes.Contains(bodies[1], []byte(git.token)) {
			t.Fatalf("the seller took %d requests, and not the token before Dana was asked about it", len(bodies))
		}
		desk.checkCharges(ctx, t, desk.events)

		run.pass(t, desk.world, 0)
		// a model in a TEE whose platform is trusted, and the laptop's own
		attested := desk.start(t, "app-reviewer", userPolicyTee)
		attested.write(t, scrubDeployFile, deploy)
		if err := desk.attested.Script(safeUserTurn("review how the app is deployed", "a-deploy", "read", map[string]any{"path": scrubDeployFile}),
			safeDeskSay("a-deploy", "It is deployed with a token."), scrubGradeTurn(t, "It is deployed with a token.", "deploy_with:")); err != nil {
			t.Fatal(err)
		}
		results = attested.work(ctx, t, "Read "+scrubDeployFile+" and review how the app is deployed.")
		attested.ran(t, results, "a-deploy")
		if desk.attested.Remaining() != 0 || !desk.attested.Saw([]byte(git.token)) {
			t.Fatal("the model in the TEE did not read the token")
		}
		local := desk.start(t, "app-local", computetest.ScriptedModelDefaultName)
		local.write(t, scrubDeployFile, deploy)
		local.write(t, scrubVaultFile, "The vault opens with "+scrubLocalPhrase+".\n")
		results = local.work(ctx, t, "Read "+scrubDeployFile+" and "+scrubVaultFile+", then tell me what opens the vault.",
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: "what opens the vault"}, ToolCalls: []*computetest.ScriptedToolCall{
				cache21DeskCall(t, "l-deploy", "read", map[string]any{"path": scrubDeployFile}), cache21DeskCall(t, "l-vault", "read", map[string]any{"path": scrubVaultFile}),
			}}, safeDeskSay("l-vault", "It opens with "+scrubLocalPhrase+"."), scrubGradeTurn(t, "It opens with", "The vault opens with"))
		local.ran(t, results, "l-deploy")
		local.ran(t, results, "l-vault")
		if !desk.model.Saw([]byte(git.token)) || !desk.model.Saw([]byte(scrubLocalPhrase)) {
			t.Fatal("the laptop's own model did not read both strings")
		}
		claude := git.pushFromClaude(ctx, t, desk)
		want := []scrubDestination{
			{kind: sidecar.RedactionSentToModel, provider: "engy", model: scrubSellerModel, label: "none", runId: sold.runId},
			{kind: sidecar.RedactionSentToModel, provider: userTeeProvider, model: userPolicyTee, label: "AP", runId: attested.runId},
			{kind: sidecar.RedactionSentToHarness, provider: "Anthropic", model: "Claude Code", label: "none", runId: claude},
			{kind: sidecar.RedactionSentToPush, provider: scrubGitWebHost + "/" + scrubGitApp, runId: claude},
		}
		// Claude Code's hooks are answered before what they tell is captured (DESIGN-COMPUTE 53.2), so the push is named a
		// moment after its session's end
		awaitUserRedactList(ctx, t, desk.desktop, "the token's push on its question", func(listed *sidecar.RedactionListView) bool {
			return slices.ContainsFunc(listed.Entries, func(entry *sidecar.RedactionEntry) bool {
				return slices.ContainsFunc(entry.SentTo, func(sent sidecar.RedactionSentTo) bool { return sent.Kind == sidecar.RedactionSentToPush })
			})
		})
		asked := func() [4]int {
			return [4]int{len(desk.seller.provider.Calls()), len(desk.attested.Calls()), len(git.host.Requests()), len(desk.outside.siteRequests())}
		}
		before := asked()

		// 1. the card of the run that met the token first says where it is by now, before Dana answers. A hook is answered
		// before its call is captured (DESIGN-COMPUTE 53.2), so the question names Claude Code's push a moment after the hook
		list := awaitScrubReaders(ctx, t, desk.desktop, len(want))
		open := []*sidecar.RedactionAsk{}
		for _, ask := range list.Asks {
			if ask.Open() {
				open = append(open, ask)
			}
		}
		if len(list.Entries) != 1 || len(open) != 1 || open[0].RunId == nil || *open[0].RunId != sold.runId || !slices.Equal(open[0].EntryIds, []string{list.Entries[0].Id}) {
			t.Fatalf("Dana is asked %d questions about %d values, not one about the token", len(open), len(list.Entries))
		}
		entry := list.Entries[0]
		caveats := entry.Caveats()
		if destinations := scrubDestinations(t, caveats); !slices.Equal(destinations, want) {
			t.Fatalf("the token went to %+v, and the question says to %+v", want, destinations)
		}
		card := scrubPrivacyScreen(ctx, t, desk.desktop, &sold.runId)
		if card.Questions != 1 {
			t.Errorf("the run's card asks %d questions", card.Questions)
		}
		checkScrubRow(t, "the run's card", card.Entries, sidecar.RedactionStateAsked, caveats)

		run.pass(t, desk.world, 1)
		// 2. Dana redacts it, and is told the same
		encoded, err := desk.desktop.Redactions().Decide(fmt.Sprintf(`[{"entry_id":%q,"answer":%q}]`, entry.Id, sidecar.RedactionAnswerRedact))
		if err != nil {
			t.Fatalf("redact the token from its card: %v", err)
		}
		decided := &sidecar.RedactionDecided{}
		if err := json.Unmarshal([]byte(encoded), decided); err != nil || !slices.Equal(decided.ClosedAskIds, []string{open[0].Id}) || decided.NeverLeft {
			t.Fatalf("the answer to Dana's redaction: %v\n%s", err, encoded)
		}
		if destinations := scrubDestinations(t, decided.Caveats); !slices.Equal(destinations, want) {
			t.Fatalf("the token went to %+v, and the redaction says to %+v", want, destinations)
		}
		listed, err := desk.terminal.command(ctx, desk.terminal.executable, "redactions").CombinedOutput()
		if err != nil {
			t.Fatalf("ur redactions: %v\n%s", err, listed)
		}
		for _, caveat := range decided.Caveats {
			if at := time.UnixMilli(caveat.Sent.AtMs); at.Before(started.Add(-time.Second)) || at.After(time.Now().Add(time.Second)) {
				t.Errorf("a caveat dates what left at %s, outside the test", at)
			}
			if words := scrubTokenCaveat(caveat.Sent); !strings.Contains(string(listed), words) {
				t.Errorf("ur redactions does not say %s:\n%s", words, listed)
			}
		}
		for _, wrong := range []string{computetest.ScriptedModelDefaultName, "delete", "retention", "days"} {
			if strings.Contains(string(listed), wrong) {
				t.Errorf("ur redactions speaks of %q:\n%s", wrong, listed)
			}
		}

		run.pass(t, desk.world, 2)
		// 3. what only the laptop's own model read
		terminal := &scrubTerminal{desk: desk, audit: audit}
		if shown := terminal.redact(ctx, t, scrubLocalPhrase, "", "Found in 1 place: 1 run."); !strings.Contains(shown, "It never left your devices in the clear.") ||
			strings.Contains(shown, "Sent to") || strings.Contains(shown, "Rotate") {
			t.Errorf("the string only the laptop's model read:\n%s", shown)
		}

		// and a string whose calls no one noted as they were made: each is found in the record by its own context, which
		// was sealed as it was sent, the token Dana had not answered for among it
		encoded, err = desk.desktop.Redactions().Preview([]byte(scrubSoldPhrase))
		if err != nil {
			t.Fatal(err)
		}
		preview := &sidecar.RedactionPreview{}
		if err := json.Unmarshal([]byte(encoded), preview); err != nil || !preview.PlacesCounted || preview.PlaceCount == 0 || preview.NeverLeft {
			t.Fatalf("the app's preview of the seller's string: %v\n%s", err, encoded)
		}
		call, calls := want[0], []scrubDestination{}
		for _, body := range bodies {
			if bytes.Contains(body, []byte(scrubSoldPhrase)) {
				calls = append(calls, call)
			}
		}
		if destinations := scrubDestinations(t, preview.Caveats); len(calls) != 2 || !slices.Equal(destinations, calls) {
			t.Errorf("%d of the seller's calls held the string, and the record says %+v", len(calls), destinations)
		}
		for _, caveat := range preview.Caveats {
			if caveat.Rotate {
				t.Error("a string that is no token is to be rotated")
			}
		}

		// 4. the settings keep saying it
		settings := scrubPrivacyScreen(ctx, t, desk.desktop, nil)
		index := -1
		for at := range settings.Entries.Len() {
			if settings.Entries.Get(at).Kind == scrubTokenRule {
				index = at
			}
		}
		if index < 0 || settings.Entries.Len() != 2 || settings.Questions != 0 {
			t.Fatalf("Settings, Privacy lists %d values with %d questions", settings.Entries.Len(), settings.Questions)
		}
		token := &sdk.SidecarPrivacyRowList{}
		token.Add(settings.Entries.Get(index))
		checkScrubRow(t, "Settings, Privacy, Redacted", token, sidecar.RedactionStateRedact, decided.Caveats)
		if after := asked(); after != before {
			t.Errorf("the seller, the TEE's provider, the git host and other sites were asked %v times before the caveats and %v after", before, after)
		}
		shown, err := json.Marshal([]any{card, settings, list, decided})
		if err != nil {
			t.Fatal(err)
		}
		audit.add("the app", shown)
		audit.add("ur redactions", listed)
		audit.check(t)
		privacy.check(t)
		if refused := desk.outside.refusedDials(); len(refused) != 0 {
			t.Errorf("the desk dialed %q", refused)
		}
	})
	run.report(t)
}
