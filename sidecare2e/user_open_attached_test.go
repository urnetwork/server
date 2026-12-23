//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A recorded Claude Code session beside the file editor, for OPEN-7 and OPEN-8: it works in a folder of Dana's with the
// harness's own file tools, whose hooks are all her daemon hears of it, while she opens the same files from her desk and
// her terminal.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/fsnotify/fsnotify"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
)

const (
	// The two of Claude Code's file tools a case uses.
	open8Read  = "Read"
	open8Write = "Write"

	open8Session  = "dana-claude-notes"
	open8PlanPath = "notes/plan.md"
	open8Plan     = "Plan the rooms first.\n"

	// Where a chaos run of the attached cases loses EVS.
	open7BeforeAttached = "before the session writes the open file"
	open8BeforeAttached = "before Dana saves what the session edited"
)

// The recorded model calls one of Claude Code's own file tools: Read of the path in Text, or Write of it with the text in
// the call's arguments. The harness itself touches the file, between the two hooks.
func (self *userFlHarness) file(ctx context.Context, call *userFlHarnessCall, reply *userFlHarnessReply) error {
	self.calls++
	callId, path := fmt.Sprintf("call_%s_%d", self.sessionId, self.calls), filepath.Join(self.project, filepath.FromSlash(call.Text))
	input := map[string]any{"file_path": path}
	content, _ := call.Args["content"].(string)
	switch call.Tool {
	case open8Read:
	case open8Write:
		input["content"] = content
	default:
		return fmt.Errorf("no file tool %q", call.Tool)
	}
	if err := self.keep(userFlHarnessBlock{role: "assistant", kind: "call", callId: callId, tool: call.Tool, args: input}); err != nil {
		return err
	}
	fields := map[string]any{"tool_name": call.Tool, "tool_use_id": callId, "tool_input": input}
	if printed, err := self.hook(ctx, "PreToolUse", fields); err != nil || printed != "" {
		return errors.Join(err, fmt.Errorf("the PreToolUse hook held %s of %s: %s", call.Tool, call.Text, printed))
	}
	before, err := os.ReadFile(path)
	if err != nil && (call.Tool == open8Read || !errors.Is(err, fs.ErrNotExist)) {
		return err
	}
	result := "The file " + path + " has been written."
	if call.Tool == open8Read {
		result = string(before)
		fields["tool_response"] = map[string]any{"type": "text", "file": map[string]any{"filePath": path, "content": result,
			"numLines": strings.Count(result, "\n"), "startLine": 1, "totalLines": strings.Count(result, "\n")}}
	} else {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			return err
		}
		fields["tool_response"] = map[string]any{"type": "update", "filePath": path, "content": content, "structuredPatch": []any{}, "originalFile": string(before)}
	}
	if err := self.keep(userFlHarnessBlock{role: "user", kind: "result", callId: callId, text: result}); err != nil {
		return err
	}
	if _, err := self.hook(ctx, "PostToolUse", fields); err != nil {
		return err
	}
	return self.ask(ctx, reply)
}

// Tells of every change under root as the daemon's own watch does, git's directory left out.
func watchUserOpenFolder(root string, directoryCount int, sink *mcp.IngestFileWatchSink) (func(), error) {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	add := func(directory string) error {
		return filepath.WalkDir(directory, func(path string, entry fs.DirEntry, err error) error {
			switch {
			case err != nil:
				return err
			case !entry.IsDir():
				return nil
			case entry.Name() == ".git":
				return filepath.SkipDir
			case directoryCount <= len(watcher.WatchList()):
				return errors.New("the folder has more directories than a watch may")
			}
			return watcher.Add(path)
		})
	}
	if err := add(root); err != nil {
		return nil, errors.Join(err, watcher.Close())
	}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		for {
			select {
			case event, open := <-watcher.Events:
				if !open {
					return
				}
				relative, err := filepath.Rel(root, event.Name)
				if err != nil || relative == "." || relative == ".git" {
					continue
				}
				change := &mcp.IngestFileChange{Path: filepath.ToSlash(relative)}
				switch {
				case event.Has(fsnotify.Create):
					change.Op = mcp.IngestFileCreate
					// a file, or a directory gone again, has nothing to add
					if info, err := os.Lstat(event.Name); err == nil && info.IsDir() && add(event.Name) != nil {
						sink.Lost()
					}
				case event.Has(fsnotify.Write):
					change.Op = mcp.IngestFileWrite
				case event.Has(fsnotify.Remove):
					change.Op = mcp.IngestFileDelete
				case event.Has(fsnotify.Rename):
					change.Op = mcp.IngestFileRename
				default:
					continue
				}
				sink.Change(change)
			case _, open := <-watcher.Errors:
				if !open {
					return
				}
				sink.Lost()
			}
		}
	}()
	return sync.OnceFunc(func() {
		watcher.Close()
		<-ended
	}), nil
}

