//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// NET-1's laptop that is removed and pairs again (INTEGRATION.md section 11; DESIGN.md 5.8, DESIGN-DETAILS 12.2.4). It
// stays the device it was, with its address and its name, and is another client of the network's from then on, which no
// entry of the network's log says. Her phone and her server, which had its page open, find it there by themselves.

package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/device"
	"github.com/urnetwork/sidecar/sidecartest"
)

// A device of Dana's that opens the laptop's page.
type net1Reader struct {
	name string
	// opens the page once, within timeout
	open func(ctx context.Context, timeout time.Duration) error
}

// How long a device may take to reach another that paired again, as the product's own waits add up. A link that asked for
// its target's client just before asks again LinkDownTimeout later. A session that still stands open to the client that is
// gone gives way to one whose handshake nobody answers, at the longest, and a link that never had a session says so after
// LinkConnectTimeout. A read that api does not answer, the case's planned fault, is tried again after
// CompileRetryInterval, and the state with the new client is compiled within CompileMinInterval and CompileDelay. Then
// one page is opened. The app's waits are the longer ones of the two kinds of device.
func net1FollowTimeout() time.Duration {
	bridgeSettings, forwarderSettings := device.DefaultBridgeSettings(), sidecar.DefaultForwarderSettings(sidecar.ForwarderHostDesktop)
	return bridgeSettings.LinkDownTimeout + bridgeSettings.LinkConnectTimeout + connect.DefaultEncryptionSettings().TlsTimeout +
		forwarderSettings.CompileRetryInterval + forwarderSettings.CompileMinInterval + forwarderSettings.CompileDelay +
		defaultUserNetSettings().DialTimeout
}

// Dana removes a computer on the list of devices her account shows in the app. Its client ends there and then.
func removeNet1Client(ctx context.Context, t testing.TB, world *userVariantWorld, native *userVariantNative) {
	t.Helper()
	clientId, err := sdk.ParseId(native.Binding.ClientId.String())
	if err != nil {
		t.Fatal(err)
	}
	list := sdk.NewSignInManageDevicesViewController(world.Space.GetApi(), world.Credential, nil)
	defer list.Close()
	await := func(what string, listed bool) {
		t.Helper()
		if err := s5Wait(ctx, func() error {
			snapshot := list.GetSnapshot()
			if snapshot.Loading || !snapshot.Loaded || snapshot.RemovingClientId != nil || snapshot.ErrorId != sdk.ManageDevicesErrorNone {
				return fmt.Errorf("the device list is not there: %+v", snapshot)
			}
			found := false
			for i := range snapshot.Devices.Len() {
				found = found || snapshot.Devices.Get(i).ClientId.Cmp(clientId) == 0
			}
			if found != listed {
				return fmt.Errorf("listed is %t", found)
			}
			return nil
		}); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	list.Start()
	await("Dana's devices show the "+native.Name, true)
	list.RemoveDevice(clientId)
	await("Dana's devices show no "+native.Name+" once she removed it", false)
}

// Waits until the device's own `ur` says that it is signed out, which it has to know before it can pair again.
func awaitNet1SignedOut(ctx context.Context, t testing.TB, native *userVariantNative) {
	t.Helper()
	if err := s5Wait(ctx, func() error {
		callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		client, err := native.dial(callCtx)
		if err != nil {
			return err
		}
		defer client.Close()
		var status struct {
			Networks []struct {
				State  string `json:"state"`
				Reason string `json:"reason"`
			} `json:"networks"`
		}
		if err := client.Call(callCtx, "status", struct{}{}, false, &status); err != nil {
			return err
		}
		if len(status.Networks) != 1 || status.Networks[0].State != string(sidecar.SidecarStateUnenrolled) {
			return fmt.Errorf("its network is %+v", status.Networks)
		}
		return nil
	}); err != nil {
		t.Fatalf("the removed %s does not say that it is signed out: %v\n%s", native.Name, err, native.recentLogs())
	}
}

// How many contracts were made with a client after its network removed it.
func net1ContractsPastRemoval(ctx context.Context, clientId sidecar.Id) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `
			SELECT count(*) FROM transfer_contract
			INNER JOIN network_client ON network_client.client_id = transfer_contract.destination_id
			WHERE transfer_contract.destination_id = $1 AND network_client.deactivate_time < transfer_contract.create_time
		`, server.Id(clientId))
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&count))
			}
		})
	})
	return count
}

