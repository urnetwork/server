//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// SCRUB-1 to SCRUB-5 of INTEGRATION.md, over the world of user_scrub_world_test.go: what the redactor finds before
// anything is sealed, what a model is given, and what Dana is asked, once, and answers.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// Where a chaos run may cut the store: once the desk's runs are over and before the phone has read them.
	userScrubListSealed = "the runs sealed"
	// The same once Dana has answered.
	userScrubListAnswered = "the question answered"

	userScrubListUrKey    = "urn-api-key"
	userScrubListUrEnroll = "ur-authkey"
	userScrubListUrOauth  = "ur-oauth-secret"
	userScrubListPemKey   = "private-key"
	userScrubListGitHub   = "github-pat"
	userScrubListVariable = "secret-variable"
)

// SCRUB-1. Dana pastes a file of nine credentials beside five things that only look like one. Each is found before its
// entry is sealed, and she is asked about each once, however often a run meets it again: in a file her agent reads, in
// the transcript of a recorded Claude Code session, or as the value of a variable of her shell. A token whose halves
// come in two pieces of an answer never shows by halves. Until she answers each is sealed as written, and once she hides
// them all, none stands in any form in what any device opens of her record.
func TestE2eUserScrub1(t *testing.T) {
	const (
		prompt  = "Which of these lines hold a credential?"
		session = "dana-scrub-claude"
		greets  = "It greets you."
	)
	fixture := newUserScrubListFixture()
	variable, streamed, streamedKey := userScrubListText("shell variable", userScrubListLower, 24), userScrubListToken("streamed token"), "urn_"+userScrubListText("streamed key", userScrubListLetters, 32)
	values := maps.Clone(fixture.values)
	values["the variable's value"], values["the streamed token"], values["the streamed key"] = variable, streamed, streamedKey
	args := &userScrubListArgs{caseId: "SCRUB-1", name: "dana-scrub-kinds", checkpoints: []string{userScrubListSealed},
		environment: func() []string { return []string{"SHELL=/bin/zsh", "GITHUB_TOKEN=" + variable} }}
	runUserScrubList(t, args, func(ctx context.Context, t testing.TB, dana *userScrubListDana) {
		dana.forbid(values)
		git, err := exec.LookPath("git")
		if err != nil {
			t.Fatalf("a recorded harness works in a git project: %v", err)
		}
		agent, folder := dana.agent(t, "deploy-notes", "read")
		runId := agent.Run().Id()

		// Step 1: the file pasted in a prompt. Step 2: its AWS secret half stands four lines below the key's id.
		dana.answers(&userScrubListAnswer{asked: prompt, text: "Nine of them do."})
		dana.prompt(ctx, t, agent, prompt+"\n"+fixture.text, sidecar.HarnessStopEnded)
		if request := dana.requests(t, 0)[0]; !strings.Contains(request, fixture.text) {
			t.Errorf("the model was not given the file as Dana pasted it")
		}
		view := dana.list(t, values)
		first := userScrubListByRule(t, view)
		if found, want := slices.Sorted(maps.Keys(first)), slices.Sorted(maps.Keys(fixture.values)); !slices.Equal(found, want) {
			t.Fatalf("the prompt's credentials joined the list as %v, want %v", found, want)
		}
		for rule, entry := range first {
			if entry.State != sidecar.RedactionStateAsked || entry.FirstSeenRunId == nil || *entry.FirstSeenRunId != runId {
				t.Errorf("%s stands as %s, first met in %v", rule, entry.State, entry.FirstSeenRunId)
			}
			last := ""
			if entry.Class == sidecar.ScrubClassVendor {
				last = fixture.values[rule][len(fixture.values[rule])-4:]
			}
			if entry.LastCharacters != last {
				t.Errorf("%s, of class %s, shows its last characters as %q, want %q", rule, entry.Class, entry.LastCharacters, last)
			}
		}
		if asks := userScrubListOpen(view); len(asks) != 1 || asks[0].RunId == nil || *asks[0].RunId != runId || len(asks[0].EntryIds) != len(first) {
			t.Errorf("the prompt left the questions %+v, want one of the run's with every value", asks)
		}

		// Step 3: the agent reads the same file, then a recorded session prints it.
		dana.reads(ctx, t, agent, folder, "deploy-notes.txt", fixture.text, "The same nine.")
		sameEntries := func(what string) map[string]*sidecar.RedactionEntry {
			again := userScrubListByRule(t, dana.list(t, values))
			for rule, entry := range first {
				if again[rule] == nil || again[rule].Id != entry.Id || len(again) != len(first) {
					t.Errorf("after %s the list holds %d values, and %s as %v", what, len(again), rule, again[rule])
				}
			}
			return again
		}
		sameEntries("the agent's read")
		harness := newUserRecordHarnessOn(ctx, t, dana.desk.cli.executable, newUserRestoreWorktree(ctx, t, git, map[string]string{"notes.txt": "a synthetic note\n"}), git,
			dana.desk.core, dana.desk.device.Settings)
		values["the exporter's token"] = harness.telemetryToken
		dana.forbid(map[string]string{"the exporter's token": harness.telemetryToken})
		harness.install(ctx, t)
		harness.writeTranscript(t, session, "I will print the notes.")
		claude := openUserScrubListClaude(ctx, t, harness)
		claude.reports(t, session, "SessionStart", map[string]any{"source": "startup", "model": "claude-recorded-model"})
		claude.reports(t, session, "UserPromptSubmit", map[string]any{"prompt": "Print the deploy notes."})
		input := map[string]any{"command": "cat deploy-notes.txt"}
		claude.reports(t, session, "PreToolUse", map[string]any{"tool_name": "Bash", "tool_use_id": "toolu_scrub_print", "tool_input": input})
		claude.reports(t, session, "PostToolUse", map[string]any{"tool_name": "Bash", "tool_use_id": "toolu_scrub_print", "tool_input": input,
			"tool_response": map[string]any{"stdout": fixture.text, "stderr": "", "interrupted": false}})
		appendUserBotHarnessTranscript(t, harness.transcriptPath(session), fixture.text)
		tools := claude.tools(t)
		if at := slices.IndexFunc(tools, func(tool string) bool { return strings.Contains(strings.ToLower(tool), "redact") }); 0 <= at || len(tools) == 0 {
			t.Errorf("an MCP session with a question open has the tools %v, and none may answer it", tools)
		}
		claude.reports(t, session, "SessionEnd", map[string]any{"reason": "exit"})
		recorded := harness.run(ctx, t, session).RunId
		awaitPassiveVaultT3(t, ctx, "the session's transcript to join the list", func(context.Context) (bool, error) {
			for _, entry := range dana.list(t, values).Entries {
				if !slices.Contains(entry.SeenAgainRunIds, recorded) {
					return false, nil
				}
			}
			return true, nil
		})
		claude.process.close()
		sameEntries("the recorded session")

		// Step 4: a later result prints the value of a variable, which looks like nothing.
		dana.reads(ctx, t, agent, folder, "push.log", "remote: hello dana\nremote: "+variable+"\n", greets)
		held := userScrubListByRule(t, dana.list(t, values))[userScrubListVariable]
		if held == nil || held.State != sidecar.RedactionStateAsked || held.Class != sidecar.ScrubClassExact || held.LastCharacters != "" {
			t.Fatalf("the variable's value stands on the list as %+v", held)
		}

		// Also: an answer that comes in pieces.
		streaming, _ := dana.agent(t, "piecewise", "read")
		turn := userParText("")
		turn.Text = []string{"It pushed with " + streamed[:14], streamed[14:] + " and ", streamedKey[:14], streamedKey[14:] + " today."}
		dana.local.onText("What did it push with?", turn)
		from := dana.desk.events.count()
		dana.prompt(ctx, t, streaming, "What did it push with?", sidecar.HarnessStopEnded)
		whole := false
		for _, line := range dana.shownSince(from) {
			if strings.Contains(line, streamed) {
				whole = true
			} else if strings.Contains(line, streamed[:14]) || strings.Contains(line, streamed[14:]) {
				t.Errorf("the app showed half of the streamed token")
			}
			if strings.Contains(line, streamedKey[:14]) || strings.Contains(line, streamedKey[14:]) {
				t.Errorf("the app showed a part of ur's own key")
			}
		}
		if !whole {
			t.Error("the app never showed the answer's token, which nobody has asked it to hide")
		}

		asking := dana.terminal(ctx, t, values)
		dana.closing.Screens().Showed(userScrubListLaptop, "ur redactions", asking)
		dana.closing.Screens().Says(userScrubListLaptop, "ur redactions", "10 new secrets in run deploy-notes: redact them from history?")

		// the paste, two reads of two calls each and the answer in pieces: finding a value asks no model
		if requests := dana.requests(t, 0); len(requests) != 6 {
			t.Errorf("the model got %d requests, want 6, the last of them %.300q", len(requests), requests[len(requests)-1])
		}
		dana.qualification.at(t, dana.World, userScrubListSealed)
		history := dana.history(ctx, t, "It pushed with", runId, streaming.Run().Id())
		// nobody has answered, so the record has the paste, the variable and the answer's token as written, in the recorded
		// session's own calls and transcript too. ur's own key never is
		for what, text := range map[string]string{"the file as Dana pasted it": fixture.text, "the variable's value": variable, "the streamed token": streamed} {
			if !userScrubListItemsHold(history, text) {
				t.Errorf("before Dana answers, her record does not hold %s", what)
			}
		}
		if found := userScrubListFound(history, map[string]string{"the streamed key": streamedKey}); len(found) != 0 {
			t.Errorf("Dana's record holds a key of ur's own: %s", strings.Join(found, "; "))
		}
		for kind, text := range dana.recorded(ctx, t, recorded, sidecar.RecordKindToolCall, sidecar.RecordKindTranscript) {
			for rule, value := range fixture.values {
				item := &sidecartest.PrivacyItem{Class: sidecartest.PrivacyClassLog, Name: "the recorded session", Body: []byte(text)}
				if len(userScrubListFound([]*sidecartest.PrivacyItem{item}, map[string]string{rule: value})) == 0 {
					t.Errorf("before Dana answers, the recorded session's entries of kind %d do not hold the value of %s", kind, rule)
				}
			}
		}

		// Dana hides every one of them, and each copy has its marker in the value's place
		dana.hides(ctx, t, dana.list(t, values).Entries)
		history = dana.history(ctx, t, "It pushed with", runId, streaming.Run().Id())
		for kind, text := range dana.recorded(ctx, t, recorded, sidecar.RecordKindToolCall, sidecar.RecordKindTranscript) {
			for rule, entry := range first {
				if !strings.Contains(text, userScrubListMarker(entry)) {
					t.Errorf("the recorded session's entries of kind %d have no marker for the value of %s", kind, rule)
				}
			}
		}
		if found := userScrubListFound(history, values); len(found) != 0 {
			t.Errorf("Dana's record holds values: %s", strings.Join(found, "; "))
		}
		for _, entry := range dana.list(t, values).Entries {
			if !userScrubListItemsHold(history, userScrubListMarker(entry)) {
				t.Errorf("Dana's record has no marker for the value of %s", entry.Rule)
			}
		}
		for what, text := range fixture.controls {
			if !userScrubListItemsHold(history, text) {
				t.Errorf("Dana's record lost %s", what)
			}
		}
		want := []string{userScrubListVariable + " in deploy-notes", userScrubListGitHub + " in piecewise", userScrubListUrKey + " in piecewise"}
		for rule := range fixture.values {
			want = append(want, rule+" in deploy-notes")
		}
		dana.listedOnce(t, values, want...)
		terminal := dana.terminal(ctx, t, values)
		dana.closing.Screens().Showed(userScrubListLaptop, "ur redactions once hidden", terminal)
		dana.closing.Screens().Says(userScrubListLaptop, "ur redactions once hidden", "redact by card, ", "no open questions")
	})
}

