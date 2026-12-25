//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-3 on Community: Sam's NAS holds her network's store, and her laptop, phone and a new tablet use it over
// `evs/store` (FS-129, FS-130, FS-140, FS-149).
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/pushservice"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	// the file both devices change, one each device adds, one only the laptop read and one only the phone read
	home3Plan       = "plan.md"
	home3PhoneList  = "phone-list.md"
	home3LaptopList = "laptop-list.md"
	home3LaptopOnly = "laptop-only.md"
	home3PhoneOnly  = "phone-only.md"
	home3Asleep     = "while-you-slept.md"
	home3Restarted  = "after-the-restart.md"
	// past the 45 seconds a peer may be silent and the dial after them, and past the 30 seconds between a device's dials
	// of a holder that was away
	home3Redial = 90 * time.Second
	// how long a push's window lets the phone work
	home3Window = 25 * time.Second
	// the lines of a file too large to travel inside its commit, which a device has only once it opened it
	home3LineCount = 6000
	// where the seed may restart the NAS once more
	home3Cuts = 3
)

// The vendor's whole body for one wake: a class and a version.
var home3WakeBody = regexp.MustCompile(`^\{"aps":\{"content-available":1\},"t":"evs","v":[0-9]+\}$`)

// Sam's NAS, which holds the network's store, with her laptop and phone on it and a repo each may write.
type home3Store struct {
	world  *userVariantWorld
	run    *userVariantRun
	laptop *userVariantNative
	repoId *sdk.Id
}

// What the laptop's agent reads of a file.
type home3File struct {
	Version  uint64 `json:"version"`
	SignerId string `json:"signer_id"`
	Content  string `json:"content"`
	State    string `json:"state"`
	// the content came between the markers of data nobody vouches for, which Content is then without: what waits for
	// the NAS, and what an agent wrote through `ur mcp` in no harness session, whose run reads tainted
	fenced bool
}

// The settings of a store world, opened later one device at a time.
func home3Settings() *userVariantSettings {
	settings := DefaultUserVariantSettings(userVariantStore)
	settings.Phone, settings.Laptop = false, false
	// a sleeping phone is woken
	settings.Configure = append(settings.Configure, func(world *WorldSettings) {
		world.SidecarYamlLines = append(world.SidecarYamlLines, "  wake: {enabled: true}")
	})
	return settings
}

// Sam's laptop and phone while each holds an island of its own.
func openHome3Islands(ctx context.Context, t testing.TB, world *userVariantWorld) {
	t.Helper()
	world.Laptop = world.openNative(ctx, t, userVariantLaptop)
	world.Laptop.AwaitStorage(ctx, t, sidecar.StorageModeIsland)
	phone := world.NewPhone(ctx, t)
	enrollUserSdkPhone(ctx, t, phone)
	core := phone.app.Core()
	if _, err := core.ConfigFollower().WaitStanding(ctx); err != nil {
		t.Fatalf("the phone's own island did not stand: %v", err)
	}
	if mode := core.StorageMode(); mode != sidecar.StorageModeIsland {
		t.Fatalf("a phone with no store indexer keeps its files on %s", mode)
	}
}

// Sam opens the app on her NAS and picks it as her store indexer.
func designateHome3Nas(ctx context.Context, t testing.TB, world *userVariantWorld) {
	t.Helper()
	world.OpenNasIsland(ctx, t)
	app := openHomeDesktop(ctx, t, world.Nas)
	nasId, err := sdk.ParseId(world.Nas.Binding.SidecarId.String())
	if err != nil {
		t.Fatal(err)
	}
	userVariantResult(ctx, t, "pick the NAS as the store indexer", func(callback sdk.SidecarResultCallback) {
		app.Storage().SetStoreIndexer(nasId, nil, callback)
	})
	world.Nas.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
}

// The phone finds the store by itself and joins it: both devices show one number.
func joinHome3Phone(ctx context.Context, t testing.TB, world *userVariantWorld) {
	t.Helper()
	world.JoinApp(ctx, t, world.Phone)
	world.StandPhone(ctx, t)
}

// A repo Sam makes on her phone, which each of her devices may write, and the NAS's name on every screen.
func newHome3Store(ctx context.Context, t testing.TB, world *userVariantWorld, run *userVariantRun, name string) *home3Store {
	t.Helper()
	repoId, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
		world.Phone.app.GetEvs().CreateRepo("general", name, false, callback)
	}))
	if err != nil {
		t.Fatal(err)
	}
	world.Grant(ctx, t, repoId, world.Network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	world.Laptop.AwaitConfig(ctx, t, world.NameDevice(ctx, t, world.Nas.Binding.SidecarId, "nas"))
	return &home3Store{world: world, run: run, laptop: world.Laptop, repoId: repoId}
}

func (self *home3Store) core() *sidecar.Sidecar {
	return self.world.Phone.app.Core()
}

func (self *home3Store) repo(core *sidecar.Sidecar) *sidecar.EvsRepo {
	return core.EvsClient().Repo(sidecar.Id(self.repoId.Bytes()))
}

// What app shows of path now. A refusal is an answer.
func (self *home3Store) open(ctx context.Context, t testing.TB, app *sdk.Sidecar, path string) *sdk.SidecarBytes {
	t.Helper()
	file := homeAnswer(ctx, t, "open "+path+" in the app", func(callback connect.ApiCallback[*sdk.SidecarBytes]) {
		app.GetEvs().ReadHead(self.repoId, path, callback)
	})
	if file == nil {
		t.Fatalf("the app answered nothing for %s", path)
	}
	return file
}

// Waits until app shows path with text.
func (self *home3Store) awaitOpen(ctx context.Context, t testing.TB, app *sdk.Sidecar, path string, text string) *sdk.SidecarBytes {
	t.Helper()
	var file *sdk.SidecarBytes
	defer func() {
		if t.Failed() && file != nil {
			t.Logf("the app shows %s as ok %t, %q, %s %s", path, file.Ok, file.Data, file.Code, file.Message)
		}
	}()
	awaitPassiveVaultWithinT3(t, ctx, home3Redial, path+" in the app", func(ctx context.Context) (bool, error) {
		file = self.open(ctx, t, app, path)
		return file.Ok && string(file.Data) == text, nil
	})
	return file
}

// Sam saves text on her phone, which answers "queued" for a change that waits.
func (self *home3Store) save(ctx context.Context, t testing.TB, path string, text string) string {
	t.Helper()
	return userVariantResult(ctx, t, "save "+path+" on the phone", func(callback sdk.SidecarResultCallback) {
		self.world.Phone.app.GetEvs().Write(self.repoId, path, []byte(text), "", callback)
	})
}