// open8Claude is Dana's Claude Code session in her sidecar folder, a git worktree with the notes in it.
type open8Claude struct {
	laptop  *userFlLaptop
	session *userFlSession
}

// Installs ur in Claude Code on Dana's laptop and opens a session in a folder whose notes hold text.
func (self *userParStack) openClaude(ctx context.Context, t testing.TB, text string) *open8Claude {
	t.Helper()
	device := &userFlDevice{Name: "dana-laptop", MemberId: self.team.Owner.MemberId, core: self.core, settings: self.laptop.Settings, t3: self.laptop,
		watch: watchUserOpenFolder}
	laptop := newUserFlLaptop(t, ctx, self.terminal.executable, device, nil)
	if err := os.MkdirAll(filepath.Join(laptop.project, filepath.Dir(open6Path)), 0o755); err != nil {
		t.Fatal(err)
	}
	userRestoreWriteFile(t, laptop.project, open6Path, text)
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "--all"}, {"commit", "-q", "-m", "Before the session"}} {
		args = append([]string{"-c", "user.name=Dana", "-c", "user.email=dana@open.example", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull}, args...)
		command := exec.CommandContext(ctx, "git", args...)
		command.Dir = laptop.project
		command.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_TERMINAL_PROMPT=0")
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("make the session's worktree: %v\n%s", err, output)
		}
	}
	laptop.install(t, ctx, userFlClaude)
	return &open8Claude{laptop: laptop, session: laptop.open(t, ctx, userFlClaude, open8Session, userFlClaude)}
}

// Has the session's model read or write one file of the folder.
func (self *open8Claude) file(t testing.TB, tool, path, content string) {
	t.Helper()
	self.session.asks++
	self.session.call(t, &userFlHarnessCall{Op: "file", Tool: tool, Text: path, Args: map[string]any{"content": content}})
}

// The name Dana's own devices open a file of the folder by.
func (self *open8Claude) path(path string) string {
	return filepath.ToSlash(self.laptop.project) + "/" + path
}

// Waits until the laptop shows the file with text, as the folder's watch tells it.
func (self *open8Claude) await(ctx context.Context, t testing.TB, laptop *open6Files, path, text string) {
	t.Helper()
	awaitPassiveVaultT3(t, ctx, path+" in the session's folder", func(context.Context) (bool, error) {
		cards, err := laptop.cards(t, sidecar.FileOpenArgs{Path: self.path(path)})
		// the folder is not indexed yet, or the file changed under the read
		return err == nil && len(cards.Cards) == 1 && cards.Cards[0].Preview == strings.TrimSuffix(text, "\n"), nil
	})
}

// Fails unless the folder's file holds text.
func (self *open8Claude) want(t testing.TB, when, path, text string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(self.laptop.project, filepath.FromSlash(path)))
	if err != nil || string(data) != text {
		t.Errorf("%s, %s holds %q, want %q: %v", when, path, data, text, err)
	}
}

// The session's run.
func (self *open8Claude) run(ctx context.Context, t testing.TB) sidecar.Id {
	t.Helper()
	runs, err := self.laptop.runs.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(runs, func(run *sidecar.RunFile) bool { return slices.Contains(run.SessionIds, open8Session) })
	if index < 0 {
		t.Fatal("the laptop has no run of the Claude Code session")
	}
	return runs[index].RunId
}