// Accounts for what was still being sent to and by the client that a device had before it paired again, with which no
// contract is made any more. Each of the case's three other devices ends up to four sequences with it (expectUserNetUnsent),
// and so does each window client of a link to it. A link dials its one target again after half of connect's
// FixedDestinationRetryMin at the soonest and half as often after each failure, all within the case's bound. Every client
// may also have begun a session, which ends after its minute. How many of them come before the links follow is a race.
func expectNet1Followed(t testing.TB, closing *caseClose, who string, firstClientId sidecar.Id, links int) {
	t.Helper()
	const devices, sequenceEnds = 3, 4
	dials, wait := 0, connect.DefaultMultiClientSettings().FixedDestinationRetryMin/2
	for elapsed := time.Duration(0); elapsed < caseBound("NET-1"); elapsed, wait = elapsed+wait, 2*wait {
		dials++
	}
	clients := devices + links*dials
	const noContract = ` s\([0-9a-f-]+\) exit could not create contract\.$`
	for _, end := range []struct {
		reason, pattern string
		count           int
	}{
		{"a device still had something to send the first client of the ", `\[s\]` + caseRedisId + `->\[\]\.\.\.` + firstClientId.String() + noContract, clients * sequenceEnds},
		{"a device waits its minute for the first client of the ", `\[tls\]` + caseRedisId + ` client c=false ` + firstClientId.String() + caseHandshakeUnanswered, clients},
		{"there was still something to send by the first client of the ", `\[s\]` + firstClientId.String() + `->\[\]\.\.\.` + caseRedisId + noContract, devices * sequenceEnds},
	} {
		if err := closing.Surprises().Expect(end.reason+who, sidecartest.CaseSurpriseError, end.pattern, 0, end.count); err != nil {
			t.Fatal(err)
		}
	}
}

