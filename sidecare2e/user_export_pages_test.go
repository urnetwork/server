//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// The two pages by which an export comes back, as a person who has it and its 12 words goes through them in an app: "Restore
// from an export" on a new device with no storage, and "Bring files back" on one that has some.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// How long one step of a page may take: our servers may still list a device that just went off, and the page then has its
// person try again.
const exportPageStep = 4 * time.Minute

// The window that the 12 words open.
const exportPageWindow = 72 * time.Hour

// Whether admitsAt is the end of a window that opened since filed, by clock.
func requireExportWindow(t testing.TB, clock *caseWorldClock, filed time.Time, admitsAt time.Time) {
	t.Helper()
	if admitsAt.Before(filed.Add(exportPageWindow-time.Minute)) || admitsAt.After(clock.Now().Add(exportPageWindow+time.Minute)) {
		t.Fatalf("the words started no window of %s: it ends at %v, filed %v", exportPageWindow, admitsAt, filed)
	}
}

// The page shows nothing of the words that were typed in it.
func requireExportWordsUnseen(t testing.TB, shown any, words []byte) {
	t.Helper()
	wire, err := json.Marshal(shown)
	if err != nil || bytes.Contains(wire, words) {
		t.Fatalf("the page did not keep the words to itself (%v)", err)
	}
}

// "Restore from an export" on device, a new one of its person's.
type exportRestorePage struct {
	world   *userVariantWorld
	clock   *caseWorldClock
	account *sdk.Api
	device  *userSdkPhone
	// nil while the app is closed
	page  *sdk.SidecarStorageRestoreViewController
	shown *sdk.SidecarStorageRestoreSnapshot
}

// Opens the page. clock is the one the app's own stores' logs run on. The caller closes it.
func openExportRestorePage(world *userVariantWorld, clock *caseWorldClock, account *sdk.Api, device *userSdkPhone) *exportRestorePage {
	restore := &exportRestorePage{world: world, clock: clock, account: account, device: device}
	restore.open()
	return restore
}

func (self *exportRestorePage) open() {
	self.page = self.device.app.OpenStorageRestoreViewController(self.account)
	self.page.Start()
}

// Closes the page, with what it last showed where the test failed.
func (self *exportRestorePage) close(t testing.TB) {
	t.Helper()
	if self.page == nil {
		return
	}
	self.page.Close()
	self.page = nil
	if shown := self.shown; t.Failed() && shown != nil {
		t.Logf("the restore shows %+v, read as %+v, the export %+v, the question %+v", shown, shown.Read, shown.Export, shown.OtherHolder)
	}
}

// Runs step every second while nothing else of the page does, until it answers true.
func (self *exportRestorePage) await(ctx context.Context, t testing.TB, what string, step func() bool) {
	t.Helper()
	awaitPassiveVaultEveryT3(t, ctx, exportPageStep, time.Second, what, func(context.Context) (bool, error) {
		self.shown = self.page.GetSnapshot()
		if self.shown.ActId == sdk.SidecarStorageRestoreActNone && step() {
			return true, nil
		}
		self.page.Refresh()
		return false, nil
	})
}

// Closes the app and opens it again, and the page in it.
func (self *exportRestorePage) reopen(ctx context.Context, t testing.TB) {
	t.Helper()
	self.close(t)
	if err := self.device.app.CloseAndWait(ctx); err != nil {
		t.Fatalf("close the new device's app: %v", err)
	}
	reopensHome13(ctx, t, self.world, self.device)
	self.open()
}

// Has the page read the export in dir, which it can restore.
func (self *exportRestorePage) pick(ctx context.Context, t testing.TB, dir string) {
	t.Helper()
	self.await(ctx, t, "the new device to offer a restore", func() bool { return self.shown.StateId == sdk.SidecarStorageRestoreReady })
	self.page.Check(dir)
	self.await(ctx, t, "the export to be read", func() bool { return self.shown.Export != nil })
	if !self.shown.Export.HasCode || !self.shown.Export.HasRoom {
		t.Fatalf("the export can't be restored: %+v", self.shown.Export)
	}
}

