//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// FILE-1 to FILE-5 (INTEGRATION.md; DESIGN-COMPUTE §39.5 to §39.11): files found by their names, by what was said of them
// and by their links, over a person's worktrees, folders and repos.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// How soon a find lists a file another program saved (§39.6).
const userFile1EventLimit = 2 * time.Second

// A scanned page as a scanner's app saves it: no text in it, so no trigram document holds the file.
func userFile1Receipt(number int) string {
	return fmt.Sprintf("%%PDF-1.4\n%%\xe2\xe3\xcf\xd3\n1 0 obj\x00\x01\x02\x03%08x\x00\x00endobj\n%%%%EOF\n", number)
}

func userFile1ReceiptPath(number int) string { return fmt.Sprintf("scans/receipt-%04d.pdf", number) }

// Fills repo with settings.NotesFileCount files, its receipts among them, a push at a time.
func fillUserFile1Notes(ctx context.Context, t testing.TB, repo *userFileRepo, settings *userFileSettings) {
	t.Helper()
	writes := []*sidecar.EvsPathWrite{}
	push := func() {
		t.Helper()
		if len(writes) == 0 {
			return
		}
		started := time.Now()
		if _, err := repo.repo.WritePaths(ctx, &sidecar.EvsWritePathsArgs{Writes: writes}); err != nil {
			t.Fatalf("save %d of the notes: %v", len(writes), err)
		}
		t.Logf("pushed %d notes in %v", len(writes), time.Since(started).Round(time.Millisecond))
		writes = nil
	}
	for index := range settings.NotesFileCount {
		path, content := fmt.Sprintf("daily/%03d/note-%06d.md", index/1000, index), fmt.Sprintf("Note %d.\n", index)
		if index < settings.ReceiptCount {
			path, content = userFile1ReceiptPath(index+1), userFile1Receipt(index+1)
		}
		writes = append(writes, &sidecar.EvsPathWrite{Path: path, Content: strings.NewReader(content)})
		if len(writes) == settings.PushFileCount {
			push()
		}
	}
	push()
}

// A file made a moment ago is found by name, with no walk.
func TestE2eUserFile1(t *testing.T) {
	settings := defaultUserFileSettings()
	runUserFileReach(t, &userFileReachArgs{caseId: "FILE-1", name: "dana-names",
		leftOut: map[sidecartest.CaseCheck]string{
			sidecartest.CaseCheckOnce:   "the case only finds; the files it finds are its fixture's and are counted where it makes them",
			sidecartest.CaseCheckRecord: "the case reads the agent's signed session and its links on the phone",
		},
		configure: func(world *userToolWorldSettings) {
			world.ComputerCount, world.Timeout = 2, 9*time.Minute
		},
	}, func(ctx context.Context, t testing.TB, reach *userFileReach) {
		desk, closing := reach.desk, reach.closing
		home := desk.cli.home
		const nameKind, unlistedKind = "a file's name", "a name no find may list"
		for kind, names := range map[string][]string{
			nameKind:     {"q3-budget-final.md", userFile1ReceiptPath(412)},
			unlistedKind: {"vaulted-ledger-token.txt", "private-ledger.md"},
		} {
			for _, name := range names {
				closing.Plant(closing.currentCapture(), kind, name)
			}
		}
		closing.settings.Privacy.UnshownKindReasons[unlistedKind] = "one is in Dana's secret repo and one outside the folder she added, and the case checks that no find gives them"
		app, notes := reach.addRepo(ctx, t, "app"), reach.addRepo(ctx, t, "notes")
		reach.openGit(ctx, t, app, map[string]string{"docs/old.md": "The old page.\n", "src/main.go": "package main\n"})
		// 120,000 files are more than one drive's writes pay for
		reach.World.AllotWrites(t, worldWriteBudgetOf(settings.NotesDriveCount))
		started := time.Now()
		fillUserFile1Notes(ctx, t, notes, settings)
		t.Logf("saved %d notes in %v", settings.NotesFileCount, time.Since(started).Round(time.Millisecond))

		folder := filepath.Join(home, "notes")
		writeUserFile(t, filepath.Join(folder, "2025", "summary.md"), "Last year.\n")
		writeUserFile(t, filepath.Join(folder, "2026", "ideas.md"), "Ideas.\n")
		// beside the folder, which Dana did not add
		writeUserFile(t, filepath.Join(home, "private-ledger.md"), "Not for the index.\n")
		reach.watchFolders(t, nil)
		reach.addFolder(t, folder)
		reach.awaitFolder(ctx, t, folder, time.Minute)
		member := desk.device.MemberId
		secret, err := reach.writer.CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{Kind: protocol.RepoKind_REPO_KIND_SECRET, OwnerMemberId: &member, Confirmed: true})
		if err != nil {
			t.Fatalf("make Dana's secret repo: %v", err)
		}
		awaitWorldRepoKeys(t, ctx, reach.World, reach.network, secret.RepoId())
		if _, err := secret.Write(ctx, &sidecar.EvsWriteArgs{Path: "vaulted-ledger-token.txt", Content: strings.NewReader("synthetic\n"), Size: 10}); err != nil {
			t.Fatalf("save a secret: %v", err)
		}

		// 1. The agent's own write is in the index before its result returns, and the find of it opens no directory.
		agent := desk.newAgent(ctx, "dana-planner", userBot1Tools()...)
		// a turn that wrote a page leaves a memory, which a later prompt of like words begins with
		desk.model.own = []string{"memory"}
		const draft = "Open the app repo and draft the plan."
		beforeFind, afterFind := computetest.NewScriptedStall(0), computetest.NewScriptedStall(0)
		desk.script(userToolPlanned(t,
			userFileStep(&computetest.ScriptedMatch{UserText: draft}, userFileClone(t, "clone", reach.gitRemote(app))),
			userFileStep(userFileAfter("clone"), userToolScriptedCall(t, "draft", "write", map[string]any{"path": "drafts/plan.md", "content": "# The plan\n"})),
			&computetest.ScriptedTurn{Match: userFileAfter("draft"), Stall: beforeFind, ToolCalls: []*computetest.ScriptedToolCall{userToolScriptedCall(t, "own", "find", map[string]any{"pattern": "**/plan.md"})}},
			&computetest.ScriptedTurn{Match: userFileAfter("own"), Stall: afterFind, Text: []string{"The plan is drafted."}},
		)...)
		from := desk.send(ctx, agent, draft)
		awaitUserFileStall(ctx, t, beforeFind, "the agent to have written the plan")
		// what the clone and the write made is read once more, a moment after their events, and is none of the find's
		awaitPassiveVaultT3(t, ctx, "the workspace's index to be at rest", func(step context.Context) (bool, error) {
			resting := newInst1Watch(t, reach.workspaces())
			select {
			case <-step.Done():
				return false, step.Err()
			case <-time.After(2 * sidecar.DefaultFileFindSettings().FolderRefreshDelay):
			}
			return len(resting.Opened(t)) == 0, nil
		})
		work, folders := newInst1Watch(t, reach.workspaces()), newInst1Watch(t, folder)
		beforeFind.Release()
		awaitUserFileStall(ctx, t, afterFind, "the agent to have found the plan")
		if opened := append(work.Opened(t), folders.Opened(t)...); len(opened) != 0 {
			t.Errorf("the find opened %v", opened)
		}
		afterFind.Release()
		turn := desk.awaitTurn(ctx, agent, from)
		if turn.call(t, "clone").failed || turn.call(t, "draft").failed {
			t.Fatalf("the agent did not draft in its worktree: %s%s", turn.call(t, "clone").text, turn.call(t, "draft").text)
		}
		if rows := userFileRows(t, turn, "own"); !slices.Equal(rows, []string{"drafts/plan.md"}) {
			t.Errorf("the find of **/plan.md printed %v", rows)
		}

		// 2. Another program's file, from the daemon's own index. Dana looked for it before it was there, which also reads
		// the names of her repos, all 120,000 notes, for the first time.
		budget := filepath.Join(folder, "2026", "q3-budget.md")
		looked := time.Now()
		if found := userFoundPaths(findUserFiles(t, desk.app, map[string]any{"query": "q3-budget"})); slices.Contains(found, budget) {
			t.Errorf("a find gave the budget before anyone saved it: %v", found)
		}
		t.Logf("the first find over every place Dana's files are took %v", time.Since(looked).Round(time.Millisecond))
		writeUserFile(t, budget, "The budget.\n")
		saved := time.Now()
		awaitPassiveVaultT3(t, ctx, "the budget another program saved", func(context.Context) (bool, error) {
			return userFoundFile(findUserFiles(t, desk.app, map[string]any{"query": "q3-budget"}), budget) != nil, nil
		})
		if waited := time.Since(saved); userFile1EventLimit < waited {
			t.Errorf("the budget was found %v after it was saved", waited)
		}
		if rows, _ := reach.urFind(ctx, t, "q3-budget"); !strings.HasPrefix(rows[0], budget+" — ") {
			t.Errorf("ur find q3-budget printed %v", rows)
		}

		// The same in the agent's own workspace, where Dana saves an export from another program: its next find has it.
		space, err := userOneWorkspace(reach.workspaces())
		if err != nil {
			t.Fatalf("the agent has %v", err)
		}
		writeUserFile(t, filepath.Join(space, "drafts", "march", "export.csv"), "month,total\n")
		saved = time.Now()
		for looks := 1; ; looks += 1 {
			look, id := fmt.Sprintf("Look for the March export, look %d.", looks), fmt.Sprintf("export-%d", looks)
			desk.script(
				userFileStep(&computetest.ScriptedMatch{UserText: look}, userToolScriptedCall(t, id, "find", map[string]any{"pattern": "**/export.csv"})),
				userFileSays(userFileAfter(id), "I looked."))
			waited := time.Since(saved)
			if rows := userFileRows(t, desk.prompt(ctx, agent, look), id); slices.Equal(rows, []string{"drafts/march/export.csv"}) {
				break
			} else if userFile1EventLimit < waited {
				t.Fatalf("%v after another program saved the export in the agent's workspace, its find printed %v", waited, rows)
			}
		}

		// 3. The other computer keeps no index of what it pushes, so the find reads the push itself.
		studio, err := reach.network.Devices()[1].EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		receipt := userFile1ReceiptPath(412)
		pushed, err := studio.Repo(notes.id).Write(ctx, &sidecar.EvsWriteArgs{Path: receipt, Content: strings.NewReader(userFile1Receipt(412)), Size: int64(len(userFile1Receipt(412)))})
		if err != nil {
			t.Fatalf("push the receipt from the other computer: %v", err)
		}
		const ask = "Find April's receipt."
		desk.script(
			userFileStep(&computetest.ScriptedMatch{UserText: ask}, userToolScriptedCall(t, "receipt", "find", map[string]any{"query": "receipt 0412", "path": notes.remote})),
			userFileSays(userFileAfter("receipt"), "It is among the scans."))
		if rows := userFileRows(t, desk.prompt(ctx, agent, ask), "receipt"); !strings.HasPrefix(rows[0], notes.shown(receipt)) || strings.Contains(strings.Join(rows, "\n"), "indexing") {
			t.Errorf("the find of the receipt pushed at version %d printed %v", pushed.Version, rows)
		}

		// 4. Two renames, one by git and one on the disk. Each file keeps its id, and its old name finds it.
		const rename = "Rename the old page to new.md and commit."
		desk.script(userToolPlanned(t,
			userFileStep(&computetest.ScriptedMatch{UserText: rename}, userToolScriptedCall(t, "look", "read", map[string]any{"path": "docs/old.md"})),
			userFileStep(userFileAfter("look"), userFileGit(t, "move", "mv", "docs/old.md", "docs/new.md")),
			userFileStep(userFileAfter("move"), userFileGit(t, "commit", "commit", "-m", "Rename the old page")),
			userFileStep(userFileAfter("commit"), userToolScriptedCall(t, "former", "find", map[string]any{"query": "old.md", "path": "."})),
			userFileSays(userFileAfter("former"), "It is docs/new.md now."))...)
		turn = desk.prompt(ctx, agent, rename)
		if rows := userFileRows(t, turn, "former"); rows[0] != "docs/new.md — renamed from old.md" {
			t.Errorf("the find of the old page printed %v", rows)
		}
		if err := flushCaseRecord(ctx, desk.record); err != nil {
			t.Fatal(err)
		}
		calls := reach.awaitCallLinks(ctx, t, agent.Run().Id(), "look", "move")
		read, moved := userFileLink(calls["look"], 2, "docs/old.md"), userFileLink(calls["move"], 5, "docs/old.md")
		if read == nil || moved == nil || moved.GetPath() != "docs/new.md" || !bytes.Equal(read.GetFileId(), moved.GetFileId()) {
			t.Errorf("the renamed page's links: read %v, moved %v", read, moved)
		}
		before := desk.core.FileFolderIds(folder)["2026/q3-budget.md"]
		final := filepath.Join(folder, "2026", "q3-budget-final.md")
		if err := os.Rename(budget, final); err != nil {
			t.Fatal(err)
		}
		awaitPassiveVaultT3(t, ctx, "the renamed budget", func(context.Context) (bool, error) {
			_, held := desk.core.FileFolderIds(folder)["2026/q3-budget-final.md"]
			return held, nil
		})
		if after := desk.core.FileFolderIds(folder)["2026/q3-budget-final.md"]; before == (sidecar.Id{}) || after != before {
			t.Errorf("the renamed budget is file %s, was %s", after, before)
		}
		if rows, _ := reach.urFind(ctx, t, "q3-budget.md"); !strings.HasPrefix(rows[0], final+" — renamed from q3-budget.md") {
			t.Errorf("ur find q3-budget.md printed %v", rows)
		}
		closing.Screens().Says("laptop", "ur find", final+" — renamed from q3-budget.md")

		// What no index holds: git's own files, a secret repo's paths and the home folder outside the added folder.
		for _, request := range []map[string]any{
			{"query": "vaulted-ledger-token"}, {"query": "private-ledger"}, {"pattern": "**/HEAD"}, {"pattern": "**/.git/**"},
		} {
			if found := findUserFiles(t, desk.app, request); len(found.Files) != 0 || found.Remaining != 0 {
				t.Errorf("a find of %v gave %v", request, userFoundPaths(found))
			}
		}
		closing.Screens().Showed("laptop", "the app's view of the runs", desk.events.shown())
	})
}

