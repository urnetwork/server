//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// ur.io's page on Community (DESIGN.md §18.8's Islands; D-SDK-36, D-SOCK-18; owner decision 816), for HOME-1, HOME-2 and
// SITE-3. With no store indexer the browser holds an island of its own in the key origin's private file system, which
// the page host keeps in a folder of the test's (testdata/page/files.mjs). With one, the browser joins the store
// another of Sam's devices holds. The page runs as in user_site_page_test.go, on the build whose local model the test
// scripts, so a chat needs no exit.

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// How long the storage screen's acts on files may take: an export writes and signs a whole store.
const pageIslandFilesTimeout = 4 * time.Minute

// The storage screen of ur.io (the page Worker's app_storage).
type pageIslandStorage struct {
	Mode      string `json:"mode"`
	Local     bool   `json:"local"`
	Reachable bool   `json:"reachable"`
	Clearable bool   `json:"clearable"`
	Persisted *bool  `json:"persisted"`
	Stored    int64  `json:"stored"`
	Cap       int64  `json:"cap"`
	Free      int64  `json:"free"`
	// the changes and the words of its chats that this browser alone holds
	Queued int `json:"queued"`
	Join   *struct {
		Stage   string           `json:"stage"`
		Numbers []*sitePageStore `json:"numbers"`
	} `json:"join"`
}

// The chats the browser lists (app_sessions).
type pageIslandSessions struct {
	Runs []*pageIslandRun `json:"runs"`
	// a search left something out
	Incomplete bool `json:"incomplete"`
}

// One run in the page's list.
type pageIslandRun struct {
	Run   string `json:"run"`
	Label string `json:"agent_label"`
	Open  bool   `json:"open"`
}

// What an export or a check of one came to.
type pageIslandFiles struct {
	Objects int64 `json:"objects"`
	Written int64 `json:"written"`
}

// Sam's browser with a bot that answers from a script.
type pageIsland struct {
	world   *userVariantWorld
	page    *sitePage
	model   *computetest.ScriptedModel
	keep    func(page *sitePage)
	id      sidecar.Id
	privacy *userVariantPrivacy
	// ur.io says that Sam may start the network from here
	mayStart bool
	// what Sam asked and heard in the browser
	asked, said string
	// the browser's last answer about its chats, for a failure
	listed string
}

// Sam's Community network on variant, and ur.io open and signed in on it.
func openPageIsland(t testing.TB, closing *caseClose, variant string, phone bool, configure ...func(settings *userVariantSettings)) (*pageIsland, context.Context) {
	t.Helper()
	model, err := computetest.NewScriptedModel(nil)
	if err != nil {
		t.Fatal(err)
	}
	self := &pageIsland{model: model, privacy: newUserVariantPrivacy(t)}
	settings := DefaultUserVariantSettings(variant)
	settings.Phone, settings.Laptop = phone, true
	// a browser reaches her other devices over its own socket alone
	settings.Configure = append(settings.Configure, admitSitePageOrigin, closing.join)
	pageSettings := DefaultSitePageSettings()
	pageSettings.Model, pageSettings.ReplyTimeout = model, pageIslandFilesTimeout
	self.keep = pageSettings.keepCredentials(settings)
	for _, change := range configure {
		change(settings)
	}
	self.world = newUserVariantWorld(t, settings)
	ctx, cancel := self.world.World.StepContext(t.Context(), 9*time.Minute)
	userVariantCleanup(t, cancel)
	// no exit is dialed, so the page needs no authority but the one its browser trusts
	if pageSettings.Roots, err = os.ReadFile(self.world.Ingress.RootPath); err != nil {
		t.Fatal(err)
	}
	self.page = newSitePage(ctx, t, self.world, pageSettings)
	self.page.SignIn(ctx, t, self.world.mailbox.address, self.world.mailbox.password)
	hello := self.page.Open(ctx, t, "first")
	if !hello.MemberDevice || !hello.Persisted || !hello.MayStart {
		t.Fatalf("ur.io opens as %+v", hello)
	}
	self.mayStart = hello.MayStart
	self.asked, self.said = self.privacy.Capture.CanaryText("what Sam asked ur.io"), self.privacy.Capture.CanaryText("what ur.io's bot answered")
	return self, ctx
}

