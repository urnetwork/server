//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-10 on Community, where no server holds a policy: what Sam writes is enforced by the device that holds the store
// and by each device of his, while api, sockets and connect pass every client of his network.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The names Sam's devices listen on, and the one the guest claims with no right to.
const (
	userHome10Workshop = "workshop"
	userHome10Garden   = "garden"
	userHome10Cellar   = "cellar"
	userHome10Path     = "plan.txt"
	userHome10Guest    = "guest.txt"
	// The laptop's port the guest may reach by address.
	userHome10Port = 8443
)

// What a policy lets the guest do beside Sam's own devices, which keep everything.
type userHome10Grants struct {
	Dials []string
	Reads []sidecar.Id
	// a port of the devices it may reach by address, which its VPN component enforces
	Reach []sidecar.Id
	// Sam's own devices that keep islands of their own: a rule for them holds reach alone, or it gives them nothing
	Paired []sidecar.Id
}

// Sam's policy, with the tests he writes in it: what the guest may do, and what it may not.
func userHome10Document(t testing.TB, own []sidecar.Id, guestId sidecar.Id, grants *userHome10Grants) []byte {
	t.Helper()
	guest := "sidecar:" + guestId.String()
	sams := []string{}
	for _, id := range own {
		sams = append(sams, "sidecar:"+id.String())
	}
	rows := []map[string][]string{
		{"src": sams, "dst": {"*"}, "allow": {"dial", "listen", "route", "read", "write", "admin", "deposit", "send"}},
		{"src": sams, "dst": {"evs:*"}, "allow": {"write", "admin"}},
	}
	for _, id := range grants.Paired {
		rows = append(rows, map[string][]string{"src": {"sidecar:" + id.String()}, "dst": {"*"}, "allow": {"dial"}})
	}
	accept, deny := []string{}, []string{"sock:" + userHome10Cellar + "#listen"}
	for _, name := range []string{userHome10Workshop, userHome10Garden} {
		if slices.Contains(grants.Dials, name) {
			rows = append(rows, map[string][]string{"src": {guest}, "dst": {"sock:" + name}, "allow": {"dial"}})
			accept = append(accept, "sock:"+name+"#dial")
		} else {
			deny = append(deny, "sock:"+name+"#dial")
		}
	}
	for _, repoId := range grants.Reads {
		rows = append(rows, map[string][]string{"src": {guest}, "dst": {"evs:" + repoId.String()}, "allow": {"read"}})
	}
	for _, id := range grants.Reach {
		rows = append(rows, map[string][]string{"src": {guest}, "dst": {"sidecar:" + id.String()}, "allow": {"dial"}, "ip": {fmt.Sprintf("tcp:%d", userHome10Port)}})
	}
	guestTest := map[string]any{"src": guest, "deny": deny}
	if 0 < len(accept) {
		guestTest["accept"] = accept
	}
	document, err := json.MarshalIndent(map[string]any{
		"grants": rows,
		"tests":  []map[string]any{guestTest, {"src": sams[0], "accept": []string{"sock:" + userHome10Workshop + "#dial", "sock:" + userHome10Workshop + "#listen"}}},
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return document
}

// `ur acl test` on Sam's device: his policy passes the tests he wrote, and one that says more than its tests allow is
// caught before he saves it.
func requireUserHome10Tests(ctx context.Context, t testing.TB, native *userVariantNative, document []byte) string {
	t.Helper()
	path := filepath.Join(native.dir, "tested.hujson")
	if err := os.WriteFile(path, document, 0o600); err != nil {
		t.Fatal(err)
	}
	words, err := native.run(ctx, "acl", "test", path)
	if err != nil || !strings.Contains(words, "2 tests, ") || !strings.Contains(words, " checks passed") {
		t.Errorf("ur acl test on Sam's policy: %v\n%s", err, words)
	}
	wrong := strings.Replace(string(document), `"sock:`+userHome10Cellar+`#listen"`, `"sock:`+userHome10Workshop+`#dial"`, 1)
	if err := os.WriteFile(path, []byte(wrong), 0o600); err != nil {
		t.Fatal(err)
	}
	if output, err := native.run(ctx, "acl", "test", path); err == nil || !strings.Contains(output, "FAIL tests[0].deny[0]") {
		t.Errorf("ur acl test passes a policy that grants what its test denies: %v\n%s", err, output)
	}
	return words
}

// The status the store's holder answers a request with that a client sends whatever its own copy of the policy says.
func userHome10Raw(ctx context.Context, transport http.RoundTripper, url string, method string) (int, error) {
	callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(callCtx, method, url, nil)
	if err != nil {
		return 0, err
	}
	response, err := (&http.Client{Transport: transport}).Do(request)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	_, err = io.Copy(io.Discard, io.LimitReader(response.Body, 1024*1024))
	return response.StatusCode, err
}

// Holds what the store's holder answers to a request made without the app.
func requireUserHome10Raw(ctx context.Context, t testing.TB, what string, transport http.RoundTripper, url string, method string, want int) {
	t.Helper()
	if status, err := userHome10Raw(ctx, transport, url, method); err != nil || status != want {
		t.Errorf("the holder answers %s with HTTP %d, not %d: %v", what, status, want, err)
	}
}

// A dial the listener's own device refuses.
func requireUserHome10Denied(t testing.TB, what string, stream userHomeStream, err error) {
	t.Helper()
	if stream != nil {
		stream.Close()
		t.Errorf("%s got a stream", what)
		return
	}
	if !errors.Is(err, sidecar.ErrSocketDenied) {
		t.Errorf("%s was not denied by its listener: %v", what, err)
	}
}

// The server's gates passed every call of Sam's devices so far: a refusal below is a device's.
func requireUserHome10Passed(t testing.TB, world *userVariantWorld) {
	t.Helper()
	finds := 0
	for _, call := range world.Ingress.Calls("", "", "") {
		if call.Fault != "" {
			continue
		}
		if call.Service == "sockets" && strings.HasPrefix(call.Path, "/socket/find") && call.Status == http.StatusOK {
			finds += 1
		}
		if call.Service == "api" && call.Path == "/sidecar/let-in" {
			// no gate: a computer that came by an auth key says that it stands, and api counts no such one (DESIGN 7.10)
			continue
		}
		if call.Status == http.StatusForbidden || call.Status == http.StatusUnauthorized {
			t.Errorf("a server's gate refused a device: %s %s %s HTTP %d", call.Device, call.Method, call.Path, call.Status)
		}
	}
	if finds == 0 {
		t.Error("no dial went through the server's gate")
	}
}

// Accounts for what the devices that stay were still sending to the one Sam removes, or opening with it: no contract is
// signed for it any more, so each ends the two sequences it may have had there, its session's and its streams', and says so.
func expectUserHome10Unanswered(t testing.TB, closing *caseClose, removed sidecar.Id, senders map[string]sidecar.Id) {
	t.Helper()
	for name, sender := range senders {
		for _, end := range [][2]string{
			{"was still opening a session with", `\[tls\]` + sender.String() + ` client c=false ` + removed.String() + ` completeHandshake failed: tls handshake timeout after 1m0s$`},
			{"still had something to send", `\[s\]` + sender.String() + `->\[\]\.\.\.` + removed.String() + ` s\([0-9a-f-]+\) exit could not create contract\.$`},
		} {
			if err := closing.Surprises().Expect(name+" "+end[0]+" the device that Sam removed", sidecartest.CaseSurpriseError, end[1], 0, 2); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// Sam's network keeps its store on his NAS. He narrows a guest's phone, narrows it again while the guest is connected,
// takes the rest away while the phone sleeps, and removes a lost tablet. Every refusal is a device's.
func runUserHome10Store(t *testing.T, run *userVariantRun) {
	t.Helper()
	closing := newCaseClose(t, "HOME-10", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(userVariantStore)
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantBase(t, settings)
		// where the guest's VPN component keeps its place in the network's policy, as in an app's own storage
		sdk.SetSpaceStorageForTest(t, world.Space, t.TempDir())
		ctx, cancel := world.World.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		world.OpenDevices(ctx, t)
		world.AllowPhoneApprovals(ctx, t)
		settings.PhoneDevice = userHomeForwardDevice
		guest := world.AddPhone(ctx, t)
		guest.app.SetForwardingDevice(guest.device)
		settings.PhoneDevice = nil
		userRecoveryWait(ctx, t, "the guest's phone to delegate to its VPN component", func() (bool, error) {
			core := guest.app.Core()
			return core.ConfigFollower().Client().State().ForwardingDelegation(core.Identity().SidecarId) != nil, nil
		})
		tablet := world.AddPhone(ctx, t)
		sam, nasId, laptopId := world.Phone, world.Nas.Binding.SidecarId, world.Laptop.Binding.SidecarId
		samId, guestId, tabletId := sam.app.Core().Identity().SidecarId, guest.app.Core().Identity().SidecarId, tablet.app.Core().Identity().SidecarId
		guestClientId := guest.app.Core().Identity().ClientId
		own := []sidecar.Id{nasId, laptopId, samId, tabletId}

		// a service on the NAS and one on the laptop, and a plan the guest may read
		workshop, garden := newUserHomeEcho(t), newUserHomeEcho(t)
		for name, each := range map[string]struct {
			native *userVariantNative
			echo   *userHomeEcho
		}{userHome10Workshop: {native: world.Nas, echo: workshop}, userHome10Garden: {native: world.Laptop, echo: garden}} {
			if output, err := each.native.run(ctx, "socket", "listen", name, each.echo.Address); err != nil {
				t.Fatalf("ur socket listen on the %s: %v\n%s", each.native.Name, err, output)
			}
		}
		// the laptop's port that the guest may reach by address, which gives the laptop one
		if output, err := world.Laptop.run(ctx, "bridge", "expose", fmt.Sprintf(":%d=%s", userHome10Port, garden.Address)); err != nil {
			t.Fatalf("ur bridge expose on the laptop: %v\n%s", err, output)
		}
		first, second := privacy.Canary("Sam's plan"), privacy.Capture.CanaryText("Sam's next plan")
		repoId, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
			sam.app.GetEvs().CreateRepo("general", privacy.Capture.CanaryText("repo name"), false, callback)
		}))
		if err != nil {
			t.Fatal(err)
		}
		userVariantResult(ctx, t, "write the plan", func(callback sdk.SidecarResultCallback) {
			sam.app.GetEvs().Write(repoId, userHome10Path, []byte(first), "", callback)
		})
		coreRepoId := sidecar.Id(repoId.Bytes())

		save := func(grants *userHome10Grants, phones ...*userSdkPhone) uint64 {
			version := world.savePolicy(ctx, t, userHome10Document(t, own, guestId, grants))
			world.Nas.AwaitConfig(ctx, t, version)
			world.Laptop.AwaitConfig(ctx, t, version)
			for _, phone := range phones {
				if _, err := phone.app.Core().ConfigFollower().Client().WaitFor(ctx, version); err != nil {
					t.Fatalf("a phone follows Sam's policy: %v", err)
				}
			}
			// what the close reads of the log at the end, past the bases a client lets go of
			if err := closing.hearLog(ctx, sam.app.Core().ConfigFollower().Client()); err != nil {
				t.Fatalf("Sam's phone reads its log: %v", err)
			}
			return version
		}

		// the first policy: the guest visits both services and reads the plan, and nothing more
		narrow := &userHome10Grants{Dials: []string{userHome10Workshop, userHome10Garden}, Reads: []sidecar.Id{coreRepoId}, Reach: []sidecar.Id{laptopId}}
		tested := requireUserHome10Tests(ctx, t, world.Nas, userHome10Document(t, own, guestId, narrow))
		closing.Screens().Showed("nas", "policy tests", tested)
		closing.Screens().Says("nas", "policy tests", "2 tests, ", "checks passed")
		narrowed := save(narrow, sam, guest, tablet)
		if run.Chaos {
			// sockets loses one of the guest's look-ups, and the guest tries again
			fault := world.Ingress.AddFault(userVariantFault{Device: userVariantPhone, Service: "sockets", PathPrefix: "/socket/find", Status: http.StatusServiceUnavailable, Count: 1})
			visitUserHome(ctx, t, guest, userHome10Garden, "guest: after a lost look-up").Close()
			run.AddFaults(fault.Stop())
		}
		guestWorkshop := visitUserHome(ctx, t, guest, userHome10Workshop, "guest: hello to the workshop")
		guestGarden := visitUserHome(ctx, t, guest, userHome10Garden, "guest: hello to the garden")
		tabletWorkshop := visitUserHome(ctx, t, tablet, userHome10Workshop, "tablet: hello")
		file := userFindRead(ctx, t, guest.app.GetEvs(), repoId, userHome10Path, 0)
		if string(file.Data) != first {
			t.Error("the guest does not read the plan it may read")
		}
		closing.Screens().Showed("guest phone", "plan", string(file.Data))
		closing.Screens().Says("guest phone", "plan", first)
		wrote, err := userHomeTry(ctx, func(callback connect.ApiCallback[*sdk.SidecarResult]) {
			guest.app.GetEvs().Write(repoId, userHome10Guest, []byte("the guest was here"), "", callback)
		})
		if err == nil && wrote != nil && wrote.Ok {
			t.Error("the guest wrote where it may only read")
		}

		// a modified client ignores its own copy of the policy: the holder still judges each request
		evs := guest.app.Core().CurrentStore().Evs()
		repoUrl := evs.Url + "/evs/v1/repos/" + sidecar.EvsKeyId(coreRepoId)
		refs, push := repoUrl+"/refs", repoUrl+"/push"
		requireUserHome10Raw(ctx, t, "a reader's list", evs.Transport, refs, http.MethodGet, http.StatusOK)
		requireUserHome10Raw(ctx, t, "a reader's push", evs.Transport, push, http.MethodPost, http.StatusForbidden)
		// and no device of Sam's takes it for a service it may not be, though the server lists it. Its own app would not
		// even ask
		if refused, err := guest.app.GetSockets().Listen(userHome10Cellar, 0); err == nil {
			refused.Close()
			t.Error("the guest's app offers a service its own copy of the policy refuses")
		} else if !errors.Is(err, sidecar.ErrSocketDenied) {
			t.Errorf("the guest's app offers no service: %v", err)
		}
		guest.app.Core().IgnoreOwnPolicyForTest(t, true)
		impostor, err := guest.app.GetSockets().Listen(userHome10Cellar, 0)
		if err != nil {
			t.Fatalf("the modified client could not list its service: %v", err)
		}
		if stream, err := dialUserHome(sam, userHome10Cellar); err == nil {
			stream.Close()
			t.Error("Sam's phone reached a service the policy lets nobody but his own devices offer")
		}
		if output, err := world.Laptop.run(ctx, "socket", "dial", userHome10Cellar); err == nil {
			t.Errorf("Sam's laptop reached a service the policy does not allow:\n%s", output)
		}
		if stream, err := impostor.Accept((2 * time.Second).Milliseconds()); err == nil {
			stream.Close()
			t.Error("a device of Sam's opened a stream to the guest's own service")
		}
		if err := impostor.Close(); err != nil {
			t.Errorf("close the guest's service: %v", err)
		}
		guest.app.Core().IgnoreOwnPolicyForTest(t, false)

		// narrowed again while connected: the NAS cuts its stream and refuses the next, the laptop's stays as it was
		narrow = &userHome10Grants{Dials: []string{userHome10Garden}, Reach: []sidecar.Id{laptopId}}
		narrowed = save(narrow, sam, guest, tablet)
		requireUserHomeRevoked(t, "the guest's stream to the NAS", guestWorkshop)
		if err := sayUserHome(guestGarden, "guest: still here"); err != nil {
			t.Errorf("the guest's stream to the laptop, which the policy still allows: %v", err)
		}
		stream, err := dialUserHome(guest, userHome10Workshop)
		requireUserHome10Denied(t, "the guest's next dial of the NAS", stream, err)
		if err != nil {
			closing.Screens().Showed("guest phone", "refused dial", err.Error())
			closing.Screens().Says("guest phone", "refused dial", sidecar.ErrSocketDenied.Error())
		}
		// a modified client asks anyway, and the NAS refuses it
		guest.app.Core().IgnoreOwnPolicyForTest(t, true)
		pinned, err := guest.app.Core().DialPinned(ctx, userHome10Workshop, nasId, nil)
		guest.app.Core().IgnoreOwnPolicyForTest(t, false)
		if pinned != nil {
			stream = pinned
		} else {
			stream = nil
		}
		requireUserHome10Denied(t, "a modified client's dial of the NAS", stream, err)
		if err := sayUserHome(tabletWorkshop, "tablet: still here"); err != nil {
			t.Errorf("the tablet's stream, which no policy narrowed: %v", err)
		}
		userVariantResult(ctx, t, "change the plan", func(callback sdk.SidecarResultCallback) {
			sam.app.GetEvs().Write(repoId, userHome10Path, []byte(second), "", callback)
		})
		requireUserHome10Raw(ctx, t, "a former reader's list", evs.Transport, refs, http.MethodGet, http.StatusForbidden)
		requireUserHome10Raw(ctx, t, "a former reader's push", evs.Transport, push, http.MethodPost, http.StatusForbidden)
		after, err := userHomeTry(ctx, func(callback connect.ApiCallback[*sdk.SidecarBytes]) {
			guest.app.GetEvs().ReadHead(repoId, userHome10Path, callback)
		})
		if err == nil && after != nil && strings.Contains(string(after.Data), second) {
			t.Error("the guest reads the plan Sam wrote after he took reading away")
		}
		requireUserHome10Passed(t, world)

		// the guest's phone sleeps with its VPN component running, and Sam takes the rest away
		awake := awaitUserHomeForwarding(ctx, t, guest, world.NetworkId(), narrowed)
		if err := guest.app.CloseAndWait(ctx); err != nil {
			t.Fatalf("the guest puts the phone away: %v", err)
		}
		guest.app = nil
		nothing := save(&userHome10Grants{}, sam, tablet)
		// the tablet signs one more statement before it is lost: the guest's phone reads it after a restart, when it holds
		// the tablet's row and only the hash of its key, and the tablet is gone
		userVariantResult(ctx, t, "create a repo on the tablet", func(callback sdk.SidecarResultCallback) {
			tablet.app.GetEvs().CreateRepo("general", privacy.Capture.CanaryText("the tablet's repo name"), false, callback)
		})

		// a lost tablet: Sam removes it from his phone, and api refuses its client at once
		api := world.World.T3().Api()
		bearer := "Bearer " + api.ClientToken(tablet.app.Core().Identity().ClientId)
		requireUserLife4Identity(ctx, t, api, tabletId, bearer, true)
		tabletEvs := tablet.app.Core().CurrentStore().Evs()
		expectUserHome10Unanswered(t, closing, tablet.app.Core().Identity().ClientId, map[string]sidecar.Id{
			"the NAS":           world.Nas.Binding.ClientId,
			"the laptop":        world.Laptop.Binding.ClientId,
			"Sam's phone":       sam.app.Core().Identity().ClientId,
			"the guest's phone": guestClientId,
		})
		removeUserHomeDevice(ctx, t, sam.app, tabletId)
		requireUserLife4Identity(ctx, t, api, tabletId, bearer, false)
		requireUserHome10Cut(t, "the removed tablet's stream to the NAS", tabletWorkshop)
		if stream, err := dialUserHome(tablet, userHome10Workshop); err == nil {
			stream.Close()
			t.Error("the removed tablet opened a new stream")
		}
		if status, err := userHome10Raw(ctx, tabletEvs.Transport, refs, http.MethodGet); err == nil && status != http.StatusForbidden && status != http.StatusUnauthorized {
			t.Errorf("the holder answers the removed tablet with HTTP %d", status)
		}

		// the narrowing reaches the sleeping phone's forwarding at the app's next run, as the trust page says
		asleep := userHomeForwarding(guest, world.NetworkId())
		if asleep == nil || int64(nothing) <= asleep.CompiledN {
			t.Errorf("the phone's forwarding followed a policy of %d with its app closed: %+v", nothing, asleep)
		}
		guest.app = openUserSdkApp(t, guest)
		s12SdkResult(ctx, t, "unlock", func(callback sdk.SidecarResultCallback) { guest.app.Unlock("", callback) })
		awaitUserSdkState(ctx, t, guest.app, sidecar.SidecarStateOnline, "")
		guest.app.SetForwardingDevice(guest.device)
		woken := awaitUserHomeForwarding(ctx, t, guest, world.NetworkId(), nothing)
		if awake.EntryCount <= woken.EntryCount {
			t.Errorf("the phone's forwarding holds %d rules after the narrowing and %d before", woken.EntryCount, awake.EntryCount)
		}
		stream, err = dialUserHome(guest, userHome10Garden)
		requireUserHome10Denied(t, "the guest's dial of the laptop with nothing left", stream, err)

		// what the services keep: no log, file or key of this network
		if calls := append(world.Ingress.Calls("", "evs", ""), world.Ingress.Calls("", "gkm", "")...); len(calls) != 0 {
			t.Errorf("a Community network's content went to the hosted services: %+v", calls)
		}
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Errorf("api holds a log to %d, so a server could enforce or forge a policy", tip)
		}
		privacy.Check(ctx, t)

		visits := []string{"guest: hello to the workshop", "guest: hello to the garden", "guest: still here", "tablet: hello", "tablet: still here"}
		if run.Chaos {
			visits = append(visits, "guest: after a lost look-up")
		}
		userHome10Visits(closing, visits, workshop, garden)
		plan := sam.app.Core().EvsClient().Repo(coreRepoId)
		closing.expect(&caseNetwork{
			network: world.Network, client: sam.app.Core().ConfigFollower().Client(), community: true,
			deviceNames: map[sidecar.Id]string{nasId: "nas", laptopId: "laptop", samId: "phone", guestId: "guest phone", tabletId: "tablet"},
			files: []*caseRepoFile{{repo: plan, path: userHome10Path, versions: []*caseFileWrite{
				{deviceName: "phone", byteCount: len(first)}, {deviceName: "phone", byteCount: len(second)},
			}}},
			statements: []string{
				// Sam's laptop and his phone, which he lets answer its own requests by his face
				"indexer_set by nas", "sidecar_admit by nas", "sidecar_admit by nas", "key_register by phone",
				// the guest's phone, which delegates to its VPN component (18.6), and the tablet
				"sidecar_admit by nas", "delegation by guest phone", "sidecar_admit by nas",
				"bridge_address by laptop", "bridge_map by laptop", "repo_create by phone", "repo_create by tablet", "sidecar_revoke by phone",
			},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// A removed device's stream ends: its listener's device reset it, or its client lost its place at once.
func requireUserHome10Cut(t testing.TB, what string, stream userHomeStream) {
	t.Helper()
	if err := stream.SetReadDeadline(time.Now().Add(20 * time.Second)); err != nil {
		return // it is closed already
	}
	n, err := stream.Read(make([]byte, 1))
	var timeout net.Error
	if n != 0 || err == nil || errors.As(err, &timeout) && timeout.Timeout() {
		t.Errorf("%s still stands: %d bytes, %v", what, n, err)
	}
}

// What `ur devices revoke` says where the device it removed goes on at api, which takes no removal of another device from
// a computer that came by an auth key (DESIGN 7.10, owner decision 1592).
const userRevokedStaysSignedIn = "it is still signed in to URnetwork, which this computer may not end: remove it in a URnetwork app or at ur.io too"

// Sam removes the phone from his devices with his own sign-in, as ur.io and the apps' list of devices do.
func removeUserHome10SignIn(ctx context.Context, t testing.TB, world *userVariantWorld, phone *userSdkPhone) {
	t.Helper()
	endUserDeviceSignIn(ctx, t, world, sidecar.Id(phone.device.GetClientId().Bytes()))
}

// The network's person removes the device whose client is clientId with their own sign-in.
func endUserDeviceSignIn(ctx context.Context, t testing.TB, world *userVariantWorld, clientId sidecar.Id) {
	t.Helper()
	status, answer, err := world.World.T3().Api().Call(ctx, http.MethodPost, "/network/remove-client", "Bearer "+world.Credential,
		&model.RemoveNetworkClientArgs{ClientId: server.Id(clientId)})
	removed := &model.RemoveNetworkClientResult{}
	if err != nil || status != http.StatusOK || json.Unmarshal(answer, removed) != nil || removed.Error != nil {
		t.Fatalf("the person's removal of a device's sign-in answered %d %s, %v", status, answer, err)
	}
}

// Holds the close to the lines the services heard, each once: a refused visitor's never came.
func userHome10Visits(closing *caseClose, lines []string, echoes ...*userHomeEcho) {
	const visits = "line heard by a service"
	for _, line := range lines {
		closing.Effects().Did(visits, line)
	}
	closing.Effects().Read(visits, func(ctx context.Context) ([]string, error) {
		heard := []string{}
		for _, echo := range echoes {
			heard = append(heard, echo.Lines()...)
		}
		return heard, nil
	})
}

// Sam's laptop is an island, and a guest's phone and a tablet are islands paired with it: each keeps its own storage,
// and the laptop's own policy says what each reaches. He narrows the guest, narrows it while it is connected, and
// removes the tablet.
func runUserHome10Island(t *testing.T, run *userVariantRun) {
	t.Helper()
	closing := newCaseClose(t, "HOME-10", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(userVariantIsland)
		settings.Phone, settings.Laptop = false, true
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		world.OpenDevices(ctx, t)
		guest, tablet := world.AddPhone(ctx, t), world.AddPhone(ctx, t)
		laptop := world.Laptop
		laptopId, guestId, tabletId := laptop.Binding.SidecarId, guest.app.Core().Identity().SidecarId, tablet.app.Core().Identity().SidecarId
		workshop, garden := newUserHomeEcho(t), newUserHomeEcho(t)
		for name, echo := range map[string]*userHomeEcho{userHome10Workshop: workshop, userHome10Garden: garden} {
			if output, err := laptop.run(ctx, "socket", "listen", name, echo.Address); err != nil {
				t.Fatalf("ur socket listen on the laptop: %v\n%s", err, output)
			}
		}

		// a note on the guest's own island, which no pairing opens to anybody
		note := privacy.Canary("the guest's note")
		repoId, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
			guest.app.GetEvs().CreateRepo("general", privacy.Capture.CanaryText("repo name"), false, callback)
		}))
		if err != nil {
			t.Fatal(err)
		}
		userVariantResult(ctx, t, "write a note", func(callback sdk.SidecarResultCallback) {
			guest.app.GetEvs().Write(repoId, userHome10Path, []byte(note), "", callback)
		})

		island := pairUserHome(ctx, t, laptop, guest)
		pairUserHome(ctx, t, laptop, tablet)
		document := func(grants *userHome10Grants) []byte {
			grants.Paired = []sidecar.Id{tabletId}
			return userHome10Document(t, []sidecar.Id{laptopId}, guestId, grants)
		}
		save := func(grants *userHome10Grants) {
			laptop.AwaitConfig(ctx, t, world.savePolicy(ctx, t, document(grants)))
		}

		// what the laptop tells the guest it may reach follows the laptop's policy
		narrow := &userHome10Grants{Dials: []string{userHome10Workshop, userHome10Garden}}
		tested := requireUserHome10Tests(ctx, t, laptop, document(narrow))
		closing.Screens().Showed("laptop", "policy tests", tested)
		closing.Screens().Says("laptop", "policy tests", "2 tests, ", "checks passed")
		save(narrow)
		if run.Chaos {
			// sockets loses one of the guest's look-ups, and the guest asks again
			fault := world.Ingress.AddFault(userVariantFault{Device: userVariantPhone, Service: "sockets", PathPrefix: "/socket/find", Status: http.StatusServiceUnavailable, Count: 1})
			awaitUserHome10Reach(ctx, t, guest, laptopId, userHome10Workshop, userHome10Garden)
			run.AddFaults(fault.Stop())
		}
		paths := awaitUserHome10Reach(ctx, t, guest, laptopId, userHome10Workshop, userHome10Garden)
		tabletPaths := awaitUserHome10Reach(ctx, t, tablet, laptopId, userHome10Workshop, userHome10Garden)
		guestWorkshop := visitUserHome10Island(ctx, t, guest, laptopId, userHome10Workshop, paths, "guest: hello to the workshop")
		guestGarden := visitUserHome10Island(ctx, t, guest, laptopId, userHome10Garden, paths, "guest: hello to the garden")
		tabletWorkshop := visitUserHome10Island(ctx, t, tablet, laptopId, userHome10Workshop, tabletPaths, "tablet: hello")

		// a pairing is for reach alone: the laptop's store refuses a modified client each of its routes
		transport := userHome10IslandTransport(t, guest.app.Core(), island)
		repoKey := sidecar.EvsKeyId(sidecar.Id(repoId.Bytes()))
		for _, request := range []struct{ what, method, path string }{
			{what: "a paired phone's list of files", method: http.MethodGet, path: "/evs/v1/repos/" + repoKey + "/refs"},
			{what: "a paired phone's push", method: http.MethodPost, path: "/evs/v1/repos/" + repoKey + "/push"},
			{what: "a paired phone's ask for keys", method: http.MethodGet, path: "/gkm/v1/groups/" + repoKey},
			{what: "a paired phone's read of the policy's log", method: http.MethodGet, path: "/network/config/projection"},
		} {
			requireUserHome10Raw(ctx, t, request.what, transport, sidecar.StorageServiceUrl+request.path, request.method, http.StatusForbidden)
		}

		// narrowed while connected
		save(&userHome10Grants{Dials: []string{userHome10Garden}})
		requireUserHomeRevoked(t, "the guest's stream to the workshop", guestWorkshop)
		if err := sayUserHome(guestGarden, "guest: still here"); err != nil {
			t.Errorf("the guest's stream to the garden, which the policy still allows: %v", err)
		}
		awaitUserHome10Reach(ctx, t, guest, laptopId, userHome10Garden)
		// a modified client kept what it was told before, and dials on it
		denied, err := guest.app.Core().DialTokenPathForTest(ctx, t, userHome10Workshop, paths[userHome10Workshop], laptopId)
		requireUserHome10IslandDenied(t, "a modified client's dial of the workshop", denied, err)
		if err != nil {
			closing.Screens().Showed("guest phone", "refused dial", err.Error())
			closing.Screens().Says("guest phone", "refused dial", sidecar.ErrSocketDenied.Error())
		}
		if err := sayUserHome(tabletWorkshop, "tablet: still here"); err != nil {
			t.Errorf("the tablet's stream, which no policy narrowed: %v", err)
		}
		requireUserHome10Passed(t, world)

		// a lost tablet: Sam removes it on the laptop's terminal, and the laptop refuses it at once. The laptop came by an auth
		// key, from which api takes no removal of another device (DESIGN 7.10, owner decision 1592): ur says so, and Sam ends
		// the tablet's sign-in with his own, as ur.io does. From then on api refuses its client too
		api := world.World.T3().Api()
		bearer := "Bearer " + api.ClientToken(tablet.app.Core().Identity().ClientId)
		requireUserLife4Identity(ctx, t, api, tabletId, bearer, true)
		removing := laptop.Revoke(ctx, t, tabletId.String(), time.Now())
		removing.Await("Revoke it? [y/N] ")
		removing.Answer("yes")
		words := removing.Finish()
		if !strings.Contains(words, "device "+tabletId.String()+" revoked at entry ") {
			t.Errorf("ur devices revoke does not say the tablet is gone: %q", words)
		}
		if !strings.Contains(words, userRevokedStaysSignedIn) {
			t.Errorf("ur devices revoke does not say that the tablet's sign-in goes on: %q", words)
		}
		requireUserHome10Cut(t, "the removed tablet's stream to the laptop", tabletWorkshop)
		if again, err := tablet.app.Core().DialTokenPathForTest(ctx, t, userHome10Workshop, tabletPaths[userHome10Workshop], laptopId); err == nil {
			again.Close()
			t.Error("the removed tablet opened a new stream")
		}
		removeUserHome10SignIn(ctx, t, world, tablet)
		requireUserLife4Identity(ctx, t, api, tabletId, bearer, false)

		if calls := append(world.Ingress.Calls("", "evs", ""), world.Ingress.Calls("", "gkm", "")...); len(calls) != 0 {
			t.Errorf("an island's content went to the hosted services: %+v", calls)
		}
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Errorf("api holds a log to %d, so a server could enforce or forge a policy", tip)
		}
		privacy.Check(ctx, t)

		visits := []string{"guest: hello to the workshop", "guest: hello to the garden", "guest: still here", "tablet: hello", "tablet: still here"}
		userHome10Visits(closing, visits, workshop, garden)
		notes := guest.app.Core().EvsClient().Repo(sidecar.Id(repoId.Bytes()))
		closing.Screens().Reads("guest phone", "note", func(ctx context.Context) (string, error) {
			return string(userFindRead(ctx, t, guest.app.GetEvs(), repoId, userHome10Path, 0).Data), nil
		})
		closing.Screens().Says("guest phone", "note", note)
		// the laptop's own log is on its `ur` alone, which verified it: the guest's island is the one read here, whose log
		// says the guest admitted the laptop for reach
		closing.expect(&caseNetwork{
			network: world.Network, client: guest.app.Core().ConfigFollower().Client(), community: true,
			deviceNames: map[sidecar.Id]string{guestId: "guest phone", laptopId: "laptop"},
			files:       []*caseRepoFile{{repo: notes, path: userHome10Path, versions: []*caseFileWrite{{deviceName: "guest phone", byteCount: len(note)}}}},
			statements:  []string{"repo_create by guest phone", "sidecar_admit by guest phone"},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Waits until the laptop tells the phone it may dial names and no other, and answers the token path of each.
func awaitUserHome10Reach(ctx context.Context, t testing.TB, phone *userSdkPhone, laptopId sidecar.Id, names ...string) map[string][]byte {
	t.Helper()
	paths := map[string][]byte{}
	want := slices.Sorted(slices.Values(names))
	userRecoveryWait(ctx, t, "a reach answer of "+strings.Join(want, ", "), func() (bool, error) {
		reach, err := phone.app.Core().IslandPairReach(ctx, laptopId)
		if err != nil {
			return false, err
		}
		clear(paths)
		got := []string{}
		for _, socket := range reach.Sockets {
			got = append(got, socket.Name)
			paths[socket.Name] = socket.TokenPaths[0]
		}
		slices.Sort(got)
		return slices.Equal(got, want), fmt.Errorf("it names %q", got)
	})
	return paths
}

// A visit of a paired phone to one of the laptop's services by the path its reach answer named.
func visitUserHome10Island(ctx context.Context, t testing.TB, phone *userSdkPhone, laptopId sidecar.Id, name string, paths map[string][]byte, line string) userHomeStream {
	t.Helper()
	stream, err := phone.app.Core().DialTokenPathForTest(ctx, t, name, paths[name], laptopId)
	if err != nil {
		t.Fatalf("visit the laptop's %s: %v", name, err)
	}
	userVariantCleanup(t, func() { stream.Close() })
	if err := sayUserHome(stream, line); err != nil {
		t.Fatalf("use the laptop's %s: %v", name, err)
	}
	return stream
}

// Holds that an island's connection was refused. A nil connection must not become a net.Conn that isn't nil.
func requireUserHome10IslandDenied(t testing.TB, what string, conn *sidecar.SocketConn, err error) {
	t.Helper()
	if conn == nil {
		requireUserHome10Denied(t, what, nil, err)
		return
	}
	requireUserHome10Denied(t, what, conn, err)
}

// Requests to the store of a paired island, as a client sends them that takes a pairing for more than reach.
func userHome10IslandTransport(t testing.TB, core *sidecar.Sidecar, island *sidecar.IslandPairingCandidate) http.RoundTripper {
	t.Helper()
	holder := &sidecar.StorageHolder{SidecarId: island.SidecarId, Mark: sidecar.SocketStoreAppModeIsland, StoreGenesis: island.StoreGenesis}
	transport, err := sidecar.NewStorageTransport(&sidecar.StorageTransportArgs{
		Dial: func(ctx context.Context, kind protocol.StoreOpenKind) (net.Conn, error) {
			return core.DialStoreHolder(ctx, holder, kind)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if closer, ok := transport.(interface{ CloseIdleConnections() }); ok {
		userVariantCleanup(t, closer.CloseIdleConnections)
	}
	return transport
}
