//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// THR-12: Drop shows what would be lost, archives it in the person's vault and only then removes what the thread names,
// from the laptop's app, its terminal or a phone, and Restore brings it back for 30 days.
package sidecare2e

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	// The names Sam gave his two devices.
	thr12Laptop = "sam-laptop"
	thr12Phone  = "sam-phone"
	// His ignored build cache of 2 GB, which no archive keeps. It takes no room on the test's disk.
	thr12CacheByteCount = int64(2) << 30
	// How far his laptop's next look at a folder is, at most, and how long work has to stand still to be filed.
	thr12Sweep  = 16 * time.Minute
	thr12Settle = time.Hour + time.Minute
	// What a sheet calls a file that the removal deletes and no archive keeps.
	thr12Ignored = "Ignored, will be deleted without an archive"
	// What a phone's sheet and row say of a drop the laptop has to carry out.
	thr12Waits = "Drop waits for " + thr12Laptop
)

// The folder Sam added on his laptop, and the repository in it.
type thr12Home struct {
	desk *dueDesk
	app  *thrWorkRepo
	// his worktrees, each on a branch of its own: the one with the build cache, one he goes on writing in, and one he
	// drops from his phone
	cache, draft, trip *thrWorkRepo
	// the commits of spike, whose first is on another branch too, and his stash
	first, spike, stash string
	// words of his own that no service may hold
	secret string
	// every ref of the repository before anything was dropped, and its stash as git lists it
	refs, stashes string
}

// Sam drops a worktree, a branch and a stash, one worktree from his phone and a call that waits for him, and restores
// what he misses ten days later.
func TestE2eUserThr12(t *testing.T) {
	closing := newCaseClose(t, "THR-12", nil)
	closing.leaveOut("the case reads each thread Sam dropped from the phone's copy of the signed record, and evs' own list of the erased bundles", sidecartest.CaseCheckRecord)
	withDueDesk(t, &dueOptions{StepWait: 90 * time.Second, Close: closing}, func(t testing.TB, ctx context.Context, desk *dueDesk) {
		var err error
		if desk.gate, err = desk.world.InstallApprovalGate(ctx, desk.laptop); err != nil {
			t.Fatal(err)
		}
		thr12NameDevices(ctx, t, desk)
		desk.clock.advanceTo(t, desk.start)
		home := openThr12Home(ctx, t, desk)
		home.dropWorktree(ctx, t)
		home.dropBranch(ctx, t)
		home.dropStash(ctx, t)
		home.changeAfterTheSheet(ctx, t)
		home.dropFromThePhone(ctx, t)
		if calls := len(desk.model.Calls()); calls != 0 {
			t.Errorf("an agent had a part in Sam's drops: %d calls to a model", calls)
		}
		desk.interruptStore(t)
		thr12DropCall(ctx, t, desk)
		home.restore(ctx, t)
		home.expire(ctx, t)
		closing.settings.Privacy.UnshownKindReasons["Sam's notes on the cache"] = "the words are in the dropped files, and a sheet names files and shows none"
		desk.closesThr(ctx, t, closing, map[string]string{"a repository's folder": home.app.dir, "a branch": "draft-notes"})
	})
}

// Sam names his devices, in the config that both of them follow.
func thr12NameDevices(ctx context.Context, t testing.TB, desk *dueDesk) {
	t.Helper()
	table := &protocol.ConfigNameTable{Names: []*protocol.ConfigName{
		{SidecarId: desk.laptop.Sidecar().Identity().SidecarId.Bytes(), Name: thr12Laptop},
		{SidecarId: desk.phone.Core().Identity().SidecarId.Bytes(), Name: thr12Phone},
	}}
	encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(table)
	if err != nil {
		t.Fatal(err)
	}
	// opening the desk saved a base too, and the network takes one a minute
	pin, err := saveWorldBase(ctx, desk.world.settings.RateLimitWaitTimeout, func(ctx context.Context) (*bridge.AuthPin, error) {
		return desk.laptop.Follower().Client().ConfirmedWriter().SaveHead(ctx, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
			return head.WithFile(sidecar.ConfigHeadNamesPath, encoded)
		})
	})
	if err != nil {
		t.Fatalf("name Sam's devices: %v", err)
	}
	for _, follower := range []*sidecar.SidecarConfigFollower{desk.laptop.Follower(), desk.phone.Core().ConfigFollower()} {
		if _, err := follower.Client().WaitFor(ctx, pin.GetVersion()); err != nil {
			t.Fatalf("follow the devices' names: %v", err)
		}
	}
}

