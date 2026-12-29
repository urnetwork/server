//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A phone that sleeps, wakes and moves (INTEGRATION.md 10.8 item 2; README.md, "Devices"): the sdk app over a link of
// its own, driven by the calls its operating system makes. A sleeping phone's app is paused and its network gone, so
// nothing but a push's window reaches it, and a phone that moves loses every connection of the network it left.
// case_device_process_test.go has a computer's daemon.

package sidecare2e

import (
	"context"
	"net"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
)

// What a phone of a case stands on and how long its app may take.
type casePhoneSettings struct {
	// The networks the phone can stand on, and the one it starts on.
	Link *sidecartest.CaseLinkSettings
	// How long the app may take to pause, to resume or to come back online, and how often its paused state, which
	// raises no event, is read.
	StateTimeout  time.Duration
	StateInterval time.Duration
	// Adjusts the app's core each time the app opens, nil for nothing.
	Core func(settings *sidecar.SidecarSettings)
}

// A phone on the shipped link, whose app has a minute for each change.
func defaultCasePhoneSettings() *casePhoneSettings {
	return &casePhoneSettings{
		Link:          sidecartest.DefaultCaseLinkSettings(runtime.GOOS == "linux"),
		StateTimeout:  time.Minute,
		StateInterval: 20 * time.Millisecond,
	}
}

// One phone, by the name its person calls it.
type casePhone struct {
	*userSdkPhone
	name     string
	settings *casePhoneSettings
	log      *sidecartest.CaseLog
	link     *sidecartest.CaseLink
	dial     *connect.ClientStrategySettings
	// The phone's own clock from its app's next open on, real time when nil.
	clock sidecar.Clock
	// the network it stood on when it slept, empty while awake
	sleptOn string
}

// Enrolls a phone of network's owner over a link of its own. closing nil keeps its log to itself; settings nil takes
// the defaults. The case closes it before its world.
func openCasePhone(ctx context.Context, t testing.TB, world *World, closing *caseClose, network *sidecart3.T3Network, name string,
	settings *casePhoneSettings, components ...string,
) *casePhone {
	t.Helper()
	if settings == nil {
		settings = defaultCasePhoneSettings()
	}
	log := sidecartest.NewCaseLog()
	if closing != nil {
		log = closing.Log()
	}
	link, err := sidecartest.NewCaseLink(log, name, settings.Link)
	if err != nil {
		t.Fatal(err)
	}
	dial := connect.DefaultClientStrategySettings()
	dial.EnableResilient = false
	dial.DialContextSettings = &connect.DialContextSettings{
		DialContext:       link.DialContext,
		PacketConnFactory: func(ctx context.Context) (net.PacketConn, error) { return link.ListenPacket(ctx, "udp", "") },
	}
	space := sdk.NewNetworkSpaceWithUrls(t.Context(), world.settings.T3.Sidecar.ApiOrigin, world.T3().Exchange().PlatformUrl(), dial)
	t.Cleanup(space.Close)
	root := session.NewByJwt(network.NetworkId, network.OwnerUserId, "dana", false, false).Testing_Sign()
	phone := &casePhone{name: name, settings: settings, log: log, link: link, dial: dial}
	phone.userSdkPhone = openUserSdkPhoneWithApp(ctx, t, space, root, phone.open, components...)
	return phone
}

// Waits until the app says it is paused, or not.
func (self *casePhone) awaitPaused(ctx context.Context, t testing.TB, paused bool) {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, self.settings.StateTimeout)
	defer cancel()
	if !self.readsPaused(wait, paused) {
		t.Fatalf("%s's app did not read paused=%t: %v", self.name, paused, wait.Err())
	}
}

// Whether the app says so before ctx ends.
func (self *casePhone) readsPaused(ctx context.Context, paused bool) bool {
	poll := time.NewTicker(self.settings.StateInterval)
	defer poll.Stop()
	for self.app.GetPaused() != paused {
		select {
		case <-poll.C:
		case <-ctx.Done():
			return false
		}
	}
	return true
}