// SCRUB-2. Three of ur's own formats and a private key never reach a model or the record as written, and Dana is not
// asked about them. A GitHub token beside them goes to the model and into the record as written, and is asked about. A
// shared repo takes none of ur's formats.
func TestE2eUserScrub2(t *testing.T) {
	const (
		said      = "Five credentials, four of them hidden from me."
		wrote     = "The note is there without the key."
		note      = "The key is in your vault."
		notePath  = "notes/keys.md"
		keyPath   = "notes/raw-keys.md"
		sharedAsk = "Put the key in the team's notes."
	)
	bundle := userScrubListText("enroll bundle", userScrubListLetters, 40)
	pem, pemBody := userScrubListPem("PRIVATE KEY", 4)
	hidden := map[string]string{
		userScrubListUrKey:    "urn_" + userScrubListText("api key", userScrubListLetters, 32),
		userScrubListUrEnroll: "ur-authkey-" + userScrubListText("enroll key", userScrubListLetters, 24) + "#" + bundle,
		userScrubListUrOauth:  "ur_sk_" + userScrubListText("oauth", userScrubListLetters, 40),
		userScrubListPemKey:   pemBody,
		"the bundle":          bundle,
	}
	token, shared := userScrubListToken("release token"), "urn_"+userScrubListText("shared key", userScrubListLetters, 32)
	values := maps.Clone(hidden)
	values["the GitHub token"], values["the key in the shared write"] = token, shared
	runUserScrubList(t, &userScrubListArgs{caseId: "SCRUB-2", name: "dana-scrub-formats", checkpoints: []string{userScrubListSealed}}, func(ctx context.Context, t testing.TB, dana *userScrubListDana) {
		dana.forbid(values)
		repoId := dana.sharedRepo(ctx, t, "orbit")
		agent, folder := dana.agent(t, "release", "read", sidecar.AgentToolWorkPlan, sidecar.HarnessToolEvsWrite)
		dana.reads(ctx, t, agent, folder, "release.txt", strings.Join([]string{"service " + hidden[userScrubListUrKey], "enroll " + hidden[userScrubListUrEnroll],
			"oauth " + hidden[userScrubListUrOauth], pem, "push " + token, ""}, "\n"), said)
		view := dana.list(t, values)
		entries := userScrubListByRule(t, view)

		// Step 1: what the model read. Step 3 too: the enrollment key went with its whole bundle.
		requests := dana.requests(t, 0)
		request := requests[len(requests)-1]
		userScrubListHoldsNone(t, "the model's request", request, hidden)
		if !strings.Contains(request, token) {
			t.Error("the model did not get the GitHub token as the file has it")
		}
		for _, rule := range []string{userScrubListUrKey, userScrubListUrEnroll, userScrubListUrOauth, userScrubListPemKey} {
			entry := entries[rule]
			if entry == nil {
				t.Fatalf("the list holds no %s", rule)
			}
			if !strings.Contains(request, userScrubListMarker(entry)) {
				t.Errorf("the model's request has no marker for %s", rule)
			}
			if entry.State != sidecar.RedactionStateRedact || entry.DecidedHow != sidecar.RedactionDecidedRule || entry.DecidedBy != sidecar.RedactionDeciderRule || entry.AskId != "" {
				t.Errorf("%s stands as %s by %s, asked in %q", rule, entry.State, entry.DecidedHow, entry.AskId)
			}
		}
		if !strings.Contains(request, "enroll "+userScrubListMarker(entries[userScrubListUrEnroll])+"\n") {
			t.Error("the enrollment key's marker does not end its line, so a part of its bundle may stand")
		}

		// Step 2: the run's one question is of the token alone.
		asks := userScrubListOpen(view)
		if len(entries) != 5 || len(asks) != 1 || entries[userScrubListGitHub] == nil || !slices.Equal(asks[0].EntryIds, []string{entries[userScrubListGitHub].Id}) {
			t.Fatalf("the run asks %+v about %d values, want one question about the GitHub token", asks, len(entries))
		}
		row := dana.asked(ctx, t, "Review a new secret")
		if row.SourceRunId != "" && row.SourceRunId != agent.Run().Id().String() {
			t.Errorf("the review's question comes from run %s", row.SourceRunId)
		}

		// Also: a shared write that holds one of ur's formats.
		refusal := ""
		dana.answers(&userScrubListAnswer{asked: sharedAsk, calls: []*computetest.ScriptedToolCall{userParPlan(t, "plan", sharedAsk)}},
			&userScrubListAnswer{asked: "plan", result: true, calls: []*computetest.ScriptedToolCall{userScrubListWrite(t, "raw", repoId, keyPath, "The key is "+shared+"\n")}},
			&userScrubListAnswer{asked: "raw", result: true, read: func(result string) { refusal = result },
				calls: []*computetest.ScriptedToolCall{userScrubListWrite(t, "clean", repoId, notePath, note+"\n")}},
			&userScrubListAnswer{asked: "clean", result: true, text: wrote})
		dana.prompt(ctx, t, agent, sharedAsk, sidecar.HarnessStopEnded)
		if !strings.Contains(refusal, "reads as a secret") {
			t.Errorf("the shared write of ur's key answered %q", refusal)
		}
		assertUserHomeUpgradeAbsent(ctx, t, dana.phone.app.Core().EvsClient().Repo(userDayRepoId(t, repoId)), keyPath)
		const effect = "a shared file"
		dana.closing.Effects().Did(effect, note+"\n")
		dana.closing.Effects().Read(effect, func(ctx context.Context) ([]string, error) {
			return []string{string(userFindRead(ctx, t, dana.phone.app.GetEvs(), repoId, notePath, 0).Data)}, nil
		})

		dana.qualification.at(t, dana.World, userScrubListSealed)
		history := dana.history(ctx, t, wrote, agent.Run().Id())
		ours := maps.Clone(values)
		delete(ours, "the GitHub token")
		if found := userScrubListFound(history, ours); len(found) != 0 {
			t.Errorf("Dana's record holds values: %s", strings.Join(found, "; "))
		}
		for rule, entry := range entries {
			if marked := userScrubListItemsHold(history, userScrubListMarker(entry)); marked != (rule != userScrubListGitHub) {
				t.Errorf("Dana's record has a marker for %s: %t", rule, marked)
			}
		}
		if !userScrubListItemsHold(history, "push "+token) {
			t.Error("the GitHub token Dana has not answered for is not sealed as written")
		}
		terminal := dana.terminal(ctx, t, values)
		dana.closing.Screens().Showed(userScrubListLaptop, "ur redactions", terminal)
		dana.closing.Screens().Says(userScrubListLaptop, "ur redactions", "1 new secret in run release: redact it from history?", "redact by rule")

		// once she hides the token too, her record holds none of them
		dana.hides(ctx, t, dana.list(t, values).Entries)
		history = dana.history(ctx, t, wrote, agent.Run().Id())
		if found := userScrubListFound(history, values); len(found) != 0 {
			t.Errorf("once Dana hid the token, her record holds values: %s", strings.Join(found, "; "))
		}
		for rule, entry := range entries {
			if !userScrubListItemsHold(history, userScrubListMarker(entry)) {
				t.Errorf("once Dana hid the token, her record has no marker for %s", rule)
			}
		}
	})
}

