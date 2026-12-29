//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// The world the cases of ur doctor run in, INST-21 to INST-27, and what each hands the shared close of what it did
// there.

package sidecare2e

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computer"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// How the close names the person's devices beside the case's computers.
const (
	userDocFirst = "first device"
	userDocPhone = "phone"
)

// The world of a case of ur doctor's, with what the case did in it for the shared close.
type userDocWorld struct {
	*userOffWorld
	closing *caseClose
	privacy *userVariantPrivacy
	// Each computer the network admitted, and what the network's log holds since the phone is in it, oldest first.
	names      map[sidecar.Id]string
	statements []string
	files      []*userDocFile
	// Dana's record, nil where the case opens no vault.
	record *inst1World
	// What the case did on another network than hers.
	others []*caseNetwork
}

// A file one of the person's devices wrote, which nothing changes after but what later names: the case's own writes of
// other texts, after which the file has its text again.
type userDocFile struct {
	repoId sidecar.Id
	path   string
	by     string
	text   string
	later  []*caseFileWrite
}

// Where a computer keeps the log of each of the person's units.
const userDocUnits = "/run/user/1000/units"

// What every daemon of the computer's has logged, for the close to look through.
func userDocLogs(on *userOffComputer) []*sidecartest.PrivacyItem {
	entries, err := os.ReadDir(on.Host(userDocUnits))
	if err != nil {
		// no unit has run there
		return nil
	}
	items := []*sidecartest.PrivacyItem{}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".log") {
			items = append(items, &sidecartest.PrivacyItem{
				Class: sidecartest.PrivacyClassLog, Name: "the " + on.Name + "'s " + entry.Name(),
				Open: func() (io.ReadCloser, error) { return os.Open(on.Host(userDocUnits + "/" + entry.Name())) },
			})
		}
	}
	return items
}

// The computer before ur is on it. The close looks through what its daemons log and, once its programs have ended,
// through every store ur kept there.
func (self *userDocWorld) LayOut(t testing.TB, name string, method computetest.FakeInstallMethod, args *computer.Args, harnesses ...string) *userOffComputer {
	t.Helper()
	// the test's temporary folder is there before the cleanup below, so that it goes after it, and the computer's end is
	// added later, so that it comes before it
	self.t.TempDir()
	folder := ""
	self.t.Cleanup(func() {
		if _, err := os.Stat(folder); err == nil {
			self.closing.readHeldStores("the "+name, folder)
		}
	})
	on := self.userOffWorld.LayOut(t, name, method, args, harnesses...)
	folder = on.Host(path.Dir(on.State()))
	self.closing.currentCapture().AddSource(func() []*sidecartest.PrivacyItem { return userDocLogs(on) })
	return on
}

// A computer with ur on it from the promoted release.
func (self *userDocWorld) NewComputer(ctx context.Context, t testing.TB, name string, method computetest.FakeInstallMethod, args *computer.Args, harnesses ...string) *userOffComputer {
	t.Helper()
	on := self.LayOut(t, name, method, args, harnesses...)
	if result, err := on.Install(ctx, self.release); err != nil {
		t.Fatalf("install ur on the %s: %v\n%+v", name, err, result)
	}
	return on
}

// A computer signed in to the hosted network and admitted by Dana, with ur in each of its harnesses.
func (self *userDocWorld) SetUp(ctx context.Context, t testing.TB, name string, method computetest.FakeInstallMethod, harnesses ...string) *userOffComputer {
	t.Helper()
	on := self.NewComputer(ctx, t, name, method, nil, harnesses...)
	self.Enroll(ctx, t, on, harnesses...)
	return on
}

// Signs the computer in, has it admitted, and installs ur for harnesses.
func (self *userDocWorld) Enroll(ctx context.Context, t testing.TB, on *userOffComputer, harnesses ...string) {
	t.Helper()
	on.SignIn(ctx, t)
	self.Admit(ctx, t, on, on.Name)
	on.Do(ctx, t, 0, append([]string{"ur", "install", "--yes"}, harnesses...)...)
}