// Waits until the record holds the session's own edit of path to text, with the bytes in a blob: the daemon has then
// kept that version.
func (self *userParStack) awaitAttachedEdit(ctx context.Context, t testing.TB, runId sidecar.Id, path, text string) {
	t.Helper()
	awaitPassiveVaultT3(t, ctx, "the session's edit of "+path+" in the record", func(ctx context.Context) (bool, error) {
		if err := self.writer.Flush(ctx); err != nil {
			return false, err
		}
		if err := self.phoneRecord.Reader().Sync(ctx, self.vaultId); err != nil {
			return false, err
		}
		entries, _ := self.phoneRecord.Reader().EntriesOfKinds(self.vaultId, 0, sidecar.RecordKindChange, sidecar.RecordKindBlob)
		held := map[sidecar.Id]bool{}
		for _, entry := range entries {
			if !slices.Equal(entry.Header.Header.GetRunId(), runId.Bytes()) {
				continue
			}
			if entry.Kind() == sidecar.RecordKindBlob {
				blob := &protocol.BlobBody{}
				if err := proto.Unmarshal(entry.Body, blob); err != nil {
					return false, err
				}
				held[entry.EntryId] = blob.GetPath() == path && string(blob.GetContent()) == text
				continue
			}
			body := &protocol.ChangeBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil {
				return false, err
			}
			for _, changed := range body.GetPaths() {
				blobId, _ := sidecar.IdFromBytes(changed.GetBlobEntryId())
				if changed.GetPath() == path && changed.GetAttribution() == uint32(mcp.RestoreAttributionEdit) && held[blobId] {
					return true, nil
				}
			}
		}
		return false, nil
	})
}

// The line an attached session is told of a save by, with no diff and, for a file on a disk, no version.
func open8Attached(counts string) *regexp.Regexp {
	return regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(open8Line+open6Path+" at ") + `\d\d:\d\d` + regexp.QuoteMeta(": "+counts+" lines. Don't undo it unless they ask.") + `$`)
}

// The title of a draft of a file on a disk, which has no shorter name than its whole path: cut where a thread's title
// ends.
func open7DraftTitle(path string) string {
	title := []rune("Draft of " + path + ", not saved")
	if limit := sidecar.DefaultThreadSettings().TitleMaxCharCount; limit < len(title) {
		return string(title[:limit-1]) + "…"
	}
	return string(title)
}

// Fails unless all that is left open is what the finished session's repository holds past Dana's last commit, the notes
// among it.
func open7LeftUncommitted(t testing.TB, review *sidecar.ThreadReview) {
	t.Helper()
	left := []*sidecar.ThreadReviewRow{}
	for _, group := range review.Groups {
		for _, row := range group.Rows {
			if row.State == "open" {
				left = append(left, row)
			}
		}
	}
	if review.Work != 1 || review.Questions != 0 || review.Problems != 0 || len(left) != 1 || left[0].What != "uncommitted" || !slices.Contains(left[0].Paths, open6Path) {
		t.Fatalf("the finished session leaves %s, want the uncommitted notes alone", userProgramJson(t, review))
	}
}