// What the agent on native reads of path, or its refusal.
func (self *home3Store) read(ctx context.Context, t testing.TB, native *userVariantNative, path string) (*home3File, *userStartSelectionMcpError) {
	t.Helper()
	file := &home3File{}
	refusal, err := callUserStartSelectionMcp(ctx, native.s5NativeUr, native.dir, "evs_read", map[string]any{"repo": self.repoId.String(), "path": path}, file)
	if err != nil {
		// a wait that ended, or ends the call as it ends, says itself what it waited for
		if ctx.Err() != nil {
			return file, &userStartSelectionMcpError{Message: err.Error()}
		}
		t.Fatalf("evs_read on the %s: %v", native.Name, err)
	}
	if fenced, ok := strings.CutPrefix(file.Content, sidecar.HarnessUntrustedBegin+"\n"); ok {
		file.Content, file.fenced = strings.CutSuffix(fenced, "\n"+sidecar.HarnessUntrustedEnd)
	}
	return file, refusal
}

// Waits until the agent on native reads path with text.
func (self *home3Store) awaitRead(ctx context.Context, t testing.TB, native *userVariantNative, path string, text string) *home3File {
	t.Helper()
	var file *home3File
	var refusal, answered *userStartSelectionMcpError
	defer func() {
		if t.Failed() {
			t.Logf("the %s reads %s as %+v, %+v, and before the wait ended %+v\n%s", native.Name, path, file, refusal, answered, native.recentLogs())
		}
	}()
	awaitPassiveVaultWithinT3(t, ctx, home3Redial, path+" on the "+native.Name, func(ctx context.Context) (bool, error) {
		file, refusal = self.read(ctx, t, native, path)
		if ctx.Err() == nil {
			answered = refusal
		}
		return refusal == nil && file.Content == text, nil
	})
	return file
}

// The agent on native writes path over base, and answers "written" or, for a change that waits, "queued".
func (self *home3Store) write(ctx context.Context, t testing.TB, native *userVariantNative, path string, text string, base uint64) string {
	t.Helper()
	var wrote struct {
		Status string `json:"status"`
	}
	callHomeMcp(ctx, t, native, "evs_write", map[string]any{"repo": self.repoId.String(), "path": path, "content": text, "base_version": base}, &wrote)
	return wrote.Status
}

// The NAS is unplugged, and both devices learn it: a fresh read is answered by the store's holder alone, and an agent's
// read tries the holder before the device's own copy.
func (self *home3Store) unplug(ctx context.Context, t testing.TB) {
	t.Helper()
	self.world.Nas.Stop()
	repo := self.repo(self.core())
	awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the phone to learn that the NAS is off", func(ctx context.Context) (bool, error) {
		_, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: home3Plan, Fresh: true, NoWait: true}, io.Discard)
		if err == nil {
			return false, errors.New("a store on a device that is off answered a fresh read")
		}
		return errors.Is(err, sidecar.ErrEvsHolderOffline), nil
	})
	awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the laptop to learn that the NAS is off", func(ctx context.Context) (bool, error) {
		// a call may still go out on a stream the NAS left, and end with its own limit
		_, _ = callUserStartSelectionMcp(ctx, self.laptop.s5NativeUr, self.laptop.dir, "evs_read",
			map[string]any{"repo": self.repoId.String(), "path": home3Plan}, &home3File{})
		words, err := self.laptop.run(ctx, "storage", "status")
		return err == nil && strings.Contains(words, ", offline"), nil
	})
}

// The NAS is on again and holds the store.
func (self *home3Store) plugIn(ctx context.Context, t testing.TB) {
	t.Helper()
	self.world.Nas.Start(ctx, t)
	self.world.Nas.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
}

// With chaos, the NAS restarts once more, where the seed picks.
func (self *home3Store) cut(ctx context.Context, t testing.TB, at uint64) {
	t.Helper()
	if !self.run.Chaos || self.run.Seed%home3Cuts != at {
		return
	}
	self.unplug(ctx, t)
	self.plugIn(ctx, t)
	self.run.AddFaults(1)
}

// Waits until the laptop's changes reached the NAS, or false once they wait at a NAS that says it is full, which takes
// them when it has room again.
func (self *home3Store) deliveredOrFull(ctx context.Context, t testing.TB) bool {
	t.Helper()
	delivered := false
	awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the laptop's changes to reach the NAS, or the NAS to be full", func(ctx context.Context) (bool, error) {
		words, err := self.laptop.run(ctx, "storage", "status")
		if err != nil || !strings.Contains(words, ", online") {
			return false, nil
		}
		delivered = !strings.Contains(words, "queued:")
		return delivered || strings.Contains(words, "Storage full on "), nil
	})
	return delivered
}

// Waits until neither the phone nor the laptop has a change waiting.
func (self *home3Store) delivered(ctx context.Context, t testing.TB) {
	t.Helper()
	awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the phone's changes to reach the NAS", func(context.Context) (bool, error) {
		return self.core().EvsClient().QueueCount() == 0, nil
	})
	last := ""
	defer func() {
		if t.Failed() {
			t.Logf("the laptop's storage status: %s", last)
		}
	}()
	awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the laptop's changes to reach the NAS", func(ctx context.Context) (bool, error) {
		words, err := self.laptop.run(ctx, "storage", "status")
		last = words
		return err == nil && strings.Contains(words, ", online") && !strings.Contains(words, "queued:"), nil
	})
}

// The phone's app hears of a change the laptop made, which shows that its subscription at the NAS stands.
func (self *home3Store) awaitNotice(ctx context.Context, t testing.TB, changes userStoreRepoChanges) {
	t.Helper()
	for {
		select {
		case notice := <-changes:
			if signerId := notice.change.SignerSidecarId; signerId != nil && signerId.String() == self.laptop.Binding.SidecarId.String() {
				return
			}
		case <-ctx.Done():
			t.Fatalf("the phone heard of no change of the laptop's: %v", ctx.Err())
		}
	}
}

// Each version of path at the store, newest first, as the phone verifies them.
func (self *home3Store) history(ctx context.Context, t testing.TB, path string) []*sidecar.EvsHistoryVersion {
	t.Helper()
	history, err := self.repo(self.core()).History(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true})
	if err != nil {
		t.Fatalf("the history of %s: %v", path, err)
	}
	return history.Versions
}

// The migration bar's kind in the app once it has read one.
func home3Bar(ctx context.Context, t testing.TB, app *sdk.Sidecar) *home3BarLine {
	t.Helper()
	line := &home3BarLine{}
	awaitPassiveVaultT3(t, ctx, "the app's migration bar", func(context.Context) (bool, error) {
		text := app.Storage().Bar()
		if text == "" {
			return false, nil
		}
		return true, json.Unmarshal([]byte(text), line)
	})
	return line
}