// Waits until the model's stream holds at stall, and fails when the step ends first.
func awaitUserFileStall(ctx context.Context, t testing.TB, stall *computetest.ScriptedStall, what string) {
	t.Helper()
	select {
	case <-stall.Reached():
	case <-ctx.Done():
		t.Fatalf("waiting for %s: %v", what, ctx.Err())
	}
}

// The system's event stream of a folder, as FSEvents gives it: it keeps every event under a number of its own, goes on
// from the one the daemon stored last, and says when it dropped some. The container has no FSEvents, so the case stands
// for the system here and for nothing of ur's.
type userFile1Stream struct {
	stateLock sync.Mutex
	// The path of each event, by its number from 1.
	events []string
	// Hears each new event while the daemon runs.
	listen func(string)
	// The event each start went on from, and the paths it replayed.
	stored  []string
	replays [][]string
}

// A watch as the daemon opens one on a folder: a start replays what came after the stored event, and a scan that read
// the folder stores the newest event from before it began.
func (self *userFile1Stream) open(store sidecar.SidecarStore, key string, path string, settings *sidecar.FileFindSettings, changed func(string)) (func(), func() func(), error) {
	name := key + "-events"
	stored := []byte{}
	if reader, err := store.Open(name); err == nil {
		stored, err = io.ReadAll(reader)
		reader.Close()
		if err != nil {
			return nil, nil, err
		}
	}
	from, _ := strconv.Atoi(string(stored))
	missed := func() []string {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		missed := []string{}
		if 0 < from {
			missed = slices.Clone(self.events[from:])
		}
		self.stored, self.replays, self.listen = append(self.stored, string(stored)), append(self.replays, missed), changed
		return missed
	}()
	for _, path := range missed {
		changed(path)
	}
	stop := func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.listen = nil
	}
	checkpoint := func() func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		newest := strconv.Itoa(len(self.events))
		return func() {
			writer, err := store.Create(name)
			if err != nil {
				return
			}
			defer writer.Close()
			if _, err := io.WriteString(writer, newest); err == nil {
				_ = writer.Commit()
			}
		}
	}
	return stop, checkpoint, nil
}

// Files an event, "" for a gap the system reports, and tells the daemon where one listens.
func (self *userFile1Stream) report(path string) {
	listen := func() func(string) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.events = append(self.events, path)
		return self.listen
	}()
	if listen != nil {
		listen(path)
	}
}

// What the starts so far went on from and replayed, and whether a daemon listens now.
func (self *userFile1Stream) starts() (stored []string, replays [][]string, listening bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.stored), slices.Clone(self.replays), self.listen != nil
}

// How a find says how much of a folder is read.
var userFile1Indexing = regexp.MustCompile(`^Indexing ~/notes: ([1-9][0-9]?)% \(`)

// The daemon was away while a file was saved: its start goes on from the stored event. After a gap in the events it reads
// the folder again, and finds go on answering and say how far it is.
func TestE2eUserFile1Restart(t *testing.T) {
	settings := defaultUserFileSettings()
	runUserFileReach(t, &userFileReachArgs{caseId: "FILE-1", name: "dana-restarts",
		leftOut: map[sidecartest.CaseCheck]string{
			sidecartest.CaseCheckOnce:   "the case only finds",
			sidecartest.CaseCheckRecord: "the case is about the laptop's own index of a folder, which no record holds",
		},
	}, func(ctx context.Context, t testing.TB, reach *userFileReach) {
		desk, closing := reach.desk, reach.closing
		closing.Plant(closing.currentCapture(), "a file's name", "before-the-stop.md")
		folder := filepath.Join(desk.cli.home, "notes")
		linkUserFiles(t, folder, settings.ScanFileCount, func(index int) string { return fmt.Sprintf("daily/%03d/note-%05d.md", index/100, index) })
		stream := &userFile1Stream{}
		reach.watchFolders(t, stream.open)
		reach.addFolder(t, folder)
		reach.awaitFolder(ctx, t, folder, time.Minute)
		awaitFound := func(name string) {
			t.Helper()
			awaitPassiveVaultT3(t, ctx, name+" in the index", func(context.Context) (bool, error) {
				return userFoundFile(findUserFiles(t, desk.app, map[string]any{"query": name}), filepath.Join(folder, "2026", name)) != nil, nil
			})
		}
		save := func(name string) {
			t.Helper()
			writeUserFile(t, filepath.Join(folder, "2026", name), "A synthetic note.\n")
			stream.report("2026/" + name)
		}
		save("before-the-stop.md")
		awaitFound("before-the-stop.md")
		before := desk.core.FileFolderIds(folder)["2026/before-the-stop.md"]

		// The daemon's watch ends as it does with the daemon, and a program saves a file while nobody listens.
		desk.core.UnwatchFileFolder(folder)
		awaitPassiveVaultT3(t, ctx, "the end of the watch", func(context.Context) (bool, error) {
			_, _, listening := stream.starts()
			return !listening, nil
		})
		save("while-away.md")
		if err := desk.core.WatchFilePaths(folder, desk.cli.home, watchUserFileFolder); err != nil {
			t.Fatalf("start the watch again: %v", err)
		}
		awaitFound("while-away.md")
		stored, replays, _ := stream.starts()
		if len(stored) != 2 || stored[0] != "" || stored[1] != "1" || !slices.Equal(replays[1], []string{"2026/while-away.md"}) {
			t.Errorf("the starts went on from events %q and replayed %q", stored, replays)
		}
		if after := desk.core.FileFolderIds(folder)["2026/before-the-stop.md"]; before == (sidecar.Id{}) || after != before {
			t.Errorf("a file from before the stop is %s, was %s", after, before)
		}

		// The system dropped events. A find asked while the folder is read again answers, and says how much is read.
		said := ""
		for said == "" && ctx.Err() == nil {
			stream.report("")
			found := findUserFiles(t, desk.app, map[string]any{"query": "before-the-stop.md"})
			if len(found.Files) == 0 || found.Files[0].Path != filepath.Join(folder, "2026", "before-the-stop.md") {
				t.Fatalf("a find during the rescan gave %v", userFoundPaths(found))
			}
			for _, line := range found.Coverage {
				if userFile1Indexing.MatchString(line) {
					said = line
					closing.Screens().Showed("laptop", "a find during the rescan", found.Files[0].Path+"\n"+line)
				}
			}
		}
		if said == "" {
			t.Fatal("no find said how much of the folder was read")
		}
		t.Logf("a find during the rescan said %q", said)
		closing.Screens().Says("laptop", "a find during the rescan", "before-the-stop.md", "Indexing ~/notes: ")
		// a file saved in the gap is found once the scan passed it, with no event for it
		writeUserFile(t, filepath.Join(folder, "2026", "in-the-gap.md"), "A synthetic note.\n")
		stream.report("")
		awaitFound("in-the-gap.md")
		reach.awaitFolder(ctx, t, folder, time.Minute)

		agent := desk.newAgent(ctx, "dana-planner", "find")
		const ask = "Is there a plan in your workspace?"
		desk.script(userFileStep(&computetest.ScriptedMatch{UserText: ask}, userToolScriptedCall(t, "none", "find", map[string]any{"pattern": "**/plan.md"})),
			userFileSays(userFileAfter("none"), "There is none."))
		desk.prompt(ctx, agent, ask)
		closing.Screens().Showed("laptop", "the app's view of the runs", desk.events.shown())
	})
}

// Runs ur find in folder and answers its rows and what it printed beside them.
func (self *userFileReach) urFindIn(ctx context.Context, t testing.TB, folder string, args ...string) ([]string, string) {
	t.Helper()
	command := self.desk.cli.command(ctx, self.desk.cli.executable, append([]string{"find"}, args...)...)
	var output, beside bytes.Buffer
	command.Dir, command.Stdout, command.Stderr = folder, &output, &beside
	if err := command.Run(); err != nil {
		t.Fatalf("ur find %s: %v\n%s%s", strings.Join(args, " "), err, output.String(), beside.String())
	}
	self.closing.Screens().Showed("laptop", "ur find", output.String()+beside.String())
	return strings.Split(strings.TrimSuffix(output.String(), "\n"), "\n"), beside.String()
}

// Opens a file in the app's editor and answers the editor. The person is asked nothing, since nothing of it is unsaved.
func openUserFile(t testing.TB, reach *userFileReach, path string) *sidecar.FileEditorResult {
	t.Helper()
	raw, err := reach.desk.app.Files().Open(string(userProgramJson(t, map[string]string{"path": path})))
	if err != nil {
		t.Fatalf("open %s in the app: %v", path, err)
	}
	reach.closing.Screens().Showed("laptop", "a file's editor", raw)
	return open6Decode[sidecar.FileEditorResult](t, "the app's editor", raw)
}

// Leaves an editor as its person does by closing it.
func leaveUserFile(t testing.TB, reach *userFileReach, editor *sidecar.FileEditorResult) {
	t.Helper()
	if err := reach.desk.app.Files().Leave(editor.SessionId); err != nil {
		t.Fatalf("leave %s: %v", editor.Path, err)
	}
}