// OPEN-7, step 4: Dana has the notes open in place in her own editor when her Claude Code session writes them. Nothing
// can hold that write, so her daemon keeps it, and offers it once her editor closes over it.
func TestE2eUserOpen7Attached(t *testing.T) {
	place := openOpen6Case(t, "OPEN-7", open7BeforeAttached)
	openUserFlHarnessPaths(t)
	place.run(t, "dana-open-7-attached", nil, nil, func(t testing.TB, ctx context.Context, stack *userParStack) {
		claude := stack.openClaude(ctx, t, open8Text)
		// the session is an agent of Dana's, with a repo of its own
		place.started(open6Laptop)
		laptop := &open6Files{device: "laptop", app: stack.desk}
		claude.session.prompt(t, "Read the notes.")
		claude.file(t, open8Read, open6Path, "")
		claude.await(ctx, t, laptop, open6Path, open8Text)

		editors := newUserOpenEditors(t, userOpenEditor)
		command := stack.terminal.command(ctx, stack.terminal.executable, "open", claude.path(open6Path))
		command.Env = editors.environ(command.Env, "EDITOR="+editors.path(userOpenEditor))
		window := startUserPar12Console(t, command, "ur open")
		if run := editors.await(ctx, t, window, 0, userOpenEditor); run.Path != claude.path(open6Path) || string(run.Before) != open8Text {
			t.Errorf("her editor opened %s with %q, want the file in its place", run.Path, run.Before)
		}

		place.qualification.at(t, stack.world, open7BeforeAttached)
		theirs := strings.Replace(open8Text, "Two rooms", "Three rooms", 1)
		claude.file(t, open8Write, open6Path, theirs)
		claude.want(t, "after the session's write", open6Path, theirs)
		runId := claude.run(ctx, t)
		stack.awaitAttachedEdit(ctx, t, runId, open6Path, theirs)

		mine := strings.Replace(open8Text, "Three desks", "Four desks", 1)
		editors.tell(ctx, t, window, "line 2 Four desks for the new studio.", "save", "quit")
		open6Showed(open6Laptop, open6TerminalShown, window.awaitText(ctx, t, "the version her save replaced",
			"Changed while you edited. Your save replaced a write from a connected harness.",
			"Review their version (r), keep it as a draft (d), or keep the current file (Enter) "))
		claude.want(t, "with the offer open", open6Path, mine)
		window.press(t, "d"+userPar12Enter)
		window.ended(ctx, t)
		claude.want(t, "after her editor", open6Path, mine)
		draft := open6LeftAs(t, laptop.awaitWork(ctx, t, stack, 1), open7DraftTitle(claude.path(open6Path)))
		if edited, held := stack.heldDraft(ctx, t, draft.Id); held == nil || edited != theirs {
			t.Errorf("the session's version is kept as %q, want %q", edited, theirs)
		}
		place.saved(open6Path)
		stack.personChanges(ctx, t, open6Path, 1)[0].check(t, theirs, mine, false)
		open6Showed(open6Laptop, "her own editor", mine)
		place.Screens().Says(open6Laptop, open6TerminalShown, "Changed while you edited. Your save replaced a write from a connected harness.")
		claude.session.finish(t)

		laptop.decide(t, sidecar.ThreadDrop, draft.Id)
		open7LeftUncommitted(t, laptop.awaitWork(ctx, t, stack, 1))
		claude.session.close(t)
		place.private(t, "Three desks for the new studio.", "Four desks for the new studio.")
		place.privateUnshown(t, "Three rooms on the north side.", "the session wrote it, and Dana kept that version as a draft she did not open")
	})
}

