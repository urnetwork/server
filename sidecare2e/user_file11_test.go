//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// FILE-11: names, links and turns stay sealed. Dana's laptop saves fifty files whose names are secret to a shared repo,
// watches a folder of her own, and runs an agent she names one of the files to. Everything the hosted side keeps, logs,
// counts or passes is read for a name, a link, or a byte of the laptop's index.
package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userFile11Count  = 50
	userFile11Prompt = "What does secret-plan-3.md say about the heron launch?"
	userFile11Answer = "The heron launch waits for the ringing permit."
	userFile11Body   = "The heron launch waits for the ringing permit until spring."
	userFile11Folder = "tern-ledger-of-the-north-shore.md"
)

func userFile11Path(index int) string { return fmt.Sprintf("secret-plan-%d.md", index) }

// No server sees a name, a path, a link or a turn's words.
func TestE2eUserFile11(t *testing.T) {
	runUserFileReach(t, &userFileReachArgs{caseId: "FILE-11", name: "dana-names", leftOut: map[sidecartest.CaseCheck]string{
		sidecartest.CaseCheckRecord: "the case reads the run's signed session and its links on the phone, and the save each index file came with",
	}}, func(ctx context.Context, t testing.TB, reach *userFileReach) {
		desk, closing := reach.desk, reach.closing
		capture := closing.currentCapture()
		const nameKind, folderKind, wordsKind = "a file's name", "a name in the laptop's own folder", "a turn's words"
		for index := 1; index <= userFile11Count; index++ {
			closing.Plant(capture, nameKind, userFile11Path(index))
		}
		closing.Plant(capture, nameKind, "secret-plan-")
		closing.Plant(capture, folderKind, userFile11Folder)
		closing.Plant(capture, wordsKind, userFile11Prompt)
		closing.Plant(capture, wordsKind, userFile11Answer)
		closing.Plant(capture, "a file's text", userFile11Body)

		// 1. Fifty files in ur://acme/notes. The names index is written by the save that made the file, sealed and padded.
		notes := reach.addRepo(ctx, t, "notes")
		pushIds := map[sidecar.Id]bool{}
		zeroTail, versions := 0, []string{}
		for index := 1; index <= userFile11Count; index++ {
			text := fmt.Sprintf("Plan %d of Dana's fixture.\n", index)
			if index == 3 {
				text = userFile11Body + "\n"
			}
			wrote := notes.save(ctx, t, userFile11Path(index), text)
			pushIds[wrote.PushId] = true
			versions = append(versions, fmt.Sprintf("%s v%d", userFile11Path(index), wrote.PathVersion))
			if index%5 == 0 {
				zeroTail = max(zeroTail, checkUserFile11Index(ctx, t, notes.repo, index, wrote.PushId, pushIds))
			}
		}
		// the pad is drawn below a step of at least 32 bytes, so ten saves that all ended in under eight are not padded
		if zeroTail < 8 {
			t.Errorf("no index file of ten saves ended in more than %d bytes of padding", zeroTail)
		}
		rows, beside := reach.urFind(ctx, t, "secret-plan-*.md")
		if len(rows) != userFile11Count || beside != "" {
			t.Errorf("ur find gave %d files and said %q, want the %d Dana saved", len(rows), beside, userFile11Count)
		}
		// the phone names the repo by its network's label, which the desk's core never asked for
		phoneCore := reach.phone.app.Core()
		awaitUserFilePhoneLabel(ctx, t, phoneCore)
		onPhone := userFileRemote(t, phoneCore, phoneCore.EvsClient(), notes.id)
		if found := findUserFiles(t, reach.phone.app, map[string]any{"pattern": "secret-plan-*.md", "path": onPhone}); len(found.Files) != userFile11Count {
			t.Errorf("the phone's find gave %d files: %v", len(found.Files), found.Coverage)
		}
		closing.Effects().Read("a save", func(ctx context.Context) ([]string, error) {
			kept := []string{}
			for index := 1; index <= userFile11Count; index++ {
				history, err := notes.repo.History(ctx, &sidecar.EvsReadArgs{Path: userFile11Path(index)})
				if err != nil {
					return nil, err
				}
				for _, version := range history.Versions {
					kept = append(kept, fmt.Sprintf("%s v%d", userFile11Path(index), version.Version))
				}
			}
			return kept, nil
		})
		for _, version := range versions {
			closing.Effects().Did("a save", version)
		}

		// 2. The laptop indexes the names of ~/notes for itself: no byte of that index leaves it.
		folder := reach.watchFolder(ctx, t, "notes", map[string]string{userFile11Folder: "Terns.\n", "2026/spring-count.md": "Two.\n"})
		for path, id := range desk.core.FileFolderIds(folder) {
			capture.Forbid("the index's id of "+path, id.Bytes())
			capture.Forbid("the index's id of "+path+" as text", []byte(id.String()))
		}
		if rows, _ := reach.urFind(ctx, t, "tern", "ledger"); !slices.ContainsFunc(rows, func(row string) bool { return strings.HasPrefix(row, folder+"/"+userFile11Folder) }) {
			t.Errorf("the laptop did not find its own folder's file: %v", rows)
		}

		// 3. Dana names a file to an agent, which finds and reads it.
		agent := desk.newAgent(ctx, "dana-launch", "find", sidecar.HarnessToolEvsRead)
		desk.script(
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: userFile11Prompt},
				ToolCalls: []*computetest.ScriptedToolCall{userToolScriptedCall(t, "find-plan", "find", map[string]any{"pattern": "secret-plan-3.md", "path": notes.remote})}},
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: "find-plan", ToolResultText: notes.url(userFile11Path(3))},
				ToolCalls: []*computetest.ScriptedToolCall{userToolScriptedCall(t, "read-plan", sidecar.HarnessToolEvsRead, map[string]any{"repo": notes.id.String(), "path": userFile11Path(3)})}},
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: "read-plan", ToolResultText: userFile11Body}, Text: []string{userFile11Answer}},
		)
		turn := desk.prompt(ctx, agent, userFile11Prompt)
		if turn.answer != userFile11Answer || turn.call(t, "read-plan").failed {
			t.Fatalf("the agent answered %q after %v", turn.answer, turn.order)
		}
		if err := desk.record.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		nodes := awaitUserFileSession(ctx, t, reach.phoneRecord, reach.vaultId, agent.Run().Id(), userFile11Answer)
		links := userFileLinks(nodes)
		if !slices.ContainsFunc(links, func(link *protocol.FileLink) bool {
			return bytes.Equal(link.GetRepoId(), notes.id.Bytes()) && link.GetPath() == userFile11Path(3)
		}) {
			t.Errorf("no entry of the session links the file Dana named: %v", links)
		}
		closing.Screens().Showed("laptop", "the app's view of the runs", desk.events.shown())
		phoneSaid := []string{}
		for _, node := range nodes {
			phoneSaid = append(phoneSaid, string(node.Body.GetItem()))
		}
		closing.Screens().Showed("phone", "the run's session", strings.Join(phoneSaid, "\n"))
	})
}