// Waits until app's bar says that what the device keeps waits to move to the NAS, by its name.
func awaitHome3Waiting(ctx context.Context, t testing.TB, app *sdk.Sidecar, device string) *home3BarLine {
	t.Helper()
	var bar *home3BarLine
	defer func() {
		if t.Failed() {
			t.Logf("the %s's migration bar reads %+v", device, bar)
		}
	}()
	awaitPassiveVaultT3(t, ctx, "the "+device+"'s migration bar", func(ctx context.Context) (bool, error) {
		// the wizard's list, opened again, which names the NAS once the device has read its name
		home4Migrations(ctx, t, app)
		bar = home3Bar(ctx, t, app)
		return bar.Kind == "waiting" && bar.DestinationName == "nas", nil
	})
	return bar
}

// Whether a move lists repoId, with what it holds and none of it moved, and beside it no more than the device's list of
// what listens on it.
func home3Waits(migration *sdk.SidecarMigration, repoId *sdk.Id) bool {
	found := false
	for i := range migration.Repos.Len() {
		repo := migration.Repos.Get(i)
		switch {
		case repo.RepoId != nil && repo.RepoId.String() == repoId.String():
			found = 0 < repo.ByteCount && !repo.Finished
		case repo.Kind != protocol.RepoKind_REPO_KIND_LISTENERS.String():
			return false
		}
	}
	return found
}

// The bar's one line (ST1), as the app is given it.
type home3BarLine struct {
	Kind            string `json:"kind"`
	RepoCount       int64  `json:"repos"`
	ByteCount       int64  `json:"bytes"`
	HolderName      string `json:"holder_name"`
	DestinationName string `json:"destination_name"`
}

// The phone sleeps with its push token registered, the laptop writes, and one wake with nothing in it brings the phone
// to the NAS for the change, inside the push's window.
func (self *home3Store) wakePhone(ctx context.Context, t testing.TB, closing *caseClose, text string) {
	t.Helper()
	world, app := self.world, self.world.Phone.app
	host, identity := world.World.T3().Host(), app.Core().Identity()
	phone := &userLifeWakePhone{
		userRecordApprovalWake: &userRecordApprovalWake{
			redis: host.Redis, clientId: connect.Id(identity.ClientId), settled: make(chan *pushservice.WakeSettled, 64),
			vendor: newCaseWakeVendor(world.World, sdk.SidecarPushPlatformApns),
		},
		phone: world.Phone, platform: sdk.SidecarPushPlatformApns, sidecarId: identity.SidecarId,
	}
	phone.setToken(ctx, t, "fixture-home3-"+sidecar.NewId().String())
	sender := startUserLifeWakeSender(ctx, t, world.World, phone)
	defer sender.Close()

	awaitPaused := func(paused bool) {
		t.Helper()
		awaitPassiveVaultT3(t, ctx, "the app to read paused="+strconv.FormatBool(paused), func(context.Context) (bool, error) {
			return app.GetPaused() == paused, nil
		})
	}
	app.SetForeground(false)
	awaitPaused(true)
	// the system lets the app end its work, its stream to the NAS too, before it takes the network from it
	awaitUserSdkState(ctx, t, app, sidecar.SidecarStateOffline, "")
	world.Ingress.SetOffline(userVariantPhone, true)
	before := len(phone.vendor.Submissions())
	if status := self.write(ctx, t, self.laptop, home3Asleep, text, 0); status != "written" {
		t.Fatalf("the laptop's write beside the NAS is %s", status)
	}
	// the write moves more than one ref of the repo, and a hint in the window of the one wake settles as part of it
	late := time.After(home3Redial)
	for sent := false; !sent; {
		select {
		case settled := <-phone.settled:
			sent = settled.Result == pushservice.WakeSettledSent
			if settled.TopicClass != "evs" || !sent && settled.Result != pushservice.WakeSettledCoalesced {
				t.Fatalf("the phone's wake settled as %+v", settled)
			}
		case <-late:
			t.Fatalf("no wake reached the sleeping phone; the NAS asked api %d times", len(world.Ingress.Calls(userVariantNas, "api", "/sidecar/hint")))
		}
	}
	wakes := phone.vendor.Submissions()[before:]
	for _, wake := range wakes {
		if wake.Token != phone.token || !home3WakeBody.Match(wake.Body) {
			t.Errorf("the phone's vendor was sent %q", wake.Body)
		}
	}
	if len(wakes) != 1 {
		t.Errorf("one change woke the phone %d times", len(wakes))
	}
	if calls := world.Ingress.Calls(userVariantNas, "api", "/sidecar/hint"); len(calls) == 0 {
		t.Error("the wake did not come from the device that holds the store")
	}

	world.Ingress.SetOffline(userVariantPhone, false)
	ended := make(chan error, 1)
	app.RunWindow(sidecar.SidecarWindowWake, home3Window.Milliseconds(), s12SdkCallback(func(result *sdk.SidecarResult, err error) {
		if err == nil && (result == nil || !result.Ok) {
			err = fmt.Errorf("the app refused the push's window: %+v", result)
		}
		ended <- err
	}))
	file := self.awaitOpen(ctx, t, app, home3Asleep, text)
	closing.Screens().Showed("phone", home3Asleep, string(file.Data))
	closing.Screens().Says("phone", home3Asleep, text)
	select {
	case err := <-ended:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatalf("the push's window did not end: %v", ctx.Err())
	}
	app.SetForeground(true)
	awaitPaused(false)
	awaitUserSdkState(ctx, t, app, sidecar.SidecarStateOnline, "")
}

