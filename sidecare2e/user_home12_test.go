//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// HOME-12's VPN (DESIGN.md section 18.7, D-SDK-11; owner decision 1322): the app on Windows and Linux keeps its device's own
// sign-in on the disk and never the account's. That Burner and Bot work after a start with nothing asked, and that the first
// page of the account asks once, is the journey TestJourneyAsksForTheAccountOnceAStart (sdk/cgo/alone).

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userHome12Site    = "news.home12.example"
	userHome12Address = "203.0.113.112"
	userHome12Words   = "The synthetic harbor opens at nine."
	userHome12Name    = "Dana's PC"
)

// Dana's app on her PC, one start of it: its store on the disk, its network space and its VPN.
type userHome12App struct {
	store  *sdk.AsyncLocalState
	space  *sdk.NetworkSpace
	device *sdk.DeviceLocal
	tun    *connect.Tun
	stop   func()
	pumps  sync.WaitGroup
}

// Starts the app over the store in home, and its VPN with what that store holds. What it holds of nobody yet is signed in
// first, with root.
func startUserHome12App(ctx context.Context, t testing.TB, world *World, home string, root string) *userHome12App {
	t.Helper()
	self := &userHome12App{store: sdk.NewSessionOnlyLocalStateForTest(t, home), space: newUserStart5EntryPhoneSpace(t, world)}
	sdk.SetSpaceSignInForTest(t, self.space, self.store)
	state := self.store.GetLocalState()
	if root != "" {
		if err := errors.Join(state.SetByJwt(root), state.SetInstanceId(sdk.NewId())); err != nil {
			t.Fatal(err)
		}
		parent, err := signUserSdkClientIn(ctx, self.space, root, userHome12Name, "synthetic PC")
		if err != nil || parent == nil || parent.Error != nil || parent.ByClientJwt == "" {
			t.Fatalf("sign Dana's PC in: %v", err)
		}
		best := &sdk.ConnectLocation{ConnectLocationId: &sdk.ConnectLocationId{BestAvailable: true}}
		if err := errors.Join(state.SetByClientJwt(parent.ByClientJwt), state.SetConnectLocation(best)); err != nil {
			t.Fatal(err)
		}
	}
	clientJwt, location := state.GetByClientJwt(), state.GetConnectLocation()
	if clientJwt == "" || location == nil || state.GetByJwt() != "" {
		t.Fatalf("the app starts with a device's sign-in: %t, where it connects: %t, the account's sign-in: %t",
			clientJwt != "", location != nil, state.GetByJwt() != "")
	}
	settings := sdk.DefaultDeviceLocalSettings()
	settings.AllowProvider = false
	settings.ProvideExtenderEnabled = false
	settings.EnableRpc = false
	device, err := sdk.NewDeviceLocal(self.space, clientJwt, userHome12Name, "synthetic PC", "user-e2e", state.GetInstanceId(), settings)
	if err != nil {
		t.Fatalf("start the VPN: %v", err)
	}
	tunSettings := connect.DefaultTunSettings()
	tunSettings.DisableIpv6 = true
	tun, err := connect.CreateTun(t.Context(), tunSettings)
	if err != nil {
		t.Fatal(err)
	}
	self.device, self.tun = device, tun
	// a stack that isn't the system's has an address of its own, whose packets the VPN drops until it knows it
	unmap, err := device.MapTunnelNatAddresses(tun.LocalAddresses())
	if err != nil {
		t.Fatal(err)
	}
	unreceive := device.AddReceivePacketCallback(func(_ connect.TransferPath, _ protocol.ProvideMode, _ *connect.IpPath, packet []byte) {
		// a packet that the stack has no room for is lost, as on any link
		tun.Write(packet)
	})
	self.stop = func() {
		unreceive()
		unmap()
	}
	self.pumps.Go(func() {
		for {
			packets := make([][]byte, 64)
			n, err := tun.ReadBatch(packets)
			if err != nil {
				return
			}
			device.SendPacketsNoCopy(packets[:n])
		}
	})
	device.SetConnectLocation(location)
	return self
}

