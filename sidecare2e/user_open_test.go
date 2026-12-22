//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// OPEN-6 to OPEN-11 of INTEGRATION.md: what a person leaves unsaved, what crosses her edit, who is told of it, files on
// another host, copies that leave, and the console's keys.
package sidecare2e

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	open6Text  = "# Budget\nThree desks for the new studio.\n# Rooms\nTwo rooms on the north side.\n# Dates\nThe move is planned on a Friday.\n"
	open6Title = "Draft of notes/123.md, not saved"

	// Where a chaos run of OPEN-6 loses EVS.
	open6BeforeFinish  = "before the draft is finished on the laptop"
	open6BeforeDrop    = "before the second draft is dropped"
	open6BeforeOffline = "before the phone loses its store"
)

// OPEN-6: Dana leaves edits unsaved on her phone, finishes them on the laptop, drops and restores a draft, opens it on
// a third device, saves while the store is away, and loses her app while she types. The file changes only by her Save.
func TestE2eUserOpen6(t *testing.T) {
	qualification := userParQualificationFor(t, "OPEN-6", []string{"default"}, open6BeforeFinish, open6BeforeDrop, open6BeforeOffline)
	withUserParStack(t, "dana-open-6", func(t testing.TB, ctx context.Context, stack *userParStack) {
		notes := newOpen6Notes(ctx, t, stack)
		version := notes.write(ctx, t, open6Path, open6Text)
		notes.awaitReader(ctx, t, "phone", stack.phone.app.Core())
		address := notes.address(open6Path)
		laptop, phone := &open6Files{device: "laptop", app: stack.desk}, &open6Files{device: "phone", app: stack.phone.app}

		// 1: she edits on her phone and closes the app
		screen := openOpen6Screen(t, "phone", stack.phone, nil)
		if view := screen.open(ctx, t, address, ""); view.Text != open6Text || view.Revision.State != sidecar.HarnessFileOpened || view.Dirty {
			t.Fatalf("the phone opened %+v", view)
		}
		desks := strings.Replace(open6Text, "Three desks", "Four desks", 1)
		screen.edit(ctx, t, desks)
		screen.leave(ctx, t)
		left := open6Left(t, laptop.awaitWork(ctx, t, stack, 1))
		stack.reopenPhone(ctx, t, func() {
			open6Left(t, laptop.review(t))
			notes.want(ctx, t, "with the phone's app closed", open6Path, version, open6Text)
		})
		phone.app = stack.phone.app
		if row := open6Left(t, phone.awaitWork(ctx, t, stack, 1)); row.Id != left.Id {
			t.Errorf("the phone names the draft %s and the laptop %s", row.Id, left.Id)
		}
		if listed := stack.ur(ctx, t, "threads"); !strings.Contains(listed, left.Id+"  "+open6Title) {
			t.Errorf("ur threads does not list the draft:\n%s", listed)
		}

		// 2: the file moves on, and she finishes the draft on the laptop
		qualification.at(t, stack.world, open6BeforeFinish)
		version = notes.write(ctx, t, open6Path, strings.Replace(open6Text, "on a Friday", "on a Monday", 1))
		if _, err := stack.desk.Threads().Preview(string(userProgramJson(t, &sidecar.ThreadChoice{Verb: sidecar.ThreadFinish, Id: left.Id}))); err == nil ||
			!strings.Contains(err.Error(), sidecar.ErrThreadNeedsOwner.Error()) {
			t.Errorf("Finish does not lead to the draft's own editor: %v", err)
		}
		opened := laptop.open(t, sidecar.FileOpenArgs{Path: address, DraftId: left.Id})
		if opened.State != sidecar.HarnessFileDraft || opened.Text != desks || opened.DraftId != left.Id {
			t.Fatalf("the laptop opened %+v, want the phone's draft", opened)
		}
		notes.want(ctx, t, "with the draft open", open6Path, version, strings.Replace(open6Text, "on a Friday", "on a Monday", 1))
		text := strings.Replace(desks, "on a Friday", "on a Monday", 1)
		saved := laptop.save(t, opened.SessionId, opened.Text, "")
		if saved.State != sidecar.HarnessFileMerged || saved.Text != text || saved.VersionNumber != version+1 {
			t.Fatalf("the draft's save answered %+v, want both changes at version %d", saved, version+1)
		}
		version++
		laptop.leave(t, opened.SessionId)
		notes.want(ctx, t, "after the draft was finished", open6Path, version, text)
		if row := open6Row(t, laptop.awaitWork(ctx, t, stack, 0), "closed", open6Title); row == nil || row.Id != left.Id || row.State != "finished" {
			t.Errorf("the finished draft's row reads %+v", row)
		}
		if listed := stack.ur(ctx, t, "threads"); !strings.Contains(listed, "Nothing left behind") {
			t.Errorf("ur threads still counts work:\n%s", listed)
		}

		// 3: another draft, dropped and brought back
		opened = laptop.open(t, sidecar.FileOpenArgs{Path: address})
		if opened.State != sidecar.HarnessFileOpened || opened.Text != text {
			t.Fatalf("the finished file opened as %+v", opened)
		}
		rooms := strings.Replace(text, "Two rooms", "Three rooms", 1)
		laptop.draft(t, opened.SessionId, rooms)
		laptop.leave(t, opened.SessionId)
		second := open6Left(t, laptop.awaitWork(ctx, t, stack, 1))
		if second.Id == left.Id {
			t.Error("the second draft took the first one's thread")
		}
		qualification.at(t, stack.world, open6BeforeDrop)
		preview := laptop.decide(t, sidecar.ThreadDrop, second.Id)
		if shown := strings.Join(preview.Lines, "\n"); preview.Title != open6Title || !strings.Contains(shown, "30 days") {
			t.Errorf("the drop was shown as %q\n%s", preview.Title, shown)
		}
		row := open6Row(t, laptop.awaitWork(ctx, t, stack, 0), "dropped", open6Title)
		if row == nil || row.Id != second.Id || time.Duration(row.RestoreUntilMillis-row.ClosedMillis)*time.Millisecond != 30*24*time.Hour {
			t.Fatalf("the dropped draft's row reads %+v", row)
		}
		if edited, held := stack.heldDraft(ctx, t, second.Id); held == nil || edited != rooms || held.Dropped == 0 {
			t.Errorf("the vault keeps the dropped draft as %q, %+v", edited, held)
		}
		opened = laptop.open(t, sidecar.FileOpenArgs{Path: address})
		if opened.State != sidecar.HarnessFileOpened || opened.Text != text {
			t.Errorf("the file opened as %+v after its draft was dropped", opened)
		}
		laptop.leave(t, opened.SessionId)
		laptop.decide(t, sidecar.ThreadRestore, second.Id)
		if row := open6Left(t, laptop.awaitWork(ctx, t, stack, 1)); row.Id != second.Id {
			t.Errorf("Restore opened the draft %s, want %s", row.Id, second.Id)
		}
		notes.want(ctx, t, "after the drop and the restore", open6Path, version, text)

		// also: a third device opens the same draft, from the vault
		third := openUserSdkPhoneWithRoot(ctx, t, stack.space, strings.TrimPrefix(stack.team.Owner.Root, "Bearer "), sdk.SidecarComponentEvs)
		defer third.close(t)
		userFindAdmitPhone(ctx, t, stack.laptop, third.app)
		thirdRecord := userBot5ApprovalReplica(ctx, t, third.app, stack.laptop, stack.vaultId)
		notes.awaitReader(ctx, t, "tablet", third.app.Core())
		tablet := openOpen6Screen(t, "tablet", third, nil)
		if view := tablet.open(ctx, t, address, ""); view.Text != rooms || view.Revision.DraftId != second.Id || !view.Dirty {
			t.Fatalf("the tablet opened %+v, want the restored draft", view)
		}
		if view := tablet.save(ctx, t, ""); view.Revision.State != sidecar.HarnessFileSaved || view.Dirty {
			t.Fatalf("the tablet's save answered %+v", view)
		}
		version, text = version+1, rooms
		tablet.leave(ctx, t)
		if err := thirdRecord.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		notes.want(ctx, t, "after the tablet's save", open6Path, version, text)
		laptop.awaitWork(ctx, t, stack, 0)

		// 4: her phone's save finds the store away
		qualification.at(t, stack.world, open6BeforeOffline)
		screen = openOpen6Screen(t, "phone", stack.phone, nil)
		if view := screen.open(ctx, t, address, ""); view.Text != text || view.Dirty {
			t.Fatalf("the phone opened %+v, want the tablet's save", view)
		}
		screen.edit(ctx, t, strings.Replace(text, "Four desks", "Five", 1))
		version = notes.write(ctx, t, open6Path, strings.Replace(text, "on a Monday", "on a Tuesday", 1))
		if err := stack.world.Stop(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}
		offline := strings.Replace(text, "Four desks", "Five desks", 1)
		screen.edit(ctx, t, offline)
		view := screen.save(ctx, t, "")
		if view.Revision.State != sidecar.HarnessFileWaiting || !view.Dirty || view.Text != offline {
			t.Errorf("a save with no store answered %+v, want it waiting with its text", view)
		}
		if line := view.Revision.File().Line(); line != "Waits for the store · notes/123.md" {
			t.Errorf("the waiting save reads %q", line)
		}
		if err := stack.world.Start(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}
		text = strings.Replace(offline, "on a Monday", "on a Tuesday", 1)
		screen.awaitWithin(ctx, t, open6StoreWait, "the save made with the store back", func(view *open6View) bool { return !view.Dirty && view.Text == text })
		version++
		notes.want(ctx, t, "after the store came back", open6Path, version, text)
		phone.awaitWork(ctx, t, stack, 0)

		// 5: the app is killed while she types
		typed := []string{}
		for _, word := range []string{" Paint", " Paint the", " Paint the walls."} {
			typed = append(typed, strings.Replace(text, "north side.", "north side."+word, 1))
		}
		screen.edit(ctx, t, typed[0])
		screen.edit(ctx, t, typed[1])
		killed := open6Left(t, laptop.awaitWork(ctx, t, stack, 1))
		awaitPassiveVaultT3(t, ctx, "the draft of what she typed", func(ctx context.Context) (bool, error) {
			edited, _ := stack.heldDraft(ctx, t, killed.Id)
			return edited == typed[1], nil
		})
		screen.edit(ctx, t, typed[2])
		stack.reopenPhone(ctx, t, func() {})
		phone.app = stack.phone.app
		screen = openOpen6Screen(t, "phone", stack.phone, nil)
		view = screen.open(ctx, t, address, "")
		if view.Revision.DraftId != killed.Id || !view.Dirty || view.Text != typed[1] && view.Text != typed[2] {
			t.Fatalf("after the kill the phone opened %+v, want what she had typed", view)
		}
		notes.want(ctx, t, "after the kill", open6Path, version, text)
		text = view.Text
		if view := screen.save(ctx, t, ""); view.Revision.State != sidecar.HarnessFileSaved {
			t.Errorf("the recovered draft's save answered %+v", view)
		}
		version++
		notes.want(ctx, t, "at the end", open6Path, version, text)
		phone.awaitWork(ctx, t, stack, 0)
		laptop.awaitWork(ctx, t, stack, 0)
		screen.leave(ctx, t)

		checkUserParPrivacy(t, stack.privacy, []string{open6Path, "Four desks for the new studio.", "Three rooms on the north side.", "Five desks for the new studio.", "Paint the walls."})
		qualification.report(t)
	})
}