// Types the words until the restore begins, and answers when it lets the device in, 72 h later.
func (self *exportRestorePage) begin(ctx context.Context, t testing.TB, words []byte) time.Time {
	t.Helper()
	filed := self.clock.Now()
	// connect may still list a device that just went off, and then the page says so: the person tries again
	self.await(ctx, t, "the restore to begin", func() bool {
		if self.shown.StateId == sdk.SidecarStorageRestoreWaiting {
			return true
		}
		if self.shown.StateId == sdk.SidecarStorageRestoreReady && !self.page.Restore(string(words)) ||
			self.shown.StateId == sdk.SidecarStorageRestoreUnfiled && !self.page.GoOn(string(words)) {
			t.Fatal("the page takes the words for none")
		}
		return false
	})
	requireExportWordsUnseen(t, self.shown, words)
	admitsAt := time.UnixMilli(self.shown.AdmitsAtMillis)
	requireExportWindow(t, self.clock, filed, admitsAt)
	return admitsAt
}

// Lets the window pass. The restored store's timers run on real time, so what its end leaves due runs as the app next opens.
func (self *exportRestorePage) letIn(ctx context.Context, t testing.TB, admitsAt time.Time) {
	t.Helper()
	self.clock.advanceTo(admitsAt.Add(time.Minute))
	self.reopen(ctx, t)
	self.await(ctx, t, "the new device to be let in", func() bool { return self.shown.StateId == sdk.SidecarStorageRestoreAdmitted })
}

// Types the words again until the restore is over, which takes every other device out and leaves held in use here.
func (self *exportRestorePage) end(ctx context.Context, t testing.TB, words []byte, held sidecar.StorageStoreRef) {
	t.Helper()
	self.await(ctx, t, "the restore to end", func() bool {
		switch {
		case self.shown.OtherHolder != nil:
			t.Fatalf("the restore asks about %+v, and no other device has the storage", self.shown.OtherHolder)
		case self.shown.StateId == sdk.SidecarStorageRestoreNone:
			return self.shown.ErrorId == sdk.SidecarStorageRestoreErrorNone && self.inUse(held)
		case self.shown.StateId == sdk.SidecarStorageRestoreAdmitted && !self.page.GoOn(string(words)):
			t.Fatal("the page takes the words for none")
		}
		return false
	})
	requireExportWordsUnseen(t, self.shown, words)
}

// Fails the test where the device can already use held, the storage that was exported. The export comes into the device's own
// empty storage (DESIGN 11.13.1, owner decisions 1158 and 1162). So before the words are typed the device has nothing of held,
// and from then on held is the storage it has in use, locked: held's own log lets the device in when the window ends.
func (self *exportRestorePage) requireShut(ctx context.Context, t testing.TB, when string, held sidecar.StorageStoreRef) {
	t.Helper()
	core := self.device.app.Core()
	phase, status, err := core.StorageRestoreAloneStatus(ctx)
	inUse, admitted := self.inUse(held), core.Admitted()
	switch {
	case err != nil || admitted:
	case phase == sidecar.StorageRestoreAloneReady && !inUse:
		return
	case phase == sidecar.StorageRestoreAloneLocked && inUse && status.Locked && !status.Admitted && status.AdmitsAt != nil:
		return
	}
	t.Fatalf("%s the lost storage is not shut: the restore is %q, %+v (%v), it is in use: %t, the device is let in: %t", when, phase, status, err, inUse, admitted)
}