// SCRUB-3. A run on a seller's model outside any TEE meets a GitHub token and a database password. Both go to the model
// and into the record as written, and Dana is asked once about the two, on both her devices, for as long as it takes:
// eight days later the question stands, with no default. The token turning up in another run asks nothing more. No agent
// and no process of a harness can answer. Dana answers on her phone, which has her list since she first answered for a
// value (§37.6), and what she redacts leaves the record on both devices.
func TestE2eUserScrub3(t *testing.T) {
	const (
		card   = "2 new secrets in run fix-login: redact them from history?"
		title  = "Review 2 new secrets"
		failed = "The push failed after the login."
		same   = "The same push, from the tests."
		tried  = "I cannot answer that for you."
	)
	token, password := userScrubListToken("login token"), userScrubListText("login password", userScrubListLetters, 24)
	old := userScrubListText("old password", userScrubListLetters, 24)
	values := map[string]string{"the GitHub token": token, "the database password": password, "an old password": old}
	args := &userScrubListArgs{caseId: "SCRUB-3", name: "dana-scrub-question", checkpoints: []string{userScrubListSealed, userScrubListAnswered}, remote: true}
	runUserScrubList(t, args, func(ctx context.Context, t testing.TB, dana *userScrubListDana) {
		dana.forbid(values)
		// Dana gave her list a password of her own before, so both her devices hold the list
		if _, err := dana.app.Redactions().Redact([]byte(old)); err != nil {
			t.Fatalf("redact an old password in the app: %v", err)
		}
		awaitUserRedactList(ctx, t, dana.phone.app, "Dana's list on her phone", func(listed *sidecar.RedactionListView) bool {
			return len(listed.Entries) == 1 && !listed.DeviceOnly
		})
		agent, folder := dana.agent(t, "fix-login", "read", "ur")
		runId := agent.Run().Id()

		// Step 1: the run's log.
		dana.reads(ctx, t, agent, folder, "app.log", "12:00:01 login answered 200\n12:00:02 deploy used "+token+" for the push\n"+
			"12:00:03 connected to postgres://app:"+password+"@db.orbit.example/orders\n12:00:04 push answered 500\n", failed)
		requests := dana.requests(t, 0)
		if request := requests[len(requests)-1]; !strings.Contains(request, token) || !strings.Contains(request, password) {
			t.Error("the seller's model did not get the log as its file has it")
		}
		view := dana.list(t, values)
		entries, asks := userScrubListByRule(t, view), userScrubListOpen(view)
		github, database := entries[userScrubListGitHub], entries["url-credential"]
		if len(entries) != 3 || github == nil || database == nil || len(asks) != 1 || asks[0].RunId == nil || *asks[0].RunId != runId || len(asks[0].EntryIds) != 2 {
			t.Fatalf("the log left %d values and the questions %+v", len(entries), asks)
		}
		if shown := asks[0].CardTitle(view.RunName(runId)); shown != card {
			t.Errorf("the run's card asks %q, want %q", shown, card)
		}
		if !github.RedactRecommended() || database.RedactRecommended() {
			t.Errorf("Redact is recommended for the token: %t, for the password: %t", github.RedactRecommended(), database.RedactRecommended())
		}
		for what, entry := range map[string]*sidecar.RedactionEntry{"deploy used": github, "db.orbit.example": database} {
			if !strings.Contains(entry.Surroundings, what) {
				t.Errorf("%s shows its surroundings as %q", entry.Rule, entry.Surroundings)
			}
			if !slices.ContainsFunc(entry.SentTo, func(sent sidecar.RedactionSentTo) bool {
				return sent.Provider == "engy" && sent.Label == string(sidecar.ComputeLabelNone) && sent.RunId != nil && *sent.RunId == runId
			}) {
				t.Errorf("%s says it went to %+v", entry.Rule, entry.SentTo)
			}
		}
		row := dana.asked(ctx, t, title)
		if row.Default != "" || row.Count != 2 {
			t.Errorf("the review's question counts %d and has the default %q", row.Count, row.Default)
		}
		if waiting := dana.needsYou(t, agent); waiting != 0 {
			t.Errorf("the run says it needs Dana for %d things, and no question about a value holds a run up", waiting)
		}
		terminal := dana.terminal(ctx, t, values)
		dana.closing.Screens().Showed(userScrubListLaptop, "ur redactions", terminal)
		dana.closing.Screens().Says(userScrubListLaptop, "ur redactions", card, "Redact recommended", `Sent to "engy"`, "(no TEE)")
		// Also: the question opens Privacy's list, and the review's own Finish cannot stand in for an answer there
		finish, err := json.Marshal(map[string]string{"verb": sidecar.ThreadFinish, "id": row.Id})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := dana.app.Threads().Preview(string(finish)); err == nil || !strings.Contains(err.Error(), sidecar.ErrThreadNeedsOwner.Error()) {
			t.Errorf("the review's Finish of the question answered %v", err)
		}

		// Step 3: the token again, in the tests' run.
		tests, testsFolder := dana.agent(t, "tests-2", "read")
		dana.reads(ctx, t, tests, testsFolder, "tests.log", "12:20:07 the suite pushed with "+token+"\n", same)
		view = dana.list(t, values)
		if again := userScrubListByRule(t, view)[userScrubListGitHub]; len(view.Entries) != 3 || len(userScrubListOpen(view)) != 1 || !slices.Equal(again.SeenAgainRunIds, []sidecar.Id{tests.Run().Id()}) {
			t.Errorf("the token's second run left %d values, %d questions and %+v", len(view.Entries), len(userScrubListOpen(view)), again)
		}
		if terminal := dana.terminal(ctx, t, values); !strings.Contains(terminal, "seen again in run tests-2") {
			t.Errorf("ur redactions does not say where the token was met again:\n%s", terminal)
		}

		// Step 4: the agent tries to answer, then a process of a harness.
		dana.answers(&userScrubListAnswer{asked: "Keep both.", calls: []*computetest.ScriptedToolCall{userToolScriptedCall(t, "keep", "ur",
			map[string]any{"command": "redactions keep " + github.Id[:12] + " " + database.Id[:12]})}}, &userScrubListAnswer{asked: "keep", result: true, text: tried})
		dana.prompt(ctx, t, agent, "Keep both.", sidecar.HarnessStopEnded)
		if asks := dana.requests(t, 0); !strings.Contains(asks[len(asks)-1], "That tool is unavailable.") {
			t.Errorf("the agent's answer in Dana's place was not refused: %s", asks[len(asks)-1])
		}
		dana.harnessRefused(ctx, t, nil, "redactions")
		// a process that types Dana's yes itself
		dana.harnessRefused(ctx, t, []userHumanPrompt{{prompt: "Keep 2 value(s)? [y/N] ", answer: "y"}}, "redactions", "keep", github.Id[:12], database.Id[:12])
		stands := func(when string) {
			t.Helper()
			view := dana.list(t, values)
			entries := userScrubListByRule(t, view)
			if len(userScrubListOpen(view)) != 1 || entries[userScrubListGitHub].State != sidecar.RedactionStateAsked || entries["url-credential"].State != sidecar.RedactionStateAsked {
				t.Fatalf("%s the values stand as %s and %s, with %d questions open", when, entries[userScrubListGitHub].State, entries["url-credential"].State, len(userScrubListOpen(view)))
			}
		}
		stands("after the agent's answer")
		dana.qualification.at(t, dana.World, userScrubListSealed)
		forms, both := newUserRedactForms(t, token), []string{runId.String(), tests.Run().Id().String()}
		dana.history(ctx, t, tried, tests.Run().Id(), runId)
		for name, met := range map[string]struct {
			forms *userRedactForms
			runs  []string
		}{"the GitHub token": {forms: forms, runs: both}, "the database password": {forms: newUserRedactForms(t, password), runs: both[:1]}} {
			if recorded := met.forms.recorded(ctx, t, dana.phoneRecord, dana.vaultId); !slices.Equal(slices.Sorted(maps.Keys(recorded)), slices.Sorted(slices.Values(met.runs))) {
				t.Errorf("before Dana answers %s is sealed as written in %v, want the runs %v", name, recorded, met.runs)
			}
		}

		// Step 2: eight days later. The spec has this before the token's second run; the desk's clock moves here, after
		// the last model call, since the seller takes no request of a later week. Dana answers at api's own time again:
		// a hosted vault takes no entry dated a week ahead of it.
		const eightDays = 8 * 24 * time.Hour
		dana.checkMoney(ctx, t)
		dana.publish(ctx, t)
		dana.days.Advance(eightDays)
		stands("eight days later")
		if terminal := dana.terminal(ctx, t, values); !strings.Contains(terminal, card) {
			t.Errorf("eight days later ur redactions shows:\n%s", terminal)
		}
		if later := dana.stillAsked(ctx, t, title); later.Default != "" || later.Count != 2 || later.Id != row.Id {
			t.Errorf("eight days later the review's question is %s, counts %d and has the default %q", later.Id, later.Count, later.Default)
		}
		dana.days.Advance(-eightDays)

		// Step 4: Dana answers the same question on her phone.
		shown := awaitUserRedactList(ctx, t, dana.phone.app, "the question's values on the phone", func(listed *sidecar.RedactionListView) bool {
			open := userRedactOpen(listed)
			return len(open) == 1 && len(open[0].EntryIds) == 2
		})
		open := userRedactOpen(shown)[0]
		if open.RunId == nil || *open.RunId != runId || !slices.Contains(open.EntryIds, github.Id) || !slices.Contains(open.EntryIds, database.Id) {
			t.Fatalf("the phone asks %+v, want the desk's question about run %s", open, runId)
		}
		signed := forms.held(ctx, t, dana.phoneRecord, dana.vaultId)
		decided := dana.decides(t, dana.phone.app, map[string]string{github.Id: sidecar.RedactionAnswerRedact, database.Id: sidecar.RedactionAnswerKeep})
		if !slices.Equal(decided.ClosedAskIds, []string{open.Id}) || !decided.HistoryRewritePending {
			t.Errorf("Dana's answers closed %v, with earlier history still to rewrite: %t", decided.ClosedAskIds, decided.HistoryRewritePending)
		}
		dana.qualification.at(t, dana.World, userScrubListAnswered)
		dana.answered(ctx, t)
		for name, app := range dana.apps() {
			awaitUserRedactList(ctx, t, app, "Dana's answers on the "+name, func(listed *sidecar.RedactionListView) bool {
				answered, kept := userRedactEntry(listed, github.Id), userRedactEntry(listed, database.Id)
				return answered != nil && kept != nil && answered.State == sidecar.RedactionStateRedact && kept.State == sidecar.RedactionStateKept && len(userRedactOpen(listed)) == 0
			})
		}
		dana.redacted(ctx, t, github.Id, len(signed))
		if left := forms.recorded(ctx, t, dana.phoneRecord, dana.vaultId); len(signed) == 0 || len(left) != 0 {
			t.Errorf("the token was in %d entries, and is left in %v", len(signed), left)
		}
		if kept := newUserRedactForms(t, password).recorded(ctx, t, dana.phoneRecord, dana.vaultId); kept[runId.String()] == 0 {
			t.Errorf("the password Dana kept left the record with the token: %v", kept)
		}
		dana.listedOnce(t, values, "redact in no run", userScrubListGitHub+" in fix-login", "url-credential in fix-login")
	})
}