// The one open draft of the file in a review whose indicator reads "1 unmerged".
func open6Left(t testing.TB, review *sidecar.ThreadReview) *sidecar.ThreadReviewRow {
	t.Helper()
	row := open6Row(t, review, "waiting", open6Title)
	if review.Work != 1 || review.Questions != 0 || review.Problems != 0 || review.Amber || row == nil || row.State != "open" {
		t.Fatalf("the review counts %d of work, %d questions and %d problems, and shows the draft as %+v", review.Work, review.Questions, review.Problems, row)
	}
	return row
}

const (
	open11Agent = "dana-open-11"
	open11Draft = "fix the tests"
	open11Text  = "# Budget\nThree desks for the new studio.\n# Rooms\nTwo rooms on the north side.\n"

	// Where a chaos run of OPEN-11 loses EVS.
	open11BeforeOpen     = "before the first card"
	open11BeforeConflict = "before the conflict"
	open11BeforeList     = "before the long list"
)

// OPEN-11: Dana edits a file at the console with no editor of her own. Each key does its one thing while a run goes on
// beside her: none stops it, leaves with an edit lost, or needs a second press.
func TestE2eUserOpen11(t *testing.T) {
	qualification := userParQualificationFor(t, "OPEN-11", []string{"default"}, open11BeforeOpen, open11BeforeConflict, open11BeforeList)
	withUserParStack(t, "dana-open-11", func(t testing.TB, ctx context.Context, stack *userParStack) {
		notes := newOpen6Notes(ctx, t, stack)
		version := notes.write(ctx, t, open6Path, open11Text)
		address := notes.address(open6Path)
		events := newUserPar12Events()
		defer stack.harness.Subscribe(events.take)()
		console := stack.openConsole(ctx, t, open11Agent)
		agent := stack.consoleAgent(ctx, t, open11Agent)

		// a run is at work all the while
		const count = "Count the chairs in the plan."
		counting := userParText("There are forty chairs.")
		counting.Stall = computetest.NewScriptedStall(0)
		stack.model.onText(count, counting)
		mark := events.mark()
		console.enter(ctx, t, count)
		select {
		case <-counting.Stall.Reached():
		case <-ctx.Done():
			t.Fatalf("the run did not reach its model: %v", ctx.Err())
		}

		// 1: the prompt holds a draft, and /open above it shows the card
		qualification.at(t, stack.world, open11BeforeOpen)
		console.write(ctx, t, open11Draft)
		openAbove := func() {
			t.Helper()
			console.awaitPrompt(ctx, t, open11Draft)
			console.press(t, strings.Repeat(open6LeftKey, len(open11Draft))+"/open "+open6Path+open6Newline)
			console.await(ctx, t, "the command above the draft", func(screen *userPar12Screen) bool {
				return screen.holds("/open "+open6Path) && screen.holds(open11Draft)
			})
			console.press(t, userPar12Enter)
			console.awaitPainted(ctx, t, "the card", open6Holds("123.md", notes.url, "Three desks for the new studio.", "Two rooms on the north side.", open6Ask))
		}
		openAbove()
		console.press(t, userPar12Escape)
		openAbove()
		console.press(t, userPar12Enter)
		frame := console.awaitPainted(ctx, t, "the editor", open6Holds(address, open6Rows(1, "# Budget", "Three desks for the new studio.", "# Rooms", "Two rooms on the north side."), open6Hint))
		if strings.Contains(frame, open6Unsaved) {
			t.Errorf("the untouched file reads unsaved:\n%q", frame)
		}

		// 2: the keys that type, type, and Ctrl-C clears the prompt alone
		console.press(t, "Opening hours"+userPar12Enter+"\tNine to five"+userPar12Enter)
		typed := open6Holds(open6Unsaved, open6Rows(1, "Opening hours", "\tNine to five", "# Budget"), open6Hint)
		console.awaitPainted(ctx, t, "a line break and a tab typed", typed)
		console.press(t, open6Clear+"!")
		console.awaitPainted(ctx, t, "the key after Ctrl-C", open6Holds(open6Rows(1, "Opening hours", "\tNine to five", "!# Budget"), open6Hint))
		console.press(t, "\x7f")
		console.awaitPainted(ctx, t, "that key taken back", typed)
		text := "Opening hours\n\tNine to five\n" + open11Text
		notes.want(ctx, t, "after typing and Ctrl-C", open6Path, version, open11Text)

		// 3: Escape goes to the prompt, which Ctrl-C cleared, and the edit waits
		console.press(t, userPar12Escape)
		console.card(ctx, t, open6Path, "You have unsaved changes")
		console.press(t, userPar12Enter)
		console.awaitPainted(ctx, t, "the edit as it was left", typed)
		notes.want(ctx, t, "before Ctrl-S", open6Path, version, open11Text)
		console.press(t, open6Save)
		version++
		console.awaitSaid(ctx, t, "Saved notes/123.md · version "+strconv.FormatUint(version, 10)+" · +2")
		notes.want(ctx, t, "after Ctrl-S", open6Path, version, text)

		console.editor(ctx, t, open6Path, open6Rows(1, "Opening hours"))
		console.press(t, open6Find+"the")
		console.awaitPainted(ctx, t, "the matches counted", open6Holds("Find the  "+strconv.Itoa(strings.Count(text, "the"))+" matches"))
		console.press(t, userPar12Enter+open6Find)
		console.awaitPainted(ctx, t, "the end of Find", open6Holds(open6Hint))
		console.press(t, "~")
		console.awaitPainted(ctx, t, "the key typed at the match", open6Holds("~", open6Unsaved, open6Hint))
		console.press(t, open6Undo)
		console.awaitPainted(ctx, t, "the key undone", func(frame string) bool {
			return open6Holds(open6Hint)(frame) && !strings.Contains(frame, "~") && !strings.Contains(frame, open6Unsaved)
		})
		console.press(t, open6Redo)
		console.awaitPainted(ctx, t, "the key redone", open6Holds("~", open6Unsaved, open6Hint))
		console.press(t, open6Save)
		version++
		console.awaitSaid(ctx, t, "Saved notes/123.md · version "+strconv.FormatUint(version, 10)+" · +1 −1")
		held, signed := notes.head(ctx, t, open6Path)
		if signed.Version != version || strings.Count(held, "~") != 1 || strings.Replace(held, "~", "", 1) != text {
			t.Errorf("after undo, redo and a save the file is at version %d with %q", signed.Version, held)
		}
		text = held

		// no key above stopped the run
		if !agent.Running() {
			t.Error("the run ended while the file was edited")
		}
		counting.Stall.Release()
		if events.settled(ctx, t, mark, agent.Id().String()) {
			t.Error("the run beside the editor ended aborted")
		}
		console.await(ctx, t, "the run's answer", func(screen *userPar12Screen) bool { return screen.holds("There are forty chairs.") })

		// 4: the same line changes elsewhere before Ctrl-S
		qualification.at(t, stack.world, open11BeforeConflict)
		console.editor(ctx, t, open6Path, open6Rows(1, "Opening hours"))
		console.press(t, "Late ")
		console.awaitPainted(ctx, t, "the line typed on", open6Holds(open6Rows(1, "Late Opening hours"), open6Unsaved, open6Hint))
		mine, theirs := "Late "+text, strings.Replace(text, "Opening", "Closing", 1)
		version = notes.write(ctx, t, open6Path, theirs)
		console.press(t, open6Save)
		console.awaitPainted(ctx, t, "the conflict", open6Holds("Changed while you edited", "Late Opening hours", "Closing hours",
			"> Keep mine\r\n  Take theirs\r\n  Save mine as a copy\r\n  Resolve here", open6Conflict))
		console.press(t, userPar12Escape)
		console.card(ctx, t, open6Path, "You have unsaved changes")
		console.press(t, userPar12Enter)
		console.awaitPainted(ctx, t, "the edit after Escape", open6Holds(open6Rows(1, "Late Opening hours"), open6Unsaved, open6Hint))
		console.press(t, open6Save)
		console.awaitPainted(ctx, t, "the conflict again", open6Holds("> Keep mine", open6Conflict))
		for _, step := range []struct{ key, at string }{
			{key: userPar12Down, at: "> Take theirs"}, {key: userPar12Down, at: "> Save mine as a copy"},
			{key: open6Up, at: "> Take theirs"}, {key: userPar12Down, at: "> Save mine as a copy"},
		} {
			console.press(t, step.key)
			console.awaitPainted(ctx, t, step.at, open6Holds(step.at, open6Conflict))
		}
		notes.want(ctx, t, "before a choice", open6Path, version, theirs)
		console.press(t, userPar12Enter)
		console.awaitSaid(ctx, t, "Saved a copy, "+open6CopyPath)
		notes.want(ctx, t, "after the copy", open6Path, version, theirs)
		notes.want(ctx, t, "after the copy", open6CopyPath, 1, mine)

		// 5: forty files, then five hundred
		qualification.at(t, stack.world, open11BeforeList)
		notes.fill(ctx, t, 0, 38)
		console.awaitPrompt(ctx, t, "")
		console.press(t, "/open notes"+userPar12Enter)
		frame = console.awaitPainted(ctx, t, "five of forty files", open6Holds("\n1. ", "\n5. ", "35 more. Open number, m for more, Esc to the prompt"))
		if strings.Contains(frame, "\n6. ") {
			t.Errorf("more than five cards show:\n%q", frame)
		}
		console.press(t, userPar12Escape)
		notes.fill(ctx, t, 38, 498)
		console.awaitPrompt(ctx, t, "")
		console.press(t, "/open notes"+userPar12Enter)
		console.awaitPainted(ctx, t, "five of five hundred files", open6Holds("495 more. Open number, m for more, Esc to the prompt"))
		console.press(t, "m"+userPar12Enter)
		const keys = "Number · n next · p previous · /words filter · / clear · Esc prompt "
		pages := func(count int) func(string) bool {
			return func(frame string) bool { return strings.Count(frame, keys) == count }
		}
		frame = console.awaitPainted(ctx, t, "the whole list's first page", pages(1))
		if !open6Holds("500 matches", notes.url, "\n20. ")(frame) || strings.Contains(frame, "\n21. ") {
			t.Errorf("the list's first page reads:\n%q", frame)
		}
		console.press(t, "n"+userPar12Enter)
		if frame = console.awaitPainted(ctx, t, "the next page", pages(2)); !open6Holds("\n21. ", "\n40. ")(frame) || strings.Contains(frame, "\n41. ") {
			t.Errorf("the list's second page reads:\n%q", frame)
		}
		console.press(t, "/plan-12"+userPar12Enter)
		if frame = console.awaitPainted(ctx, t, "the filtered list", pages(3)); !strings.Contains(frame, "\n10 matches") {
			t.Errorf("the filter left:\n%q", frame)
		}
		console.press(t, "/plan-123"+userPar12Enter)
		if frame = console.awaitPainted(ctx, t, "the one file left", pages(4)); !strings.Contains(frame, "\n1 match\r\n") {
			t.Errorf("the narrower filter left:\n%q", frame)
		}
		console.press(t, "1"+userPar12Enter)
		console.awaitPainted(ctx, t, "the chosen file's card", open6Holds("Plan 123 of the studio.", open6Ask))
		console.press(t, userPar12Escape)

		// also: Ctrl-D leaves the console, and the next ur comes back to the draft
		console.editor(ctx, t, open6Path, open6Rows(1, "Closing hours"))
		console.press(t, "Early ")
		early := open6Holds(open6Rows(1, "Early Closing hours"), open6Unsaved, open6Hint)
		console.awaitPainted(ctx, t, "the last edit", early)
		console.leave(ctx, t)
		notes.want(ctx, t, "after Ctrl-D", open6Path, version, theirs)
		next := startUserPar12Console(t, stack.terminal.command(ctx, stack.terminal.executable), open11Agent)
		if screen := next.awaitPrompt(ctx, t, ""); !screen.holds(open11Agent) {
			t.Errorf("the next ur opened another session:\n%s", screen)
		}
		next.card(ctx, t, open6Path, "You have unsaved changes")
		next.press(t, userPar12Enter)
		next.awaitPainted(ctx, t, "the draft in the next ur", early)
		next.press(t, open6Save)
		version++
		next.awaitSaid(ctx, t, "Saved notes/123.md · version "+strconv.FormatUint(version, 10)+" · +1 −1")
		notes.want(ctx, t, "at the end", open6Path, version, "Early "+theirs)
		next.leave(ctx, t)
		if review := (&open6Files{device: "laptop", app: stack.desk}).awaitWork(ctx, t, stack, 0); review.Questions != 0 || review.Problems != 0 {
			t.Errorf("the case left %+v behind", review)
		}
		agent.Close()

		checkUserParPrivacy(t, stack.privacy, []string{"Three desks for the new studio.", "Nine to five", "Late Opening hours", "Early Closing hours", "Plan 123 of the studio."})
		qualification.report(t)
	})
}