// Dana's first device admits an instance that has signed in, which the close knows as name.
func (self *userDocWorld) Admit(ctx context.Context, t testing.TB, on *userOffComputer, name string) {
	t.Helper()
	approveUserStartSelectionDevice(ctx, t, self.Owner, on.Binding, self.Network.MemberId())
	on.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
	self.names[on.Binding.SidecarId] = name
	self.statements = append(self.statements, "sidecar_admit by "+userDocFirst)
}

// Dana's phone makes her vault as it opens, so that a computer's request can reach it, and then keeps a note from before
// any computer of the case, which it still reads at the end.
func (self *userDocWorld) KeepNote(ctx context.Context, t testing.TB) {
	t.Helper()
	awaitWorldMemberVault(ctx, t, self.Phone.app.Core().ConfigFollower(), self.Network.MemberId())
	self.statements = append(self.statements, "repo_create(vault) by "+userDocPhone)
	const name = "note.txt"
	evs, text := self.Phone.app.GetEvs(), self.privacy.Canary("a note on the phone")
	repoId, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
		evs.CreateRepo("general", self.privacy.Capture.CanaryText("repo name"), false, callback)
	}))
	if err != nil {
		t.Fatal(err)
	}
	userVariantResult(ctx, t, "write a note", func(callback sdk.SidecarResultCallback) {
		evs.Write(repoId, name, []byte(text), "", callback)
	})
	self.statements = append(self.statements, "repo_create by "+userDocPhone)
	self.files = append(self.files, &userDocFile{repoId: sidecar.Id(repoId.Bytes()), path: name, by: userDocPhone, text: text})
}

// A repo on is the first to know, with plan.txt pushed from a clone. Answers its address.
func (self *userDocWorld) Push(ctx context.Context, t testing.TB, on *userOffComputer, text string) string {
	t.Helper()
	const name = "plan.txt"
	address := on.PushRepo(ctx, t, "notes", name, text)
	self.statements = append(self.statements, "repo_create by "+on.Name)
	self.Wrote(t, on, address, name, text)
	return address
}

// Keeps for the close that on wrote a file to the repo at address.
func (self *userDocWorld) Wrote(t testing.TB, on *userOffComputer, address string, name string, text string) {
	t.Helper()
	_, id, _ := strings.Cut(address, "/id:")
	repoId, err := sidecar.ParseId(id)
	if err != nil {
		t.Fatal(err)
	}
	self.files = append(self.files, &userDocFile{repoId: repoId, path: name, by: on.Name, text: text})
}

// Dana's own record, which the close then holds to the sessions that ran.
func (self *userDocWorld) Record(ctx context.Context, t testing.TB, on *userOffComputer) *inst1World {
	t.Helper()
	self.record = self.userOffWorld.Record(ctx, t, on)
	return self.record
}

// Keeps for the close that script's session ran and its harness told ur of it: it is one run of Dana's record, which her
// phone shows with its prompt.
func (self *userDocWorld) Ran(script *inst1Script) {
	self.closing.Effects().Did(inst7RunEffect, script.SessionId)
	self.closing.Screens().Says(userDocPhone, inst7RunView, script.SessionId, script.Prompt)
}

// Keeps for the close that the person opened a session of ur's own and asked nothing in it: it is one run of Dana's record.
func (self *userDocWorld) Opened() {
	self.closing.Effects().Did(inst7RunEffect, sidecar.HarnessRunHarnessName)
}

// A run's name in the close: its session, or for one no hook named, its calls, or its harness where it made none.
func userDocRun(run *inst1Run) string {
	if len(run.SessionIds) == 0 {
		return cmp.Or(strings.Join(slices.Concat(run.Tools, run.Observed), " "), strings.Join(run.Harness, " "))
	}
	return run.key()
}