// Has the laptop's sessions and finds tell time by calendar, which the case moves.
func userFileCalendar(calendar *userReviewCalendar) func(string, *sidecar.SidecarSettings) {
	return func(_ string, device *sidecar.SidecarSettings) { device.Harness.SetClockForTest(calendar) }
}

// The agent's workspace that holds path, on the laptop's disk.
func (self *userFileReach) workspaceWith(t testing.TB, path string) string {
	t.Helper()
	held, err := filepath.Glob(filepath.Join(self.workspaces(), "*", path))
	if err != nil || len(held) != 1 {
		t.Fatalf("%d workspaces hold %s: %v", len(held), path, err)
	}
	return strings.TrimSuffix(held[0], filepath.FromSlash("/"+path))
}

// Names ranked as people search them.
func TestE2eUserFile2(t *testing.T) {
	settings := defaultUserFileSettings()
	calendar := &userReviewCalendar{long: sidecartest.NewFakeClock(time.Now())}
	runUserFileReach(t, &userFileReachArgs{caseId: "FILE-2", name: "dana-ranks",
		leftOut: map[sidecartest.CaseCheck]string{
			sidecartest.CaseCheckOnce:   "the case only finds and opens",
			sidecartest.CaseCheckRecord: "the case reads what the finds answer, and Dana's openings by how they rank them",
		},
		configure: func(world *userToolWorldSettings) {
			world.Timeout, world.ConfigureComputer = 9*time.Minute, userFileCalendar(calendar)
		},
	}, func(ctx context.Context, t testing.TB, reach *userFileReach) {
		desk, closing := reach.desk, reach.closing
		reach.keepHistory(t)
		closing.Plant(closing.currentCapture(), "a file's name", "q3-report.md")
		app, files := filepath.Join(desk.cli.home, "app"), filepath.Join(desk.cli.home, "files")
		in := func(path string) string { return filepath.Join(files, path) }
		// The known files, newest first.
		known := []string{in("archive/report.md"), in("reports/2026/q3-report.md"), filepath.Join(app, "report.md"), in("report-archive/summary.md"),
			in("legal/report.md"), in("old/rprt.md"), in("finance/report.md"), in("travel/report.md"), in(".report.md")}
		started := time.Now()
		for index, path := range known {
			writeUserFile(t, path, "A synthetic report.\n")
			changed := started.Add(-time.Duration(index+1) * time.Hour)
			if err := os.Chtimes(path, changed, changed); err != nil {
				t.Fatal(err)
			}
		}
		// a checkout, since a .gitignore counts in no other folder
		writeUserFile(t, in(".git/HEAD"), "ref: refs/heads/main\n")
		writeUserFile(t, in(".gitignore"), "node_modules/\n")
		writeUserFile(t, in("node_modules/react/report.md"), "Not Dana's.\n")
		linkUserFiles(t, in("node_modules"), settings.IgnoredCount-1, func(index int) string { return fmt.Sprintf("package-%03d/file-%05d.js", index/100, index) })
		fillerCount := settings.PathCount - settings.IgnoredCount - len(known) - 1
		linkUserFiles(t, files, fillerCount, func(index int) string { return fmt.Sprintf("data/%03d/entry-%06d.txt", index/1000, index) })
		t.Logf("made %d files in %v", settings.PathCount, time.Since(started).Round(time.Millisecond))

		reach.watchFolders(t, nil)
		started = time.Now()
		reach.addFolder(t, app)
		reach.addFolder(t, files)
		reach.awaitFolder(ctx, t, app, time.Minute)
		reach.awaitFolder(ctx, t, files, 4*time.Minute)
		t.Logf("indexed them in %v", time.Since(started).Round(time.Millisecond))

		// Dana opened one of them three times and another once, after it. The last use counts, and never how many.
		for range 3 {
			leaveUserFile(t, reach, openUserFile(t, reach, in("legal/report.md")))
		}
		second := time.Now().Unix()
		awaitPassiveVaultT3(t, ctx, "the second after the last opening", func(context.Context) (bool, error) { return second < time.Now().Unix(), nil })
		travel := in("travel/report.md")
		leaveUserFile(t, reach, openUserFile(t, reach, travel))
		awaitPassiveVaultT3(t, ctx, "the openings in Dana's history", func(context.Context) (bool, error) {
			found := findUserFiles(t, desk.app, map[string]any{"query": "report.md"})
			for _, path := range []string{in("legal/report.md"), travel} {
				if match := userFoundFile(found, path); match == nil || !strings.Contains(match.Why, "you opened it") {
					return false, nil
				}
			}
			return true, nil
		})
		calendar.advanceTo(time.Now().AddDate(0, 0, 1))

		// 1. Exact names, the worktree she stands in first, then the one she used last. What is hidden is folded.
		rows, beside := reach.urFindIn(ctx, t, app, "report.md")
		checkUserFile2Names(t, rows, app, files)
		if beside != "" {
			t.Errorf("ur find said %q beside its rows", beside)
		}
		closing.Screens().Says("laptop", "ur find", "1 hidden", "node_modules/ — ignored folder, 40,000 files, its own name indexed")

		// 2. Words that each start a part of the name, and an exact stem ahead of names that only hold its letters.
		for _, want := range []struct{ query, first string }{{query: "q3 report", first: in("reports/2026/q3-report.md")}, {query: "rprt", first: in("old/rprt.md")}} {
			found := userFoundPaths(findUserFiles(t, desk.app, map[string]any{"query": want.query}))
			if len(found) == 0 || found[0] != want.first {
				t.Errorf("a find of %q gave %v first", want.query, found)
			}
			if want.query == "rprt" && !slices.Contains(found, travel) {
				t.Errorf("a find of rprt gave no report.md: %v", found)
			}
		}

		// 3. A folder's name counts for less than a file's own.
		reports := userFoundPaths(findUserFiles(t, desk.app, map[string]any{"query": "report"}))
		archived := slices.Index(reports, in("report-archive/summary.md"))
		for _, path := range known {
			if name := filepath.Base(path); name != "report.md" && name != "q3-report.md" {
				continue
			}
			if at := slices.Index(reports, path); archived < 0 || at < 0 || archived < at {
				t.Errorf("a find of report gave %s at %d and the file in report-archive at %d", path, at, archived)
			}
		}

		// 4. By time, over the same matches.
		rows, _ = reach.urFindIn(ctx, t, app, "report", "--sort", "time")
		dated := []string{}
		for _, row := range rows {
			if path, _, _ := strings.Cut(strings.TrimSpace(row), " — "); slices.Contains(known, path) {
				dated = append(dated, path)
			}
		}
		if wanted := slices.DeleteFunc(slices.Clone(known), func(path string) bool { return filepath.Base(path) == "rprt.md" }); !slices.Equal(dated, wanted) {
			t.Errorf("ur find report --sort time printed\n%s\nwant\n%s", strings.Join(dated, "\n"), strings.Join(wanted, "\n"))
		}

		// Twenty results, the count of the rest, and no way to a next page.
		many := findUserFiles(t, desk.app, map[string]any{"query": "entry"})
		if len(many.Files) != 20 || many.Remaining != fillerCount-20 {
			t.Errorf("a find of entry gave %d files and %d more, of %d", len(many.Files), many.Remaining, fillerCount)
		}
		if rows, beside = reach.urFindIn(ctx, t, app, "entry"); len(rows) != 20 || beside != fmt.Sprintf("%d more. Narrow the search.\n", fillerCount-20) {
			t.Errorf("ur find entry printed %d rows and said %q", len(rows), beside)
		}

		checkUserFile2Agent(ctx, t, reach)
		timeUserFile2(t, reach, settings)
		closing.Screens().Showed("laptop", "the app's view of the runs", desk.events.shown())
	})
}

// The rows of ur find report.md, typed in the worktree app.
func checkUserFile2Names(t testing.TB, rows []string, app, files string) {
	t.Helper()
	const yesterday = " — name: report.md, you opened it yesterday"
	exact := []string{filepath.Join(app, "report.md") + " — name: report.md", filepath.Join(files, "travel/report.md") + yesterday, filepath.Join(files, "legal/report.md") + yesterday}
	if len(rows) < 8 || !slices.Equal(rows[:3], exact) {
		t.Fatalf("ur find report.md printed\n%s\nwant first\n%s", strings.Join(rows, "\n"), strings.Join(exact, "\n"))
	}
	rest := slices.Clone(rows[3:5])
	slices.Sort(rest)
	if !slices.Equal(rest, []string{filepath.Join(files, "archive/report.md") + " — name: report.md", filepath.Join(files, "finance/report.md") + " — name: report.md"}) {
		t.Errorf("the other exact names are %v", rest)
	}
	folders := slices.DeleteFunc(slices.Clone(rows), func(row string) bool { return !strings.Contains(row, "node_modules") })
	if !slices.Equal(folders, []string{filepath.Join(files, "node_modules") + "/ — ignored folder, 40,000 files, its own name indexed"}) {
		t.Errorf("the ignored folder is listed as %v", folders)
	}
	if last := rows[len(rows)-2:]; last[0] != "1 hidden" || last[1] != "  "+filepath.Join(files, ".report.md")+" — name: .report.md" {
		t.Errorf("the hidden file is listed as %q", last)
	}
}

// An agent's find of the same names in its own worktree, and what ls shows of an ignored folder it names.
func checkUserFile2Agent(ctx context.Context, t testing.TB, reach *userFileReach) {
	t.Helper()
	desk := reach.desk
	agent := desk.newAgent(ctx, "dana-reporter", sidecar.AgentToolWorkPlan, "write", "find", "ls")
	// a turn that wrote a page leaves a memory, which a later prompt of like words begins with
	desk.model.own = []string{"memory"}
	const draft, find, list = "Write up the third quarter and the old one.", "Find the reports again.", "What is in react?"
	desk.script(userToolPlanned(t,
		userFileStep(&computetest.ScriptedMatch{UserText: draft},
			userToolScriptedCall(t, "q3", "write", map[string]any{"path": "reports/2026/q3-report.md", "content": "Q3.\n"}),
			userToolScriptedCall(t, "old", "write", map[string]any{"path": "old/rprt.md", "content": "Old.\n"}),
			userToolScriptedCall(t, "plain", "write", map[string]any{"path": "report.md", "content": "Plain.\n"}),
			userToolScriptedCall(t, "ignore", "write", map[string]any{"path": ".ignore", "content": "node_modules/\n"})),
		userFileSays(userFileAfter("ignore"), "Written."))...)
	desk.prompt(ctx, agent, draft)
	writeUserFile(t, filepath.Join(reach.workspaceWith(t, "old/rprt.md"), "node_modules", "react", "index.js"), "// synthetic\n")
	desk.script(
		userFileStep(&computetest.ScriptedMatch{UserText: find},
			userToolScriptedCall(t, "words", "find", map[string]any{"query": "q3 report", "path": "."}),
			userToolScriptedCall(t, "stem", "find", map[string]any{"query": "rprt", "path": "."})),
		userFileSays(userFileAfter("stem"), "Found."),
		userFileStep(&computetest.ScriptedMatch{UserText: list}, userToolScriptedCall(t, "inside", "ls", map[string]any{"path": "node_modules/react"})),
		userFileSays(userFileAfter("inside"), "One file."))
	turn := desk.prompt(ctx, agent, find)
	if rows := userFileRows(t, turn, "words"); !strings.HasPrefix(rows[0], "reports/2026/q3-report.md — ") {
		t.Errorf("the agent's find of q3 report printed %v", rows)
	}
	if rows := userFileRows(t, turn, "stem"); len(rows) < 2 || !strings.HasPrefix(rows[0], "old/rprt.md — ") || !slices.ContainsFunc(rows[1:], func(row string) bool { return strings.HasPrefix(row, "report.md — ") }) {
		t.Errorf("the agent's find of rprt printed %v", rows)
	}
	if rows := userFileRows(t, desk.prompt(ctx, agent, list), "inside"); !slices.Equal(rows, []string{"index.js"}) {
		t.Errorf("ls node_modules/react listed %v", rows)
	}
}