const (
	open8Strong = "build-helper"
	open8Weak   = "plan-helper"
	open8Other  = "mail-helper"
	open8Model  = "open-plain"
	open8Text   = "# Budget\nThree desks for the new studio.\n# Rooms\nTwo rooms on the north side.\n"

	// Where a chaos run of OPEN-8 loses EVS.
	open8BeforeSave  = "before the first save"
	open8BeforeTwice = "before the two saves"
	open8BeforeToken = "before the save with a token"
)

// OPEN-8: Dana's save is hers in the record, and the agents that read the file are told of it once before their next
// request, the strong and the weak alike. The agent that never read it hears nothing, and none is woken.
func TestE2eUserOpen8(t *testing.T) {
	qualification := userParQualificationFor(t, "OPEN-8", []string{"default"}, open8BeforeSave, open8BeforeTwice, open8BeforeToken)
	models := []*sidecar.InferManifestModel{userParDeskModel(open8Model, sidecar.HarnessStrengthWeak)}
	withUserParStackModels(t, "dana-open-8", models, func(t testing.TB, ctx context.Context, stack *userParStack) {
		notes := newOpen6Notes(ctx, t, stack)
		version := notes.write(ctx, t, open6Path, open8Text)
		laptop := &open6Files{device: "laptop", app: stack.desk}
		strong := stack.agent(ctx, t, open8Strong, sidecar.HarnessToolEvsRead)
		other := stack.agent(ctx, t, open8Other, sidecar.HarnessToolEvsRead)
		weak, err := stack.harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: open8Weak, Model: userParDeskModelName(open8Model), Tools: []string{sidecar.HarnessToolEvsRead}})
		if err != nil {
			t.Fatal(err)
		}
		stack.readNotes(ctx, t, notes, strong, "Read the notes before the build.", "Three desks")
		stack.readNotes(ctx, t, notes, weak, "Read the notes before the plan.", "Three desks")
		if told := stack.nextTold(ctx, t, other, "Say when the mail is quiet."); len(told) != 0 {
			t.Errorf("the mail agent heard of a save before any: %q", told)
		}
		asked := func() []int {
			counts := []int{}
			for _, agent := range []sidecar.HarnessAgent{strong, weak, other} {
				counts = append(counts, len(stack.model.requestsOf(agent.Id().String())))
			}
			return counts
		}

		// 1: she saves from the strong agent's session
		qualification.at(t, stack.world, open8BeforeSave)
		opened := laptop.open(t, sidecar.FileOpenArgs{Path: notes.address(open6Path), AgentId: strong.Id().String()})
		if opened.State != sidecar.HarnessFileOpened || opened.Text != open8Text {
			t.Fatalf("the laptop opened %+v", opened)
		}
		quiet := asked()
		text := strings.Replace(open8Text, "Three desks for the new studio.\n", "Four desks for the new studio.\nTwo lamps.\nOne plant.\n", 1)
		const diff = "-Three desks for the new studio.\n+Four desks for the new studio.\n+Two lamps.\n+One plant.\n"
		saved := laptop.save(t, opened.SessionId, text, "")
		version++
		if saved.State != sidecar.HarnessFileSaved || saved.VersionNumber != version || !slices.Equal(saved.Told, []string{open8Strong, open8Weak}) {
			t.Fatalf("the save answered %+v, want version %d told to both readers", saved, version)
		}
		notes.want(ctx, t, "after the save", open6Path, version, text)
		stack.personChanges(ctx, t, open6Path, 1)[0].check(t, open8Text, text, false)
		if edit := stack.sessionEdits(ctx, t, strong.Run().Id(), 1)[0]; !strings.Contains(edit, "The person saved notes/123.md at ") ||
			!strings.Contains(edit, "(version "+strconv.FormatUint(version, 10)+", from "+strconv.FormatUint(version-1, 10)+"): +3 −1 lines") || !strings.Contains(edit, "+Two lamps.") {
			t.Errorf("the session holds the save as %s", edit)
		}
		if now := asked(); !slices.Equal(now, quiet) || strong.Running() || weak.Running() || other.Running() {
			t.Errorf("the save woke an agent: %v requests, then %v", quiet, now)
		}

		// 2: both readers are told before their next request, and the third agent is not
		for _, agent := range []sidecar.HarnessAgent{strong, weak} {
			if told := stack.nextTold(ctx, t, agent, "Go on with the plan."); len(told) != 1 || !open8Notice(open6Path, version, "+3 −1", diff).MatchString(told[0]) {
				t.Errorf("%s was told %q of version %d", agent.Name(), told, version)
			}
			// what it was told stands in its context, and is not said again
			if told := stack.nextTold(ctx, t, agent, "And then the next step."); len(told) != 1 {
				t.Errorf("%s was told of one save as %q", agent.Name(), told)
			}
		}
		if told := stack.nextTold(ctx, t, other, "Say when the mail is quiet again."); len(told) != 0 {
			t.Errorf("the mail agent was told of a file it never read: %q", told)
		}

		// 3: two saves before the strong agent's next request are one note, from the version it last read
		stack.readNotes(ctx, t, notes, strong, "Read the notes once more.", "Two lamps.")
		qualification.at(t, stack.world, open8BeforeTwice)
		between := strings.Replace(text, "Two lamps.", "Five lamps.", 1)
		if saved := laptop.save(t, opened.SessionId, between, ""); saved.State != sidecar.HarnessFileSaved || saved.VersionNumber != version+1 {
			t.Fatalf("the second save answered %+v", saved)
		}
		read := text
		text = strings.Replace(between, "One plant.", "Nine plants.", 1)
		if saved := laptop.save(t, opened.SessionId, text, ""); saved.State != sidecar.HarnessFileSaved || saved.VersionNumber != version+2 {
			t.Fatalf("the third save answered %+v", saved)
		}
		version += 2
		told := stack.nextTold(ctx, t, strong, "Is the plan still right?")
		if last := len(told) - 1; last != 1 || !open8Notice(open6Path, version, "+2 −2", "-Two lamps.\n-One plant.\n+Five lamps.\n+Nine plants.\n").MatchString(told[last]) {
			t.Errorf("after two saves %s was told %q, want one more note", open8Strong, told)
		}
		changes := stack.personChanges(ctx, t, open6Path, 3)
		changes[1].check(t, read, between, false)
		changes[2].check(t, between, text, false)

		// a token she writes is in the file as she wrote it, and nowhere else
		qualification.at(t, stack.world, open8BeforeToken)
		stack.readNotes(ctx, t, notes, strong, "Read the notes a last time.", "Nine plants.")
		token := "ghp_" + strings.Join([]string{"Rm2Xv7Kc9Lp4", "Hd6Bq1Tz8Wn3", "Jf5Gs0Ya7Ue2"}, "")
		stack.privacy.AddSecret("the token Dana wrote", []byte(token))
		laptop.save(t, opened.SessionId, text+"The studio's key is "+token+" for now.\n", "")
		version++
		notes.want(ctx, t, "after the save with a token", open6Path, version, text+"The studio's key is "+token+" for now.\n")
		change := stack.personChanges(ctx, t, open6Path, 4)[3]
		if held := string(change.blob.GetContent()); !change.blob.GetRedacted() || strings.Contains(held, token) || !strings.HasPrefix(held, text+"The studio's key is ") {
			t.Errorf("the record holds the token's save as %q", held)
		} else {
			change.check(t, text, held, true)
		}
		told = stack.nextTold(ctx, t, strong, "Say what changed last.")
		if last := strings.Join(told[min(2, len(told)):], ""); len(told) != 3 || strings.Contains(last, token) || !strings.Contains(last, "+The studio's key is ") || !strings.Contains(last, " for now.\n") {
			t.Errorf("%s was told of the token's save as %q", open8Strong, told)
		}
		for _, edit := range stack.sessionEdits(ctx, t, strong.Run().Id(), 7) {
			if strings.Contains(edit, token) {
				t.Errorf("the session holds the token: %s", edit)
			}
		}
		for _, call := range stack.model.answered() {
			for _, message := range call.Request.Messages {
				if message != nil && strings.Contains(message.Text(), token) {
					t.Error("a model was sent the token Dana wrote")
				}
			}
		}
		laptop.leave(t, opened.SessionId)
		laptop.awaitWork(ctx, t, stack, 0)
		stack.closeAgents()

		checkUserParPrivacy(t, stack.privacy, []string{"Three desks for the new studio.", "Four desks for the new studio.", "Two rooms on the north side."})
		qualification.report(t)
	})
}