// HOME-3, "Add a store indexer". Sam makes her NAS the store indexer in the app; her laptop and phone find it, each
// shows the number the NAS shows, and they use its store. The laptop writes, and the sleeping phone is woken and reads.
// With the NAS unplugged both change the same file and one more each, and see what waits for it; back on, it takes each
// change once and in order, and settles the shared file as it does online. A tablet she adds then reads everything.
func TestE2eUserHome3(t *testing.T) {
	run := newUserVariantRun(t, "HOME-3", userVariantStore)
	closing := newCaseClose(t, "HOME-3", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := home3Settings()
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		openHome3Islands(ctx, t, world)
		designateHome3Nas(ctx, t, world)
		world.JoinNative(ctx, t, world.Laptop)
		joinHome3Phone(ctx, t, world)
		store := newHome3Store(ctx, t, world, run, privacy.Capture.CanaryText("repo name"))
		app, laptop, core := world.Phone.app, world.Laptop, store.core()
		phoneId, laptopId := core.Identity().SidecarId, laptop.Binding.SidecarId

		// each device reads what the other wrote, but for one file each has not opened
		plan := privacy.Capture.CanaryText("the plan") + "\n"
		store.save(ctx, t, home3Plan, plan)
		base := store.awaitRead(ctx, t, laptop, home3Plan, plan)
		if base.SignerId != phoneId.String() {
			t.Errorf("the laptop reads the phone's plan as signed by %s", base.SignerId)
		}
		laptopOnly := privacy.Capture.CanaryText("the laptop's own file") + "\n" + strings.Repeat("A line of the laptop's file.\n", home3LineCount)
		phoneOnly := privacy.Capture.CanaryText("the phone's own file") + "\n" + strings.Repeat("A line of the phone's file.\n", home3LineCount)
		changes := make(userStoreRepoChanges, 256)
		listen := app.GetEvs().AddRepoChangeListener(store.repoId, changes)
		defer listen.Close()
		// the app subscribes on its own time; this one answers once the NAS holds the subscription
		if _, err := store.repo(core).Subscribe(ctx, &sidecar.EvsSubscribeArgs{RefName: sidecar.EvsMainRefName}); err != nil {
			t.Fatalf("subscribe the phone to its repo: %v", err)
		}
		if status := store.write(ctx, t, laptop, home3LaptopOnly, laptopOnly, 0); status != "written" {
			t.Fatalf("a write with the NAS on is %s", status)
		}
		store.awaitNotice(ctx, t, changes)
		store.save(ctx, t, home3PhoneOnly, phoneOnly)
		store.cut(ctx, t, 0)

		asleep := privacy.Capture.CanaryText("written while the phone slept") + "\n"
		store.wakePhone(ctx, t, closing, asleep)
		store.awaitOpen(ctx, t, app, home3Plan, plan)
		store.cut(ctx, t, 1)

		// unplugged: each device edits the plan and adds a list, and says what waits
		store.unplug(ctx, t)
		phonePlan, laptopPlan := plan+privacy.Capture.CanaryText("the phone's line")+"\n", plan+privacy.Capture.CanaryText("the laptop's line")+"\n"
		phoneList, laptopList := privacy.Capture.CanaryText("the phone's list")+"\n", privacy.Capture.CanaryText("the laptop's list")+"\n"
		if value := store.save(ctx, t, home3PhoneList, phoneList); value != "queued" {
			t.Errorf("with the NAS off the phone's list is saved as %q", value)
		}
		if value := store.save(ctx, t, home3Plan, phonePlan); value != "queued" {
			t.Errorf("with the NAS off the phone's plan is saved as %q", value)
		}
		if status := store.write(ctx, t, laptop, home3LaptopList, laptopList, 0); status != "queued" {
			t.Errorf("with the NAS off the laptop's list is %s", status)
		}
		if status := store.write(ctx, t, laptop, home3Plan, laptopPlan, base.Version); status != "queued" {
			t.Errorf("with the NAS off the laptop's plan is %s", status)
		}
		store.checkWaiting(ctx, t, closing)

		// each still opens what it had and its own changes, and says where the rest is
		if file := store.open(ctx, t, app, home3Plan); !file.Ok || !file.Queued || string(file.Data) != phonePlan {
			t.Errorf("with the NAS off the phone shows its plan as %+v", file)
		}
		if file := store.open(ctx, t, app, home3Asleep); !file.Ok || string(file.Data) != asleep {
			t.Errorf("with the NAS off the phone shows what it had read as %+v", file)
		}
		if file, refusal := store.read(ctx, t, laptop, home3Plan); refusal != nil || file.Content != laptopPlan || file.State != "queued" || !file.fenced {
			t.Errorf("with the NAS off the laptop reads its plan as %+v, %+v", file, refusal)
		}
		if file := store.open(ctx, t, app, home3LaptopOnly); file.Ok || file.Code != "EVS_HOLDER_OFFLINE" || file.Message != "nas" {
			t.Errorf("with the NAS off the phone answers a file it never read %+v", file)
		}
		if file, refusal := store.read(ctx, t, laptop, home3PhoneOnly); refusal == nil || !strings.Contains(string(refusal.Data)+refusal.Message, "nas") {
			t.Errorf("with the NAS off the laptop answers a file it never read %+v, %+v", file, refusal)
		}

		// the laptop is switched off and on while the NAS is still away, which has not told it since what its network's log
		// says: what waited waits on, and it takes one more change
		laptop.Stop()
		laptop.Start(ctx, t)
		restarted := privacy.Capture.CanaryText("written after the laptop's restart") + "\n"
		if status := store.write(ctx, t, laptop, home3Restarted, restarted, 0); status != "queued" {
			t.Errorf("with the NAS off the restarted laptop's new file is %s", status)
		}
		// its agents read on too, though it can't ask the NAS which model policy holds: its cache knows
		if file, refusal := store.read(ctx, t, laptop, home3Plan); refusal != nil || file.Content != laptopPlan || file.State != "queued" || !file.fenced {
			t.Errorf("with the NAS off the restarted laptop reads its plan as %+v, %+v\n%s", file, refusal, laptop.recentLog())
		}
		if file, refusal := store.read(ctx, t, laptop, home3PhoneOnly); refusal == nil || !strings.Contains(string(refusal.Data)+refusal.Message, "nas") {
			t.Errorf("with the NAS off the restarted laptop answers a file it never read %+v, %+v\n%s", file, refusal, laptop.recentLog())
		}
		if words, err := laptop.run(ctx, "storage", "status"); err != nil || !strings.Contains(words, "changes waiting for nas") {
			t.Errorf("with the NAS off the restarted laptop's ur storage status says %q, %v", words, err)
		}

		// back on: each change lands once and in order, and the plan settles as two edits of one version do online
		store.plugIn(ctx, t)
		store.delivered(ctx, t)
		winner, versions := store.settled(ctx, t)
		store.cut(ctx, t, 2)

		// the device whose edit lost reads the other's and adds its own
		merged, loserName := phonePlan+laptopPlan[len(plan):], "laptop"
		if winner == phoneId {
			file := store.awaitRead(ctx, t, laptop, home3Plan, phonePlan)
			if status := store.write(ctx, t, laptop, home3Plan, merged, file.Version); status != "written" {
				t.Fatalf("the laptop's merged plan is %s", status)
			}
		} else {
			loserName, merged = "phone", laptopPlan+phonePlan[len(plan):]
			store.awaitOpen(ctx, t, app, home3Plan, laptopPlan)
			store.save(ctx, t, home3Plan, merged)
		}
		store.awaitOpen(ctx, t, app, home3Plan, merged)
		store.awaitRead(ctx, t, laptop, home3Plan, merged)

		// a new tablet finds the store too, and reads every file
		tablet := world.AddPhone(ctx, t).app
		texts := map[string]string{
			home3Plan: merged, home3PhoneList: phoneList, home3LaptopList: laptopList, home3LaptopOnly: laptopOnly, home3PhoneOnly: phoneOnly, home3Asleep: asleep,
			home3Restarted: restarted,
		}
		for path, text := range texts {
			store.awaitOpen(ctx, t, tablet, path, text)
			store.awaitOpen(ctx, t, app, path, text)
			store.awaitRead(ctx, t, laptop, path, text)
		}

		store.serversHoldNothing(ctx, t)
		privacy.Check(ctx, t)
		capture := world.World.T3().Net().Capture()
		for path, text := range texts {
			closing.Plant(capture, path, text)
		}
		for path, text := range texts {
			closing.Screens().Reads("tablet", path, func(ctx context.Context) (string, error) {
				var content strings.Builder
				_, err := store.repo(tablet.Core()).ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &content)
				return content.String(), err
			})
			closing.Screens().Says("tablet", path, text)
		}
		repo := store.repo(core)
		winnerPlan := laptopPlan
		names := map[sidecar.Id]string{world.Nas.Binding.SidecarId: "nas", phoneId: "phone", laptopId: "laptop", tablet.Core().Identity().SidecarId: "tablet"}
		if winner == phoneId {
			winnerPlan = phonePlan
		}
		if versions != 2 {
			t.Errorf("two edits of one version left the plan with %d versions", versions)
		}
		closing.expect(&caseNetwork{
			network: world.Network, client: core.ConfigFollower().Client(), community: true, deviceNames: names,
			files: []*caseRepoFile{
				{repo: repo, path: home3Plan, versions: []*caseFileWrite{
					{deviceName: "phone", byteCount: len(plan)}, {deviceName: names[winner], byteCount: len(winnerPlan)}, {deviceName: loserName, byteCount: len(merged)},
				}},
				{repo: repo, path: home3PhoneList, versions: []*caseFileWrite{{deviceName: "phone", byteCount: len(phoneList)}}},
				{repo: repo, path: home3LaptopList, versions: []*caseFileWrite{{deviceName: "laptop", byteCount: len(laptopList)}}},
				{repo: repo, path: home3LaptopOnly, versions: []*caseFileWrite{{deviceName: "laptop", byteCount: len(laptopOnly)}}},
				{repo: repo, path: home3PhoneOnly, versions: []*caseFileWrite{{deviceName: "phone", byteCount: len(phoneOnly)}}},
				{repo: repo, path: home3Asleep, versions: []*caseFileWrite{{deviceName: "laptop", byteCount: len(asleep)}}},
				{repo: repo, path: home3Restarted, versions: []*caseFileWrite{{deviceName: "laptop", byteCount: len(restarted)}}},
			},
			statements: []string{"indexer_set by nas", "sidecar_admit by nas", "sidecar_admit by nas", "repo_create by phone", "repo_grant by phone", "sidecar_admit by nas"},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Logs each change that waits on the phone.
func (self *home3Store) logWaiting(t testing.TB) {
	t.Helper()
	entries, err := self.core().EvsClient().QueueWaiting(false)
	if err != nil {
		t.Logf("list what waits on the phone: %v", err)
	}
	for _, entry := range entries {
		t.Logf("waiting on the phone: a %s change of repo %s, Sam's own %t, at %q", entry.Kind, entry.RepoId, entry.RepoId == sidecar.Id(self.repoId.Bytes()), entry.Paths)
	}
}

// Both devices say two changes wait for nas, which is away, and neither shows the migration bar.
func (self *home3Store) checkWaiting(ctx context.Context, t testing.TB, closing *caseClose) {
	t.Helper()
	app := self.world.Phone.app
	status := homeStorageStatus(ctx, t, app)
	if status.Mode != string(sidecar.StorageModeNetwork) || status.HolderThis || status.Holder != "nas" || status.HolderReachable || status.QueuedCount != 2 ||
		status.HolderId == nil || status.HolderId.String() != self.world.Nas.Binding.SidecarId.String() || status.MigrationPending || status.MigrationCount != 0 {
		t.Errorf("with the NAS off the phone's storage screen reads %+v", status)
	}
	if queue, err := self.core().EvsClient().QueueStatus(); err != nil || queue.Text != "2 changes waiting for nas" {
		t.Errorf("with the NAS off the phone's sync status is %+v, %v", queue, err)
		self.logWaiting(t)
	} else {
		closing.Screens().Showed("phone", "sync status", queue.Text)
		closing.Screens().Says("phone", "sync status", "2 changes waiting for nas")
	}
	if bar := home3Bar(ctx, t, app); bar.Kind != "none" {
		t.Errorf("changes that wait for the NAS raise the migration bar %+v", bar)
	}
	words, err := self.laptop.run(ctx, "storage", "status")
	if err != nil || !strings.Contains(words, "On nas, your store indexer.") || !strings.Contains(words, ", offline") ||
		!strings.Contains(words, "2 changes waiting for nas") || strings.Contains(words, "migrations:") {
		t.Errorf("with the NAS off ur storage status says %q, %v", words, err)
	}
	closing.Screens().Showed("laptop", "storage status", words)
	closing.Screens().Says("laptop", "storage status", "2 changes waiting for nas")
}

// Each device's new file is at the store once, and the plan has one of the two edits. The device whose edit landed made
// it after its list, and its commits keep that order; the other's edit ended as a conflict, as it would online. Answers
// who won and the plan's count of versions.
func (self *home3Store) settled(ctx context.Context, t testing.TB) (sidecar.Id, int) {
	t.Helper()
	phoneId, laptopId := self.core().Identity().SidecarId, self.laptop.Binding.SidecarId
	plan := self.history(ctx, t, home3Plan)
	if len(plan) == 0 {
		t.Fatal("the plan has no history")
	}
	last := plan[0]
	if last.SignerSidecarId != phoneId && last.SignerSidecarId != laptopId || len(plan) == 1 {
		t.Fatalf("no edit made with the NAS off landed: %+v", plan)
	}
	lists := map[sidecar.Id]string{phoneId: home3PhoneList, laptopId: home3LaptopList}
	for signerId, path := range lists {
		rows := self.history(ctx, t, path)
		if len(rows) != 1 || rows[0].SignerSidecarId != signerId {
			t.Fatalf("%s landed as %+v", path, rows)
		}
		if signerId == last.SignerSidecarId && last.CommitVersion <= rows[0].CommitVersion {
			t.Errorf("%s was changed first and landed at %d, after the plan at %d", path, rows[0].CommitVersion, last.CommitVersion)
		}
	}
	conflicts := 0
	if last.SignerSidecarId != phoneId {
		conflicts = 1
	}
	if queue, err := self.core().EvsClient().QueueStatus(); err != nil || queue.Conflicts != conflicts || queue.Refused != 0 {
		t.Errorf("the phone's changes ended as %+v, %v, with %d in conflict expected", queue, err, conflicts)
	}
	return last.SignerSidecarId, len(plan)
}

// api keeps no log of the network and the hosted services were asked for nothing of it: its devices reached the store
// over contracts between themselves.
func (self *home3Store) serversHoldNothing(ctx context.Context, t testing.TB) {
	t.Helper()
	world := self.world
	if calls := append(world.Ingress.Calls("", "evs", ""), world.Ingress.Calls("", "gkm", "")...); len(calls) != 0 {
		t.Errorf("a network whose store is on a NAS asked the hosted services: %+v", calls)
	}
	if calls := world.Ingress.Calls("", "api", "/network/config"); len(calls) != 0 {
		t.Errorf("a network whose log is on a NAS asked api for it: %+v", calls)
	}
	if tip := world.HostedTip(ctx, t); tip != 0 {
		t.Errorf("api holds a log to %d", tip)
	}
	contracts, err := itBridgeRelayedContracts(ctx, server.Id(world.Network.NetworkId))
	if err != nil {
		t.Fatal(err)
	}
	direct := 0
	for _, contract := range contracts {
		if contract.StreamBound {
			direct++
		}
	}
	// owner decision 296: a sidecar opens no direct path to another until the owner turns those on
	if len(contracts) == 0 || direct != 0 {
		t.Errorf("the devices reached the store over %d relayed and %d direct contracts", len(contracts)-direct, direct)
	}
}

// The store world of HOME-3's Also cases: the NAS holds the store, and the laptop and phone use it.
func openHome3World(t testing.TB, closing *caseClose) *userVariantWorld {
	t.Helper()
	settings := DefaultUserVariantSettings(userVariantStore)
	settings.Configure = append(settings.Configure, closing.join)
	return newUserVariantWorld(t, settings)
}

// Opens path in device's app, which shows text. The close then wants the first line of it on that screen and nowhere
// the servers see.
func (self *home3Store) shows(ctx context.Context, t testing.TB, closing *caseClose, device string, app *sdk.Sidecar, path string, text string) {
	t.Helper()
	line, _, _ := strings.Cut(text, "\n")
	closing.Plant(closing.currentCapture(), path, line)
	file := self.awaitOpen(ctx, t, app, path, text)
	closing.Screens().Showed(device, path, string(file.Data))
	closing.Screens().Says(device, path, line)
}

// The files a device of Sam's wrote into the repo, one version each, as the shared close reads them.
func (self *home3Store) caseFiles(deviceName string, files map[string]string) []*caseRepoFile {
	written := []*caseRepoFile{}
	for _, path := range slices.Sorted(maps.Keys(files)) {
		written = append(written, &caseRepoFile{repo: self.repo(self.core()), path: path, versions: []*caseFileWrite{{deviceName: deviceName, byteCount: len(files[path])}}})
	}
	return written
}

// The network of HOME-3's and HOME-4's cases at their end, whose store is on the NAS, by the phone's own reading of it.
func (self *home3Store) caseNetwork(files []*caseRepoFile, statements ...string) *caseNetwork {
	world, core := self.world, self.core()
	return &caseNetwork{
		network: world.Network, client: core.ConfigFollower().Client(), community: true, files: files, statements: statements,
		deviceNames: map[sidecar.Id]string{world.Nas.Binding.SidecarId: "nas", self.laptop.Binding.SidecarId: "laptop", core.Identity().SidecarId: "phone"},
	}
}

// HOME-3 with the phone's VPN on. Sam's phone enforces its own store's log until it joins the store her NAS holds. Its
// component then goes by that store's log with nothing started again: a page her laptop serves there opens on the phone,
// and the laptop's name answers.
func TestE2eUserHome3PhoneVpnFollows(t *testing.T) {
	run := newUserVariantRun(t, "HOME-3", userVariantStore)
	closing := newCaseClose(t, "HOME-3", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := home3Settings()
		settings.Configure = append(settings.Configure, closing.join, allowUserNetSaves)
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		openHome3Islands(ctx, t, world)
		laptop, networkId := world.Laptop, world.NetworkId()
		path := startNet1PhonePath(ctx, t, world)
		path.awaitEnforcing(ctx, t, networkId)

		designateHome3Nas(ctx, t, world)
		world.JoinNative(ctx, t, laptop)
		joinHome3Phone(ctx, t, world)
		world.NameDevice(ctx, t, world.Nas.Binding.SidecarId, "nas")
		laptop.AwaitConfig(ctx, t, world.NameDevice(ctx, t, laptop.Binding.SidecarId, laptop.Name))
		served := startNet1Server(ctx, t, world.World.T3().Net().Capture().CanaryText("the laptop's page in the NAS's store"))
		address := exposeNet1(ctx, t, laptop, served)
		opens := func(when string) {
			t.Helper()
			if err := s5Wait(ctx, func() error {
				openCtx, cancel := context.WithTimeout(ctx, defaultUserNetSettings().DialTimeout)
				defer cancel()
				body, err := served.get(openCtx, path.tun.DialContext, "http://"+address.String()+"/")
				if err == nil && string(body) != served.page {
					err = fmt.Errorf("the page has %d bytes that are not the laptop's", len(body))
				}
				return err
			}); err != nil {
				t.Fatalf("%s the phone opens the laptop's page: %v, with the VPN component at %+v\n%s", when, err, path.status(networkId), laptop.recentLogs())
			}
		}
		opens("in the NAS's store")
		path.awaitEnforcing(ctx, t, networkId)
		holdNet1Names(ctx, t, path.tun.DialContext, laptop.Name+"."+net1Zone(ctx, t, world.Phone), address)
		if run.Chaos {
			if world.Ingress.SetOffline(userVariantPhone, true) == 0 {
				t.Fatal("the phone had no connection for the cut to end")
			}
			world.Ingress.SetOffline(userVariantPhone, false)
			opens("after its network came back")
			run.AddFaults(1)
		}
		showUserNet(closing, userVariantPhone, "the laptop's page", served.page, served.page)
		path.close()
		closeNet1Pair(ctx, t, world, closing, []string{"delegation by phone"}, laptop)
	})
	run.Complete()
}

// HOME-3's "the NAS answers with an older or forked head". Sam puts an old copy of its disk back into the NAS, whose own
// agent then writes on: neither her laptop nor her phone shows the old version or the forked one, and both apps alarm.
func TestE2eUserHome3OlderHead(t *testing.T) {
	run := newUserVariantRun(t, "HOME-3", userVariantStore)
	closing := newCaseClose(t, "HOME-3", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		world := openHome3World(t, closing)
		ctx, cancel := world.World.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		store := newHome3Store(ctx, t, world, run, privacy.Capture.CanaryText("repo name"))
		app, desktop := world.Phone.app, openHomeDesktop(ctx, t, world.Laptop)
		alarms := map[string]*atomic.Int64{"phone": {}, "laptop": {}}
		for name, each := range map[string]*sdk.Sidecar{"phone": app, "laptop": desktop} {
			subscription := each.AddEventListener(userSdkEventListener(func(event *sdk.SidecarEvent) {
				if event.Kind == string(sidecar.SidecarEventHeadAlarm) {
					alarms[name].Add(1)
				}
			}))
			defer subscription.Close()
		}
		first, second := privacy.Capture.CanaryText("the first plan")+"\n", privacy.Capture.CanaryText("the second plan")+"\n"
		store.save(ctx, t, home3Plan, first)
		base := store.awaitRead(ctx, t, world.Laptop, home3Plan, first)

		// a copy of the NAS's disk, then the plan's next version
		nas, dir := world.Nas, world.Nas.profile.dir
		nas.Stop()
		copied := dir + ".copy"
		userVariantCleanup(t, func() { os.RemoveAll(copied) })
		if output, err := exec.CommandContext(ctx, "cp", "-a", dir, copied).CombinedOutput(); err != nil {
			t.Fatalf("copy the NAS's disk: %v\n%s", err, output)
		}
		store.plugIn(ctx, t)
		// a laptop that has not found the NAS again yet keeps the change until it has
		if status := store.write(ctx, t, world.Laptop, home3Plan, second, base.Version); status != "written" && status != "queued" {
			t.Fatalf("the laptop's second plan is %s", status)
		}
		store.delivered(ctx, t)
		store.shows(ctx, t, closing, "phone", app, home3Plan, second)
		// a write alone raises no pin: the laptop has seen a version once it reads it (§11.9)
		store.awaitRead(ctx, t, world.Laptop, home3Plan, second)
		if count := alarms["phone"].Load() + alarms["laptop"].Load(); count != 0 {
			t.Errorf("%d alarms before the old disk is in", count)
		}

		// the old disk goes in, and each device says so
		if err := closing.Surprises().Expect("the NAS comes back with an older disk, and then writes on from it",
			sidecartest.CaseSurpriseAlarm, "^"+string(sidecar.SidecarEventHeadAlarm)+`\b`, 1, 40); err != nil {
			t.Fatal(err)
		}
		nas.Stop()
		newer := dir + ".newer"
		userVariantCleanup(t, func() { os.RemoveAll(newer) })
		if err := errors.Join(os.Rename(dir, newer), os.Rename(copied, dir)); err != nil {
			t.Fatal(err)
		}
		store.plugIn(ctx, t)
		if run.Chaos {
			// the NAS goes away once more with the old disk in it
			store.unplug(ctx, t)
			store.plugIn(ctx, t)
			run.AddFaults(1)
		}
		store.refusesHead(ctx, t, "an older head", first)
		for name, count := range alarms {
			awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the "+name+"'s alarm of an older head", func(context.Context) (bool, error) {
				return 0 < count.Load(), nil
			})
		}

		// the NAS's own agent writes on from the old version: a second history from there
		forked := privacy.Capture.CanaryText("the forked plan") + "\n"
		old, refusal := store.read(ctx, t, nas, home3Plan)
		if refusal != nil || old.Content != first {
			t.Fatalf("the NAS with its old disk reads the plan as %+v, %+v", old, refusal)
		}
		if status := store.write(ctx, t, nas, home3Plan, forked, old.Version); status != "written" {
			t.Fatalf("the NAS's own write on its old disk is %s", status)
		}
		store.refusesHead(ctx, t, "a forked head", first, forked)
		if app.Core().EvsClient().QueueCount() != 0 {
			t.Error("a refused head left a change waiting on the phone")
		}
		refused := store.open(ctx, t, app, home3Plan)
		closing.Screens().Showed("phone", "the plan of a forked head", string(refused.Data)+refused.Message)
		closing.Screens().Says("phone", "the plan of a forked head", "does not extend")
		store.serversHoldNothing(ctx, t)
		privacy.Check(ctx, t)
		// no file is counted here: her devices refuse the history of the disk she put back
		closing.expect(store.caseNetwork(nil, "indexer_set by nas", "sidecar_admit by nas", "sidecar_admit by nas", "repo_create by phone", "repo_grant by phone"))
		closing.finish(ctx, t)
		run.Complete()
	})
}