// The person quits the app.
func (self *userHome12App) quit(ctx context.Context, t testing.TB) {
	t.Helper()
	self.stop()
	if err := self.tun.Close(); err != nil {
		t.Errorf("close the PC's stack: %v", err)
	}
	self.pumps.Wait()
	if err := self.device.CloseAndWait(ctx); err != nil {
		t.Errorf("stop the VPN: %v", err)
	}
	self.space.Close()
	self.store.Close()
}

// Opens the page on the internet through the VPN, once it is connected.
func (self *userHome12App) browses(ctx context.Context, t testing.TB, when string) {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _ string, _ string) (net.Conn, error) {
			return self.tun.DialContext(ctx, "tcp4", net.JoinHostPort(userHome12Address, "443"))
		},
	}}
	if err := s5Wait(ctx, func() error {
		pageCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		request, err := http.NewRequestWithContext(pageCtx, http.MethodGet, "https://"+userHome12Site+"/", nil)
		if err != nil {
			return err
		}
		response, err := client.Do(request)
		if err != nil {
			return err
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		if err == nil && (response.StatusCode != http.StatusOK || string(body) != userHome12Words) {
			err = fmt.Errorf("the page answered HTTP %d and %q", response.StatusCode, body)
		}
		return err
	}); err != nil {
		t.Fatalf("%s the VPN doesn't carry the page: %v", when, err)
	}
}

// What a page of the account gets, here the one with the API keys.
func (self *userHome12App) readsKeys(ctx context.Context) error {
	callback, results := connect.NewBlockingApiCallback[*sdk.ListApiKeysResult](ctx)
	self.space.GetApi().ListApiKeys(callback)
	select {
	case answer := <-results:
		if answer.Error == nil && answer.Result.Error != nil {
			return errors.New(answer.Result.Error.Message)
		}
		return answer.Error
	case <-ctx.Done():
		return ctx.Err()
	}
}

