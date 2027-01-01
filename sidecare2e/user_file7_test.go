//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// FILE-7: a redaction takes its links with it. Dana pastes a token into a prompt that names three files, one of them by a
// path that holds it, and another repo has a file whose own name holds it. She redacts it at her terminal.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// A value in the form GitHub's tokens had before their ghp prefix, which no one was ever given, the index'th of the case.
// A token of today's form never reaches the history: the laptop's scanner knows it and seals the words without it. This
// one has only its forty digits, so it stays until Dana says what it is.
func userFile7Token(index uint64) string {
	const digits = "0123456789abcdef"
	// a fixed seed, so that the index'th is the same wherever the case asks for it
	random := rand.New(rand.NewPCG(7, index))
	token := make([]byte, 40)
	for at := range token {
		token[at] = digits[random.IntN(len(digits))]
	}
	return string(token)
}

// Redacting a value drops the links that hold it and folds the turn again without it, and names the files that keep it.
func TestE2eUserFile7(t *testing.T) {
	runUserFileReach(t, &userFileReachArgs{caseId: "FILE-7", name: "dana-redacts", leftOut: map[sidecartest.CaseCheck]string{
		sidecartest.CaseCheckRecord: "the case reads the redacted history by what a find of it answers",
		sidecartest.CaseCheckOnce:   "the redaction is one value on Dana's list, which the case reads",
	}}, func(ctx context.Context, t testing.TB, reach *userFileReach) {
		desk, closing := reach.desk, reach.closing
		reach.keepHistory(t)
		capture := closing.currentCapture()
		token, toolToken := userFile7Token(1), userFile7Token(2)
		const toolKind = "a token in a tool's result"
		closing.Plant(capture, "a pasted token", token)
		closing.Plant(capture, toolKind, toolToken)
		closing.settings.Privacy.UnshownKindReasons[toolKind] = "the laptop's own agent reads it, and Dana redacts it before any view is asked for it"

		// her list belongs to one network, so she redacts in the app she signed in to
		signedIn := openUserScrubApp(ctx, t, reach.space, session.NewByJwt(reach.network.NetworkId, reach.network.OwnerUserId, "dana-redacts", false, false).Testing_Sign(),
			desk.core, filepath.Dir(desk.cli.home), desk.cli.instance)
		ops, app := reach.addRepo(ctx, t, "ops"), reach.addRepo(ctx, t, "app")
		named, linked := "exports/backup-"+token+".txt", "logs/"+token+".log"
		ops.save(ctx, t, "keys/ghp-backup.txt", "Kept in the safe.\n")
		ops.save(ctx, t, named, "An export.\n")
		app.save(ctx, t, "notes/plan.md", "The plan.\n")
		app.save(ctx, t, linked, "A build log.\n")
		app.save(ctx, t, "config/owl.txt", "owl = "+toolToken+"\n")

		agent := desk.newAgent(ctx, "dana-keys", sidecar.HarnessToolEvsRead)
		prompt := "Rotate " + token + " before the heron launch. It is in " + ops.url("keys/ghp-backup.txt") + " and the plan is " + app.url("notes/plan.md") +
			", and a build left it in " + app.url(linked) + " too."
		desk.script(userFileSays(&computetest.ScriptedMatch{UserText: "before the heron launch"}, "I will rotate it."))
		desk.prompt(ctx, agent, prompt)
		if err := flushCaseRecord(ctx, desk.record); err != nil {
			t.Fatal(err)
		}
		history := func(words string) []*sidecar.FileFindMatch {
			t.Helper()
			matches := []*sidecar.FileFindMatch{}
			for _, file := range findUserFiles(t, desk.app, map[string]any{"query": words, "limit": 100}).Files {
				if !strings.HasPrefix(file.Why, "name: ") {
					matches = append(matches, file)
				}
			}
			return matches
		}
		const words = "rotate heron launch"
		led := []string{"nothing yet"}
		awaitPassiveVaultT3(t, ctx, "the three files Dana named by what she said", func(context.Context) (bool, error) {
			if now := userFoundPaths(&sidecar.FileFindResult{Files: history(words)}); !slices.Equal(now, led) {
				led = now
				t.Logf("what Dana said leads to %v", led)
			}
			return len(led) == 3, nil
		})

		// 2. Her terminal names both repos before she confirms: the one a link led to, and the one no history mentions.
		warnings := []string{"Also in a file's name in " + app.remote + ". The name will stay the same.", "Also in a file's name in " + ops.remote + ". The name will stay the same."}
		output, err := answerUserCliPrompt(t, desk.cli.command(ctx, desk.cli.executable, "redact", token), "", "wherever it is met from now on? [y/N] ", "y", nil)
		if err != nil {
			t.Fatalf("ur redact: %v\n%s", err, output)
		}
		for _, warning := range warnings {
			if !strings.Contains(string(output), warning+"\n") {
				t.Errorf("ur redact did not say %q:\n%s", warning, output)
			}
		}
		if !strings.Contains(string(output), "Added to the redaction list") || strings.Contains(string(output), token) {
			t.Errorf("ur redact printed\n%s", output)
		}
		closing.Screens().Showed("laptop", "ur redact", string(output))
		closing.Screens().Says("laptop", "ur redact", warnings...)

		// 1. The turn keeps the two links beside the token and loses the one that held it. It reads with the marker.
		kept := history(words)
		paths := userFoundPaths(&sidecar.FileFindResult{Files: kept})
		slices.Sort(paths)
		want := []string{app.url("notes/plan.md"), ops.url("keys/ghp-backup.txt")}
		slices.Sort(want)
		if !slices.Equal(paths, want) {
			t.Errorf("after the redaction the turn leads to %v, want %v", paths, want)
		}
		for _, file := range kept {
			if strings.Contains(file.Why, token) || !strings.Contains(file.Why, "[REDACTED:") {
				t.Errorf("after the redaction %s is found because %q", file.Path, file.Why)
			}
		}
		if found := history(token); len(found) != 0 {
			t.Errorf("a find by the token still finds %s in history: %q", found[0].Path, found[0].Why)
		}
		rows, _ := reach.urFind(ctx, t, token)
		if len(rows) != 2 {
			t.Errorf("ur find by the token gave %v, want the two files whose names hold it", rows)
		}
		for _, row := range rows {
			if path, why, _ := strings.Cut(row, " — "); path != ops.shown(named) && path != app.shown(linked) || strings.Contains(why, token) {
				t.Errorf("ur find by the token printed %q", row)
			}
		}

		// the files keep their names until Dana renames one
		for repo, path := range map[*userFileRepo]string{ops: named, app: linked} {
			if _, err := repo.repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &bytes.Buffer{}); err != nil {
				t.Errorf("the redaction took a file from %s: %v", repo.remote, err)
			}
		}
		ops.save(ctx, t, "exports/backup.txt", "An export.\n")
		if _, err := ops.repo.Write(ctx, &sidecar.EvsWriteArgs{Path: named, Remove: true}); err != nil {
			t.Fatal(err)
		}
		if preview := previewUserFileRedaction(t, reach, signedIn, token); !slices.Equal(preview.FileRepositories, []string{app.remote}) {
			t.Errorf("after Dana renamed the export her app still names %v", preview.FileRepositories)
		}
		closing.Screens().Says("laptop", "a redaction's preview", app.remote)

		// Also: a token only a tool's result held goes the same way, and its turn has no link to lose.
		owl := "Read the owl settings in " + app.url("config/owl.txt") + " please."
		desk.script(
			userFileStep(&computetest.ScriptedMatch{UserText: owl}, userToolScriptedCall(t, "owl", sidecar.HarnessToolEvsRead, map[string]any{"repo": app.id.String(), "path": "config/owl.txt"})),
			userFileSays(&computetest.ScriptedMatch{ToolCallId: "owl"}, "It holds one key."))
		if turn := desk.prompt(ctx, agent, owl); turn.call(t, "owl").failed {
			t.Fatalf("the agent did not read the settings: %s", turn.call(t, "owl").text)
		}
		if err := flushCaseRecord(ctx, desk.record); err != nil {
			t.Fatal(err)
		}
		awaitPassiveVaultT3(t, ctx, "the owl settings by what Dana said", func(context.Context) (bool, error) { return len(history("read owl settings")) == 1, nil })
		preview := previewUserFileRedaction(t, reach, signedIn, toolToken)
		if preview.PlaceCount == 0 || !preview.PlacesCounted || len(preview.FileRepositories) != 0 {
			t.Errorf("the app counts the tool's token in %d places, files %v", preview.PlaceCount, preview.FileRepositories)
		}
		if _, err := signedIn.Redactions().Redact([]byte(toolToken)); err != nil {
			t.Fatalf("redact the tool's token in the app: %v", err)
		}
		if found := findUserFiles(t, desk.app, map[string]any{"query": toolToken}); len(found.Files) != 0 {
			t.Errorf("a find by the tool's token gives %v", userFoundPaths(found))
		}
		if left := history("read owl settings"); len(left) != 1 || left[0].Path != app.url("config/owl.txt") {
			t.Errorf("redacting the tool's token changed what the turn leads to: %v", left)
		}
		if after := previewUserFileRedaction(t, reach, signedIn, toolToken); after.Listed != sidecar.RedactionStateRedact {
			t.Errorf("the tool's token stands on Dana's list as %q", after.Listed)
		}
	})
}

// What the laptop's app says before it redacts value.
func previewUserFileRedaction(t testing.TB, reach *userFileReach, app *sdk.Sidecar, value string) *sidecar.RedactionPreview {
	t.Helper()
	shown, err := app.Redactions().Preview([]byte(value))
	if err != nil {
		t.Fatalf("preview a redaction in the app: %v", err)
	}
	preview := &sidecar.RedactionPreview{}
	if err := json.Unmarshal([]byte(shown), preview); err != nil {
		t.Fatal(err)
	}
	reach.closing.Screens().Showed("laptop", "a redaction's preview", shown)
	return preview
}