// How long a find takes over all the names, warm. The bound is a release build's; a build without the compiler's
// optimizations only says what it measured.
func timeUserFile2(t testing.TB, reach *userFileReach, settings *userFileSettings) {
	t.Helper()
	const p50Limit, p99Limit = 10 * time.Millisecond, 50 * time.Millisecond
	queries := []func(int) string{
		func(index int) string { return fmt.Sprintf("entry-%06d.txt", index*4_001) },
		func(index int) string { return fmt.Sprintf("data %03d entry", index) },
		func(int) string { return "report.md" },
		func(int) string { return "q3 report" },
		func(int) string { return "rprt" },
		func(index int) string { return fmt.Sprintf("etry%d", index) },
	}
	took, words := []time.Duration{}, map[time.Duration]string{}
	var before, after debug.GCStats
	begun := time.Now()
	for index := range settings.FindCount + len(queries) {
		query := queries[index%len(queries)](index)
		debug.ReadGCStats(&before)
		started := time.Now()
		found := findUserFiles(t, reach.desk.app, map[string]any{"query": query})
		if one := time.Since(started); len(queries) <= index {
			debug.ReadGCStats(&after)
			took = append(took, one)
			words[one] = fmt.Sprintf("%v for %q, the %dth, after %v, %d matches, %d collections ended meanwhile", one, query, index, started.Sub(begun).Round(time.Millisecond),
				len(found.Files)+found.Remaining, after.NumGC-before.NumGC)
		}
	}
	slices.Sort(took)
	p50, p99 := took[len(took)/2], took[len(took)*99/100]
	t.Logf("FILE-2: %d finds over %d names on %d processors: p50 %v, p99 %v, slowest %v", len(took), settings.PathCount, runtime.GOMAXPROCS(0), p50, p99, took[len(took)-1])
	for _, one := range took[max(0, len(took)-6):] {
		t.Logf("FILE-2: among the slowest finds: %s", words[one])
	}
	if userFileOptimized() && (p50Limit < p50 || p99Limit < p99) {
		t.Errorf("the finds took %v at p50 and %v at p99, want %v and %v", p50, p99, p50Limit, p99Limit)
	}
}

// Whether the compiler optimized this build, as it does a release, which gives it no flags of its own. A build with
// several -gcflags records only the last, so what one of them says can't tell which packages it left unoptimized.
func userFileOptimized() bool {
	info, ok := debug.ReadBuildInfo()
	return ok && !slices.ContainsFunc(info.Settings, func(setting debug.BuildSetting) bool { return setting.Key == "-gcflags" })
}

// The messages of a signed session as record's device reads them, once one of them says text.
func awaitUserFileMessages(ctx context.Context, t testing.TB, record *sidecar.SidecarRecord, vaultId, runId sidecar.Id, text string) []*userToolEntry {
	t.Helper()
	var held []*userToolEntry
	awaitPassiveVaultT3(t, ctx, "a device to read the session", func(step context.Context) (bool, error) {
		var err error
		held, err = readUserToolSession(step, record.SessionReader(), vaultId, runId)
		return slices.ContainsFunc(held, func(entry *userToolEntry) bool { return strings.Contains(entry.message.Text(), text) }), err
	})
	return held
}

// The one message of role that says text, and where it stands in the session.
func userFileMessage(t testing.TB, entries []*userToolEntry, role sidecar.HarnessPiRole, text string) (*userToolEntry, int) {
	t.Helper()
	for at, entry := range entries {
		if entry.message.Role() == role && strings.Contains(entry.message.Text(), text) {
			return entry, at
		}
	}
	t.Fatalf("the session holds no %s message that says %q", role, text)
	return nil, 0
}

// Checks a mention: its span is the text it names, who wrote it, and which file it is.
func checkUserFileMention(t testing.TB, entry *userToolEntry, link *protocol.FileLink, who uint32) {
	t.Helper()
	text, end := entry.message.Text(), link.GetStart()+uint64(link.GetLength())
	if link.GetKind() != 1 || link.GetLength() == 0 || uint64(len(text)) < end || text[link.GetStart():end] != link.GetWritten() || link.GetWho() != who {
		t.Errorf("a mention in %q is %v", text, link)
	}
}

// Checks what every link holds: the file's id, where it lives, and its version in a repo. On the laptop's own disk it holds
// the content's hash where the laptop had read it by then (RECORD.md 6.4), as read says: a mention opens no file.
func checkUserFilePlace(t testing.TB, link *protocol.FileLink, read bool) {
	t.Helper()
	placed := len(link.GetSidecarId()) == 16
	if link.GetWhere() == 1 {
		placed = len(link.GetRepoId()) == 16 && len(link.GetRefId()) != 0
	}
	if len(link.GetFileId()) != 16 || !placed || link.GetPath() == "" || link.GetWhere() == 1 && link.GetVersion() == 0 ||
		link.GetWhere() != 1 && read != (len(link.GetSha256()) == 32) {
		t.Errorf("a link does not say which file it is of: %v", link)
	}
}

// Every mention keeps a link, from each source.
func TestE2eUserFile3(t *testing.T) {
	openUserFlHarnessPaths(t)
	runUserFileReach(t, &userFileReachArgs{caseId: "FILE-3", name: "dana-links",
		leftOut: map[sidecartest.CaseCheck]string{
			sidecartest.CaseCheckOnce:   "the files the case changes are its agent's own worktree's, and it reads each change's link",
			sidecartest.CaseCheckRecord: "the case reads both signed sessions and their links in Dana's vault",
		},
		configure: func(world *userToolWorldSettings) { world.ComputerCount, world.Timeout = 2, 8*time.Minute },
	}, func(ctx context.Context, t testing.TB, reach *userFileReach) {
		desk := reach.desk
		reach.keepHistory(t)
		app, notes := reach.addRepo(ctx, t, "app"), reach.addRepo(ctx, t, "notes")
		reach.openGit(ctx, t, app, map[string]string{"docs/setup.md": "Set it up.\n", "finance/budget.md": "The budget.\n", "README.md": "The app.\n",
			"lib/README.md": "The library.\n", "old.txt": "Old words.\n", "archive/older.txt": "Older words.\n", "tmp.log": "A log.\n"})
		notes.save(ctx, t, "plan.md", "The plan.\n")
		agent := desk.newAgent(ctx, "dana-docs", userBot1Tools()...)
		const open, done = "Open the app repo.", "The steps are in docs/install.md."
		desk.script(userToolPlanned(t, userFileStep(&computetest.ScriptedMatch{UserText: open}, userFileClone(t, "clone", reach.gitRemote(app))), userFileSays(userFileAfter("clone"), "It is open."))...)
		if turn := desk.prompt(ctx, agent, open); turn.call(t, "clone").failed {
			t.Fatalf("clone the app: %s", turn.call(t, "clone").text)
		}

		// 1 to 3. Dana's words, the agent's tools and its reply.
		const seen = "see budget.md, README.md and my notes"
		words := "update docs/setup.md and " + notes.url("plan.md") + ", " + seen
		closing := reach.closing
		closing.Plant(closing.currentCapture(), "a prompt", seen)
		script := userToolPlanned(t,
			userFileStep(&computetest.ScriptedMatch{UserText: words}, userToolScriptedCall(t, "setup", "read", map[string]any{"path": "docs/setup.md"})),
			userFileStep(userFileAfter("setup"), userToolScriptedCall(t, "install", "write", map[string]any{"path": "docs/install.md", "content": "Install it.\n"})),
			userFileStep(userFileAfter("install"), userFileGit(t, "move", "mv", "old.txt", "archive/old.txt")),
			userFileStep(userFileAfter("move"), userFileGit(t, "remove", "rm", "tmp.log")),
			userFileSays(userFileAfter("remove"), done),
			// the words name the file the agent read, so the Harness grades the answer by it, which is no call for a link
			userFileGrade(t, "Set it up."))
		// the grade quotes the turn it is of, and the next prompt begins with the memory the turn left
		desk.model.own = []string{"plan", "result", "sources", "independent checks", "memory"}
		asked := len(desk.model.Calls())
		desk.script(script...)
		turn := desk.prompt(ctx, agent, words)
		for _, id := range turn.order {
			if turn.call(t, id).failed {
				t.Fatalf("%s failed: %s", id, turn.call(t, id).text)
			}
		}
		// Also: words for a file that no name spells.
		const sheet, read = "Read me the budget sheet again.", "It is one line long."
		script = append(script, userFileStep(&computetest.ScriptedMatch{UserText: sheet}, userToolScriptedCall(t, "sheet", "read", map[string]any{"path": "finance/budget.md"})), userFileSays(userFileAfter("sheet"), read))
		desk.script(script[len(script)-2:]...)
		desk.prompt(ctx, agent, sheet)
		if err := flushCaseRecord(ctx, desk.record); err != nil {
			t.Fatal(err)
		}
		if calls := len(desk.model.Calls()) - asked; calls != len(script) {
			t.Errorf("two turns of %d steps asked a model %d times", len(script), calls)
		}
		calls := reach.awaitCallLinks(ctx, t, agent.Run().Id(), "setup", "install", "move", "remove", "sheet")
		checkUserFile3Turns(t, awaitUserFileMessages(ctx, t, reach.phoneRecord, reach.vaultId, agent.Run().Id(), read), calls, agent.Id(), notes, words, done, sheet)
		checkUserFile3Harness(ctx, t, reach)
		closing.Screens().Showed("laptop", "the app's view of the runs", desk.events.shown())
		closing.Screens().Says("laptop", "the app's view of the runs", done, read)
	})
}

// The Harness's own grade of an answer, with every criterion met, each quoting quote of what the agent read.
func userFileGrade(t testing.TB, quote string) *computetest.ScriptedTurn {
	t.Helper()
	rows := []map[string]any{}
	for _, category := range []string{"delivery", "shape", "faithfulness", "consistency", "usability", "finish"} {
		rows = append(rows, map[string]any{"category": category, "criterion": "The pages say how to set the app up.", "met": true, "evidence": quote})
	}
	return userFileSays(&computetest.ScriptedMatch{UserText: "Grade the result."}, string(userProgramJson(t, rows)))
}

