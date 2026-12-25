//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// What HOME-9, HOME-10 and HOME-11 share on Community: two people's screens side by side as they pair two islands, a
// phone whose VPN component forwards, and a socket that keeps what each visitor said.

package sidecare2e

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// One answer of a call of the app's that calls back once. An error of the call itself is the test's failure.
func userHomeAnswer[R any](ctx context.Context, t testing.TB, what string, call func(callback connect.ApiCallback[R])) R {
	t.Helper()
	answer, err := userHomeTry(ctx, call)
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	return answer
}

// userHomeAnswer of a call that may be refused.
func userHomeTry[R any](ctx context.Context, call func(callback connect.ApiCallback[R])) (R, error) {
	callback, results := connect.NewBlockingApiCallback[R](ctx)
	call(callback)
	select {
	case result := <-results:
		return result.Result, result.Error
	case <-ctx.Done():
		var none R
		return none, ctx.Err()
	}
}

// A VPN component's keychain, kept in memory.
type userHomeForwardKeys struct {
	stateLock sync.Mutex
	values    map[string]string
}

// Keeps the key as a phone's own key store does.
func (self *userHomeForwardKeys) PutSecret(name string, valueBase64 string) int32 {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.values[name] = valueBase64
	return sdk.SidecarForwardKeyStoreOk
}

// The key, or that there is none.
func (self *userHomeForwardKeys) GetSecret(name string) *sdk.SidecarForwardSecret {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if value, ok := self.values[name]; ok {
		return &sdk.SidecarForwardSecret{Status: sdk.SidecarForwardSecretPresent, ValueBase64: value}
	}
	return &sdk.SidecarForwardSecret{Status: sdk.SidecarForwardSecretAbsent}
}

// A key that isn't there is no error.
func (self *userHomeForwardKeys) DeleteSecret(name string) int32 {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.values, name)
	return sdk.SidecarForwardKeyStoreOk
}

// The device of a phone whose VPN component forwards, for userVariantSettings.PhoneDevice.
func userHomeForwardDevice(t testing.TB) *sdk.DeviceLocalSettings {
	t.Helper()
	return sdk.NewForwardingDeviceSettingsForTest(t, t.TempDir(), &userHomeForwardKeys{values: map[string]string{}})
}

// What the phone's VPN component enforces for its own network, nil before it has a role there.
func userHomeForwarding(phone *userSdkPhone, networkId sidecar.Id) *sdk.BridgeNetworkStatus {
	status := phone.device.GetBridgeStatus()
	if status == nil || status.Networks == nil {
		return nil
	}
	for i := range status.Networks.Len() {
		if each := status.Networks.Get(i); each.NetworkId != nil && each.NetworkId.String() == networkId.String() {
			return each
		}
	}
	return nil
}

// Waits until the phone's VPN component enforces a policy no older than version.
func awaitUserHomeForwarding(ctx context.Context, t testing.TB, phone *userSdkPhone, networkId sidecar.Id, version uint64) *sdk.BridgeStatus {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	if err := s5Wait(wait, func() error {
		network := userHomeForwarding(phone, networkId)
		if network == nil {
			return errors.New("it has no role in the network")
		}
		if network.Posture != "enforcing_doc" || network.CompiledN < int64(version) {
			return fmt.Errorf("it is %s at %d (tip %d, keys %s)", network.Posture, network.CompiledN, network.TipN, network.KeySet)
		}
		return nil
	}); err != nil {
		t.Fatalf("the phone's VPN component does not enforce the policy at %d: %v", version, err)
	}
	return phone.device.GetBridgeStatus()
}

// A small service on a device, which answers each line with itself and keeps it.
type userHomeEcho struct {
	Address string

	stateLock sync.Mutex
	lines     []string
	conns     []net.Conn
}

// A server that sends every line back, and ends each visit before the test does.
func newUserHomeEcho(t testing.TB) *userHomeEcho {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	self := &userHomeEcho{Address: listener.Addr().String()}
	var visits sync.WaitGroup
	served := make(chan struct{})
	go func() {
		defer close(served)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				self.conns = append(self.conns, conn)
			}()
			visits.Add(1)
			go func() {
				defer visits.Done()
				defer conn.Close()
				self.serve(conn)
			}()
		}
	}()
	userVariantCleanup(t, func() {
		listener.Close()
		<-served
		self.stateLock.Lock()
		conns := slices.Clone(self.conns)
		self.stateLock.Unlock()
		for _, conn := range conns {
			conn.Close()
		}
		visits.Wait()
	})
	return self
}

// Sends each line back until the visitor leaves.
func (self *userHomeEcho) serve(conn net.Conn) {
	reader := bufio.NewReader(conn)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.lines = append(self.lines, strings.TrimSuffix(line, "\n"))
		}()
		if _, err := conn.Write([]byte(line)); err != nil {
			return
		}
	}
}

// Every line a visitor said, in the order they came.
func (self *userHomeEcho) Lines() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.lines)
}