// NET-1, a laptop that is removed and pairs again. Dana has her laptop's page open on her phone, through its VPN
// component, and on her server, through `ur daemon`. She takes the laptop off the list of her account's devices: the page
// stops opening on both. She signs the laptop in again at its terminal. It has the address and the name it had, and
// within a minute or two its page opens again on both, on the same address and port, with nothing for her to restart,
// turn off or wait for: hours before either looks at the laptop's client by itself. Nothing is sent to the client she
// removed any more.
func TestE2eUserNet1PairedAgain(t *testing.T) {
	run := newUserVariantRun(t, "NET-1", userVariantHosted, userVariantStore)
	closing := newCaseClose(t, "NET-1", nil)
	settings := DefaultUserVariantSettings(run.Variant)
	settings.Phone, settings.Laptop = true, true
	settings.Configure = append(settings.Configure, closing.join, allowUserNetSaves)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), caseBound("NET-1"))
		defer cancel()
		world.SignUp(ctx, t)
		world.OpenDevices(ctx, t)
		laptop, desk := world.Laptop, world.AddNative(ctx, t, "server")
		networkId, first := sidecar.Id(world.Network.NetworkId), laptop.Binding
		served := startNet1Server(ctx, t, world.World.T3().Net().Capture().CanaryText("net1 laptop page"))
		world.NameDevice(ctx, t, first.SidecarId, laptop.Name)
		address := exposeNet1(ctx, t, laptop, served)

		// Both are linked to the laptop and read from it.
		path := startNet1PhonePath(ctx, t, world)
		path.awaitEnforcing(ctx, t, networkId)
		local := net.JoinHostPort("127.0.0.1", strconv.Itoa(userNetFreePort(t)))
		if err := s5Wait(ctx, func() error {
			words, err := desk.run(ctx, "bridge", "forward", laptop.Name+":80:"+local)
			if err == nil && readUserNetForward(t, words).Target != first.SidecarId.String() {
				t.Fatalf("the way to the laptop is another: %q", words)
			}
			return err
		}); err != nil {
			t.Fatalf("reach the laptop's page by its name: %v\n%s", err, desk.recentLogs())
		}
		reads := func(name string, dial net1Dial, where string) *net1Reader {
			return &net1Reader{name: name, open: func(ctx context.Context, timeout time.Duration) error {
				openCtx, cancel := context.WithTimeout(ctx, timeout)
				defer cancel()
				body, err := served.get(openCtx, dial, "http://"+where+"/")
				if err == nil && string(body) != served.page {
					err = fmt.Errorf("the page has %d bytes that are not the laptop's", len(body))
				}
				return err
			}}
		}
		readers := []*net1Reader{
			reads(userVariantPhone, path.tun.DialContext, address.String()),
			reads(desk.Name, (&net.Dialer{}).DialContext, local),
		}
		dialTimeout := defaultUserNetSettings().DialTimeout
		traces := func() string {
			return fmt.Sprintf("the phone's VPN component: %+v\n%s\n%s", path.status(networkId), desk.recentLogs(), laptop.recentLogs())
		}
		for _, reader := range readers {
			if err := s5Wait(ctx, func() error { return reader.open(ctx, dialTimeout) }); err != nil {
				t.Fatalf("the %s opens the laptop's page: %v\n%s", reader.name, err, traces())
			}
			showUserNet(closing, reader.name, "the laptop's page", served.page, served.page)
		}

		// She removes the laptop. Both had a session with it, and nothing answers there any more.
		expectNet1Followed(t, closing, laptop.Name, first.ClientId, len(readers))
		removeNet1Client(ctx, t, world, laptop)
		awaitNet1SignedOut(ctx, t, laptop)
		for _, reader := range readers {
			closedCtx, cancelClosed := context.WithTimeout(ctx, defaultUserNetSettings().StepTimeout)
			err := s5Wait(closedCtx, func() error {
				// a try that the end of this wait cut off says nothing of the page
				if err := reader.open(closedCtx, home2ClosedDial); err == nil || closedCtx.Err() != nil {
					return errors.New("the page opens")
				}
				return nil
			})
			cancelClosed()
			if err != nil {
				t.Fatalf("the %s after the laptop was removed: %v\n%s", reader.name, err, traces())
			}
		}

		// She pairs it again. On its seed the run loses or refuses the first read of the laptop's client that one of the
		// two makes from here on.
		disturbed := []func(){}
		for point, reader := range readers {
			disturbed = append(disturbed, run.DisturbDevice(t, world, uint64(point), uint64(len(readers)), userVariantFault{
				Device: reader.name, Method: http.MethodGet, PathPrefix: "/sidecar/identity/" + first.SidecarId.String(),
			}))
		}
		laptop.Binding = enrollUserStartSelectionNetwork(ctx, t, laptop.s5NativeUr, world.World, &WorldNetwork{T3Network: world.Network}, "Bearer "+world.Credential)
		again := laptop.Binding
		if again.SidecarId != first.SidecarId || again.ClientId == first.ClientId || again.Generation != first.Generation+1 {
			t.Fatalf("the laptop paired again as %s generation %d on client %s, and was %s generation %d on client %s",
				again.SidecarId, again.Generation, again.ClientId, first.SidecarId, first.Generation, first.ClientId)
		}
		paired, timeout := time.Now(), net1FollowTimeout()
		for who, refresh := range map[string]time.Duration{
			"the phone":  sidecar.DefaultForwarderSettings(sidecar.ForwarderHostDesktop).BindingRefreshInterval,
			"the server": sidecar.DefaultBridgeComponentSettings().BindingRefreshInterval,
		} {
			if refresh < 10*timeout {
				t.Fatalf("CONTROL FAILED: %s looks at the laptop's client by itself every %s, which %s does not tell apart", who, refresh, timeout)
			}
		}
		followCtx, cancelFollow := context.WithTimeout(ctx, timeout)
		defer cancelFollow()
		followed := make(chan error, len(readers))
		for _, reader := range readers {
			go func() {
				err := s5Wait(followCtx, func() error { return reader.open(followCtx, dialTimeout) })
				if err != nil {
					err = fmt.Errorf("the %s: %w", reader.name, err)
				}
				followed <- err
			}()
		}
		var lost error
		for range readers {
			lost = errors.Join(lost, <-followed)
		}
		if lost != nil {
			t.Fatalf("%s after the laptop paired again its page does not open: %v\n%s", time.Since(paired).Round(time.Second), lost, traces())
		}
		t.Logf("both open the laptop's page at its new client %s after it paired again", time.Since(paired).Round(time.Millisecond))
		for _, over := range disturbed {
			over()
		}
		awaitNet1Address(ctx, t, laptop, "the address it had before it paired again", func(shown *net1Address) bool {
			return slices.Equal(shown.Addresses, []netip.Addr{address})
		})
		awaitUserNetListing(ctx, t, desk, []string{"  name       " + address.String() + " " + laptop.Name})

		// nothing answers at the client she removed, and nobody was let try
		if model.GetNetworkClient(ctx, server.Id(first.ClientId)) != nil {
			t.Error("the client Dana removed is a client of her network's still")
		}
		if count := net1ContractsPastRemoval(ctx, first.ClientId); count != 0 {
			t.Errorf("%d contracts were made with the client Dana removed", count)
		}
		path.close()
		closeNet1Pair(ctx, t, world, closing, []string{"delegation by phone"}, laptop, desk)
	})
	run.Complete()
}