// Waits until a person's app lists each of their computers as one of their devices, and holds the close to it.
func userDocListed(ctx context.Context, t testing.TB, closing *caseClose, name string, app *sdk.Sidecar, sidecarIds ...sidecar.Id) {
	t.Helper()
	const what = "devices"
	devices, lines := casePersonDevices(app), []string{}
	for _, id := range sidecarIds {
		lines = append(lines, casePersonDeviceLine(id.String(), sdk.SidecarDeviceLive, false))
	}
	if err := s5Wait(ctx, func() error {
		shown, err := devices()
		if err != nil {
			return err
		}
		for _, line := range lines {
			if !strings.Contains(shown, line) {
				return fmt.Errorf("%q is not in\n%s", line, shown)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("%s: its devices: %v", name, err)
	}
	closing.Screens().Reads(name, what, func(context.Context) (string, error) { return devices() })
	closing.Screens().Says(name, what, lines...)
}

// The case's end: no service holds what only a device may, and the shared close.
func (self *userDocWorld) Finish(ctx context.Context, t testing.TB) {
	t.Helper()
	self.privacy.Check(ctx, t)
	if self.Settings.Variant == userVariantHosted {
		self.expectHosted(ctx, t)
	} else {
		self.expectCommunity()
	}
	self.closing.finish(ctx, t)
}

// Holds the close to the devices Dana's network admitted, to what each of them signed and wrote, to each session once in
// her record, and to what her phone shows of it all.
func (self *userDocWorld) expectHosted(ctx context.Context, t testing.TB) {
	t.Helper()
	core, screens := self.Phone.app.Core(), self.closing.Screens()
	files := []*caseRepoFile{}
	for _, file := range self.files {
		repo := core.EvsClient().Repo(file.repoId)
		files = append(files, &caseRepoFile{repo: repo, path: file.path, versions: append([]*caseFileWrite{{deviceName: file.by, byteCount: len(file.text)}}, file.later...)})
		screens.Reads(userDocPhone, file.path, func(ctx context.Context) (string, error) {
			var content bytes.Buffer
			_, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: file.path, Fresh: true}, &content)
			return content.String(), err
		})
		screens.Says(userDocPhone, file.path, file.text)
	}
	if 0 < len(self.names) {
		userDocListed(ctx, t, self.closing, userDocPhone, self.Phone.app, slices.Collect(maps.Keys(self.names))...)
	}
	if record := self.record; record != nil {
		self.closing.Effects().Read(inst7RunEffect, func(ctx context.Context) ([]string, error) {
			runs, err := record.runs(ctx)
			names := []string{}
			for _, run := range runs {
				names = append(names, userDocRun(run))
			}
			return names, err
		})
		screens.Reads(userDocPhone, inst7RunView, func(ctx context.Context) (string, error) {
			runs, err := record.runs(ctx)
			var shown strings.Builder
			for _, run := range runs {
				shown.WriteString(userDocRun(run) + "\n" + strings.Join(run.Prompts, "\n") + "\n")
			}
			return shown.String(), err
		})
	}
	names := maps.Clone(self.names)
	names[self.Owner.Sidecar().Identity().SidecarId] = userDocFirst
	names[core.Identity().SidecarId] = userDocPhone
	self.closing.expect(append([]*caseNetwork{{
		network: self.Network, client: self.Owner.Follower().Client(), deviceNames: names, files: files,
		// a computer's daemon compares log heads with Dana's phone whenever it starts or its keychain opens, over a relay
		// (DESIGN §6.4, owner decision 129)
		reached:    0 < len(self.names),
		statements: append([]string{"sidecar_admit by " + userDocFirst}, self.statements...),
	}}, self.others...)...)
}

// Holds the close to services that keep nothing of a Community network's and take nothing for it.
func (self *userDocWorld) expectCommunity() {
	self.closing.leaveOut("the network's log and its files are on the person's own computers alone, where the case holds every file of ur's state to what it was",
		sidecartest.CaseCheckOnce, sidecartest.CaseCheckRecord)
	repoIds := []sidecar.Id{}
	for _, file := range self.files {
		repoIds = append(repoIds, file.repoId)
	}
	self.closing.keepsItsOwnStore(self.Network, slices.Collect(maps.Keys(self.names)), repoIds...)
	ledger := self.closing.transferLedger(self.Network)
	ledger.MovesNothing(sidecar.QuotaMeterEvs+" "+self.Network.Name, self.Network.Name)
	if 1 < len(self.names) {
		ledger.DrawsAtMost(sidecar.QuotaMeterRelay+" "+self.Network.Name, self.Network.Name, self.closing.settings.RelayMostByteCount)
	}
}