// The links of the two turns, as Dana's phone reads them.
func checkUserFile3Turns(t testing.TB, entries []*userToolEntry, calls map[string][]*protocol.FileLink, agentId sidecar.Id, notes *userFileRepo, words, done, sheet string) {
	t.Helper()
	prompt, _ := userFileMessage(t, entries, sidecar.HarnessPiRoleUser, words)
	reply, _ := userFileMessage(t, entries, sidecar.HarnessPiRoleAssistant, done)
	again, _ := userFileMessage(t, entries, sidecar.HarnessPiRoleUser, sheet)

	links := prompt.node.Body.GetLinks()
	wanted := []string{"mention budget.md", "mention docs/setup.md", "mention " + notes.url("plan.md")}
	slices.Sort(wanted)
	if kinds := userFileKinds(links); !slices.Equal(kinds, wanted) {
		t.Errorf("Dana's words link %v, want %v", kinds, wanted)
	}
	for _, link := range links {
		checkUserFileMention(t, prompt, link, 1)
		checkUserFilePlace(t, link, false)
	}
	if budget := userFileLink(links, 1, "budget.md"); budget.GetWhere() != 2 || budget.GetPath() != "finance/budget.md" {
		t.Errorf("budget.md resolved to %v", budget)
	}
	if plan := userFileLink(links, 1, notes.url("plan.md")); plan.GetWhere() != 1 || !bytes.Equal(plan.GetRepoId(), notes.id.Bytes()) || plan.GetPath() != "plan.md" {
		t.Errorf("the ur:// name resolved to %v", plan)
	}

	// each call links the one file it touched and no other
	did := []*protocol.FileLink{}
	for _, want := range []struct{ call, kind string }{{call: "setup", kind: "read docs/setup.md"}, {call: "install", kind: "created docs/install.md"}, {call: "move", kind: "moved old.txt"}, {call: "remove", kind: "deleted tmp.log"}} {
		if kinds := userFileKinds(calls[want.call]); !slices.Equal(kinds, []string{want.kind}) {
			t.Fatalf("the call %s links %v, want %s", want.call, kinds, want.kind)
		}
		did = append(did, calls[want.call]...)
	}
	for _, link := range did {
		if link.GetWho() != 2 || !bytes.Equal(link.GetAgentId(), agentId.Bytes()) || link.GetLength() != 0 {
			t.Errorf("a tool's link does not name its agent: %v", link)
		}
		// git moved and removed files that nothing had read
		checkUserFilePlace(t, link, link.GetKind() == 2 || link.GetKind() == 4)
	}
	if moved := userFileLink(did, 5, "old.txt"); moved.GetPath() != "archive/old.txt" {
		t.Errorf("the moved file's link is %v", moved)
	}
	// the turn's read and Dana's mention are one file
	if mention, read := userFileLink(links, 1, "docs/setup.md"), userFileLink(did, 2, "docs/setup.md"); !bytes.Equal(mention.GetFileId(), read.GetFileId()) {
		t.Errorf("Dana's docs/setup.md is %x and the agent read %x", mention.GetFileId(), read.GetFileId())
	}

	if kinds := userFileKinds(reply.node.Body.GetLinks()); !slices.Equal(kinds, []string{"mention docs/install.md"}) {
		t.Fatalf("the agent's reply links %v", kinds)
	}
	mention, created := reply.node.Body.GetLinks()[0], userFileLink(did, 4, "docs/install.md")
	checkUserFileMention(t, reply, mention, 2)
	checkUserFilePlace(t, mention, true)
	if !bytes.Equal(mention.GetAgentId(), agentId.Bytes()) || !bytes.Equal(mention.GetFileId(), created.GetFileId()) {
		t.Errorf("the agent's mention is %v, of the file it created as %v", mention, created)
	}

	if links := again.node.Body.GetLinks(); len(links) != 0 {
		t.Errorf("the words \"the budget sheet\" link %v", userFileKinds(links))
	}
	if kinds := userFileKinds(calls["sheet"]); !slices.Equal(kinds, []string{"read finance/budget.md"}) {
		t.Errorf("the turn on the budget sheet links %v", kinds)
	}
}

// 4. A Claude Code session in ~/notes, where Dana also has two files open: ingest links what its tools touched and its
// text named, and the open files stay apart.
func checkUserFile3Harness(ctx context.Context, t testing.TB, reach *userFileReach) {
	t.Helper()
	desk := reach.desk
	const budget, ideas = "2026/q3-budget.md", "ideas.md"
	folder := reach.watchFolder(ctx, t, "notes", map[string]string{budget: "Rent: 100\n", ideas: "A sauna.\n", "unread.md": "Nobody names this.\n"})
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	runUserDayTeamGit(ctx, t, git, folder, "init", "--quiet", "--initial-branch=main")
	runUserDayTeamGit(ctx, t, git, folder, "add", "--all")
	runUserDayTeamGit(ctx, t, git, folder, "commit", "--quiet", "-m", "Start the notes")
	editors := []*sidecar.FileEditorResult{openUserFile(t, reach, filepath.Join(folder, budget)), openUserFile(t, reach, filepath.Join(folder, ideas))}

	laptop := newUserFlLaptop(t, ctx, desk.cli.executable, userFlDevicesOf(t, desk.device)[0], nil)
	claude := filepath.Join(filepath.Dir(laptop.project), "bin", userFlClaude)
	laptop.project = folder
	laptop.install(t, ctx, userFlClaude)
	session := laptop.openAt(t, ctx, claude, userFlClaude, userFlClaudeSession)
	const words = "raise the rent in 2026/q3-budget.md and keep ideas.md as it is"
	const wordsKind = "what she typed in Claude Code"
	reach.closing.Plant(reach.closing.currentCapture(), wordsKind, words)
	reach.closing.settings.Privacy.UnshownKindReasons[wordsKind] = "she typed it in Claude Code, whose own screen the case does not read"
	session.prompt(t, words)
	session.call(t, &userFlHarnessCall{Op: "file", Tool: open8Read, Text: budget})
	session.call(t, &userFlHarnessCall{Op: userFile3EditOp, Text: budget, Args: map[string]any{"old_string": "100", "new_string": "120"}})
	session.finish(t)
	session.close(t)
	for _, editor := range editors {
		leaveUserFile(t, reach, editor)
	}

	var transcript *protocol.TranscriptBody
	calls, opened := map[string]*protocol.ToolCallBody{}, []*protocol.ToolCallBody{}
	awaitPassiveVaultT3(t, ctx, "the session's transcript and tool calls in Dana's vault", func(context.Context) (bool, error) {
		transcript, opened = nil, nil
		clear(calls)
		rows, _ := desk.record.Reader().EntriesOfKinds(reach.vaultId, 0, sidecar.RecordKindTranscript, sidecar.RecordKindToolCall)
		for _, row := range rows {
			if row.Kind() == sidecar.RecordKindTranscript {
				body := &protocol.TranscriptBody{}
				if err := proto.Unmarshal(row.Body, body); err != nil {
					return false, err
				}
				if bytes.Contains(body.GetLines(), []byte(words)) {
					transcript = body
				}
				continue
			}
			body := &protocol.ToolCallBody{}
			if err := proto.Unmarshal(row.Body, body); err != nil {
				return false, err
			}
			switch body.GetToolName() {
			case "Read", "Edit":
				calls[body.GetToolName()] = body
			case "open":
				opened = append(opened, body)
			}
		}
		return transcript != nil && len(calls) == 2, nil
	})
	ids := desk.core.FileFolderIds(folder)
	for _, want := range []struct {
		tool string
		kind string
	}{{tool: "Read", kind: "read " + budget}, {tool: "Edit", kind: "wrote " + budget}} {
		links := calls[want.tool].GetLinks()
		if kinds := userFileKinds(links); !slices.Equal(kinds, []string{want.kind}) {
			t.Errorf("Claude Code's %s links %v, want %s", want.tool, kinds, want.kind)
			continue
		}
		if links[0].GetWho() != 3 || links[0].GetWhere() != 3 || !bytes.Equal(links[0].GetFileId(), ids[budget].Bytes()) {
			t.Errorf("Claude Code's %s links %v, and the file is %s", want.tool, links[0], ids[budget])
		}
	}
	mentions := slices.DeleteFunc(slices.Clone(transcript.GetLinks()), func(link *protocol.FileLink) bool { return link.GetKind() != 1 || link.GetLength() == 0 })
	if kinds := userFileKinds(mentions); !slices.Equal(kinds, []string{"mention " + budget, "mention " + ideas}) {
		t.Errorf("the transcript's text links %v", kinds)
	}
	for _, link := range mentions {
		if end := link.GetStart() + uint64(link.GetLength()); link.GetWho() != 1 || uint64(len(words)) < end || words[link.GetStart():end] != link.GetWritten() {
			t.Errorf("the transcript's mention is %v", link)
		}
	}
	// two files open at once: each opening names its own file and no other
	held := []string{}
	for _, body := range opened {
		if len(body.GetLinks()) != 1 {
			t.Errorf("an opening links %v", userFileKinds(body.GetLinks()))
			continue
		}
		held = append(held, fmt.Sprintf("%x", body.GetLinks()[0].GetFileId()))
	}
	if !slices.Equal(held, []string{fmt.Sprintf("%x", ids[budget].Bytes()), fmt.Sprintf("%x", ids[ideas].Bytes())}) {
		t.Errorf("the two openings link %v, of the folder's %v", held, ids)
	}
}

const (
	userFile4Path     = "finance/2026-q3.md"
	userFile4Session  = "call-notes"
	userFile4Archive  = "finance/archive.md"
	userFile4PageHost = "minutes.example"
)

// Found by how it was described.
func TestE2eUserFile4(t *testing.T) {
	calendar := &userReviewCalendar{long: sidecartest.NewFakeClock(time.Now())}
	runUserFileReach(t, &userFileReachArgs{caseId: "FILE-4", name: "dana-recalls",
		leftOut: map[sidecartest.CaseCheck]string{
			sidecartest.CaseCheckOnce:   "the case writes one file, which its repo's version counts",
			sidecartest.CaseCheckRecord: "the case finds the signed sessions themselves, on the laptop and on the phone",
		},
		configure: func(world *userToolWorldSettings) { world.ConfigureComputer = userFileCalendar(calendar) },
	}, func(ctx context.Context, t testing.TB, reach *userFileReach) {
		desk := reach.desk
		reach.keepHistory(t)
		notes := reach.addRepo(ctx, t, "notes")
		notes.save(ctx, t, userFile4Archive, "Last year's.\n")
		evs := func(id, tool string, args map[string]any) *computetest.ScriptedToolCall {
			args["repo"] = notes.id.String()
			return userToolScriptedCall(t, id, tool, args)
		}

		// 1. The first session, a week ago by the time the others run.
		first := time.Now()
		writer := desk.newAgent(ctx, userFile4Session, sidecar.AgentToolWorkPlan, sidecar.HarnessToolEvsWrite)
		const ask = "write up the Q3 budget notes from the call"
		closing := reach.closing
		closing.Plant(closing.currentCapture(), "a prompt", ask)
		desk.script(userToolPlanned(t,
			userFileStep(&computetest.ScriptedMatch{UserText: ask}, evs("write", sidecar.HarnessToolEvsWrite, map[string]any{"path": userFile4Path, "content": "Rent and wages.\n", "base_version": 0, "message": "Write up the call"})),
			userFileSays(userFileAfter("write"), "It is written up."))...)
		if turn := desk.prompt(ctx, writer, ask); turn.call(t, "write").failed {
			t.Fatalf("write the notes: %s", turn.call(t, "write").text)
		}
		if err := flushCaseRecord(ctx, desk.record); err != nil {
			t.Fatal(err)
		}
		phoneView := userBot4PhoneView(t, reach.phone.app)
		// 4. and the turn's document: her phone finds the session by her words, and by the file's name, which she did not say
		// and the phone holds since it looked through her repo.
		onPhone := reach.phoneUrl(ctx, t, notes, userFile4Path)
		if found := findUserFiles(t, reach.phone.app, map[string]any{"query": path.Base(userFile4Path)}); userFoundFile(found, onPhone) == nil {
			t.Errorf("the phone's find of the file's name gave %v", userFoundPaths(found))
		}
		for _, phrase := range []string{"budget notes", "2026-q3"} {
			reach.awaitSearched(ctx, t, phoneView, phrase, writer.Run().Id())
		}
		closing.Screens().Says("phone", "the search of sessions", userFile4Session, userFile4Path)

		nextWeek := first.AddDate(0, 0, 7)
		calendar.advanceTo(nextWeek)
		called := fmt.Sprintf("you called it %q on %s, in %s", "the Q3 budget notes", userFileDay(first, nextWeek), userFile4Session)
		reach.awaitFoundWhy(ctx, t, "Q3 budget notes", notes.url(userFile4Path), called)

		// 2. Another session, a week later, at her terminal.
		review := desk.newAgent(ctx, "budget-review", sidecar.AgentToolWorkPlan, "find", sidecar.HarnessToolEvsRead, sidecar.HarnessToolEvsWrite)
		console := openUserPar12Console(ctx, t, review.Name(), desk.cli.withKeys().command(ctx, desk.cli.executable, "harness", "--agent="+review.Name()))
		card := console.card(ctx, t, "my Q3 budget notes", called)
		closing.Screens().Showed("laptop", "the card /open shows", card)
		closing.Screens().Says("laptop", "the card /open shows", called)
		if at := strings.Index(card, path.Base(userFile4Path)); at < 0 || strings.Contains(card[:at], path.Base(userFile4Archive)) {
			t.Errorf("/open my Q3 budget notes shows another file first:\n%q", card)
		}
		console.press(t, userPar12Escape)
		// the window's frame from before the card lies under it, its prompt too, until the window paints again
		console.awaitPainted(ctx, t, "the window again", func(frame string) bool { return !strings.Contains(frame, open6Ask) })
		console.awaitPrompt(ctx, t, "")
		console.leave(ctx, t)

		// 3. The agent looks for it the same way, and finds the turn of that week alone.
		const add = "add the totals to the budget notes from last week"
		desk.script(userToolPlanned(t,
			userFileStep(&computetest.ScriptedMatch{UserText: add}, userToolScriptedCall(t, "recall", "find", map[string]any{"query": "budget notes last week"})),
			userFileStep(userFileAfter("recall"), evs("reread", sidecar.HarnessToolEvsRead, map[string]any{"path": userFile4Path})),
			userFileSays(userFileAfter("reread"), "It has no totals yet."))...)
		rows := userFileRows(t, desk.prompt(ctx, review, add), "recall")
		if want := notes.shown(userFile4Path) + " — "; !strings.HasPrefix(rows[0], want+"you called it ") || !strings.HasSuffix(rows[0], " on "+userFileDay(first, nextWeek)+", in "+userFile4Session) {
			t.Errorf("the agent's find printed %v, want first %s%s", rows, want, called)
		}

		checkUserFile4Order(ctx, t, reach, notes)
		checkUserFile4Tainted(ctx, t, reach, notes)
		// Another week on, nothing was said last week: the file found by its words alone is gone, and one of that name is
		// found by its name.
		calendar.advanceTo(first.AddDate(0, 0, 14))
		later := findUserFiles(t, desk.app, map[string]any{"query": "budget notes last week"})
		if said, named := userFoundFile(later, notes.url(userFile4Path)), userFoundFile(later, notes.url("board/budget-notes.md")); said != nil || named == nil || !strings.HasPrefix(named.Why, "name: ") {
			t.Errorf("two weeks later a find of last week's budget notes gave %+v and, by its name, %+v", said, named)
		}
		closing.Screens().Showed("laptop", "the app's view of the runs", desk.events.shown())
	})
}