// Makes the repository, adds its folder at the terminal and waits until the laptop has filed what is open in it.
func openThr12Home(ctx context.Context, t testing.TB, desk *dueDesk) *thr12Home {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	app := newThrWorkRepo(t, filepath.Join(root, "app"), map[string]string{".gitignore": "build/\n", "lookup.md": "Look the key up on every call.\n"})
	home := &thr12Home{desk: desk, app: app, secret: desk.privacy.word("Sam's notes on the cache")}

	app.write(t, map[string]string{"lookup.md": "Keep a second table, says " + home.secret + ".\n"})
	app.git(t, "stash", "push", "--quiet", "--message", "a second table")
	home.stash = app.git(t, "rev-parse", "refs/stash")
	app.git(t, "switch", "--quiet", "--create", "spike")
	app.write(t, map[string]string{"evict.md": "Evict by age.\n"})
	home.first = app.commit(t, "Evict by age")
	app.git(t, "branch", "later")
	app.write(t, map[string]string{"evict.md": "Evict by age, then by size.\n"})
	home.spike = app.commit(t, "Evict by size too")
	app.git(t, "switch", "--quiet", "main")

	worktree := func(name string, files map[string]string) *thrWorkRepo {
		dir := filepath.Join(root, name)
		app.git(t, "worktree", "add", "--quiet", "-b", name, dir)
		linked := &thrWorkRepo{dir: dir}
		linked.write(t, files)
		return linked
	}
	home.cache = worktree("keep-keys", map[string]string{"plan.md": "Keep each key.\n"})
	home.cache.commit(t, "Plan the cache")
	home.cache.write(t, map[string]string{"lookup.md": "Look the key up once, says " + home.secret + ".\n", "todo.md": "Ask about the limit, says " + home.secret + ".\n",
		"build/cache.bin": ""})
	if err := os.Truncate(filepath.Join(home.cache.dir, "build", "cache.bin"), thr12CacheByteCount); err != nil {
		t.Fatal(err)
	}
	home.draft = worktree("draft-notes", map[string]string{"lookup.md": "A first draft.\n"})
	home.trip = worktree("trip-notes", map[string]string{"trip.md": "Written on the train, says " + home.secret + ".\n"})
	home.refs, home.stashes = home.references(t), app.git(t, "stash", "list")

	if shown := desk.urYes(ctx, t, "threads", "add", root); !strings.Contains(shown, "Watch this folder for open work?") {
		t.Fatalf("ur threads add asked\n%s", shown)
	}
	if listed := desk.ur(ctx, t, "threads", "folders"); strings.TrimSpace(listed) != root {
		t.Fatalf("ur threads folders lists %q", listed)
	}
	// work is filed once it has stood still for an hour, so nothing Sam is in the middle of
	desk.clock.advanceTo(t, desk.clock.Now().Add(thr12Settle))
	thrWorkAwaitReview(ctx, t, "the folder's open threads", desk.app, nil, func(review *sidecar.ThreadReview) bool {
		found := map[string]int{}
		for _, row := range thrWorkRows(review, false) {
			found[row.What]++
		}
		return found["worktree"] == 3 && found["stash"] == 1 && 2 <= found["unmerged"]
	})
	return home
}

// Every ref of the repository with the object it names, one on a line.
func (self *thr12Home) references(t testing.TB) string {
	t.Helper()
	return self.app.git(t, "for-each-ref", "--format=%(refname) %(objectname)")
}