// A fresh read on the phone and a read by the laptop's agent are refused, not because the NAS is away, and neither
// device shows one of texts.
func (self *home3Store) refusesHead(ctx context.Context, t testing.TB, what string, texts ...string) {
	t.Helper()
	var content strings.Builder
	var last error
	repo := self.repo(self.core())
	defer func() {
		if t.Failed() {
			t.Logf("the phone's fresh read of %s answered %q, %v", what, content.String(), last)
		}
	}()
	awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the phone to refuse "+what, func(ctx context.Context) (bool, error) {
		content.Reset()
		_, last = repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: home3Plan, Fresh: true, NoWait: true}, &content)
		if last == nil {
			return false, fmt.Errorf("the phone took %s: %q", what, content.String())
		}
		return !errors.Is(last, sidecar.ErrEvsHolderOffline) && !errors.Is(last, sidecar.ErrSocketReset), nil
	})
	file := self.open(ctx, t, self.world.Phone.app, home3Plan)
	if slices.Contains(texts, string(file.Data)) {
		t.Errorf("the phone shows the plan of %s", what)
	}

	// until the laptop reaches the NAS again its agent reads the device's own copy, as of what it read last
	var read *home3File
	var refusal *userStartSelectionMcpError
	defer func() {
		if t.Failed() {
			t.Logf("the laptop reads the plan of %s as %+v, %+v", what, read, refusal)
		}
	}()
	awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the laptop to refuse "+what, func(ctx context.Context) (bool, error) {
		read, refusal = self.read(ctx, t, self.laptop, home3Plan)
		if slices.Contains(texts, read.Content) {
			return false, fmt.Errorf("the laptop took %s: %+v", what, read)
		}
		return refusal != nil && !home3Offline(refusal), nil
	})
}