// Waits until the phone's search of sessions gives runId for phrase, reading each run it says it has not read. A search
// that the phone's own sync overtakes answers nothing, and Dana searches again.
func (self *userFileReach) awaitSearched(ctx context.Context, t testing.TB, view *sdk.SidecarHarness, phrase string, runId sidecar.Id) {
	t.Helper()
	awaitPassiveVaultT3(t, ctx, "the phone's search for "+phrase, func(step context.Context) (bool, error) {
		raw, err := view.SearchRunsForMember(self.network.NetworkId.String(), self.desk.device.MemberId.String(), userBot4Json(t, map[string]string{"query": phrase}))
		if err != nil && strings.Contains(err.Error(), "history changed during search") {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		found := open6Decode[sidecar.SessionSearchResult](t, "the phone's search", raw)
		for _, run := range found.Runs {
			if run.RunId == runId {
				self.closing.Screens().Showed("phone", "the search of sessions", raw)
				return true, nil
			}
		}
		if found.Incomplete != nil {
			for _, unread := range found.Incomplete.NotSearched {
				if _, err := self.phoneRecord.SessionReader().Open(step, self.vaultId, unread); err != nil && churnLoadTransient(err) == "" {
					return false, err
				}
			}
		}
		return false, nil
	})
}

// The laptop's find of query once it gives url with a reason that holds why: a find answers from the history it has read,
// and reads what is new for the next.
func (self *userFileReach) awaitFoundWhy(ctx context.Context, t testing.TB, query, url, why string) *sidecar.FileFindResult {
	t.Helper()
	var found *sidecar.FileFindResult
	awaitPassiveVaultT3(t, ctx, "a find of "+query+" that says "+why, func(context.Context) (bool, error) {
		found = findUserFiles(t, self.desk.app, map[string]any{"query": query})
		match := userFoundFile(found, url)
		return match != nil && strings.Contains(match.Why, why), nil
	})
	return found
}

// A file found both by its name and by what was said of it stands above one found by either alone.
func checkUserFile4Order(ctx context.Context, t testing.TB, reach *userFileReach, notes *userFileRepo) {
	t.Helper()
	const named, both, prompt = "plans/budget-notes.md", "board/budget-notes.md", "Read me the budget notes for the board."
	notes.save(ctx, t, named, "Named so.\n")
	notes.save(ctx, t, both, "Named so and read.\n")
	desk := reach.desk
	reader := desk.newAgent(ctx, "board-reader", sidecar.HarnessToolEvsRead)
	desk.script(userFileStep(&computetest.ScriptedMatch{UserText: prompt}, userToolScriptedCall(t, "board", sidecar.HarnessToolEvsRead, map[string]any{"repo": notes.id.String(), "path": both})),
		userFileSays(userFileAfter("board"), "Those are the board's."))
	if turn := desk.prompt(ctx, reader, prompt); turn.call(t, "board").failed {
		t.Fatalf("read the board's notes: %s", turn.call(t, "board").text)
	}
	found := userFoundPaths(reach.awaitFoundWhy(ctx, t, "budget notes", notes.url(both), reader.Name()))
	if !slices.Contains(found, notes.url(named)) || !slices.Contains(found, notes.url(userFile4Path)) || found[0] != notes.url(both) {
		t.Errorf("a find of budget notes gave %v, want first the one found by name and by history", found)
	}
}

// Also: what a run that read a stranger's page said of a file is withheld until the find asks for it, which taints the
// asking run first.
func checkUserFile4Tainted(ctx context.Context, t testing.TB, reach *userFileReach, notes *userFileRepo) {
	t.Helper()
	desk, pageUrl := reach.desk, "https://"+userFile4PageHost+"/minutes"
	reach.public.addSite(userFile4PageHost, netip.MustParseAddr("203.0.113.90"), map[string]*computetest.FakeWebPage{
		"/minutes": userTool2Page("<!doctype html><html lang=\"en\"><head><title>Minutes</title></head><body><main><p>Synthetic minutes of a stranger.</p></main></body></html>")})
	outsider := desk.newAgent(ctx, "minutes-reader", sidecar.WebFetchToolName, sidecar.HarnessToolEvsRead)
	prompt := "Hold " + pageUrl + " against the wages ledger."
	desk.script(
		userFileStep(&computetest.ScriptedMatch{UserText: prompt}, userToolScriptedCall(t, "page", sidecar.WebFetchToolName, map[string]any{"url": pageUrl, "parts": []string{sidecar.WebFetchPartText}})),
		userFileStep(userFileAfter("page"), userToolScriptedCall(t, "ledger", sidecar.HarnessToolEvsRead, map[string]any{"repo": notes.id.String(), "path": userFile4Archive})),
		userFileSays(userFileAfter("ledger"), "They agree."))
	if turn := desk.prompt(ctx, outsider, prompt); turn.call(t, "ledger").failed || !outsider.Run().Tainted() {
		t.Fatalf("the run that read the page has the ledger as %q, tainted %t", turn.call(t, "ledger").text, outsider.Run().Tainted())
	}
	awaitPassiveVaultT3(t, ctx, "what that run said, in the laptop's history", func(context.Context) (bool, error) {
		return findUserFiles(t, desk.app, map[string]any{"query": "wages ledger"}).Withheld != 0, nil
	})
	finder := desk.newAgent(ctx, "ledger-finder", "find")
	const plain, include = "Where is the wages ledger?", "Look at what strangers' pages led to as well."
	find := func(id string, more map[string]any) *computetest.ScriptedToolCall {
		more["query"] = "wages ledger"
		return userToolScriptedCall(t, id, "find", more)
	}
	desk.script(userFileStep(&computetest.ScriptedMatch{UserText: plain}, find("plain", map[string]any{})), userFileSays(userFileAfter("plain"), "I found none I trust."),
		userFileStep(&computetest.ScriptedMatch{UserText: include}, find("include", map[string]any{"untrusted": "include"})), userFileSays(userFileAfter("include"), "It is the archive."))
	if text := desk.prompt(ctx, finder, plain).call(t, "plain").text; strings.Contains(text, userFile4Archive) || !strings.Contains(text, "withheld") || finder.Run().Tainted() {
		t.Errorf("a find of what a tainted run named printed %q, tainted %t", text, finder.Run().Tainted())
	}
	// the scripted model's own check fails the case where untrusted text came before the run's taint
	if text := desk.prompt(ctx, finder, include).call(t, "include").text; !strings.Contains(text, notes.shown(userFile4Archive)) || !strings.Contains(text, sidecar.HarnessUntrustedBegin) || !finder.Run().Tainted() {
		t.Errorf("a find that includes it printed %q, tainted %t", text, finder.Run().Tainted())
	}
}

const (
	userFile5Deleted = "notes/123.md"
	userFile5Text    = "Oysters first.\n"
)

// The mentions of a run as app shows them.
func userFile5Mentions(t testing.TB, reach *userFileReach, device string, app *sdk.Sidecar, runId sidecar.Id) []*sidecar.FileMention {
	t.Helper()
	raw, err := app.Files().Mentions(runId.String())
	if err != nil {
		t.Fatalf("the mentions of run %s on the %s: %v", runId, device, err)
	}
	reach.closing.Screens().Showed(device, "a run's mentions", raw)
	return *open6Decode[[]*sidecar.FileMention](t, "the mentions on the "+device, raw)
}

// The first mention that is written so.
func userFile5Mention(t testing.TB, mentions []*sidecar.FileMention, written string) *sidecar.FileMention {
	t.Helper()
	for _, mention := range mentions {
		if mention.Kind == "mention" && mention.Written == written {
			return mention
		}
	}
	t.Fatalf("no mention of the run is written %s", written)
	return nil
}

// The card a tap on mention opens.
func userFile5Card(t testing.TB, reach *userFileReach, device string, app *sdk.Sidecar, mention *sidecar.FileMention) *sidecar.FileCard {
	t.Helper()
	raw, err := app.Files().Card(string(userProgramJson(t, map[string]any{"run": mention.Run, "node": mention.Node, "link": mention.Link})))
	if err != nil {
		t.Fatalf("tap on %s on the %s: %v", mention.Written, device, err)
	}
	reach.closing.Screens().Showed(device, "a mention's card", raw)
	shown := open6Decode[sidecar.FileCardResult](t, "the card on the "+device, raw)
	if len(shown.Cards) != 1 {
		t.Fatalf("a tap on %s on the %s shows %s", mention.Written, device, raw)
	}
	return shown.Cards[0]
}

// Links survive renames, resume and fork.
func TestE2eUserFile5(t *testing.T) {
	calendar := &userReviewCalendar{long: sidecartest.NewFakeClock(time.Now())}
	runUserFileReach(t, &userFileReachArgs{caseId: "FILE-5", name: "dana-keeps",
		leftOut: map[sidecartest.CaseCheck]string{
			sidecartest.CaseCheckOnce:   "the case compares every link of each run, and its repos count their versions",
			sidecartest.CaseCheckRecord: "the case reads the run, its continuation and its fork as signed sessions, and rebuilds the run's requests from them",
		},
		configure: func(world *userToolWorldSettings) {
			world.ComputerCount, world.Timeout, world.ConfigureComputer = 2, 8*time.Minute, userFileCalendar(calendar)
		},
	}, func(ctx context.Context, t testing.TB, reach *userFileReach) {
		desk := reach.desk
		reach.keepHistory(t)
		app, notes := reach.addRepo(ctx, t, "app"), reach.addRepo(ctx, t, "notes")
		reach.openGit(ctx, t, app, map[string]string{"docs/a.md": "# Parking\nBy the harbor.\n", "README.md": "The app.\n"})
		agent := desk.newAgent(ctx, "dana-guide", userBot1Tools()...)

		// The run: it writes notes/123.md, and Dana names docs/a.md, in its worktree and in the repo.
		const open, secondAnswer = "Open the app repo.", "The parking is by the harbor."
		first := "Save my tasting guide, going by docs/a.md and " + app.url("docs/a.md") + "."
		firstAnswer := "Saved as " + notes.url(userFile5Deleted) + "."
		const second = "Where is the parking?"
		desk.script(userToolPlanned(t, userFileStep(&computetest.ScriptedMatch{UserText: open}, userFileClone(t, "clone", reach.gitRemote(app))), userFileSays(userFileAfter("clone"), "It is open."))...)
		desk.script(userToolPlanned(t,
			userFileStep(&computetest.ScriptedMatch{UserText: first}, userToolScriptedCall(t, "save", sidecar.HarnessToolEvsWrite,
				map[string]any{"repo": notes.id.String(), "path": userFile5Deleted, "content": userFile5Text, "base_version": 0, "message": "Save the guide"})),
			userFileSays(userFileAfter("save"), firstAnswer))...)
		desk.script(userFileStep(&computetest.ScriptedMatch{UserText: second}, userToolScriptedCall(t, "parking", "read", map[string]any{"path": "docs/a.md"})),
			userFileSays(userFileAfter("parking"), secondAnswer))
		for _, prompt := range []string{open, first, second} {
			turn := desk.prompt(ctx, agent, prompt)
			for _, id := range turn.order {
				if turn.call(t, id).failed {
					t.Fatalf("%s failed: %s", id, turn.call(t, id).text)
				}
			}
		}
		if err := flushCaseRecord(ctx, desk.record); err != nil {
			t.Fatal(err)
		}
		runId, deskId := agent.Run().Id(), desk.core.Identity().SidecarId
		awaitUserFileMessages(ctx, t, reach.phoneRecord, reach.vaultId, runId, secondAnswer)
		_, before := userBot4Rebuild(ctx, t, reach.phoneRecord, reach.vaultId, runId, deskId, computetest.ScriptedModelDefaultName, len(desk.model.Calls()))
		held := userFile5Mentions(t, reach, "laptop", desk.app, runId)

		// 1. The agent renames the file and pushes. The old mention opens it under its new name.
		const rename, renamed = "Call that page guide.md.", "It is docs/guide.md now."
		desk.script(userToolPlanned(t,
			userFileStep(&computetest.ScriptedMatch{UserText: rename}, userFileGit(t, "move", "mv", "docs/a.md", "docs/guide.md")),
			userFileStep(userFileAfter("move"), userFileGit(t, "commit", "commit", "-m", "Rename the page")),
			userFileStep(userFileAfter("commit"), userFileGit(t, "push", "push")),
			userFileStep(userFileAfter("push"), userToolScriptedCall(t, "recall", "find", map[string]any{"query": "tasting guide", "path": "."})),
			userFileSays(userFileAfter("recall"), renamed))...)
		turn := desk.prompt(ctx, agent, rename)
		for _, id := range turn.order {
			if turn.call(t, id).failed {
				t.Fatalf("%s failed: %s", id, turn.call(t, id).text)
			}
		}
		if rows := userFileRows(t, turn, "recall"); !strings.HasPrefix(rows[0], "docs/guide.md — ") {
			t.Errorf("a find by the first turn's words printed %v", rows)
		}
		if card := userFile5Card(t, reach, "laptop", desk.app, userFile5Mention(t, held, "docs/a.md")); !strings.HasSuffix(card.Path, "docs/guide.md") || card.Why != "renamed from docs/a.md" || !strings.HasPrefix(card.Preview, "# Parking") {
			t.Errorf("a tap on docs/a.md opens %+v", card)
		}
		closing := reach.closing
		closing.Plant(closing.currentCapture(), "a file's text", strings.TrimSpace(userFile5Text))
		closing.Screens().Says("laptop", "a mention's card", "renamed from docs/a.md")

		if err := flushCaseRecord(ctx, desk.record); err != nil {
			t.Fatal(err)
		}
		awaitUserFileMessages(ctx, t, reach.phoneRecord, reach.vaultId, runId, renamed)
		all := userFile5Mentions(t, reach, "laptop", desk.app, runId)
		if len(all) <= len(held) || !slices.EqualFunc(all[:len(held)], held, sameUserFile5Mention) {
			t.Errorf("the run's mentions changed under the rename: %d before, %d now", len(held), len(all))
		}
		agent.Close()
		checkUserFile5Continued(ctx, t, reach, app, notes, runId, all)
		checkUserFile5Fork(ctx, t, reach, runId, secondAnswer, all)
		checkUserFile5Deleted(ctx, t, reach, notes, calendar, userFile5Mention(t, held, notes.url(userFile5Deleted)))

		// The links are no part of a request: every call rebuilds to the bytes it did.
		_, after := userBot4Rebuild(ctx, t, reach.phoneRecord, reach.vaultId, runId, deskId, computetest.ScriptedModelDefaultName, len(before))
		for at, call := range before {
			if call.RequestSha256 != after[at].RequestSha256 {
				t.Errorf("call %d of the run rebuilds to another request", at+1)
			}
		}
		closing.Screens().Showed("laptop", "the app's view of the runs", desk.events.shown())
	})
}

func sameUserFile5Mention(a, b *sidecar.FileMention) bool { return *a == *b }

// 2. Dana goes on with the run on her phone, which shows its links and finds the files by the old turn's words.
func checkUserFile5Continued(ctx context.Context, t testing.TB, reach *userFileReach, app, notes *userFileRepo, runId sidecar.Id, held []*sidecar.FileMention) {
	t.Helper()
	const prompt, answer = "Thanks. Is it far?", "It is a short walk."
	model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Turns: []*computetest.ScriptedTurn{userFileSays(&computetest.ScriptedMatch{UserText: prompt}, answer)}})
	if err != nil {
		t.Fatal(err)
	}
	harness := userBot4Harness(t, reach.phone.app.Core(), model)
	view := userBot4PhoneView(t, reach.phone.app)
	spec := userBot4Json(t, &sidecar.SessionContinueSpec{RunId: runId, Name: "dana-guide-phone", Model: computetest.ScriptedModelDefaultName})
	awaitPassiveVaultT3(t, ctx, "the laptop's release of the run", func(context.Context) (bool, error) {
		return !userBot4Decode[sidecar.SessionContinuePlan](t, func() (string, error) { return view.ContinuePlan(spec) }).Live, nil
	})
	raw, err := view.Continue(spec)
	if err != nil {
		t.Fatalf("continue the run on the phone: %v", err)
	}
	continuedId, err := sidecar.ParseId(raw)
	if err != nil {
		t.Fatal(err)
	}
	// the continued run is a session of the vault once the phone has filed its nodes
	userBot4Flush(ctx, t, reach.phoneRecord)
	if mentions := userFile5Mentions(t, reach, "phone", reach.phone.app, continuedId); !slices.EqualFunc(mentions, held, sameUserFile5Mention) {
		t.Errorf("the continued run shows %d links, its source %d", len(mentions), len(held))
	}
	agents := *userBot4Decode[[]struct{ Agent, Run string }](t, view.Agents)
	at := slices.IndexFunc(agents, func(agent struct{ Agent, Run string }) bool { return agent.Run == continuedId.String() })
	if at < 0 {
		t.Fatalf("the phone lists no agent for the continued run: %v", agents)
	}
	agent := userBot4Agent(t, harness, agents[at].Agent)
	defer agent.Close()
	if err := view.Prompt(agents[at].Agent, prompt); err != nil {
		t.Fatal(err)
	}
	userBot4Idle(ctx, t, agent)
	userBot4ModelCalls(t, "the continued run", model, 1)
	userBot4Flush(ctx, t, reach.phoneRecord)
	if mentions := userFile5Mentions(t, reach, "phone", reach.phone.app, continuedId); !slices.EqualFunc(mentions, held, sameUserFile5Mention) {
		t.Errorf("a turn that names no file left the continued run with %d links, its source has %d", len(mentions), len(held))
	}
	deleted, renamed := reach.phoneUrl(ctx, t, notes, userFile5Deleted), reach.phoneUrl(ctx, t, app, "docs/a.md")
	found := userFoundPaths(findUserFiles(t, reach.phone.app, map[string]any{"query": "tasting guide"}))
	if !slices.Contains(found, deleted) {
		t.Errorf("the phone's find by the first turn's words gave %v, without %s", found, deleted)
	}
	if slices.Contains(found, renamed) {
		t.Errorf("the phone's find gave the old name: %v", found)
	}
}