// The refs before anything was dropped, without those named.
func (self *thr12Home) without(names ...string) string {
	kept := []string{}
	for line := range strings.SplitSeq(self.refs, "\n") {
		name, _, _ := strings.Cut(line, " ")
		if !slices.Contains(names, name) {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}

// The thread of one of Sam's worktrees.
func (self *thr12Home) worktree(t testing.TB, review *sidecar.ThreadReview, worktree *thrWorkRepo) *sidecar.ThreadReviewRow {
	t.Helper()
	return thrWorkRow(t, review, worktree.dir, func(row *sidecar.ThreadReviewRow) bool { return row.What == "worktree" && row.Worktree == worktree.dir })
}

// Whether a worktree's folder is there.
func thr12Stands(t testing.TB, worktree *thrWorkRepo) bool {
	t.Helper()
	_, err := os.Lstat(worktree.dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

// Sam confirms a sheet in the laptop's app, as it is now.
func (self *thr12Home) confirm(t testing.TB, id, verb string) *sidecar.ThreadPreview {
	t.Helper()
	threads := self.desk.app.Threads()
	choice, sheet, err := thrWorkSheet(self.desk.app, id, verb)
	if err != nil || sheet.Digest == "" {
		t.Fatalf("the sheet to %s %s: %+v, %v", verb, id, sheet, err)
	}
	act := threads.Drop
	if verb == sidecar.ThreadRestore {
		act = threads.Restore
	}
	if err := act(choice, sheet.Digest); err != nil {
		t.Fatalf("%s %s: %v", verb, id, err)
	}
	return sheet
}

// Step 1: the sheet lists every file at stake with its size, the build cache as one no archive keeps. With the vault out
// of reach there is no archive, so nothing goes. Then the archive is written and only the worktree is removed.
func (self *thr12Home) dropWorktree(ctx context.Context, t testing.TB) {
	t.Helper()
	desk := self.desk
	row := self.worktree(t, thrWorkReview(t, desk.app), self.cache)
	choice, sheet, err := thrWorkSheet(desk.app, row.Id, sidecar.ThreadDrop)
	if err != nil || sheet.Loss == nil {
		t.Fatalf("the worktree's sheet: %+v, %v", sheet, err)
	}
	files := map[string]sidecar.ThreadDropFile{}
	for _, file := range sheet.Loss.Files {
		files[file.Name] = file
	}
	want := map[string]sidecar.ThreadDropFile{}
	// each state has its name beside its words, which an app writes in its own language
	changes := map[string]string{"Unstaged": "unstaged", "Untracked": "untracked", thr12Ignored: "ignored"}
	for name, state := range map[string]string{"lookup.md": "Unstaged", "todo.md": "Untracked", "build/cache.bin": thr12Ignored} {
		info, err := os.Stat(filepath.Join(self.cache.dir, filepath.FromSlash(name)))
		if err != nil {
			t.Fatal(err)
		}
		want[name] = sidecar.ThreadDropFile{Name: name, Size: info.Size(), State: state, Change: changes[state]}
	}
	if !maps.Equal(files, want) || want["build/cache.bin"].Size != thr12CacheByteCount {
		t.Errorf("the sheet lists the files %+v, not %+v", files, want)
	}
	if !slices.Equal(sheet.Loss.Stashes, []string{self.stash}) || 1024*1024 < sheet.Loss.ArchiveBytes {
		t.Errorf("the archive holds the stashes %v and %d bytes", sheet.Loss.Stashes, sheet.Loss.ArchiveBytes)
	}

	if err := desk.world.Stop(WorldBlockEvs); err != nil {
		t.Fatal(err)
	}
	if err := desk.app.Threads().Drop(choice, sheet.Digest); err == nil {
		t.Error("the laptop dropped the worktree with no vault to keep its archive")
	}
	if !thr12Stands(t, self.cache) || self.references(t) != self.refs {
		t.Fatal("work was removed before its archive was in the vault")
	}
	if err := desk.world.Start(WorldBlockEvs); err != nil {
		t.Fatal(err)
	}
	desk.clock.advanceTo(t, desk.clock.Now().Add(thr12Sweep))
	awaitPassiveVaultT3(t, ctx, "the worktree's sheet once the vault is back", func(context.Context) (bool, error) {
		_, sheet, err := thrWorkSheet(desk.app, row.Id, sidecar.ThreadDrop)
		return err == nil && sheet.Digest != "", nil
	})
	self.confirm(t, row.Id, sidecar.ThreadDrop)
	if thr12Stands(t, self.cache) {
		t.Fatal("the worktree stands after its drop")
	}
	if refs := self.references(t); refs != self.refs || self.app.git(t, "stash", "list") != self.stashes {
		t.Errorf("dropping the worktree changed the refs to\n%s\nfrom\n%s", refs, self.refs)
	}
	if listed := self.app.git(t, "worktree", "list", "--porcelain"); strings.Contains(listed, self.cache.dir) ||
		!strings.Contains(listed, self.draft.dir) || !strings.Contains(listed, self.trip.dir) {
		t.Errorf("git lists the worktrees\n%s", listed)
	}
	self.wantDropped(t, row.Id)
}

// Fails unless the review holds a thread under Dropped, to be restored within 30 days.
func (self *thr12Home) wantDropped(t testing.TB, id string) {
	t.Helper()
	row := thrWorkRow(t, thrWorkReview(t, self.desk.app), id, func(row *sidecar.ThreadReviewRow) bool { return row.Id == id })
	if row.State != "dropped" || row.RestoreUntilMillis-row.ClosedMillis != (30*24*time.Hour).Milliseconds() {
		t.Errorf("after its drop the thread reads %+v", row)
	}
}

// Step 2, at the terminal: spike goes, with the one commit found nowhere else named first, and the branch that holds
// spike's other commit stays.
func (self *thr12Home) dropBranch(ctx context.Context, t testing.TB) {
	t.Helper()
	row := thrWorkRow(t, thrWorkReview(t, self.desk.app), "spike", func(row *sidecar.ThreadReviewRow) bool { return row.What == "unmerged" && row.Branch == "spike" })
	shown := self.desk.urYes(ctx, t, "threads", "drop", row.Id)
	for _, line := range []string{"Branch spike", "Unique commit " + self.spike, "Confirm drop?"} {
		if !strings.Contains(shown, line) {
			t.Errorf("ur threads drop does not show %q:\n%s", line, shown)
		}
	}
	if strings.Contains(shown, "Unique commit "+self.first) {
		t.Errorf("ur threads drop calls a commit of the branch later lost:\n%s", shown)
	}
	if refs, want := self.references(t), self.without("refs/heads/spike"); refs != want {
		t.Errorf("dropping spike left the refs\n%s\nnot\n%s", refs, want)
	}
	self.wantDropped(t, row.Id)
}

// The stash has a thread of its own. Its drop takes the stash and nothing beside it.
func (self *thr12Home) dropStash(ctx context.Context, t testing.TB) {
	t.Helper()
	row := thrWorkRow(t, thrWorkReview(t, self.desk.app), "the stash", func(row *sidecar.ThreadReviewRow) bool { return row.What == "stash" })
	sheet := self.confirm(t, row.Id, sidecar.ThreadDrop)
	if sheet.Loss == nil || !slices.Equal(sheet.Loss.Stashes, []string{self.stash}) {
		t.Errorf("the stash's sheet lists %+v", sheet.Loss)
	}
	if refs, want := self.references(t), self.without("refs/heads/spike", "refs/stash"); refs != want {
		t.Errorf("dropping the stash left the refs\n%s\nnot\n%s", refs, want)
	}
	self.wantDropped(t, row.Id)
}

// Step 3: a file changes after the sheet listed it. The removal stops, and the next sheet shows the file as it is.
func (self *thr12Home) changeAfterTheSheet(ctx context.Context, t testing.TB) {
	t.Helper()
	desk := self.desk
	row := self.worktree(t, thrWorkReview(t, desk.app), self.draft)
	choice, sheet, err := thrWorkSheet(desk.app, row.Id, sidecar.ThreadDrop)
	if err != nil || sheet.Loss == nil {
		t.Fatalf("the draft's sheet: %+v, %v", sheet, err)
	}
	const longer = "A first draft.\nAnd a second thought.\n"
	self.draft.write(t, map[string]string{"lookup.md": longer})
	if err := desk.app.Threads().Drop(choice, sheet.Digest); err == nil {
		t.Error("the laptop removed a file that changed after Sam read of it")
	}
	if text, err := os.ReadFile(filepath.Join(self.draft.dir, "lookup.md")); err != nil || string(text) != longer {
		t.Fatalf("the draft reads %q after the stopped drop: %v", text, err)
	}
	_, again, err := thrWorkSheet(desk.app, row.Id, sidecar.ThreadDrop)
	if err != nil || again.Loss == nil {
		t.Fatalf("the draft's second sheet: %+v, %v", again, err)
	}
	want := []sidecar.ThreadDropFile{{Name: "lookup.md", Size: int64(len(longer)), State: "Unstaged", Change: "unstaged"}}
	if again.Digest == sheet.Digest || !slices.Equal(again.Loss.Files, want) {
		t.Errorf("the second sheet lists %+v, not %+v", again.Loss.Files, want)
	}
}

// Also: Sam drops the third worktree from his phone while his laptop sleeps. The laptop's clock stands still and nothing
// asks it anything, so it does nothing. When it wakes, at its next look at the folder, it archives and removes.
func (self *thr12Home) dropFromThePhone(ctx context.Context, t testing.TB) {
	t.Helper()
	desk := self.desk
	id := self.worktree(t, thrWorkReview(t, desk.app), self.trip).Id
	at := func(review *sidecar.ThreadReview) *sidecar.ThreadReviewRow { return thrWorkRows(review, true)[id] }
	thrWorkAwaitReview(ctx, t, "the worktree's thread on the phone", desk.phone, desk.laptopRecord, func(review *sidecar.ThreadReview) bool { return at(review) != nil })
	var choice string
	var sheet *sidecar.ThreadPreview
	awaitPassiveVaultT3(t, ctx, "a sheet on the phone that names the laptop", func(context.Context) (bool, error) {
		var err error
		choice, sheet, err = thrWorkSheet(desk.phone, id, sidecar.ThreadDrop)
		return err == nil && slices.Contains(sheet.Lines, thr12Waits), err
	})
	if sheet.Loss == nil || sheet.Loss.Worktree != self.trip.dir {
		t.Errorf("the phone's sheet names %+v", sheet.Loss)
	}
	if err := desk.phone.Threads().Drop(choice, sheet.Digest); err != nil {
		t.Fatalf("drop the worktree from the phone: %v", err)
	}
	review := thrWorkAwaitReview(ctx, t, "the phone's waiting drop", desk.phone, desk.phoneRecord, func(review *sidecar.ThreadReview) bool {
		row := at(review)
		return row != nil && row.Next == thr12Waits
	})
	if row := at(review); row.State != "open" || !thr12Stands(t, self.trip) {
		t.Errorf("while the laptop sleeps the phone's row reads %+v, and its worktree stands %t", row, thr12Stands(t, self.trip))
	}

	desk.clock.advanceTo(t, desk.clock.Now().Add(thr12Sweep))
	awaitPassiveVaultT3(t, ctx, "the laptop to carry out the phone's drop", func(context.Context) (bool, error) { return !thr12Stands(t, self.trip), nil })
	thrWorkAwaitReview(ctx, t, "the carried out drop on the phone", desk.phone, desk.laptopRecord, func(review *sidecar.ThreadReview) bool {
		row := at(review)
		return row != nil && row.State == "dropped" && row.Next == ""
	})
	self.wantDropped(t, id)
	if refs, want := self.references(t), self.without("refs/heads/spike", "refs/stash"); refs != want || !thr12Stands(t, self.draft) {
		t.Errorf("the phone's drop left the refs\n%s\nnot\n%s", refs, want)
	}
}

// Also: a call of an agent's waits for Sam's yes. He drops its thread, so the call is withdrawn, his phone no longer asks
// and the shared file stays as it was.
func thr12DropCall(ctx context.Context, t testing.TB, desk *dueDesk) {
	t.Helper()
	// what every agent of the shared repo reads, so an agent's change to it needs his yes
	const path, before = "AGENTS.md", "Ship on Monday.\n"
	repoId, err := desk.network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	if err != nil {
		t.Fatal(err)
	}
	awaitWorldRepoKeys(t, ctx, desk.world, desk.network, repoId)
	shared := desk.laptop.Sidecar().EvsClient().Repo(repoId)
	seed := userProgramWrite(ctx, t, shared, path, []byte(before))

	run := openThrWorkAgent(t, desk, "planner", dueWorker, []string{"read", sidecar.HarnessToolEvsWrite})
	move := run.role.turn(t, "", dueCall(t, "move", sidecar.HarnessToolEvsWrite, map[string]any{
		"repo": repoId.String(), "path": path, "content": "Ship on Friday.\n", "base_version": seed.PathVersion}))
	if err := desk.view.Prompt(run.id, "Move the launch to Friday."); err != nil {
		t.Fatal(err)
	}
	run.role.request(ctx, t, move)
	reply := run.role.turn(t, "The new date waits for your yes.")
	move.stall.Release()
	if answer := dueAnswer(t, run.role.request(ctx, t, reply), "move"); !strings.Contains(answer, "This hasn't happened yet.") {
		t.Fatalf("the change to %s, which needs Sam's yes, was answered %s", path, answer)
	}
	reply.stall.Release()
	parked := desk.events.await(ctx, t, "the call that waits for Sam", func(event *sidecar.HarnessEvent) bool {
		return event.Type == sidecar.HarnessEventCallParked && event.Agent == run.id
	}).ParkedCall()
	desk.idle(ctx, t, run.agent)
	if err := flushCaseRecord(ctx, desk.laptopRecord); err != nil {
		t.Fatal(err)
	}
	approvals := desk.phone.GetApprovals()
	awaitUserRecordApprovalItem(ctx, t, approvals, parked.ApprovalId)

	home := &thr12Home{desk: desk}
	row := thrWorkRow(t, thrWorkReview(t, desk.app), "the waiting call", func(row *sidecar.ThreadReviewRow) bool {
		return row.What == "parked call" && row.Message == parked.Id.String()
	})
	if sheet := home.confirm(t, row.Id, sidecar.ThreadDrop); !slices.Contains(sheet.Lines, "Withdraw this action and cancel its request. It can't be restored.") {
		t.Errorf("the sheet of the waiting call says %q", sheet.Lines)
	}
	settled := desk.events.await(ctx, t, "the withdrawn call", func(event *sidecar.HarnessEvent) bool {
		return event.Type == sidecar.HarnessEventCallResumed && event.Agent == run.id
	}).ParkedCall()
	if settled.Id != parked.Id || settled.Outcome != sidecar.HarnessParkedWithdrawn {
		t.Errorf("the dropped call ended as %+v", settled)
	}
	awaitPassiveVaultT3(t, ctx, "the canceled request to leave the phone", func(ctx context.Context) (bool, error) {
		if err := flushCaseRecord(ctx, desk.laptopRecord); err != nil {
			return false, err
		}
		items := approvals.GetPending()
		if items == nil {
			return false, nil
		}
		for i := range items.Len() {
			if item := items.Get(i); item.ApprovalId != nil && item.ApprovalId.String() == parked.ApprovalId.String() {
				return false, nil
			}
		}
		return true, nil
	})
	if text, file, err := userProgramRead(ctx, shared, path); err != nil || string(text) != before || file.Version != seed.PathVersion {
		t.Errorf("after its drop the call left %s as %q: %v", path, text, err)
	}
}

// Step 4: ten days later the worktree, the branch and the stash come back as they were, all but the ignored cache, and
// their threads are open again.
func (self *thr12Home) restore(ctx context.Context, t testing.TB) {
	t.Helper()
	desk := self.desk
	desk.clock.advanceTo(t, desk.clock.Now().Add(10*24*time.Hour))
	review := thrWorkReview(t, desk.app)
	dropped := func(what string, found func(row *sidecar.ThreadReviewRow) bool) string {
		return thrWorkRow(t, review, what, func(row *sidecar.ThreadReviewRow) bool {
			return row.State == "dropped" && row.What == what && found(row)
		}).Id
	}
	worktree := dropped("worktree", func(row *sidecar.ThreadReviewRow) bool { return row.Worktree == self.cache.dir })
	stash := dropped("stash", func(*sidecar.ThreadReviewRow) bool { return true })
	branch := dropped("unmerged", func(row *sidecar.ThreadReviewRow) bool { return row.Branch == "spike" })

	self.confirm(t, worktree, sidecar.ThreadRestore)
	self.confirm(t, stash, sidecar.ThreadRestore)
	if shown := desk.urYes(ctx, t, "threads", "restore", branch); !strings.Contains(shown, "Confirm restore?") {
		t.Errorf("ur threads restore asked\n%s", shown)
	}
	if refs := self.references(t); refs != self.refs || self.app.git(t, "stash", "list") != self.stashes {
		t.Errorf("ten days later the refs come back as\n%s\nnot\n%s", refs, self.refs)
	}
	if text := self.app.git(t, "show", "refs/stash:lookup.md"); !strings.Contains(text, self.secret) {
		t.Errorf("the restored stash holds %q", text)
	}
	if status := strings.Split(self.cache.git(t, "status", "--porcelain"), "\n"); len(status) != 2 || !strings.HasSuffix(status[0], "M lookup.md") || status[1] != "?? todo.md" {
		t.Errorf("the restored worktree's status is %q", status)
	}
	for name, start := range map[string]string{"lookup.md": "Look the key up once", "todo.md": "Ask about the limit", "plan.md": "Keep each key."} {
		if text, err := os.ReadFile(filepath.Join(self.cache.dir, name)); err != nil || !strings.HasPrefix(string(text), start) {
			t.Errorf("the restored %s reads %q, %v", name, text, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(self.cache.dir, "build")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the ignored cache came back: %v", err)
	}
	rows := thrWorkRows(thrWorkReview(t, desk.app), false)
	for _, id := range []string{worktree, stash, branch} {
		if row := rows[id]; row == nil || row.State != "open" || row.ClosedMillis != 0 {
			t.Errorf("after its restore the thread %s reads %+v of\n%s", id, row, thrLeftText(thrWorkReview(t, desk.app)))
		}
	}
}

// Once 30 days are over the bundles are erased from the vault and the worktree Sam did not restore is gone for good. The
// record, as his phone reads it, still says which commit and paths it held.
func (self *thr12Home) expire(ctx context.Context, t testing.TB) {
	t.Helper()
	desk := self.desk
	id := self.worktree(t, thrWorkReview(t, desk.app), self.trip).Id
	client, err := desk.laptop.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	erased := func(ctx context.Context) (int, error) {
		erasures, err := client.Repo(desk.vaultId).ReadErasures(ctx, 0)
		count := 0
		for _, erasure := range erasures {
			if erasure.Complete && strings.HasPrefix(string(erasure.Note), "harness/threads/archive/") {
				count++
			}
		}
		return count, err
	}
	if count, err := erased(ctx); err != nil || count != 0 {
		t.Fatalf("%d bundles were erased within the 30 days: %v", count, err)
	}
	desk.clock.advanceTo(t, desk.clock.Now().Add(21*24*time.Hour))
	// the four Sam made: the restored worktree's, branch's and stash's, and the one from his phone
	awaitPassiveVaultT3(t, ctx, "the old bundles to be erased", func(ctx context.Context) (bool, error) {
		count, err := erased(ctx)
		return count == 4, err
	})
	if _, sheet, err := thrWorkSheet(desk.app, id, sidecar.ThreadRestore); err == nil {
		t.Errorf("a worktree dropped 31 days ago can still be restored: %+v", sheet)
	}
	if err := flushCaseRecord(ctx, desk.laptopRecord); err != nil {
		t.Fatal(err)
	}
	store, err := sidecar.NewThreadStore(desk.phoneRecord, sidecar.DefaultThreadSettings(), desk.clock)
	if err != nil {
		t.Fatal(err)
	}
	versions, err := store.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	at := slices.IndexFunc(versions, func(version *sidecar.ThreadVersion) bool { return version.Thread.Where.Worktree == self.trip.dir })
	if at < 0 {
		t.Fatal("the record no longer names the worktree Sam dropped")
	}
	thread := versions[at].Thread
	if thread.State != sidecar.ThreadStateDropped || thread.Where.Repository != self.app.dir || thread.Where.Branch != "trip-notes" ||
		thread.Where.Oid == nil || thread.Where.Oid.String() != self.app.git(t, "rev-parse", "trip-notes") {
		t.Errorf("the record keeps of the dropped worktree %+v", thread)
	}
}