// What the end of the restore on device filed in the storage's log, by signer, the device's name in the close: a DelegationRevoke of
// each forwarding Delegation of lostIds that still stood, and then a SidecarRevoke of each of lostIds, since the storage stays
// locked until nothing stands that the export brought (DESIGN 11.13.1). An app's device delegates forwarding in its own time (DESIGN
// 18.6), so the log itself says whether the export had such a Delegation.
func exportRestoreRemovals(t testing.TB, device *userSdkPhone, signer string, lostIds ...sidecar.Id) []string {
	t.Helper()
	core := device.app.Core()
	state := core.ConfigFollower().Client().VerifiedState()
	letInAt := state.SidecarRow(core.Identity().SidecarId).GetAdmittedAt()
	statements := []string{}
	for _, row := range state.Delegations() {
		isLost := slices.ContainsFunc(lostIds, func(lostId sidecar.Id) bool { return bytes.Equal(row.GetForwardSidecarId(), lostId.Bytes()) })
		if !isLost || row.GetSupersededAt() != 0 || row.GetEndedAt() != 0 && row.GetEndedAt() < letInAt {
			continue
		}
		if row.GetEndedAt() == 0 {
			t.Errorf("after the restore a lost device's forwarding Delegation still stands: %+v", row)
		}
		statements = append(statements, "delegation_revoke by "+signer)
	}
	for range lostIds {
		statements = append(statements, "sidecar_revoke by "+signer)
	}
	return statements
}

// Whether held is the storage the device has in use.
func (self *exportRestorePage) inUse(held sidecar.StorageStoreRef) bool {
	_, inUse := self.device.app.Core().StorageStoreRefs()
	return bytes.Equal(inUse.GenesisSha256, held.GenesisSha256)
}

// "Bring files back" on device, which has a storage in use.
type exportBringPage struct {
	world   *userVariantWorld
	account *sdk.Api
	device  *userSdkPhone
	// nil while the app is closed
	page  *sdk.SidecarStorageBringBackViewController
	shown *sdk.SidecarStorageBringBackSnapshot
}

// Opens the page. The caller closes it.
func openExportBringPage(world *userVariantWorld, account *sdk.Api, device *userSdkPhone) *exportBringPage {
	back := &exportBringPage{world: world, account: account, device: device}
	back.open()
	return back
}

func (self *exportBringPage) open() {
	self.page = self.device.app.OpenStorageBringBackViewController(self.account)
	self.page.Start()
}

// Closes the page, with what it last showed where the test failed.
func (self *exportBringPage) close(t testing.TB) {
	t.Helper()
	if self.page == nil {
		return
	}
	self.page.Close()
	self.page = nil
	if shown := self.shown; t.Failed() && shown != nil {
		t.Logf("Bring files back shows %+v, read as %+v, its rows %+v", shown, shown.Read, self.rows())
	}
}

// Runs step every second while nothing else of the page does, until it answers true.
func (self *exportBringPage) await(ctx context.Context, t testing.TB, what string, step func() bool) {
	t.Helper()
	awaitPassiveVaultEveryT3(t, ctx, exportPageStep, time.Second, what, func(context.Context) (bool, error) {
		self.shown = self.page.GetSnapshot()
		if self.shown.ActId == sdk.SidecarStorageBringBackActNone && step() {
			return true, nil
		}
		self.page.Refresh()
		return false, nil
	})
}

// Closes the app and opens it again, and the page in it.
func (self *exportBringPage) reopen(ctx context.Context, t testing.TB) {
	t.Helper()
	self.close(t)
	if err := self.device.app.CloseAndWait(ctx); err != nil {
		t.Fatalf("close the app: %v", err)
	}
	reopensHome13(ctx, t, self.world, self.device)
	self.open()
}