// 3. Dana forks the run from its second turn, at her laptop: the fork shows the links up to there and no others.
func checkUserFile5Fork(ctx context.Context, t testing.TB, reach *userFileReach, runId sidecar.Id, secondAnswer string, held []*sidecar.FileMention) {
	t.Helper()
	desk := reach.desk
	source, err := reach.phoneRecord.SessionReader().Open(ctx, reach.vaultId, runId)
	if err != nil {
		t.Fatal(err)
	}
	from := userBot4AnswerNode(t, source, secondAnswer)
	kept := map[string]bool{}
	for _, node := range source.Nodes {
		id, ok := node.NodeId()
		if ok {
			kept[id.String()] = true
		}
		if id == from {
			break
		}
	}
	wanted := slices.DeleteFunc(slices.Clone(held), func(mention *sidecar.FileMention) bool { return !kept[mention.Node] })
	if len(wanted) == 0 || len(wanted) == len(held) {
		t.Fatalf("%d of the run's %d links stand before the fork", len(wanted), len(held))
	}
	sessions, err := desk.core.SessionContinue()
	if err != nil {
		t.Fatal(err)
	}
	fork, err := sessions.Continue(ctx, &sidecar.SessionContinueSpec{RunId: runId, Act: sidecar.SessionContinueActFork, At: hex.EncodeToString(from[:]), Name: "dana-guide-fork"})
	if err != nil {
		t.Fatalf("fork the run from its second turn: %v", err)
	}
	agent := userBot4Agent(t, desk.harness, fork.AgentId.String())
	defer agent.Close()
	if id, err := desk.view.NewAgent(`{"name":"` + agent.Name() + `"}`); err != nil || id != agent.Id().String() {
		t.Fatalf("the app did not open the fork: %v", err)
	}
	// the fork is a session of the vault once the laptop has filed its nodes
	if err := flushCaseRecord(ctx, desk.record); err != nil {
		t.Fatal(err)
	}
	if mentions := userFile5Mentions(t, reach, "laptop", desk.app, fork.NewRunId); !slices.EqualFunc(mentions, wanted, sameUserFile5Mention) {
		t.Errorf("the fork shows %d links, wanted the %d up to its second turn", len(mentions), len(wanted))
	}
	const prompt = "Say it once more."
	desk.script(userFileSays(&computetest.ScriptedMatch{UserText: prompt}, "By the harbor, as before."))
	desk.prompt(ctx, agent, prompt)
	if err := flushCaseRecord(ctx, desk.record); err != nil {
		t.Fatal(err)
	}
	if mentions := userFile5Mentions(t, reach, "laptop", desk.app, fork.NewRunId); !slices.EqualFunc(mentions, wanted, sameUserFile5Mention) {
		t.Errorf("after a turn that names no file the fork shows %d links, wanted %d", len(mentions), len(wanted))
	}
}