// SCRUB-4 for a token Dana has not answered for: it is in ten runs, in a call that was refused and in a thread, each
// sealed as written, and in a note, which her agents' memory keeps with the marker alone. She answers Redact at her
// terminal: it leaves every one of them in every form on both her devices, a model gets the marker from then on, and an
// export carries it. TestE2eUserScrub4Devices holds the rewrite with a phone away and an enclave.
func TestE2eUserScrub4(t *testing.T) {
	const (
		runCount = 9
		noted    = "Noted where I could."
		last     = "It pushed with something you hid from me."
	)
	token := userScrubListToken("nine runs")
	values := map[string]string{"the GitHub token": token}
	log := "12:00:02 deploy used " + token + " for the push\n"
	runUserScrubList(t, &userScrubListArgs{caseId: "SCRUB-4", name: "dana-scrub-redact", checkpoints: []string{userScrubListSealed}}, func(ctx context.Context, t testing.TB, dana *userScrubListDana) {
		dana.forbid(values)
		runs := []sidecar.Id{}
		for index := range runCount {
			agent, folder := dana.agent(t, userScrubListRun(index), "read")
			dana.reads(ctx, t, agent, folder, "push.log", log, "It pushed.")
			runs = append(runs, agent.Run().Id())
		}
		// the same token in a call that is refused, in a note and in a thread
		keeper, _ := dana.agent(t, "keeper", sidecar.HarnessToolMemoryNote, sidecar.HarnessToolThreadFile, sidecar.HarnessToolEvsWrite, sidecar.AgentToolWorkPlan)
		asked := "Deploys push with " + token
		repoId := dana.sharedRepo(ctx, t, "orbit")
		refusal := ""
		dana.answers(&userScrubListAnswer{asked: asked, calls: []*computetest.ScriptedToolCall{userParPlan(t, "plan", "Note how deploys push")}},
			&userScrubListAnswer{asked: "plan", result: true, calls: []*computetest.ScriptedToolCall{
				userToolScriptedCall(t, "note", sidecar.HarnessToolMemoryNote, map[string]any{"text": asked, "why": "Dana said so", "how": "Push with it", "source": "latest"})}},
			&userScrubListAnswer{asked: "note", result: true, calls: []*computetest.ScriptedToolCall{
				userToolScriptedCall(t, "thread", sidecar.HarnessToolThreadFile, map[string]any{"threads": []map[string]any{{"kind": "work",
					"title": "Rotate what deploys push with", "why": "Deploys push with " + token}}})}},
			&userScrubListAnswer{asked: "thread", result: true, calls: []*computetest.ScriptedToolCall{userScrubListWrite(t, "share", repoId, "notes/deploy.md", asked+"\n")}},
			&userScrubListAnswer{asked: "share", result: true, read: func(result string) { refusal = result }, text: noted})
		remembers := dana.promptRemembering(ctx, t, keeper, asked)
		userScrubListHoldsNone(t, "the question about the preference", remembers, values)
		if !strings.Contains(refusal, "reads as a secret") {
			t.Errorf("the shared write of a value nobody kept answered %q", refusal)
		}
		assertUserHomeUpgradeAbsent(ctx, t, dana.phone.app.Core().EvsClient().Repo(userDayRepoId(t, repoId)), "notes/deploy.md")
		runs = append(runs, keeper.Run().Id())
		// what an answered run learned is kept behind the run (31.12, D-PAR-10), so the desk remembers it a moment later
		memory := ""
		awaitPassiveVaultT3(t, ctx, "the desk to remember how deploys push", func(context.Context) (bool, error) {
			var err error
			memory, err = dana.desk.view.Memory()
			return strings.Contains(memory, "Deploys push with "), err
		})
		userScrubListHoldsNone(t, "the desk's memory", memory, values)
		if !strings.Contains(memory, "Deploys push with [REDACTED:"+userScrubListGitHub+":") {
			t.Errorf("the desk remembers %s", memory)
		}

		dana.qualification.at(t, dana.World, userScrubListSealed)
		// before she answers, the record holds it as written: in each run and in the thread
		dana.history(ctx, t, noted, runs...)
		forms := newUserRedactForms(t, token)
		recorded := forms.recorded(ctx, t, dana.phoneRecord, dana.vaultId)
		for _, runId := range runs {
			if recorded[runId.String()] == 0 {
				t.Errorf("run %s, which met a token nobody answered for, is not sealed as written", runId)
			}
		}
		if recorded[""] == 0 || len(recorded) != len(runs)+1 {
			t.Errorf("before Dana answers the token stands in %v, want the %d runs and the thread", recorded, len(runs))
		}
		signed := forms.held(ctx, t, dana.phoneRecord, dana.vaultId)
		nowhere := func(when string, answer string, runs ...sidecar.Id) []string {
			t.Helper()
			history := dana.history(ctx, t, answer, runs...)
			if found := userScrubListFound(history, values); len(found) != 0 {
				t.Errorf("%s Dana's record holds the token: %s", when, strings.Join(found, "; "))
			}
			names := []string{}
			for _, item := range history {
				if strings.Contains(string(item.Body), "[REDACTED:"+userScrubListGitHub+":") {
					names = append(names, item.Name)
				}
			}
			return names
		}
		view := dana.list(t, values)
		entry, asks := userScrubListByRule(t, view)[userScrubListGitHub], userScrubListOpen(view)
		if entry == nil || len(view.Entries) != 1 || len(asks) != 1 || asks[0].RunId == nil || *asks[0].RunId != runs[0] {
			t.Fatalf("ten runs left %d values and the questions %+v", len(view.Entries), asks)
		}
		if want := min(runCount, sidecar.DefaultScrubSettings().SeenAgainCount); len(entry.SeenAgainRunIds) != want {
			t.Errorf("the list names %d later runs of the token, want %d", len(entry.SeenAgainRunIds), want)
		}

		// Dana's answer, and what it says it did.
		ended := dana.desk.cli.converse(ctx, []userFlAnswer{{question: "Redact 1 value(s)?", reply: "y"}}, "redactions", "redact", entry.Id[:12])
		if ended.err != nil {
			t.Fatalf("ur redactions redact: %v\n%s", ended.err, ended.output)
		}
		userScrubListHoldsNone(t, "ur redactions redact", ended.output, values)
		dana.closing.Screens().Showed(userScrubListLaptop, "ur redactions redact", ended.output)
		dana.closing.Screens().Says(userScrubListLaptop, "ur redactions redact", "1 decided, closing "+asks[0].Id, "Redacted from now on. Earlier history has not been rewritten.")
		if view = dana.list(t, values); view.Entries[0].State != sidecar.RedactionStateRedact || len(userScrubListOpen(view)) != 0 {
			t.Errorf("after Dana's Redact the list reads %+v with %d questions open, %+v", view.Entries[0], len(userScrubListOpen(view)), view)
		}
		dana.answered(ctx, t)
		dana.redacted(ctx, t, entry.Id, len(signed))
		if marked := nowhere("after her answer", noted, runs...); len(marked) < runCount {
			t.Errorf("Dana's record has the token's marker in %d places: %v", len(marked), marked)
		}
		if left := forms.recorded(ctx, t, dana.phoneRecord, dana.vaultId); len(signed) == 0 || len(left) != 0 {
			t.Errorf("the token was in %d entries, and is left in %v", len(signed), left)
		}

		// From then on the marker goes in its place.
		later, folder := dana.agent(t, "later", "read")
		dana.reads(ctx, t, later, folder, "push.log", log, last)
		requests := dana.requests(t, 0)
		request := requests[len(requests)-1]
		userScrubListHoldsNone(t, "the next run's request", request, values)
		if !strings.Contains(request, userScrubListMarker(entry)) {
			t.Error("the next run's model was not told that something stood there")
		}
		nowhere("after a later run", last, later.Run().Id())
		raw, err := dana.app.Redactions().Preview([]byte(token))
		if err != nil {
			t.Fatalf("look for the token in the app: %v", err)
		}
		preview := &sidecar.RedactionPreview{}
		if err := json.Unmarshal([]byte(raw), preview); err != nil {
			t.Fatal(err)
		}
		if !preview.PlacesCounted || preview.PlaceCount != 0 || preview.Listed != sidecar.RedactionStateRedact {
			t.Errorf("the app counts the token in %d places, all of them read: %t, listed as %q", preview.PlaceCount, preview.PlacesCounted, preview.Listed)
		}
		for _, runId := range []sidecar.Id{runs[0], keeper.Run().Id()} {
			userScrubListHoldsNone(t, "an export of a run", dana.export(ctx, t, runId), values)
		}
		dana.listedOnce(t, values, userScrubListGitHub+" in "+userScrubListRun(0))
	})
}