// Reads the repo's index after the count'th save: it names every file so far, its manifest came with that save and each
// of its files with one of the saves. It answers the longest padding a file of it ends in.
func checkUserFile11Index(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, count int, last sidecar.Id, pushIds map[sidecar.Id]bool) int {
	t.Helper()
	files, err := sidecar.ReadSearchTestEvsIndexFiles(ctx, repo, nil)
	if err != nil {
		t.Fatalf("read the repo's index after save %d: %v", count, err)
	}
	names, zeroTail, cameWithLast := 0, 0, false
	for path, plaintext := range files {
		info, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path}, &bytes.Buffer{})
		if err != nil {
			t.Fatalf("read the save index file %s came with: %v", path, err)
		}
		if !pushIds[info.PushId] {
			t.Errorf("index file %s came with a push that saved no file", path)
		}
		cameWithLast = cameWithLast || info.PushId == last
		if strings.HasPrefix(path, ".ur-index/i1/n/") {
			names += bytes.Count(plaintext, []byte("secret-plan-"))
			zeroTail = max(zeroTail, userFileZeroTail(plaintext))
		}
	}
	if names < count || !cameWithLast {
		t.Errorf("after save %d the index holds %d names, and its newest file came with the save: %t", count, names, cameWithLast)
	}
	return zeroTail
}

// Step 3's last clause and the Also: the turn's words and links reach the store in the vault's index files too, in the
// run card's companion push, padded as every index file is.
func TestE2eUserFile11InTheCompanionPush(t *testing.T) {
	t.Skip("no device writes its vault's index files yet: sidecar's newIndexCompanion (evs_index_companion.go), which folds a run's card and its turns and pushes them beside the record, has no caller outside its unit tests")
}