// Sam taps "use this browser" and sets it up, since a browser starts its own storage only as its person asked
// (sidecar_config_follower.go's BootstrapOwnIsland), and the page shows itself in state.
func (self *pageIsland) enroll(ctx context.Context, t testing.TB, tab string, state string) *sitePageAdmission {
	t.Helper()
	self.page.Enroll(ctx, t, tab)
	if err := self.page.await(ctx, func() bool {
		return self.page.AwaitAdmission(ctx, t, tab, "waiting").NetworkStart == string(sidecar.SidecarNetworkStartAbsent)
	}); err != nil {
		t.Fatalf("ur.io doesn't wait for its person before it starts its own storage: %v\n%s", err, self.page.diagnosis())
	}
	self.page.StartOwnStore(ctx, t, tab, self.mayStart)
	// the page waits from the first tap, and names its device once the device has its keys
	var admission *sitePageAdmission
	if err := self.page.await(ctx, func() bool {
		admission = self.page.AwaitAdmission(ctx, t, tab, state)
		return admission.SidecarId != ""
	}); err != nil {
		t.Fatalf("the page names no device: %v %+v\n%s", err, admission, self.page.diagnosis())
	}
	id, err := sidecar.ParseId(admission.SidecarId)
	if err != nil {
		t.Fatalf("the page names itself %+v: %v", admission, err)
	}
	self.id = id
	return admission
}

// What tab's storage screen shows.
func (self *pageIsland) storage(ctx context.Context, t testing.TB, tab string) *pageIslandStorage {
	t.Helper()
	view := self.storageNow(ctx, t, tab)
	if view == nil {
		t.Fatalf("%s shows no storage\n%s", tab, self.page.diagnosis())
	}
	return view
}

// The same, nil while the page has none to show, as when a join replaces the store it reads.
func (self *pageIsland) storageNow(ctx context.Context, t testing.TB, tab string) *pageIslandStorage {
	t.Helper()
	view := struct {
		View *pageIslandStorage `json:"view"`
	}{}
	if reply := self.page.Request(ctx, t, tab, "app_storage", nil); reply.Ok {
		reply.into(t, &view)
	}
	return view.View
}

// The chats tab lists, or with query those it finds the words in.
func (self *pageIsland) sessions(ctx context.Context, t testing.TB, tab string, query string) *pageIslandSessions {
	t.Helper()
	fields := map[string]any{}
	if query != "" {
		fields["query"] = query
	}
	view := struct {
		View *pageIslandSessions `json:"view"`
	}{}
	reply := self.page.Request(ctx, t, tab, "app_sessions", fields)
	self.listed = string(reply.raw)
	if reply.Ok {
		reply.into(t, &view)
	}
	if view.View == nil {
		return &pageIslandSessions{}
	}
	return view.View
}

// One question to the bot in tab, answered, and the chat closed and listed as a run.
func (self *pageIsland) chat(ctx context.Context, t testing.TB, tab string, name string) string {
	t.Helper()
	if err := self.model.Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: self.asked}, Text: []string{self.said}}); err != nil {
		t.Fatal(err)
	}
	bot := self.page.NewAgent(ctx, t, tab, name)
	self.page.Prompt(ctx, t, tab, bot, self.asked)
	self.page.AwaitSaid(ctx, t, tab, bot, self.said)
	self.page.AwaitRest(ctx, t, tab, bot)
	self.page.Do(ctx, t, tab, sidecar.HarnessPageOpClose, map[string]any{"agent": bot.Agent}, nil)
	self.awaitRun(ctx, t, tab, bot.Run, "")
	return bot.Run
}

// What the browser's Worker wrote to its console so far.
func (self *pageIsland) consoleLines() []string {
	self.page.stateLock.Lock()
	defer self.page.stateLock.Unlock()
	return slices.Clone(self.page.console)
}