// Whether a refusal says that the store's device is away.
func home3Offline(refusal *userStartSelectionMcpError) bool {
	return strings.Contains(refusal.Message+string(refusal.Data), "EVS_HOLDER_OFFLINE")
}

// HOME-3's "the NAS's disk fills". Sam caps the store under what it holds, which refuses as a full disk does: new content
// is refused by name on each device, what is there still opens, and with room again the same change lands once.
func TestE2eUserHome3StoreFull(t *testing.T) {
	run := newUserVariantRun(t, "HOME-3", userVariantStore)
	closing := newCaseClose(t, "HOME-3", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		world := openHome3World(t, closing)
		ctx, cancel := world.World.StepContext(t.Context(), 7*time.Minute)
		defer cancel()
		store := newHome3Store(ctx, t, world, run, privacy.Capture.CanaryText("repo name"))
		app, nas := world.Phone.app, world.Nas
		plan := privacy.Capture.CanaryText("the plan") + "\n"
		store.save(ctx, t, home3Plan, plan)
		store.awaitRead(ctx, t, world.Laptop, home3Plan, plan)
		storageCap := func(size string, words string) {
			t.Helper()
			terminal := nas.Terminal(ctx, t, "storage", "cap", size)
			terminal.Await("[y/N] ")
			terminal.Answer("yes")
			if said := terminal.Finish(); !strings.Contains(said, words) {
				t.Fatalf("ur storage cap %s says %q", size, said)
			}
		}
		storageCap("1KiB", "capped at 1 KiB")
		if words, err := nas.run(ctx, "storage", "status"); err != nil || !strings.Contains(words, "Storage full on ") {
			t.Errorf("the full NAS's storage status says %q, %v", words, err)
		}

		text := privacy.Capture.CanaryText("what does not fit") + "\n"
		refused := userDecAnswer(ctx, t, "save on the phone with the NAS full", func(callback sdk.SidecarResultCallback) {
			app.GetEvs().Write(store.repoId, home3PhoneList, []byte(text), "", callback)
		})
		if refused.Ok || refused.Code != "EVS_QUOTA_LIMIT" {
			t.Errorf("a full store answered the phone %+v", refused)
		}
		closing.Screens().Showed("phone", "the list that does not fit", refused.Message)
		closing.Screens().Says("phone", "the list that does not fit", "has reached the cap set on it")
		if refusal, err := callUserStartSelectionMcp(ctx, world.Laptop.s5NativeUr, world.Laptop.dir, "evs_write",
			map[string]any{"repo": store.repoId.String(), "path": home3LaptopList, "content": text, "base_version": 0}, nil); err != nil || refusal == nil ||
			!strings.Contains(refusal.Message, "EVS_QUOTA_LIMIT") {
			t.Errorf("a full store answered the laptop %+v, %v", refusal, err)
		}
		store.awaitOpen(ctx, t, app, home3Plan, plan)
		store.awaitRead(ctx, t, world.Laptop, home3Plan, plan)
		if run.Chaos {
			// a full store keeps its cap over a restart
			store.unplug(ctx, t)
			store.plugIn(ctx, t)
			run.AddFaults(1)
			if words, err := nas.run(ctx, "storage", "status"); err != nil || !strings.Contains(words, "Storage full on ") {
				t.Errorf("the restarted NAS's storage status says %q, %v", words, err)
			}
		}

		storageCap("none", "cap lifted")
		userRecoveryWait(ctx, t, "the phone's list with room again", func() (bool, error) {
			saved := userDecAnswer(ctx, t, "save on the phone with room again", func(callback sdk.SidecarResultCallback) {
				app.GetEvs().Write(store.repoId, home3PhoneList, []byte(text), "", callback)
			})
			return saved.Ok, fmt.Errorf("it is answered %+v", saved)
		})
		store.awaitRead(ctx, t, world.Laptop, home3PhoneList, text)
		if rows := store.history(ctx, t, home3PhoneList); len(rows) != 1 {
			t.Errorf("the change refused once landed %d times", len(rows))
		}
		store.shows(ctx, t, closing, "phone", app, home3PhoneList, text)
		store.serversHoldNothing(ctx, t)
		privacy.Check(ctx, t)
		closing.expect(store.caseNetwork(store.caseFiles("phone", map[string]string{home3Plan: plan, home3PhoneList: text}), "indexer_set by nas", "sidecar_admit by nas", "sidecar_admit by nas", "repo_create by phone", "repo_grant by phone"))
		closing.finish(ctx, t)
		run.Complete()
	})
}