// What a visitor's two ends have in common: an app's socket and the core's own stream.
type userHomeStream interface {
	SetReadDeadline(deadline time.Time) error
	Read(data []byte) (int, error)
	Write(data []byte) (int, error)
	Close() error
}

// An app's socket as a stream.
type userHomeAppStream struct{ socket *sdk.Socket }

func (self *userHomeAppStream) SetReadDeadline(deadline time.Time) error {
	return self.socket.SetReadDeadlineMillis(deadline.UnixMilli())
}

// Reads as an app does. The other side's end is an error here, since no step of the case expects it.
func (self *userHomeAppStream) Read(data []byte) (int, error) {
	read, err := self.socket.Read(len(data))
	if read == nil {
		return 0, err
	}
	if read.Eof {
		return copy(data, read.Data), errors.New("the other side ended the stream")
	}
	return copy(data, read.Data), err
}

func (self *userHomeAppStream) Write(data []byte) (int, error) { return self.socket.Write(data) }

func (self *userHomeAppStream) Close() error { return self.socket.Close() }

// Dials address from the phone's app, as a screen of the app that uses the service does.
func dialUserHome(phone *userSdkPhone, address string) (userHomeStream, error) {
	socket, err := phone.app.GetSockets().Dial(address, (20 * time.Second).Milliseconds())
	if err != nil {
		return nil, err
	}
	return &userHomeAppStream{socket: socket}, nil
}

// Says line on the stream and hears it back.
func sayUserHome(stream userHomeStream, line string) error {
	if _, err := stream.Write([]byte(line + "\n")); err != nil {
		return fmt.Errorf("say it: %w", err)
	}
	if err := stream.SetReadDeadline(time.Now().Add(20 * time.Second)); err != nil {
		return err
	}
	heard := make([]byte, 0, len(line)+1)
	for len(heard) < len(line)+1 {
		buffer := make([]byte, len(line)+1-len(heard))
		n, err := stream.Read(buffer)
		heard = append(heard, buffer[:n]...)
		if err != nil {
			return fmt.Errorf("hear it: %w", err)
		}
	}
	if string(heard) != line+"\n" {
		return fmt.Errorf("heard %q", heard)
	}
	return nil
}

// Dials address from the phone until its owner's service answers with line, and leaves the stream open.
func visitUserHome(ctx context.Context, t testing.TB, phone *userSdkPhone, address string, line string) userHomeStream {
	t.Helper()
	var stream userHomeStream
	wait, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := s5Wait(wait, func() error {
		dialed, err := dialUserHome(phone, address)
		// the listener's device may be a moment behind the policy or the admission that lets this one in
		if err != nil {
			return err
		}
		stream = dialed
		return nil
	}); err != nil {
		t.Fatalf("visit %s: %v", address, err)
	}
	userVariantCleanup(t, func() { stream.Close() })
	if err := sayUserHome(stream, line); err != nil {
		t.Fatalf("use %s: %v", address, err)
	}
	return stream
}

// The stream ends because the listener's device took back what it stood on, within the bound a revocation has.
func requireUserHomeRevoked(t testing.TB, what string, stream userHomeStream) {
	t.Helper()
	if err := stream.SetReadDeadline(time.Now().Add(20 * time.Second)); err != nil {
		t.Errorf("%s: %v", what, err)
		return
	}
	n, err := stream.Read(make([]byte, 1))
	var reset *sidecar.SocketCodeError
	if n != 0 || !errors.Is(err, sidecar.ErrSocketReset) || !errors.As(err, &reset) || reset.ResetCode != protocol.StreamResetCode_RST_REVOKED {
		t.Errorf("%s was not reset as revoked: %d bytes, %v", what, n, err)
	}
}