// Sam opens the kept chat run in tab and goes on with it: its words come out of the browser's island, and the bot's
// model is given them. Answers the run that goes on with the chat's.
func (self *pageIsland) takeUp(ctx context.Context, t testing.TB, tab string, run string) string {
	t.Helper()
	next, answer := self.privacy.Capture.CanaryText("what Sam asked ur.io next"), self.privacy.Capture.CanaryText("what ur.io's bot answered next")
	if err := self.model.Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: next}, Text: []string{answer}}); err != nil {
		t.Fatal(err)
	}
	if self.model.Saw([]byte(self.said)) {
		t.Fatal("the model was given its own answer before the chat went on")
	}
	view := struct {
		Harness *sitePageAgent `json:"harness"`
	}{}
	// a tab lost at the chat's end leaves its last words in the browser's spool, which the next one files first
	var reply *sitePageReply
	if err := self.page.await(ctx, func() bool {
		reply = self.page.Request(ctx, t, tab, sidecar.HarnessPageOpContinue, map[string]any{"run": run, "act": string(sidecar.SessionContinueActContinue)})
		return reply.Ok
	}); err != nil {
		t.Fatalf("%s does not go on with the chat: %v %s\n%s", tab, err, reply.raw, self.page.diagnosis())
	}
	if reply.into(t, &view); view.Harness == nil || view.Harness.Agent == "" || view.Harness.Run == "" || view.Harness.Run == run {
		t.Fatalf("%s goes on with no chat: %s", tab, reply.raw)
	}
	self.page.Prompt(ctx, t, tab, view.Harness, next)
	self.page.AwaitSaid(ctx, t, tab, view.Harness, answer)
	self.page.AwaitRest(ctx, t, tab, view.Harness)
	if !self.model.Saw([]byte(self.said)) {
		t.Fatal("the bot goes on without the words the browser kept")
	}
	self.page.Do(ctx, t, tab, sidecar.HarnessPageOpClose, map[string]any{"agent": view.Harness.Agent}, nil)
	return view.Harness.Run
}

// Waits until tab lists run as a chat that is over, or with query finds it by those words. A page just opened refuses
// both while it still reads its island.
func (self *pageIsland) awaitRun(ctx context.Context, t testing.TB, tab string, run string, query string) {
	t.Helper()
	if err := self.page.await(ctx, func() bool {
		for _, entry := range self.sessions(ctx, t, tab, query).Runs {
			if entry.Run == run && !entry.Open {
				return true
			}
		}
		return false
	}); err != nil {
		t.Fatalf("%s does not list the chat %s for %q: %v %s\n%s", tab, run, query, err, self.listed, self.page.diagnosis())
	}
}

// An export by the storage screen into a folder of the test's, whole or as tar parts.
func (self *pageIsland) export(ctx context.Context, t testing.TB, tab string, into string, parts bool) *sitePageReply {
	t.Helper()
	return self.page.reply(t, "export", self.page.mustAsk(ctx, t, "export", map[string]any{"tab": tab, "export": map[string]any{"into": into, "parts": parts}}))
}

// The import of what Sam picks there: a folder, or an export's saved parts.
func (self *pageIsland) check(ctx context.Context, t testing.TB, tab string, from string, parts bool) *sitePageReply {
	t.Helper()
	return self.page.reply(t, "import", self.page.mustAsk(ctx, t, "import", map[string]any{"tab": tab, "import": map[string]any{"from": from, "parts": parts}}))
}

// The files a page's answer shows, which must be some.
func pageIslandFilesOf(t testing.TB, what string, reply *sitePageReply) *pageIslandFiles {
	t.Helper()
	view := struct {
		View *pageIslandFiles `json:"view"`
	}{}
	if reply.into(t, &view); !reply.Ok || view.View == nil || view.View.Objects == 0 {
		t.Fatalf("%s: %s", what, reply.raw)
	}
	return view.View
}