// HOME-3's "two devices claim the store". A desktop of Sam's makes itself a store indexer too, on a log of its own: her
// laptop and phone stay with the NAS their signed config names, on over a restart of it, and the claimant gets nothing.
func TestE2eUserHome3TwoClaimants(t *testing.T) {
	run := newUserVariantRun(t, "HOME-3", userVariantStore)
	closing := newCaseClose(t, "HOME-3", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		world := openHome3World(t, closing)
		ctx, cancel := world.World.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		store := newHome3Store(ctx, t, world, run, privacy.Capture.CanaryText("repo name"))
		app, nasId := world.Phone.app, world.Nas.Binding.SidecarId
		plan := privacy.Capture.CanaryText("the plan") + "\n"
		store.save(ctx, t, home3Plan, plan)

		claimant := world.openNative(ctx, t, userStore1Desktop)
		claimant.AwaitStorage(ctx, t, sidecar.StorageModeIsland)
		terminal := claimant.Terminal(ctx, t, "indexer", "add", "--store")
		terminal.Await("[y/N] ")
		terminal.Answer("yes")
		terminal.Finish()
		claimant.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)

		// both listen for the network's devices now, and the NAS goes away and comes back
		store.unplug(ctx, t)
		text := privacy.Capture.CanaryText("saved with only the claimant on") + "\n"
		if value := store.save(ctx, t, home3PhoneList, text); value != "queued" {
			t.Errorf("with only the claimant on a change is saved as %q", value)
		}
		if status := homeStorageStatus(ctx, t, app); status.HolderReachable || status.QueuedCount != 1 || status.HolderId == nil || status.HolderId.String() != nasId.String() {
			t.Errorf("with only the claimant on the phone's storage screen reads %+v", status)
			store.logWaiting(t)
		}
		store.plugIn(ctx, t)
		if run.Chaos {
			store.unplug(ctx, t)
			store.plugIn(ctx, t)
			run.AddFaults(1)
		}
		// each time it came back on, a device may still have been at a handshake that its last run began
		if err := closing.Surprises().Expect("the NAS that has just started refuses the end of a handshake its last run began", sidecartest.CaseSurpriseError,
			`\[tls\]`+world.Nas.Binding.ClientId.String()+` (server|client) c=(true|false) `+caseRedisId+` completeHandshake failed: local error: tls: bad record MAC$`, 0, 3); err != nil {
			t.Fatal(err)
		}
		store.delivered(ctx, t)
		store.awaitRead(ctx, t, world.Laptop, home3PhoneList, text)
		for name, status := range map[string]*sdk.SidecarStorageStatus{
			"phone": homeStorageStatus(ctx, t, app), "laptop": homeStorageStatus(ctx, t, openHomeDesktop(ctx, t, world.Laptop)),
		} {
			if status.HolderId == nil || status.HolderId.String() != nasId.String() || !status.HolderReachable {
				t.Errorf("beside a second claimant the %s uses the store of %+v", name, status)
			}
		}
		if _, refusal := store.read(ctx, t, claimant, home3Plan); refusal == nil {
			t.Error("the claimant reads the network's plan")
		}
		if row := app.Core().ConfigFollower().Client().VerifiedState().SidecarRow(claimant.Binding.SidecarId); row != nil {
			t.Errorf("the network's log admits the claimant as %+v", row)
		}
		store.shows(ctx, t, closing, "phone", app, home3PhoneList, text)
		store.serversHoldNothing(ctx, t)
		privacy.Check(ctx, t)
		closing.expect(store.caseNetwork(store.caseFiles("phone", map[string]string{home3Plan: plan, home3PhoneList: text}), "indexer_set by nas", "sidecar_admit by nas", "sidecar_admit by nas", "repo_create by phone", "repo_grant by phone"))
		closing.finish(ctx, t)
		run.Complete()
	})
}