// Pairs the `ur` device with the phone's island as their person does, a screen in each hand: both open pairing, which is
// when each lists the other, `ur pair add` offers it, both show one number, and each gets its yes. It answers the
// device's island as the phone's list named it, which a dial of its store has to name.
func pairUserHome(ctx context.Context, t testing.TB, native *userVariantNative, phone *userSdkPhone) *sidecar.IslandPairingCandidate {
	t.Helper()
	core, pairings := phone.app.Core(), phone.app.Storage().Pairings()
	phoneId, nativeId := core.Identity().SidecarId, native.Binding.SidecarId
	opening := native.Terminal(ctx, t, "pair", "add")
	opening.Await("[y/N] ")
	opening.Answer("yes")
	if words := opening.Finish(); !strings.Contains(words, "pairing is open on this device until ") {
		t.Fatalf("ur pair add on the %s does not say pairing is open: %q", native.Name, words)
	}
	userVariantResult(ctx, t, "open pairing on the phone", func(callback sdk.SidecarResultCallback) { pairings.Open(callback) })
	var candidate *sidecar.IslandPairingCandidate
	listing, cancel := context.WithTimeout(ctx, home2Notice)
	defer cancel()
	for candidate == nil {
		output, err := native.run(ctx, "pair", "ls")
		onPhone, phoneErr := core.IslandPairings(ctx)
		if err != nil || phoneErr != nil {
			t.Fatalf("list the devices to pair with: on the %s %v %s, on the phone %v", native.Name, err, output, phoneErr)
		}
		at := slices.IndexFunc(onPhone.Candidates, func(each *sidecar.IslandPairingCandidate) bool { return each.SidecarId == nativeId })
		if 0 <= at && strings.Contains(output, phoneId.String()) {
			candidate = onPhone.Candidates[at]
			continue
		}
		missing := fmt.Sprintf("the phone lists %d devices, the %s among them: %t; the %s lists\n%s", len(onPhone.Candidates), native.Name, 0 <= at, native.Name, output)
		select {
		case <-listing.Done():
			t.Fatalf("each device on the other's list: %v: %s", listing.Err(), missing)
		case <-time.After(200 * time.Millisecond):
		}
	}

	adding := native.Terminal(ctx, t, "pair", "add", phoneId.String())
	adding.Await("[y/N] ")
	adding.Answer("yes")
	number := strings.Join(home2Group.FindAllString(adding.Await(home2Question), -1), "")
	adding.Await("[y/N] ")
	if len(number) != 60 {
		t.Fatalf("ur pair add on the %s shows no pairing number: %q", native.Name, number)
	}
	awaitUserHomePairing(ctx, t, phone, nativeId, "incoming", "confirming")
	peerId, err := sdk.ParseId(nativeId.String())
	if err != nil {
		t.Fatal(err)
	}
	pairing := userHomeAnswer(ctx, t, "accept the pairing on the phone", func(callback connect.ApiCallback[*sdk.SidecarPairing]) { pairings.Start(peerId, callback) })
	if shown := strings.Join(strings.Fields(pairing.Number), ""); shown != number {
		t.Fatalf("the phone shows %q and the %s %q", shown, native.Name, number)
	}
	userVariantResult(ctx, t, "say on the phone that the numbers match", func(callback sdk.SidecarResultCallback) {
		pairings.Confirm(pairing.PairingId, true, callback)
	})
	adding.Answer("yes")
	adding.Finish()
	awaitUserHomePairing(ctx, t, phone, nativeId, "paired")
	paired := regexp.MustCompile(regexp.QuoteMeta(phoneId.String()) + `[^\n]*\n\s+paired`)
	userRecoveryWait(ctx, t, "the pairing on the "+native.Name, func() (bool, error) {
		output, err := native.run(ctx, "pair", "ls")
		return err == nil && paired.MatchString(output), fmt.Errorf("%v %s", err, output)
	})
	return candidate
}

// Waits until the phone lists its pairing with peerId in one of states.
func awaitUserHomePairing(ctx context.Context, t testing.TB, phone *userSdkPhone, peerId sidecar.Id, states ...string) *sdk.SidecarPairing {
	t.Helper()
	var found *sdk.SidecarPairing
	userRecoveryWait(ctx, t, "a pairing that is "+strings.Join(states, " or "), func() (bool, error) {
		list, err := userHomeTry(ctx, func(callback connect.ApiCallback[*sdk.SidecarPairingList]) {
			phone.app.Storage().Pairings().List(callback)
		})
		if err != nil {
			return false, err
		}
		shown := []string{}
		for i := range list.Len() {
			each := list.Get(i)
			if each.PeerId == nil || each.PeerId.String() != peerId.String() {
				continue
			}
			if slices.Contains(states, each.State) {
				found = each
				return true, nil
			}
			shown = append(shown, each.State)
		}
		return false, fmt.Errorf("the phone shows it as %q", shown)
	})
	return found
}

// Takes a device away on app's list as lost: the preview names it, its person's yes signs the removal, and the list then
// shows it as revoked.
func removeUserHomeDevice(ctx context.Context, t testing.TB, app *sdk.Sidecar, sidecarId sidecar.Id) {
	t.Helper()
	approvals := app.GetApprovals()
	device := userStart2Device(app, sidecarId)
	if device == nil {
		t.Fatal("the app does not list the device it removes")
	}
	plan := userHomeAnswer(ctx, t, "preview the removal", func(callback connect.ApiCallback[*sdk.SidecarRevokePlan]) {
		approvals.PreviewRevokeDevice(device.SidecarId, sdk.SidecarRevokeLost, 0, 0, callback)
	})
	if plan == nil || plan.Code != "" || plan.SidecarId == nil || plan.SidecarId.String() != sidecarId.String() {
		t.Fatalf("the app previews another removal: %+v", plan)
	}
	userVariantResult(ctx, t, "remove the device", func(callback sdk.SidecarResultCallback) { approvals.RevokeDevice(plan.PlanId, nil, callback) })
	userRecoveryWait(ctx, t, "the removed device's place on the list", func() (bool, error) {
		devices := approvals.GetDevices()
		if devices == nil {
			return false, errors.New("the app has no device list")
		}
		for i := range devices.Len() {
			if each := devices.Get(i); each.SidecarId != nil && each.SidecarId.String() == sidecarId.String() {
				return each.State == sdk.SidecarDeviceRevoked, fmt.Errorf("it is %s", each.State)
			}
		}
		return false, errors.New("the list has lost it")
	})
}