// OPEN-8, steps 4 and 5: Dana's Claude Code session edited the notes, and she saves them after it. Its next prompt says
// so once, and restoring what its run changed leaves her save.
func TestE2eUserOpen8Attached(t *testing.T) {
	place := openOpen6Case(t, "OPEN-8", open8BeforeAttached)
	openUserFlHarnessPaths(t)
	place.run(t, "dana-open-8-attached", nil, nil, func(t testing.TB, ctx context.Context, stack *userParStack) {
		claude := stack.openClaude(ctx, t, open8Text)
		// the session is an agent of Dana's, with a repo of its own
		place.started(open6Laptop)
		laptop := &open6Files{device: "laptop", app: stack.desk}
		text := strings.Replace(open8Text, "Two rooms", "Three rooms", 1)
		if told := claude.session.prompt(t, "Read the notes and write the plan.").Context; strings.Contains(told, open8Line) {
			t.Errorf("the session was told of a save before any: %q", told)
		}
		claude.file(t, open8Read, open6Path, "")
		claude.file(t, open8Write, open6Path, text)
		claude.file(t, open8Write, open8PlanPath, open8Plan)
		claude.session.finish(t)
		runId := claude.run(ctx, t)
		stack.awaitAttachedEdit(ctx, t, runId, open6Path, text)
		claude.await(ctx, t, laptop, open6Path, text)

		// she saves the file it edited
		place.qualification.at(t, stack.world, open8BeforeAttached)
		opened := laptop.open(t, sidecar.FileOpenArgs{Path: claude.path(open6Path)})
		if opened.State != sidecar.HarnessFileOpened || opened.Text != text {
			t.Fatalf("the laptop opened %+v", opened)
		}
		mine := strings.Replace(text, "Three desks for the new studio.\n", "Four desks for the new studio.\nTwo lamps.\n", 1)
		saved := laptop.save(t, opened.SessionId, mine, "")
		if line := saved.File().Line(); saved.State != sidecar.HarnessFileSaved || line != "Saved notes/123.md · +2 −1" {
			t.Errorf("the save answered %+v, %q", saved, line)
		}
		laptop.leave(t, opened.SessionId)
		claude.want(t, "after her save", open6Path, mine)
		place.saved(open6Path)
		stack.personChanges(ctx, t, open6Path, 1)[0].check(t, text, mine, false)
		place.Screens().Says(open6Laptop, open6EditorShown, "Saved notes/123.md · +2 −1")

		// 4: the session's next prompt says so, and no prompt after it
		told := claude.session.prompt(t, "Go on with the rooms.").Context
		if strings.Count(told, open8Line) != 1 || !open8Attached("+2 −1").MatchString(told) || strings.Contains(told, "Two lamps.") {
			t.Errorf("the session's next prompt was given %q", told)
		}
		if again := claude.session.prompt(t, "And then the lamps.").Context; strings.Contains(again, open8Line) {
			t.Errorf("the session was told of one save twice: %q", again)
		}

		// 5: its run is restored, and her save stays: a change of another's where the folder's scan saw it by then, else one
		// made since
		preview := claude.restore(t, map[string]any{"run_id": runId.String(), "dry_run": true})
		if preview.Status != "preview" || len(preview.Diff) != 1 || preview.Diff[0].Path != open8PlanPath || preview.Diff[0].To.Kind != "absent" ||
			len(preview.Conflicts) != 1 || preview.Conflicts[0].Path != open6Path ||
			!slices.Contains([]string{mcp.RestoreReasonForeign, mcp.RestoreReasonChangedSince}, preview.Conflicts[0].Reason) {
			t.Errorf("the restore of the session's run would change %+v", preview)
		}
		applied := claude.restore(t, map[string]any{"run_id": runId.String(), "dry_run": false, "preview_id": preview.PreviewId})
		if applied.Status != "applied" || !slices.Equal(applied.Restored, []string{open8PlanPath}) || len(applied.Conflicts) != 0 {
			t.Errorf("the restore of the session's run changed %+v", applied)
		}
		claude.want(t, "after the restore", open6Path, mine)
		if _, err := os.Lstat(filepath.Join(claude.laptop.project, filepath.FromSlash(open8PlanPath))); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("the restore left the session's own file: %v", err)
		}
		claude.session.finish(t)
		open7LeftUncommitted(t, laptop.awaitWork(ctx, t, stack, 1))
		claude.session.close(t)

		place.private(t, "Three desks for the new studio.", "Four desks for the new studio.", "Three rooms on the north side.")
	})
}

// Has the session's model restore a run's changes with ur's own tool.
func (self *open8Claude) restore(t testing.TB, args map[string]any) *userRestoreReply {
	t.Helper()
	reply := self.session.tool(t, "run_restore", args)
	var result struct {
		IsError    bool `json:"isError"`
		Structured struct {
			Data *userRestoreReply `json:"data"`
		} `json:"structuredContent"`
	}
	if reply.Refusal != "" {
		t.Fatalf("run_restore %v was refused: %s", args, reply.Refusal)
	}
	if err := json.Unmarshal(reply.Result, &result); err != nil || result.IsError || result.Structured.Data == nil {
		t.Fatalf("run_restore %v answered %s: %v", args, reply.Result, err)
	}
	return result.Structured.Data
}