// Every file below folder by its path there, held to words Sam said or heard, which none may contain.
func (self *pageIsland) sealedFiles(t testing.TB, folder string) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	root := filepath.Join(self.page.work, folder)
	if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		name, err := filepath.Rel(root, path)
		files[name] = content
		for _, words := range []string{self.asked, self.said} {
			if bytes.Contains(content, []byte(words)) || strings.Contains(name, words) {
				t.Errorf("%s in %s holds Sam's words in the clear", name, folder)
			}
		}
		return err
	}); err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return files
}

// With chaos the browser loses the next tab too, as it opens what the lost one left.
func (self *pageIsland) losesTab(ctx context.Context, t testing.TB, run *userVariantRun) {
	t.Helper()
	if !run.Chaos {
		return
	}
	self.page.Open(ctx, t, "lost")
	self.page.Close(ctx, t, "lost", true)
	run.AddFaults(1)
}

// HOME-1's browser: Sam uses ur.io on Community beside a phone and a laptop. The browser holds an island of its own, with
// a chat in it that is there after the tab was lost, says that it may clear it, and gives it to her as an export. Neither
// other device admits it, and no server holds anything of it. Once she clears the site's data nothing is left.
func TestE2eUserHome1BrowserIsland(t *testing.T) {
	run := newUserVariantRun(t, "HOME-1", userVariantIsland)
	closing := newCaseClose(t, "HOME-1", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		self, ctx := openPageIsland(t, closing, userVariantIsland, true)
		page, world := self.page, self.world

		// no other device admits it: it is the first of its own island
		admitted := self.enroll(ctx, t, "first", "admitted")
		if admitted.Mode != sidecar.BrowserAdmissionMemberPage || len(admitted.Stores) != 0 {
			t.Errorf("the browser is admitted as %+v", admitted)
		}
		kept := self.storage(ctx, t, "first")
		if kept.Mode != string(sidecar.StorageModeIsland) || !kept.Local || !kept.Clearable || kept.Persisted == nil || !*kept.Persisted ||
			kept.Stored <= 0 || kept.Free <= 0 || kept.Cap != 0 || kept.Join != nil && len(kept.Join.Numbers) != 0 {
			t.Errorf("ur.io's storage screen reads %+v", kept)
		}

		// a chat, whose tab is then lost: the next one opens the same island
		chat := self.chat(ctx, t, "first", "sam-plans")
		page.Close(ctx, t, "first", true)
		self.losesTab(ctx, t, run)
		page.Open(ctx, t, "again")
		if again := page.AwaitAdmission(ctx, t, "again", "admitted"); again.SidecarId != self.id.String() {
			t.Errorf("the browser opened again is another device: %+v", again)
		}
		self.awaitRun(ctx, t, "again", chat, "")
		// a search covers the text the browser holds open, and says that it left this chat out (QD-2118)
		if found := self.sessions(ctx, t, "again", self.said); len(found.Runs) != 0 || !found.Incomplete {
			t.Errorf("a search before the chat is opened answers %s", self.listed)
		}
		next := self.takeUp(ctx, t, "again", chat)
		self.awaitRun(ctx, t, "again", chat, self.said)
		stored := self.sealedFiles(t, "files")
		if len(stored) == 0 {
			t.Fatal("the browser holds an island in no file")
		}

		// Sam's limit, and an export each way the browser offers. Both are whole, and a changed file is found out
		page.Do(ctx, t, "again", "app_storage_cap", map[string]any{"cap": "bytes", "byte_count": "2000000000", "confirmed": true}, nil)
		if limited := self.storage(ctx, t, "again"); limited.Cap != 2_000_000_000 {
			t.Errorf("Sam's limit reads %+v", limited)
		}
		exported := pageIslandFilesOf(t, "export into a folder", self.export(ctx, t, "again", "export", false))
		pageIslandFilesOf(t, "export as parts", self.export(ctx, t, "again", "parts", true))
		folder, parts := self.sealedFiles(t, "export"), self.sealedFiles(t, "parts")
		if len(folder) < int(exported.Objects) || len(parts) == 0 {
			t.Errorf("the export of %+v holds %d files, and %d parts", exported, len(folder), len(parts))
		}
		for _, picked := range []struct {
			from  string
			parts bool
		}{{"export", false}, {"parts", true}} {
			if checked := pageIslandFilesOf(t, "check "+picked.from, self.check(ctx, t, "again", picked.from, picked.parts)); checked.Objects < exported.Objects {
				t.Errorf("%s holds %d objects of %d", picked.from, checked.Objects, exported.Objects)
			}
		}
		self.damage(t, "export", folder)
		if checked := self.check(ctx, t, "again", "export", false); checked.Ok || checked.Code != sidecar.StorageRefusalExportInvalid {
			t.Errorf("a changed export is taken: %s", checked.raw)
		}

		// the island's own jobs ran in the browser, as on any device's island
		for _, line := range self.consoleLines() {
			if strings.Contains(line, "[storage]job ") && strings.Contains(line, " failed: ") {
				t.Errorf("a job of the browser's island failed: %s", line)
			}
		}

		if self.world.Phone.app.Core().ConfigFollower().Client().VerifiedState().SidecarRow(self.id) != nil {
			t.Error("the phone's island admits the browser")
		}
		// `ur devices` offers a person's own devices that the log doesn't hold (owner decision 1232), and the browser is no
		// more than that there
		if listed, err := world.Laptop.run(ctx, "devices"); err != nil || slices.ContainsFunc(strings.Split(listed, "\n"), func(line string) bool {
			return strings.Contains(line, self.id.String()) && !strings.Contains(line, "  waits to be let in, ")
		}) {
			t.Errorf("the laptop's island holds the browser: %q, %v", listed, err)
		}
		if calls := append(world.Ingress.Calls("", "evs", ""), world.Ingress.Calls("", "gkm", "")...); len(calls) != 0 {
			t.Errorf("an island's content went to the hosted services: %+v", calls)
		}
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Errorf("api holds a log to %d", tip)
		}
		self.privacy.Check(ctx, t)
		self.keep(page)
		page.RequireNoKey(ctx, t)

		capture := world.World.T3().Net().Capture()
		closing.Plant(capture, "question", self.asked)
		closing.Plant(capture, "answer", self.said)
		closing.Screens().Showed("browser", "the chat found again", self.asked+"\n"+self.said)
		closing.Screens().Says("browser", "the chat found again", self.said)
		closing.Effects().Did("chat", chat)
		closing.Effects().Did("chat", next)
		// with a limit set the browser first counts what its island holds
		self.awaitRun(ctx, t, "again", chat, "")
		self.awaitRun(ctx, t, "again", next, "")
		listed := []string{}
		for _, entry := range self.sessions(ctx, t, "again", "").Runs {
			listed = append(listed, entry.Run)
		}
		closing.Effects().Read("chat", func(context.Context) ([]string, error) { return listed, nil })
		closing.leaveOut("each island's log is on the device that holds it, which verified it, and the case holds each to its own", sidecartest.CaseCheckRecord)
		phoneId := world.Phone.app.Core().Identity().SidecarId
		closing.keepsItsOwnStore(world.Network, []sidecar.Id{self.id, phoneId, world.Laptop.Binding.SidecarId})
		ledger := closing.transferLedger(world.Network)
		ledger.MovesNothing(sidecar.QuotaMeterEvs+" "+world.Network.Name, world.Network.Name)
		ledger.DrawsAtMost(sidecar.QuotaMeterRelay+" "+world.Network.Name, world.Network.Name, closing.settings.RelayMostByteCount)

		// she clears the site's data: the island is gone with its keys, and the browser is nobody's device
		page.Close(ctx, t, "again", false)
		page.mustAsk(ctx, t, "clear the site's data", map[string]any{"clear": true})
		if hello := page.Open(ctx, t, "cleared"); hello.State != "locked" && hello.State != "unenrolled" {
			t.Errorf("a cleared browser opens %+v", hello)
		}
		if reply := page.Request(ctx, t, "cleared", "app_storage", nil); reply.Ok {
			t.Errorf("a cleared browser shows storage: %s", reply.raw)
		}
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Changes one byte of the largest file of an export.
func (self *pageIsland) damage(t testing.TB, folder string, files map[string][]byte) {
	t.Helper()
	largest := ""
	for name, content := range files {
		if len(files[largest]) < len(content) {
			largest = name
		}
	}
	content := bytes.Clone(files[largest])
	content[len(content)/2] ^= 1
	if err := os.WriteFile(filepath.Join(self.page.work, folder, largest), content, 0o600); err != nil {
		t.Fatal(err)
	}
}

// HOME-2's "a browser is not offered pairing": Sam opens "Pair a device" on her phone and laptop while ur.io is open with
// an island of its own. Each lists the other and neither lists the browser, which has no address there and no act for it
// on its page (D-SDK-40).
func TestE2eUserHome2BrowserIsNotOffered(t *testing.T) {
	run := newUserVariantRun(t, "HOME-2", userVariantIsland)
	closing := newCaseClose(t, "HOME-2", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		self, ctx := openPageIsland(t, closing, userVariantIsland, true)
		page, world := self.page, self.world
		self.enroll(ctx, t, "first", "admitted")
		phone := world.Phone.app.Core()
		phoneId, laptopId := phone.Identity().SidecarId, world.Laptop.Binding.SidecarId

		islands := newHome2Islands(t, world)
		islands.open(ctx, t)
		shown := ""
		userRecoveryWait(ctx, t, "the laptop to list the phone", func() (_ bool, err error) {
			shown, err = world.Laptop.run(ctx, "pair", "ls")
			return strings.Contains(shown, phoneId.String()), errors.Join(err, errors.New(shown))
		})
		if strings.Contains(shown, self.id.String()) {
			t.Errorf("the laptop lists the browser to pair with: %q", shown)
		}
		candidates := islands.candidates(ctx, t)
		if !slices.Contains(candidates, laptopId.String()) || slices.Contains(candidates, self.id.String()) {
			t.Errorf("the phone lists %v to pair with", candidates)
		}
		// asked for by its id all the same, it is no device to pair with
		if said, err := world.Laptop.run(ctx, "pair", "add", self.id.String()); err == nil || !strings.Contains(said, "no device listed by that name or id") {
			t.Errorf("the laptop offers to pair the browser: %q %v", said, err)
		}
		for _, operation := range []string{"app_storage_pair", "app_storage_pairings"} {
			if reply := page.Request(ctx, t, "first", operation, nil); reply.Ok {
				t.Errorf("ur.io answers %s: %s", operation, reply.raw)
			}
		}
		if run.Chaos {
			// the browser is lost and comes back to the same island, which neither device lists then either
			page.Close(ctx, t, "first", true)
			page.Open(ctx, t, "again")
			page.AwaitAdmission(ctx, t, "again", "admitted")
			run.AddFaults(1)
			if candidates := islands.candidates(ctx, t); slices.Contains(candidates, self.id.String()) {
				t.Errorf("the phone lists the browser that came back: %v", candidates)
			}
		}
		if phone.ConfigFollower().Client().VerifiedState().SidecarRow(self.id) != nil {
			t.Error("the phone's island admits the browser")
		}
		self.privacy.Check(ctx, t)
		self.keep(page)
		page.RequireNoKey(ctx, t)

		closing.settings.Privacy.NoCanaryReason = "nobody pairs and nobody writes: Sam reads which devices each screen lists"
		closing.Screens().Showed(world.Laptop.Name, "the devices to pair with", shown)
		closing.Screens().Says(world.Laptop.Name, "the devices to pair with", phoneId.String())
		closing.leaveOut("nobody pairs and no file changes: the case counts what each screen lists", sidecartest.CaseCheckOnce)
		closing.leaveOut("each island's log is on the device that holds it, which verified it, and the case holds each to its own", sidecartest.CaseCheckRecord)
		closing.keepsItsOwnStore(world.Network, []sidecar.Id{self.id, phoneId, laptopId})
		ledger := closing.transferLedger(world.Network)
		ledger.MovesNothing(sidecar.QuotaMeterEvs+" "+world.Network.Name, world.Network.Name)
		ledger.DrawsAtMost(sidecar.QuotaMeterRelay+" "+world.Network.Name, world.Network.Name, closing.settings.RelayMostByteCount)
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Joins the enrolled browser to the store Sam's NAS holds: ur.io shows the store by a number, and the NAS the same number
// for the browser, with Sam's yes on both.
func (self *pageIsland) joinStore(ctx context.Context, t testing.TB, tab string) {
	t.Helper()
	page, world := self.page, self.world
	var alone *pageIslandStorage
	if err := page.await(ctx, func() bool {
		alone = self.storageNow(ctx, t, tab)
		return alone != nil && alone.Join != nil && len(alone.Join.Numbers) != 0
	}); err != nil {
		t.Fatalf("ur.io finds no store of Sam's network: %v %+v\n%s\n%s", err, alone, page.diagnosis(), world.Nas.recentLogs())
	}
	if alone.Mode != string(sidecar.StorageModeIsland) || !alone.Local || len(alone.Join.Numbers) != 1 || alone.Join.Numbers[0].Confirmed {
		t.Fatalf("ur.io's storage screen reads %+v with the stores %+v", alone, alone.Join.Numbers)
	}
	number := alone.Join.Numbers[0].Number
	self.privacy.Capture.AddSecret("the store's number", []byte(number))
	if reply := page.Press(ctx, t, tab, "askStore", []string{"Numbers match"}, map[string]any{"number": strings.Repeat("0", 60), "language": "en", "theme": "dark"}); reply.Ok || len(reply.Shown) != 0 {
		t.Errorf("the browser asks about a store by a number it never showed: %s", reply.raw)
	}

	// the same number on the NAS, and Sam's yes on both
	approving := world.Nas.Terminal(ctx, t, "approve", "browser", self.id.String(), "--member-device")
	screen := approving.Await("[y/N] ")
	if shown := userVariantNumber(t, screen); shown != number {
		t.Fatalf("ur.io shows %s and the NAS %s", number, shown)
	}
	approving.Answer("yes")
	approving.Finish()
	page.MatchStore(ctx, t, tab, number, world.Nas.Binding.SidecarId)
	page.AwaitAdmission(ctx, t, tab, "admitted")
	var joined *pageIslandStorage
	if err := page.await(ctx, func() bool {
		joined = self.storageNow(ctx, t, tab)
		return joined != nil && joined.Mode == string(sidecar.StorageModeNetwork) && joined.Reachable
	}); err != nil || joined.Local || joined.Join == nil || joined.Join.Stage != string(sidecar.StorageJoinJoined) || len(joined.Join.Numbers) != 0 {
		t.Fatalf("the joined browser's storage reads %+v: %v\n%s", joined, err, page.diagnosis())
	}
}

// SITE-3 on Community: Sam's NAS holds the network's store. Like any device of hers the browser first stands on an island
// of its own (§11.13.1). ur.io shows the store it found by a number, which is the one the NAS shows for the browser; with
// her yes on each the browser is a device of hers on that store. Its chat is in the store where her laptop reads it, and
// nothing of it is with URnetwork. Revoked, it has nothing.
func TestE2eUserSite3Community(t *testing.T) {
	run := newUserVariantRun(t, "SITE-3", "node")
	closing := newCaseClose(t, "SITE-3", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		self, ctx := openPageIsland(t, closing, userVariantStore, false)
		page, world := self.page, self.world

		self.enroll(ctx, t, "first", "admitted")
		self.joinStore(ctx, t, "first")

		// its chat is the store's, where the laptop reads it, and stands with the browser gone
		chat := self.chat(ctx, t, "first", "sam-plans")
		// the laptop's terminal shows the chat's words, once its record holds the run
		onLaptop := func() (string, error) { return world.Laptop.Terminal(ctx, t, "harness", "show", chat).End() }
		userRecoveryWait(ctx, t, "the browser's chat on the laptop", func() (bool, error) {
			shown, err := onLaptop()
			return err == nil && strings.Contains(shown, self.asked) && strings.Contains(shown, self.said), fmt.Errorf("ur harness show: %w: %s", err, shown)
		})
		if refused := self.export(ctx, t, "first", "export", false); refused.Ok || refused.Code != sidecar.StorageRefusalNotDriver {
			t.Errorf("a browser exports the store the NAS holds: %s", refused.raw)
		}
		page.Close(ctx, t, "first", true)
		self.losesTab(ctx, t, run)
		page.Open(ctx, t, "again")
		page.AwaitAdmission(ctx, t, "again", "admitted")
		self.awaitRun(ctx, t, "again", chat, "")
		self.sealedFiles(t, "files")

		// what URnetwork saw, and Sam's no to this browser
		if calls := append(world.Ingress.Calls("", "evs", ""), world.Ingress.Calls("", "gkm", "")...); len(calls) != 0 {
			t.Errorf("a Community network's content went to the hosted services: %+v", calls)
		}
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Errorf("api holds a log to %d", tip)
		}
		self.privacy.Check(ctx, t)
		self.keep(page)
		page.RequireNoKey(ctx, t)
		revoking := world.Nas.Terminal(ctx, t, "devices", "revoke", self.id.String())
		revoking.AnswerOrdinaryRemoval()
		revoking.Await("Revoke it?")
		revoking.Answer("yes")
		// the NAS came by an auth key, so api takes no removal from it and ur says so. Sam ends the browser's sign-in with
		// her own (DESIGN 7.10, owner decision 1592)
		if words := revoking.Finish(); !strings.Contains(words, userRevokedStaysSignedIn) {
			t.Errorf("the NAS says of the removed browser's sign-in: %q", words)
		}
		bound := model.GetSidecarIdentity(ctx, world.Network.NetworkId, server.Id(self.id), 0)
		if bound == nil {
			t.Fatal("api holds no identity of the browser")
		}
		binding, err := sidecar.VerifySidecarIdentityBinding(bound.Binding)
		if err != nil {
			t.Fatalf("the browser's binding: %v", err)
		}
		removeUserSignIn(ctx, t, world, server.Id(binding.ClientId))
		if err := page.await(ctx, func() bool {
			reply := page.Call(ctx, t, "again", "admissionStatus")
			return !reply.Ok || reply.Admission == nil || reply.Admission.State != "admitted"
		}); err != nil {
			t.Fatalf("the browser still shows itself admitted after Sam revoked it: %v\n%s", err, page.diagnosis())
		}
		if reply := page.Request(ctx, t, "again", "app_sessions", nil); reply.Ok {
			t.Errorf("a revoked browser lists Sam's chats: %s", reply.raw)
		}

		capture := world.World.T3().Net().Capture()
		closing.Plant(capture, "question", self.asked)
		closing.Plant(capture, "answer", self.said)
		closing.Screens().Reads(world.Laptop.Name, "the browser's chat", func(context.Context) (string, error) { return onLaptop() })
		closing.Screens().Says(world.Laptop.Name, "the browser's chat", self.asked, self.said)
		closing.Effects().Did("question in the record", self.asked)
		closing.Effects().Read("question in the record", func(context.Context) ([]string, error) {
			shown, err := onLaptop()
			return slices.Repeat([]string{self.asked}, strings.Count(shown, self.asked)), err
		})
		closing.leaveOut("the network's log is on the NAS's `ur` alone, which verified it, and the laptop reads the chat back from it", sidecartest.CaseCheckRecord)
		closing.keepsItsOwnStore(world.Network, []sidecar.Id{self.id, world.Nas.Binding.SidecarId, world.Laptop.Binding.SidecarId})
		ledger := closing.transferLedger(world.Network)
		ledger.MovesNothing(sidecar.QuotaMeterEvs+" "+world.Network.Name, world.Network.Name)
		ledger.DrawsAtMost(sidecar.QuotaMeterRelay+" "+world.Network.Name, world.Network.Name, closing.settings.RelayMostByteCount)
		closing.finish(ctx, t)
		run.Complete()
	})
}