// Opens the phone's app with its core on the phone's own link and clock: the core dials with settings of its own, and
// not with its network space's.
func (self *casePhone) open(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
	t.Helper()
	app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, nil, phone.settings,
		func(settings *sidecar.SidecarSettings) {
			settings.Connect.ClientStrategySettings = self.dial
			if self.clock != nil {
				settings.Clock = self.clock
			}
			if self.settings.Core != nil {
				self.settings.Core(settings)
			}
		})
	if err != nil {
		t.Fatalf("open the phone's app on its link: %v", err)
	}
	hearCaseApp(t, app)
	return app
}

// Sets the phone's clock, which its app reads from its next open on.
func (self *casePhone) setClock(clock sidecar.Clock) {
	self.clock = clock
}

// Fails a step that the phone can't take where it stands, and logs it as one the script got wrong.
func (self *casePhone) refuse(t testing.TB, call string, why string) {
	t.Helper()
	err := &sidecartest.CaseUnscriptedError{Piece: self.name, Call: call, Why: why}
	self.log.Add(self.name, call, "", err)
	t.Fatal(err)
}

// The person locks the phone: its system tells the app, which finishes the item in hand and pauses, and then takes the
// network away.
func (self *casePhone) sleep(ctx context.Context, t testing.TB) {
	t.Helper()
	if self.sleptOn != "" {
		self.refuse(t, "sleep", "it is asleep")
	}
	self.app.SetForeground(false)
	self.awaitPaused(ctx, t, true)
	self.sleptOn = self.link.Link()
	if _, err := self.link.Down(); err != nil {
		t.Fatal(err)
	}
	self.log.Add(self.name, "sleep", "", nil)
}

// The person opens the phone again, on the network it slept on or on another, and the app comes back online.
func (self *casePhone) wake(ctx context.Context, t testing.TB, link string) {
	t.Helper()
	if self.sleptOn == "" {
		self.refuse(t, "wake", "it is awake")
	}
	if _, err := self.link.Move(link); err != nil {
		t.Fatal(err)
	}
	self.app.SetForeground(true)
	self.awaitPaused(ctx, t, false)
	wait, cancel := context.WithTimeout(ctx, self.settings.StateTimeout)
	defer cancel()
	awaitUserSdkState(wait, t, self.app, sidecar.SidecarStateOnline, "")
	self.sleptOn = ""
	self.log.Add(self.name, "wake", "on "+link, nil)
}

// A push wakes the sleeping phone for budget: its system gives the network back and one window of kind, runs work in
// it, and takes both away when the window ends. The person sees nothing of it.
func (self *casePhone) wakeWindow(ctx context.Context, t testing.TB, kind string, budget time.Duration, work func(ctx context.Context)) {
	t.Helper()
	if self.sleptOn == "" {
		self.refuse(t, "wake window", "it is awake")
	}
	if _, err := self.link.Move(self.sleptOn); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	self.app.RunWindow(kind, budget.Milliseconds(), s12SdkCallback(func(result *sdk.SidecarResult, err error) {
		if err == nil && (result == nil || !result.Ok) {
			err = &sidecartest.CaseUnscriptedError{Piece: self.name, Call: "wake window " + kind, Why: "the app refused the window"}
		}
		ended <- err
	}))
	windowCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	work(windowCtx)
	select {
	case err := <-ended:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatalf("%s's window did not end: %v", self.name, ctx.Err())
	}
	self.awaitPaused(ctx, t, true)
	if _, err := self.link.Down(); err != nil {
		t.Fatal(err)
	}
	self.log.Add(self.name, "wake window", kind+" "+budget.String(), nil)
}

// The awake phone leaves one network for another, losing every connection of the first. One that had none open moved
// nothing, and the case that says it moved is wrong.
func (self *casePhone) move(t testing.TB, link string) {
	t.Helper()
	if self.sleptOn != "" {
		self.refuse(t, "move", "it is asleep: wake it on the other network")
	}
	ended, err := self.link.Move(link)
	if err != nil {
		t.Fatal(err)
	}
	if ended == 0 {
		self.refuse(t, "move", "it had no connection open, so the move ended none")
	}
	self.log.Add(self.name, "move", "to "+link, nil)
}