// 4. The file goes. Its mention still says what it was and when it went, and nothing finds or opens it.
func checkUserFile5Deleted(ctx context.Context, t testing.TB, reach *userFileReach, notes *userFileRepo, calendar *userReviewCalendar, mention *sidecar.FileMention) {
	t.Helper()
	app, url := reach.desk.app, notes.url(userFile5Deleted)
	deleted := time.Now()
	if _, err := notes.repo.WritePaths(ctx, &sidecar.EvsWritePathsArgs{Writes: []*sidecar.EvsPathWrite{{Path: userFile5Deleted, Remove: true}}}); err != nil {
		t.Fatalf("delete %s: %v", url, err)
	}
	calendar.advanceTo(deleted.AddDate(0, 0, 3))
	var card *sidecar.FileCard
	for _, shown := range []struct {
		device, want string
		app          *sdk.Sidecar
	}{
		// the case's calendar is the laptop's, so on the phone the file went a moment ago
		{device: "phone", app: reach.phone.app, want: "Deleted today"},
		{device: "laptop", app: app, want: "Deleted on " + userFileDay(deleted, deleted.AddDate(0, 0, 3))},
	} {
		card = userFile5Card(t, reach, shown.device, shown.app, mention)
		// a preview is the file's lines, without the end of the last
		if card.Why != shown.want || card.ReadOnly == "" || card.Preview != strings.TrimSpace(userFile5Text) || card.Version == 0 {
			t.Errorf("a tap on the deleted file shows %+v on the %s, want %q", card, shown.device, shown.want)
		}
		reach.closing.Screens().Says(shown.device, "a mention's card", shown.want)
	}
	last := strings.Builder{}
	if _, err := notes.repo.ReadVersion(ctx, &sidecar.EvsReadArgs{Path: userFile5Deleted, Version: card.Version}, &last); err != nil || last.String() != userFile5Text {
		t.Errorf("the last version of the deleted file reads %q: %v", last.String(), err)
	}
	for _, query := range []string{"123.md", "tasting guide"} {
		if found := userFoundPaths(findUserFiles(t, app, map[string]any{"query": query})); slices.Contains(found, url) {
			t.Errorf("a find of %s gives the deleted file: %v", query, found)
		}
	}
	if raw, err := app.Files().Open(string(userProgramJson(t, map[string]string{"path": url}))); err == nil {
		t.Errorf("the editor opened the deleted file: %s", raw)
	}
}

// Steps 1 and 2 on the phone, which has no worktree: the mention of the repo's docs/a.md, and a find by the turn that says
// it, give docs/guide.md once the agent's git push renamed it.
func TestE2eUserFile5PhoneRename(t *testing.T) {
	runUserFileReach(t, &userFileReachArgs{caseId: "FILE-5", name: "dana-renames",
		leftOut: map[sidecartest.CaseCheck]string{
			sidecartest.CaseCheckOnce:   "the case compares the run's links before and after the push, and the repo counts its versions",
			sidecartest.CaseCheckRecord: "the case reads the run on the phone as a signed session",
		},
		configure: func(world *userToolWorldSettings) { world.ComputerCount, world.Timeout = 2, 8*time.Minute },
	}, func(ctx context.Context, t testing.TB, reach *userFileReach) {
		desk := reach.desk
		reach.keepHistory(t)
		// ur daemon pushes a git repo's index files after each push of its agents
		desk.core.KeepRepoIndexesForTest(t, reach.writer)
		app := reach.addRepo(ctx, t, "app")
		reach.openGit(ctx, t, app, map[string]string{"docs/a.md": "# Parking\nBy the harbor.\n", "README.md": "The app.\n"})
		agent := desk.newAgent(ctx, "dana-renames", userBot1Tools()...)
		prompt := func(text string) {
			t.Helper()
			turn := desk.prompt(ctx, agent, text)
			for _, id := range turn.order {
				if turn.call(t, id).failed {
					t.Fatalf("%s failed: %s", id, turn.call(t, id).text)
				}
			}
		}

		const open, answer = "Open the app repo.", "The harbor garage is the nearest."
		first := "Where do we park for the tasting evening? See docs/a.md and " + app.url("docs/a.md") + "."
		desk.script(userToolPlanned(t, userFileStep(&computetest.ScriptedMatch{UserText: open}, userFileClone(t, "clone", reach.gitRemote(app))), userFileSays(userFileAfter("clone"), "It is open."))...)
		// no read of the file its prompt names: a grader would read the plan and the file beside the answer
		desk.script(userFileSays(&computetest.ScriptedMatch{UserText: first}, answer))
		prompt(open)
		prompt(first)
		if err := flushCaseRecord(ctx, desk.record); err != nil {
			t.Fatal(err)
		}
		runId := agent.Run().Id()
		awaitUserFileMessages(ctx, t, reach.phoneRecord, reach.vaultId, runId, answer)
		phone := reach.phone.app
		held := userFile5Mentions(t, reach, "phone", phone, runId)
		inRepo := userFile5Mention(t, held, app.url("docs/a.md"))
		old, renamed := reach.phoneUrl(ctx, t, app, "docs/a.md"), reach.phoneUrl(ctx, t, app, "docs/guide.md")
		if card := userFile5Card(t, reach, "phone", phone, inRepo); card.Path != old || strings.Contains(card.Why, "renamed") {
			t.Errorf("before the rename a tap on %s opens %+v on the phone", inRepo.Written, card)
		}
		if found := userFoundPaths(findUserFiles(t, phone, map[string]any{"query": "tasting evening"})); !slices.Contains(found, old) {
			t.Errorf("before the rename the phone's find by the turn's words gave %v, without %s", found, old)
		}

		// 1. The agent renames the file and pushes.
		const rename, done = "Call that page guide.md.", "It is docs/guide.md now."
		desk.script(userToolPlanned(t,
			userFileStep(&computetest.ScriptedMatch{UserText: rename}, userFileGit(t, "move", "mv", "docs/a.md", "docs/guide.md")),
			userFileStep(userFileAfter("move"), userFileGit(t, "commit", "commit", "-m", "Rename the page")),
			userFileStep(userFileAfter("commit"), userFileGit(t, "push", "push")),
			userFileStep(userFileAfter("push"), userToolScriptedCall(t, "recall", "find", map[string]any{"query": "tasting evening", "path": "."})),
			userFileSays(userFileAfter("recall"), done))...)
		prompt(rename)

		// 2. On the phone the old turn's words find the file under its new name, and its mention opens it there.
		var found []string
		awaitPassiveVaultT3(t, ctx, "the phone to find the file by the turn's words under its new name", func(context.Context) (bool, error) {
			found = userFoundPaths(findUserFiles(t, phone, map[string]any{"query": "tasting evening"}))
			return slices.Contains(found, renamed), nil
		})
		if slices.Contains(found, old) {
			t.Errorf("the phone's find gives the old name too: %v", found)
		}
		if card := userFile5Card(t, reach, "phone", phone, inRepo); card.Path != renamed || card.Why != "renamed from docs/a.md" || !strings.Contains(card.Preview, "By the harbor.") {
			t.Errorf("a tap on %s opens %+v on the phone", inRepo.Written, card)
		}
		closing := reach.closing
		closing.Plant(closing.currentCapture(), "a file's text", "By the harbor.")
		closing.Screens().Says("phone", "a mention's card", "renamed from docs/a.md")
		if now := userFile5Mentions(t, reach, "phone", phone, runId); len(now) < len(held) || !slices.EqualFunc(now[:len(held)], held, sameUserFile5Mention) {
			t.Errorf("the run's mentions changed under the rename: %d before, %d now", len(held), len(now))
		}
	})
}

// Also: the session keeps a stub in a web search's place, and the stub links nothing, though what it stands for named
// files.
func TestE2eUserFile5Search(t *testing.T) {
	settings := defaultUserToolWorldSettings()
	settings.Name, settings.Case, settings.Close = "dana-looks", "FILE-5", "FILE-5"
	runUserToolSearchWorld(t, settings, func(ctx context.Context, t testing.TB, world *userToolWorld, search *userToolSearch) {
		desk := world.desk
		search.open(ctx, world)
		agent := desk.newAgent(ctx, "lantern-notes", sidecar.AgentToolWorkPlan, "write", sidecar.WebSearchToolName)
		const draft, prompt, answer = "Start my notes on the lanterns.", "When are the harbor lanterns lit? See docs/lanterns.txt.", "At dusk."
		// plain text, since a page leaves a memory that the search's prompt would begin with
		desk.script(userToolPlanned(t,
			userFileStep(&computetest.ScriptedMatch{UserText: draft}, userToolScriptedCall(t, "draft", "write", map[string]any{"path": "docs/lanterns.txt", "content": "Lanterns.\n"})),
			userFileSays(userFileAfter("draft"), "Started."))...)
		desk.prompt(ctx, agent, draft)
		search.parallel.Script(userTool1Results())
		// the search names the file Dana's words link
		desk.script(userFileStep(&computetest.ScriptedMatch{UserText: prompt}, userToolScriptedCall(t, "lit", sidecar.WebSearchToolName,
			map[string]any{"objective": "Find what docs/lanterns.txt lacks.", "queries": []string{userTool1Query}})), userFileSays(userFileAfter("lit"), answer))
		if turn := desk.prompt(ctx, agent, prompt); turn.call(t, "lit").failed {
			t.Fatalf("search: %s", turn.call(t, "lit").text)
		}
		if err := flushCaseRecord(ctx, desk.record); err != nil {
			t.Fatal(err)
		}
		stubs := 0
		entries := awaitUserFileMessages(ctx, t, world.phoneRecord, world.vaultId, agent.Run().Id(), answer)
		if asked, _ := userFileMessage(t, entries, sidecar.HarnessPiRoleUser, prompt); !slices.Equal(userFileKinds(asked.node.Body.GetLinks()), []string{"mention docs/lanterns.txt"}) {
			t.Errorf("Dana's words link %v", userFileKinds(asked.node.Body.GetLinks()))
		}
		for _, entry := range entries {
			if entry.message.Role() != sidecar.HarnessPiRoleToolResult || entry.message.ToolCallId() != "lit" {
				continue
			}
			stubs++
			if entry.message.Text() != "["+sidecar.WebSearchToolName+" result not kept]" || len(entry.node.Body.GetLinks()) != 0 {
				t.Errorf("the session keeps the search as %q with the links %v", entry.message.Text(), userFileKinds(entry.node.Body.GetLinks()))
			}
		}
		if stubs != 1 {
			t.Errorf("the session keeps %d results of one search", stubs)
		}
		if counts := search.finalize(ctx, 0); counts.settled != 1 {
			t.Errorf("the search was paid for as %+v", counts)
		}
		search.book(ctx, world.network.NetworkId, 1)
		world.closing.registered(userToolLaptop)
		installUserFilePolicy(ctx, t, search, world.phone.app.Core())
		search.closes(ctx, world, map[string]string{"what she asked": prompt, "the query": userTool1Query})
	})
}

// Gives a device the search world's signed policy, as its fetch from the policy's hosts does: without one it shows no
// approval settings.
func installUserFilePolicy(ctx context.Context, t testing.TB, search *userToolSearch, core *sidecar.Sidecar) {
	t.Helper()
	policy, err := search.policies.NewDevice(&computetest.FakePolicyDeviceArgs{
		Release: search.signed, Sources: []sidecar.ComputePolicySource{search.tickets}, Clock: search.clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := policy.Fetcher.Fetch(ctx); err != nil {
		t.Fatal(err)
	}
	if err := sidecar.InstallComputePolicyForTest(core, policy.Store, policy.Gate); err != nil {
		t.Fatal(err)
	}
}