// Has the page read the files in dir to their end, and answers where it then stands (StateId).
func (self *exportBringPage) check(ctx context.Context, t testing.TB, dir string) string {
	t.Helper()
	self.await(ctx, t, "the page to take files", func() bool { return self.shown.CanPick })
	self.page.Check(dir)
	// the page still shows what an earlier check came to until this one begins: only what two looks in a row show is its answer
	before := ""
	awaitPassiveVaultEveryT3(t, ctx, exportPageStep, time.Second, "the picked files to be read", func(context.Context) (bool, error) {
		self.shown = self.page.GetSnapshot()
		now := self.shown.StateId + " " + self.shown.ErrorId
		if self.shown.ActId != sdk.SidecarStorageBringBackActNone || self.shown.StateId == sdk.SidecarStorageBringBackChecking ||
			self.shown.StateId == sdk.SidecarStorageBringBackComparing {
			now = ""
		}
		if now != "" && now == before {
			return true, nil
		}
		before = now
		self.page.Refresh()
		return false, nil
	})
	return self.shown.StateId
}

// Types the words of a picked export of another storage until they start its window, and answers when they open it, 72 h later
// by clock, the one its log runs on.
func (self *exportBringPage) begin(ctx context.Context, t testing.TB, clock *caseWorldClock, words []byte) time.Time {
	t.Helper()
	filed := clock.Now()
	self.await(ctx, t, "the words to be taken", func() bool {
		if self.shown.StateId == sdk.SidecarStorageBringBackLetIn {
			return true
		}
		if self.shown.CanOpen && !self.page.Open(string(words)) {
			t.Fatal("the page takes the words for none")
		}
		return false
	})
	requireExportWordsUnseen(t, self.shown, words)
	admitsAt := time.UnixMilli(self.shown.AdmitsAtMillis)
	requireExportWindow(t, clock, filed, admitsAt)
	return admitsAt
}

// Types the words again after their window, which has the page list what the export holds.
func (self *exportBringPage) opens(ctx context.Context, t testing.TB, words []byte) {
	t.Helper()
	self.await(ctx, t, "the words to open the export", func() bool {
		if self.shown.StateId == sdk.SidecarStorageBringBackChoose {
			return true
		}
		self.device.app.Core().RefreshStoreJoin()
		if self.shown.CanOpen && !self.page.Open(string(words)) {
			t.Fatal("the page takes the words for none")
		}
		return false
	})
	requireExportWordsUnseen(t, self.shown, words)
}

// Brings everything listed back, all of which comes.
func (self *exportBringPage) bringAll(ctx context.Context, t testing.TB) {
	t.Helper()
	self.await(ctx, t, "all of it to come back", func() bool {
		switch {
		case self.shown.StateId == sdk.SidecarStorageBringBackDone:
			return true
		case self.shown.StateId != sdk.SidecarStorageBringBackChoose:
		case !self.shown.AllChosen:
			self.page.ChooseAll(true)
		case self.shown.CanBring:
			self.page.Bring()
		}
		return false
	})
	for _, row := range self.rows() {
		if row.Chosen && !row.Done || row.StayedId != "" {
			t.Fatalf("not all of the export came back: %+v", row)
		}
	}
}

// The person has read that it is done.
func (self *exportBringPage) seen(ctx context.Context, t testing.TB) {
	t.Helper()
	self.page.Done()
	self.await(ctx, t, "the page to take other files", func() bool { return self.shown.StateId == sdk.SidecarStorageBringBackPick })
}

// Lets go of what was picked.
func (self *exportBringPage) giveUp(ctx context.Context, t testing.TB) {
	t.Helper()
	self.await(ctx, t, "the page to let go of the files", func() bool {
		if self.shown.CanGiveUp {
			self.page.GiveUp()
			return false
		}
		return self.shown.StateId == sdk.SidecarStorageBringBackPick
	})
}

// The listed rows, none before the page showed any.
func (self *exportBringPage) rows() []sdk.SidecarStorageBringBackRow {
	rows := []sdk.SidecarStorageBringBackRow{}
	if self.shown == nil || self.shown.Rows == nil {
		return rows
	}
	for i := range self.shown.Rows.Len() {
		rows = append(rows, *self.shown.Rows.Get(i))
	}
	return rows
}