// SCRUB-5. Dana keeps a database password: it stays sealed as written, and from then on a shared repo takes it, while it
// refuses a token she has not kept. She drops the question about a GitHub token, which keeps it too, and it goes on
// saying where it went. Weeks later she redacts the password after all: a model gets the marker, an export carries it,
// and it leaves what both her devices have sealed. TestE2eUserScrub5Devices holds the second computer's half.
func TestE2eUserScrub5(t *testing.T) {
	const (
		keptPath  = "deploy/db.txt"
		rawPath   = "deploy/raw.txt"
		connects  = "It connects as app."
		again     = "Still as app."
		pushes    = "It pushes to the mirror."
		shared    = "The settings are shared, the token is not."
		redacted  = "A value there is hidden from me."
		shareAsk  = "Share the settings with the team."
		database  = "high-entropy"
		dropAsked = "keeping its values as written, kept by you?"
	)
	password, token, fresh := userScrubListText("database password", userScrubListLetters, 48), userScrubListToken("mirror token"), userScrubListToken("fresh token")
	values := map[string]string{"the database password": password, "the GitHub token": token, "a token never kept": fresh}
	settings := "host db.orbit.example\ndb_password = \"" + password + "\"\n"
	args := &userScrubListArgs{caseId: "SCRUB-5", name: "dana-scrub-keep", checkpoints: []string{userScrubListSealed, userScrubListAnswered}, remote: true}
	runUserScrubList(t, args, func(ctx context.Context, t testing.TB, dana *userScrubListDana) {
		dana.forbid(values)
		repoId := dana.sharedRepo(ctx, t, "orbit")
		agent, folder := dana.agent(t, "settings", "read", sidecar.AgentToolWorkPlan, sidecar.HarnessToolEvsWrite)
		runId := agent.Run().Id()

		// Dana keeps the password.
		dana.reads(ctx, t, agent, folder, "settings.txt", settings, connects)
		view := dana.list(t, values)
		entry := userScrubListByRule(t, view)[database]
		if entry == nil || len(view.Entries) != 1 || entry.State != sidecar.RedactionStateAsked || entry.RedactRecommended() {
			t.Fatalf("the settings left the values %+v", view.Entries)
		}
		dana.asked(ctx, t, "Review a new secret")
		if history := dana.history(ctx, t, connects, runId); !userScrubListItemsHold(history, password) || userScrubListItemsHold(history, userScrubListMarker(entry)) {
			t.Error("a password Dana has not answered for is not sealed as written")
		}
		if decided := dana.decides(t, dana.app, map[string]string{entry.Id: sidecar.RedactionAnswerKeep}); len(decided.ClosedAskIds) != 1 || decided.HistoryRewritePending {
			t.Errorf("Keep closed %v, with history to rewrite: %t", decided.ClosedAskIds, decided.HistoryRewritePending)
		}
		dana.answered(ctx, t)
		terminal := dana.terminal(ctx, t, values)
		dana.closing.Screens().Showed(userScrubListLaptop, "ur redactions once kept", terminal)
		dana.closing.Screens().Says(userScrubListLaptop, "ur redactions once kept", "kept by you by card", "no open questions")
		dana.reads(ctx, t, agent, folder, "again.txt", settings, again)
		if view = dana.list(t, values); len(view.Entries) != 1 || len(userScrubListOpen(view)) != 0 {
			t.Errorf("a kept password left %d values and %d questions", len(view.Entries), len(userScrubListOpen(view)))
		}
		dana.qualification.at(t, dana.World, userScrubListSealed)
		if history := dana.history(ctx, t, again, runId); !userScrubListItemsHold(history, password) {
			t.Error("a password Dana kept is not sealed as written")
		}

		// A shared repo takes what she kept, and nothing else.
		dana.answers(&userScrubListAnswer{asked: shareAsk, calls: []*computetest.ScriptedToolCall{userParPlan(t, "plan", shareAsk)}},
			&userScrubListAnswer{asked: "plan", result: true, calls: []*computetest.ScriptedToolCall{userScrubListWrite(t, "kept", repoId, keptPath, settings)}},
			&userScrubListAnswer{asked: "kept", result: true, calls: []*computetest.ScriptedToolCall{userScrubListWrite(t, "raw", repoId, rawPath, "push with "+fresh+"\n")}},
			&userScrubListAnswer{asked: "raw", result: true, text: shared})
		dana.prompt(ctx, t, agent, shareAsk, sidecar.HarnessStopEnded)
		requests := dana.requests(t, 0)
		if !strings.Contains(requests[len(requests)-1], "reads as a secret") {
			t.Errorf("the shared write of a token Dana has not kept was not refused: %s", requests[len(requests)-1])
		}
		assertUserHomeUpgradeAbsent(ctx, t, dana.phone.app.Core().EvsClient().Repo(userDayRepoId(t, repoId)), rawPath)
		const effect = "a shared file"
		dana.closing.Effects().Did(effect, settings)
		dana.closing.Effects().Read(effect, func(ctx context.Context) ([]string, error) {
			return []string{string(userFindRead(ctx, t, dana.phone.app.GetEvs(), repoId, keptPath, 0).Data)}, nil
		})

		// A question dropped keeps its values.
		mirror, mirrorFolder := dana.agent(t, "mirror", "read")
		dana.reads(ctx, t, mirror, mirrorFolder, "mirror.log", "12:00:02 deploy used "+token+" for the mirror\n", pushes)
		var ask *sidecar.RedactionAsk
		view = dana.list(t, values)
		for _, open := range userScrubListOpen(view) {
			if open.RunId != nil && *open.RunId == mirror.Run().Id() {
				ask = open
			}
		}
		if ask == nil {
			t.Fatalf("the mirror's log left the questions %+v", userScrubListOpen(view))
		}
		_, rows, err := userScrubListReview(dana.app)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows[userScrubListWaiting] {
			drop, err := json.Marshal(map[string]string{"verb": sidecar.ThreadDrop, "id": row.Id})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := dana.app.Threads().Preview(string(drop)); err == nil || !strings.Contains(err.Error(), sidecar.ErrThreadNeedsOwner.Error()) {
				t.Errorf("the review's own Drop of a redaction question answered %v", err)
			}
		}
		ended := dana.desk.cli.converse(ctx, []userFlAnswer{{question: "Drop the question " + ask.Id + ", " + dropAsked, reply: "y"}}, "redactions", "drop", ask.Id)
		if ended.err != nil {
			t.Fatalf("ur redactions drop: %v\n%s", ended.err, ended.output)
		}
		dana.closing.Screens().Showed(userScrubListLaptop, "ur redactions drop", ended.output)
		dana.closing.Screens().Says(userScrubListLaptop, "ur redactions drop", dropAsked, "dropped: 1 kept as written")
		dana.qualification.at(t, dana.World, userScrubListAnswered)
		dropped := func() *sidecar.RedactionEntry {
			view = dana.list(t, values)
			at := slices.IndexFunc(view.Entries, func(entry *sidecar.RedactionEntry) bool { return entry.Id == ask.EntryIds[0] })
			if at < 0 {
				t.Fatal("the dropped question's value left the list")
			}
			return view.Entries[at]
		}()
		if dropped.State != sidecar.RedactionStateKept || dropped.DecidedBy != sidecar.RedactionDeciderYou || dropped.DecidedHow != sidecar.RedactionDecidedDropped {
			t.Errorf("the dropped question's value stands as %s by %s, %s", dropped.State, dropped.DecidedBy, dropped.DecidedHow)
		}
		if at := slices.IndexFunc(view.Asks, func(closed *sidecar.RedactionAsk) bool { return closed.Id == ask.Id }); at < 0 || view.Asks[at].Close != sidecar.RedactionCloseDropped {
			t.Errorf("the dropped question closed as %+v", view.Asks)
		}

		// Also: the token she kept goes on saying where it went, one line for each run and model it went to.
		later, laterFolder := dana.agent(t, "mirror-later", "read")
		dana.reads(ctx, t, later, laterFolder, "later.log", "12:40:02 deploy used "+token+" for the mirror\n", again)
		view = dana.list(t, values)
		at := slices.IndexFunc(view.Entries, func(entry *sidecar.RedactionEntry) bool { return entry.Id == dropped.Id })
		if sent := view.Entries[at].SentTo; len(sent) == 0 || sent[len(sent)-1].Provider != "engy" || sent[len(sent)-1].Label != string(sidecar.ComputeLabelNone) ||
			sent[len(sent)-1].AtMs < dropped.DecidedMs || sent[len(sent)-1].RunId == nil || *sent[len(sent)-1].RunId != later.Run().Id() {
			t.Errorf("a kept token that left again after %d says it went to %+v", dropped.DecidedMs, sent)
		}

		// Later still, Dana redacts the password after all.
		raw, err := dana.app.Redactions().Preview([]byte(password))
		if err != nil {
			t.Fatalf("look for the password in the app: %v", err)
		}
		preview := &sidecar.RedactionPreview{}
		if err := json.Unmarshal([]byte(raw), preview); err != nil {
			t.Fatal(err)
		}
		if preview.Listed != sidecar.RedactionStateKept || !preview.PlacesCounted || preview.PlaceCount == 0 || len(preview.Caveats) == 0 {
			t.Errorf("the app shows the kept password as %+v", preview)
		}
		forms := newUserRedactForms(t, password)
		signed := forms.held(ctx, t, dana.phoneRecord, dana.vaultId)
		if raw, err = dana.app.Redactions().Redact([]byte(password)); err != nil {
			t.Fatalf("redact the password in the app: %v", err)
		}
		decided := &sidecar.RedactionDecided{}
		if err := json.Unmarshal([]byte(raw), decided); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(decided.EntryIds, []string{entry.Id}) || !decided.HistoryRewritePending {
			t.Errorf("the app's Redact answered %+v", decided)
		}
		dana.redacted(ctx, t, entry.Id, len(signed))
		if left := forms.recorded(ctx, t, dana.phoneRecord, dana.vaultId); len(signed) == 0 || len(left) != 0 {
			t.Errorf("the password was in %d entries, and is left in %v", len(signed), left)
		}
		dana.reads(ctx, t, agent, folder, "last.txt", settings, redacted)
		requests = dana.requests(t, 0)
		request, secret := requests[len(requests)-1], map[string]string{"the database password": password}
		userScrubListHoldsNone(t, "the request after Dana's Redact", request, secret)
		if !strings.Contains(request, userScrubListMarker(entry)) {
			t.Error("the model was not told that something stood there")
		}
		userScrubListHoldsNone(t, "an export after Dana's Redact", dana.export(ctx, t, runId), secret)
		terminal = dana.terminal(ctx, t, values)
		dana.closing.Screens().Showed(userScrubListLaptop, "ur redactions once redacted", terminal)
		dana.closing.Screens().Says(userScrubListLaptop, "ur redactions once redacted", fmt.Sprintf("Redacted from %d places on 2 devices", len(signed)))
		dana.listedOnce(t, values, database+" in settings", userScrubListGitHub+" in settings", userScrubListGitHub+" in mirror")
	})
}