// Dana's phone sleeps through a write and shows it once she opens the phone, on another network than it slept on, then
// reads on through a move. While it sleeps nothing it opens reaches the network but in a push's window.
func TestE2eCaseDeviceSleepsWakesAndMoves(t *testing.T) {
	closing := newCaseClose(t, "HARNESS-2", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer cancel()
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) { settings.CaseClose = closing })
		defer world.Close()
		defer space.Close()
		network := userStoreNetwork(ctx, t, world, 1)
		laptop := network.Owner()
		phone := openCasePhone(ctx, t, world, closing, network.T3Network, "phone", nil, sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, laptop, phone.app)
		capture := world.T3().Net().Capture()
		repoId := userStoreCreateRepo(ctx, t, network, phone.app.GetEvs(), "notes")
		userStoreCatchUp(ctx, t, phone.userSdkPhone)
		coreRepoId, err := sidecar.ParseId(repoId.String())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := worldKeysAwaitGeneration(ctx, laptop, coreRepoId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatal(err)
		}
		laptopEvs, err := laptop.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		repo := laptopEvs.Repo(coreRepoId)
		const path = "notes.txt"
		bodies := []string{}
		write := func(kind string) {
			t.Helper()
			body := capture.CanaryText(kind)
			result, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(body), Size: int64(len(body)), Versioning: sidecar.EvsVersioningOn})
			if err != nil || result.PathVersion != uint64(len(bodies)+1) {
				t.Fatalf("the laptop's write: %v", err)
			}
			bodies = append(bodies, body)
			closing.Effects().Did("file version", caseFileVersion(path, result.PathVersion, "laptop"))
		}
		show := func(what string) {
			t.Helper()
			// evs's cache learns of a push after its reply (§11.9), so the phone may show the version before it for a moment
			var file *sdk.SidecarBytes
			userRecoveryWait(ctx, t, "the phone's "+what, func() (bool, error) {
				file = userFindRead(ctx, t, phone.app.GetEvs(), repoId, path, 0)
				return file.Version == int64(len(bodies)), nil
			})
			closing.Screens().Showed("phone", what, string(file.Data))
			closing.Screens().Says("phone", what, bodies[len(bodies)-1])
			if string(file.Data) != bodies[len(bodies)-1] {
				t.Fatalf("%s: the phone shows version %d", what, file.Version)
			}
		}
		write("note before sleep")
		show("note before sleep")

		phone.sleep(ctx, t)
		asleep := phone.link.Counts()
		if _, err := phone.link.DialContext(ctx, "tcp", "127.0.0.1:1"); err == nil {
			t.Fatal("a sleeping phone reached the network")
		}
		write("note during sleep")
		beforeWindow := phone.link.Counts()
		if beforeWindow.Opened != asleep.Opened {
			t.Fatalf("the sleeping phone opened a connection: %+v before the write, %+v after it", asleep, beforeWindow)
		}
		phone.wakeWindow(ctx, t, sidecar.SidecarWindowWake, 3*time.Second, func(ctx context.Context) {
			// an app that is still ending what it ran before it paused takes up nothing new until that has ended
			if !phone.readsPaused(ctx, false) {
				t.Error("the app stayed paused through a push's window")
			}
			<-ctx.Done()
		})
		if !phone.app.GetPaused() || phone.link.Link() != "" {
			t.Fatal("the phone stayed awake past its window")
		}
		// what the window is for: the phone reached the network in it, though its person saw nothing
		afterWindow := phone.link.Counts()
		if afterWindow.Opened <= beforeWindow.Opened {
			t.Fatalf("the phone opened no connection in its push's window: %+v before it, %+v after it", beforeWindow, afterWindow)
		}
		t.Logf("the phone's link: %+v asleep, %+v before its window, %+v after it", asleep, beforeWindow, afterWindow)

		phone.wake(ctx, t, "cellular")
		show("note during sleep")
		phone.move(t, "wifi")
		write("note after the move")
		show("note after the move")

		names := map[sidecar.Id]string{laptop.Sidecar().Identity().SidecarId: "laptop", phone.app.Core().Identity().SidecarId: "phone"}
		closing.Effects().Read("file version", func(ctx context.Context) ([]string, error) {
			return caseFileVersions(ctx, repo, names, path)
		})
		closing.LeaveOut(sidecartest.CaseCheckMoney, "the piece's own test buys and meters nothing it can state")
		closing.LeaveOut(sidecartest.CaseCheckRecord, "the piece's own test acts on no record")
		closing.TurnOn(sidecartest.CaseCheckOnce, sidecartest.CaseCheckScreen)
		closing.turnOnWorld(t)
		closing.CheckWorld(ctx)
	})
}