// No file of the app holds a sign-in to the account, which names no device, and one holds the device's.
func requireUserHome12Files(ctx context.Context, t testing.TB, home string, when string) {
	t.Helper()
	deviceCount := 0
	if err := filepath.WalkDir(home, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, jwt := range userSite11JwtPattern.FindAllString(string(content), -1) {
			claims, err := session.ParseByJwtUnverified(ctx, jwt)
			if err != nil {
				return err
			}
			if claims.ClientId == nil {
				t.Errorf("%s the account's sign-in is in %s", when, entry.Name())
				continue
			}
			deviceCount++
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if deviceCount == 0 {
		t.Errorf("%s the device's own sign-in is in no file: nothing was read", when)
	}
}

// Dana signs in on her PC, quits the app and starts it again: its VPN connects with the device's own sign-in, and nothing
// needs the account's. The first page of the account does, before a request leaves the app, and her sign-in serves every
// page until she quits, with the VPN as it was. The next start needs it again. No file ever holds it. With chaos the API's
// answer to the started app's question for exits is lost.
func TestE2eUserHome12(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := readTierQualification(t, "HOME-12", "default", 1)
	closing := newCaseClose(t, "HOME-12", nil)
	closing.leaveOut("a page through a volunteer's exit is a few bytes, and nothing is bought", sidecartest.CaseCheckMoney)
	closing.leaveOut("the PC is no device of a network's storage here: nothing is signed", sidecartest.CaseCheckRecord)
	closing.leaveOut("Dana only reads, a page and the list of her keys, as often as she likes", sidecartest.CaseCheckOnce)
	// No object and no device's log is there to scan. The services' own log is.
	closing.settings.Privacy.Classes = slices.DeleteFunc(slices.Clone(closing.settings.Privacy.Classes), func(class sidecartest.PrivacyClass) bool {
		return class == sidecartest.PrivacyClassObject || class == sidecartest.PrivacyClassLog
	})
	closing.settings.Close.NoObjectsReason = "the PC is no device of a network's storage here: its VPN stores nothing with us"
	closing.settings.Close.Leftovers.SharedGoroutines = append(closing.settings.Close.Leftovers.SharedGoroutines, &sidecartest.CaseSharedGoroutine{
		Frame: "connect.startFirstLoadLogDispatcher", Rest: "chan receive",
		Reason: "the worker a process starts at its VPN's first page, which writes how long each took to come",
	})
	e2eTestEnv().Run(t, func(t testing.TB) {
		public := newUserPublicNet(t, nil)
		world, unused := newUserSdkWorld(t, public.configureWorld, closing.join)
		defer world.Close()
		unused.Close()
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		account, err := world.T3().AddNetwork(ctx, "dana")
		if err != nil {
			t.Fatal(err)
		}
		network := &WorldNetwork{T3Network: account}
		public.addSite(userHome12Site, netip.MustParseAddr(userHome12Address), map[string]*computetest.FakeWebPage{
			"/": {ContentType: "text/plain", Body: []byte(userHome12Words)},
		})
		public.start(ctx, world)
		defer public.close()
		// what she reads through the VPN is no business of any service
		closing.Plant(closing.currentCapture(), "the page she reads", userHome12Words)
		public.expectWindowEnds(closing, 3)

		home := t.TempDir()
		app := startUserHome12App(ctx, t, world, home, signInUserTerminalAccount(t, ctx, world, network))
		app.browses(ctx, t, "after the sign-in")
		requireUserHome12Files(ctx, t, home, "after the sign-in")
		app.quit(ctx, t)

		var lost *sidecart3.T3ApiFaultRun
		if qualification.chaos {
			if lost, err = world.T3().Api().AddFault(sidecart3.T3ApiFault{Method: http.MethodPost, PathPrefix: "/network/find-providers", Count: 1}); err != nil {
				t.Fatal(err)
			}
		}
		app = startUserHome12App(ctx, t, world, home, "")
		app.browses(ctx, t, "after the start")
		if lost != nil {
			qualification.faults += lost.Stop()
		}
		if app.space.GetApi().HasNetworkCredential() {
			t.Fatal("the started app has a sign-in to the account that nobody gave it")
		}
		if err := app.readsKeys(ctx); !errors.Is(err, sdk.ErrNetworkCredentialRequired) {
			t.Fatalf("the first page of the account doesn't ask for the sign-in: %v", err)
		}
		if kept := app.space.KeepAccountSignIn(signInUserTerminalAccount(t, ctx, world, network)); kept != sdk.AccountSignInKept {
			t.Fatalf("the app took Dana's sign-in as %q", kept)
		}
		for range 2 {
			if err := app.readsKeys(ctx); err != nil {
				t.Fatalf("a page of the account after Dana signed in: %v", err)
			}
		}
		app.browses(ctx, t, "after the sign-in to the account")
		requireUserHome12Files(ctx, t, home, "after the sign-in to the account")
		app.quit(ctx, t)

		app = startUserHome12App(ctx, t, world, home, "")
		defer app.quit(ctx, t)
		app.browses(ctx, t, "after another start")
		if err := app.readsKeys(ctx); !errors.Is(err, sdk.ErrNetworkCredentialRequired) {
			t.Fatalf("the next start doesn't ask for the sign-in: %v", err)
		}
		requireUserHome12Files(ctx, t, home, "after another start")
		for _, dial := range public.siteDials() {
			if !public.isExit(dial.ExitClientId) || dial.Address.String() != net.JoinHostPort(userHome12Address, "443") {
				t.Errorf("the VPN led to %s by %s", dial.Address, dial.ExitClientId)
			}
		}
		closing.Screens().Showed(userHome12Name, "the page", userHome12Words)
		closing.Screens().Says(userHome12Name, "the page", userHome12Words)
		closing.finish(ctx, t)
	})
	qualification.finish(t)
}
