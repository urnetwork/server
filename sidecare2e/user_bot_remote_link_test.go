//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// BOT-5's way from Dana's other devices to her desktop: the devices' registered SSH keys, the desktop's SSH endpoint,
// the signed roster and the app's own management views are the shipped ones. The bridge between two devices is a
// loopback stream here, which names the device that dialed as the bridge's verified principal does.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// The longest a view may take to show what the desktop already did.
const userBot5ViewTimeout = 30 * time.Second

// What a dial meets while the desktop sleeps.
var errUserBot5Asleep = errors.New("the desktop does not answer")

// The bridge to Dana's desktop. A device's stream can be cut and refused, and the desktop can sleep.
type userBot5Link struct {
	ctx       context.Context
	networkId sidecar.Id
	desktopId sidecar.Id
	endpoint  *sidecar.SshDeviceEndpoint

	stateLock sync.Mutex
	// the device the bridge verified for each stream the desktop accepted
	principals map[net.Conn]sidecar.Id
	conns      map[sidecar.Id][]net.Conn
	down       map[sidecar.Id]bool
	// a device whose streams the bridge attributes to another, for a stolen key's case
	attributed map[sidecar.Id]sidecar.Id
	serving    sync.WaitGroup
}

// The desktop's side, once its own SSH key is registered.
func newUserBot5Link(ctx context.Context, t testing.TB, desktop *sidecar.Sidecar) *userBot5Link {
	t.Helper()
	identity := desktop.Identity()
	link := &userBot5Link{ctx: ctx, networkId: identity.NetworkId, desktopId: identity.SidecarId,
		principals: map[net.Conn]sidecar.Id{}, conns: map[sidecar.Id][]net.Conn{}, down: map[sidecar.Id]bool{}, attributed: map[sidecar.Id]sidecar.Id{}}
	endpoint, err := desktop.NewSshDeviceEndpoint(link.flow)
	if err != nil {
		t.Fatalf("open the desktop's endpoint for its owner's devices: %v", err)
	}
	link.endpoint = endpoint
	t.Cleanup(link.close)
	return link
}

// The bridge's verified principal for a delivered stream, never the stream's address.
func (self *userBot5Link) flow(ctx context.Context, conn net.Conn) (sidecar.Id, sidecar.AclSubject, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	deviceId, ok := self.principals[conn]
	if !ok || ctx.Err() != nil {
		return sidecar.Id{}, sidecar.AclSubject{}, errUserBot5Asleep
	}
	return self.networkId, sidecar.AclSidecarSubject(deviceId), nil
}

// The dial one device's roster owns.
func (self *userBot5Link) dial(deviceId sidecar.Id) sidecar.SshDeviceDial {
	return func(ctx context.Context, networkId sidecar.Id, targetId sidecar.Id) (net.Conn, error) {
		if networkId != self.networkId || targetId != self.desktopId {
			return nil, sidecar.ErrRemoteHarnessUnavailable
		}
		client, server, err := userBot5Stream(ctx)
		if err != nil {
			return nil, err
		}
		accepted := func() bool {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if self.ctx.Err() != nil || self.down[deviceId] {
				return false
			}
			principal := deviceId
			if other, ok := self.attributed[deviceId]; ok {
				principal = other
			}
			self.principals[server] = principal
			self.conns[deviceId] = append(self.conns[deviceId], client, server)
			self.serving.Add(1)
			return true
		}()
		if !accepted {
			client.Close()
			server.Close()
			return nil, errUserBot5Asleep
		}
		go func() {
			defer self.serving.Done()
			// a cut or refused stream ends with an error, which the dialing device's view shows
			self.endpoint.Serve(self.ctx, server)
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			delete(self.principals, server)
		}()
		return client, nil
	}
}

// One connected loopback stream, both ends in this process.
func userBot5Stream(ctx context.Context) (net.Conn, net.Conn, error) {
	listener, err := new(net.ListenConfig).Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, nil, err
	}
	defer listener.Close()
	client, err := new(net.Dialer).DialContext(ctx, "tcp4", listener.Addr().String())
	if err != nil {
		return nil, nil, err
	}
	server, err := listener.Accept()
	if err != nil {
		client.Close()
		return nil, nil, err
	}
	return client, server, nil
}

// Cuts the devices' streams and refuses new ones until restore.
func (self *userBot5Link) cut(deviceIds ...sidecar.Id) {
	conns := func() []net.Conn {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		conns := []net.Conn{}
		for _, deviceId := range deviceIds {
			self.down[deviceId] = true
			conns = append(conns, self.conns[deviceId]...)
			delete(self.conns, deviceId)
		}
		return conns
	}()
	for _, conn := range conns {
		conn.Close()
	}
}

// Lets the devices reach the desktop again.
func (self *userBot5Link) restore(deviceIds ...sidecar.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, deviceId := range deviceIds {
		delete(self.down, deviceId)
	}
}

// Has the bridge attribute deviceId's next streams to otherId, or to itself again where they are the same.
func (self *userBot5Link) attribute(deviceId sidecar.Id, otherId sidecar.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if deviceId == otherId {
		delete(self.attributed, deviceId)
		return
	}
	self.attributed[deviceId] = otherId
}

// Ends every stream and waits for the desktop's side of each.
func (self *userBot5Link) close() {
	self.stateLock.Lock()
	deviceIds := []sidecar.Id{}
	for deviceId := range self.conns {
		deviceIds = append(deviceIds, deviceId)
	}
	self.stateLock.Unlock()
	self.cut(deviceIds...)
	self.serving.Wait()
}

// Registers a device's own SSH key as its owner does: the preview names this device and network, a decline files
// nothing and uses the reference up, and a fresh one confirmed is filed.
func registerUserBot5Key(ctx context.Context, t testing.TB, core *sidecar.Sidecar, call func(operation string, body any) (*sidecar.HarnessRemoteKeyPreview, error)) {
	t.Helper()
	if err := confirmUserBot5Key(ctx, t, core, call); err != nil {
		t.Fatalf("confirm the review of the device's SSH key: %v", err)
	}
}

// registerUserBot5Key's review, answering what the owner is told when she confirms it.
func confirmUserBot5Key(ctx context.Context, t testing.TB, core *sidecar.Sidecar, call func(operation string, body any) (*sidecar.HarnessRemoteKeyPreview, error)) (told error) {
	t.Helper()
	identity := core.Identity()
	// each review names the config this device follows, and one it has only heard of would be waited for
	syncUserBot5(ctx, t, core)
	for _, confirmed := range []bool{false, true} {
		preview, err := call("register_key_preview", nil)
		if err != nil || preview == nil || preview.Reference == "" || preview.Network != identity.NetworkId.String() ||
			preview.Device != identity.SidecarId.String() || preview.Purpose != "ssh" || preview.Fingerprint == "" {
			state, facts := core.ConfigFollower().Client().State(), ""
			if acl, aclErr := state.Acl(); aclErr == nil {
				facts = fmt.Sprintf("consented %t", acl.Consented(identity.SidecarId))
			}
			t.Fatalf("review the SSH key of %s, %s, at version %d with enclaves %t: %+v, %v", identity.SidecarId, facts,
				state.Pin().GetVersion(), state.AuthFeatureOn(sidecar.AuthFeatureEnclaves), preview, err)
		}
		confirmation := &sidecar.HarnessRemoteKeyConfirmation{Reference: preview.Reference, Confirmed: confirmed}
		_, told = call("register_key", confirmation)
		if !confirmed {
			if told == nil {
				t.Fatal("declining the review of the device's SSH key filed it")
			}
			if _, err := call("register_key", &sidecar.HarnessRemoteKeyConfirmation{Reference: preview.Reference, Confirmed: true}); err == nil {
				t.Fatal("a declined SSH key review was confirmed afterwards")
			}
		}
	}
	if err := ctx.Err(); err != nil {
		t.Fatal(err)
	}
	return told
}

// A device whose person sits at its terminal: the daemon's control, as `ur harness` reaches it.
func registerUserBot5DaemonKey(ctx context.Context, t testing.TB, core *sidecar.Sidecar) {
	t.Helper()
	call, closeControl := userBot5DaemonControl(ctx, core)
	defer closeControl()
	registerUserBot5Key(ctx, t, core, call)
}

// The daemon's control as registerUserBot5Key calls it, until closeControl.
func userBot5DaemonControl(ctx context.Context, core *sidecar.Sidecar) (call func(operation string, body any) (*sidecar.HarnessRemoteKeyPreview, error), closeControl func()) {
	control := core.NewHarnessRemoteControl(ctx)
	return func(operation string, body any) (*sidecar.HarnessRemoteKeyPreview, error) {
		params := &sidecar.HarnessRemoteParams{Network: core.Identity().NetworkId.String(), Operation: operation}
		if body != nil {
			raw, err := json.Marshal(body)
			if err != nil {
				return nil, err
			}
			params.Body = raw
		}
		reply, err := control.Call(ctx, params)
		if err != nil {
			return nil, err
		}
		return reply.Key, nil
	}, func() { control.Close() }
}

// One of Dana's other devices: its app, its management view and what the view has shown.
type userBot5Device struct {
	app     *sdk.Sidecar
	core    *sidecar.Sidecar
	view    *sdk.SidecarHarness
	id      sidecar.Id
	harness string

	stateLock sync.Mutex
	events    []*sidecar.HarnessEvent
	states    []string
	changed   chan struct{}
	broken    error
}

// Opens the app's view, registers the device's key and gives the roster its way to the desktop.
func newUserBot5Device(ctx context.Context, t testing.TB, app *sdk.Sidecar, desktopId sidecar.Id) *userBot5Device {
	t.Helper()
	core := app.Core()
	device := &userBot5Device{app: app, core: core, view: userBot4PhoneView(t, app), id: core.Identity().SidecarId,
		harness: "device:" + desktopId.String(), changed: make(chan struct{})}
	registerUserBot5Key(ctx, t, core, func(operation string, body any) (*sidecar.HarnessRemoteKeyPreview, error) {
		if confirmation, ok := body.(*sidecar.HarnessRemoteKeyConfirmation); ok {
			return nil, device.view.RegisterRemoteKey(confirmation.Reference, confirmation.Confirmed)
		}
		text, err := device.view.PreviewRemoteKey()
		if err != nil {
			return nil, err
		}
		preview := &sidecar.HarnessRemoteKeyPreview{}
		return preview, json.Unmarshal([]byte(text), preview)
	})
	sub := device.view.AddListener(device)
	t.Cleanup(sub.Close)
	return device
}

// The app's listener. An approval, a dialog of any kind or an attestation must never come over the link.
func (self *userBot5Device) OnEvent(eventJson string) {
	event := &sidecar.HarnessEvent{}
	err := json.Unmarshal([]byte(eventJson), event)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	defer func() {
		close(self.changed)
		self.changed = make(chan struct{})
	}()
	if err != nil {
		self.broken = err
		return
	}
	if event.Type == sidecar.HarnessEventAttachStatus {
		state := ""
		event.Decode("state", &state)
		self.states = append(self.states, state)
		return
	}
	if event.Enclave != self.harness || !userBot5CarriedEvent(event) {
		self.broken = fmt.Errorf("the link carried %s from %s", event.Type, event.Enclave)
		if dialog := event.UiRequest(); dialog != nil {
			self.broken = fmt.Errorf("%w: %s %q, one of %q", self.broken, dialog.Method, dialog.Title, dialog.Options)
		}
		return
	}
	// the desktop's own event, as its daemon reads it
	event.Enclave = ""
	self.events = append(self.events, event)
}

// Waits until what this device has shown meets check.
func (self *userBot5Device) await(ctx context.Context, t testing.TB, label string, check func(events []*sidecar.HarnessEvent, states []string) bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, userBot5ViewTimeout)
	defer cancel()
	for {
		self.stateLock.Lock()
		events, states, changed, broken := self.events, self.states, self.changed, self.broken
		self.stateLock.Unlock()
		if broken != nil {
			t.Fatalf("%s: %v", label, broken)
		}
		if check(events, states) {
			return
		}
		select {
		case <-changed:
		case <-ctx.Done():
			last := uint64(0)
			if 0 < len(events) {
				last = events[len(events)-1].Seq
			}
			t.Fatalf("%s: %d events up to %d, link states %v: %v", label, len(events), last, states, ctx.Err())
		}
	}
}

// Waits for the link's newest state.
func (self *userBot5Device) awaitState(ctx context.Context, t testing.TB, state string) {
	t.Helper()
	self.await(ctx, t, "the link to read "+state, func(_ []*sidecar.HarnessEvent, states []string) bool {
		return 0 < len(states) && states[len(states)-1] == state
	})
}

// Waits through the desktop's event at until, and returns what this device has shown.
func (self *userBot5Device) through(ctx context.Context, t testing.TB, until uint64) []*sidecar.HarnessEvent {
	t.Helper()
	var shown []*sidecar.HarnessEvent
	self.await(ctx, t, "the desktop's events", func(events []*sidecar.HarnessEvent, _ []string) bool {
		shown = events
		return 0 < len(events) && until <= events[len(events)-1].Seq
	})
	return shown
}

// The link states this device has shown.
func (self *userBot5Device) shown() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.states)
}

// The last event this device has shown.
func (self *userBot5Device) last() uint64 {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.events) == 0 {
		return 0
	}
	return self.events[len(self.events)-1].Seq
}

// Attaches to one of the desktop's runs and reads on from the last event shown.
func (self *userBot5Device) attach(ctx context.Context, t testing.TB, runId string, agentId string) {
	t.Helper()
	if attached, err := self.view.Attach(self.harness, runId); err != nil || attached != agentId {
		t.Fatalf("attach to the desktop's run: %q, %v, link states %v", attached, err, self.shown())
	}
	self.watch(ctx, t, agentId)
}

// Manages the desktop whole and reads the agent's run on from the last event shown.
func (self *userBot5Device) manage(ctx context.Context, t testing.TB, agentId string) {
	t.Helper()
	if err := self.view.Manage(self.harness); err != nil {
		t.Fatalf("manage the desktop: %v", err)
	}
	self.watch(ctx, t, agentId)
}

// Watches the agent from the last event the device has.
func (self *userBot5Device) watch(ctx context.Context, t testing.TB, agentId string) {
	t.Helper()
	options := userBot4Json(t, map[string]any{"agents": []string{agentId}, "from": map[string]uint64{agentId: self.last()}})
	if err := self.view.Watch(self.harness, options); err != nil {
		t.Fatalf("watch the desktop's run: %v", err)
	}
	self.awaitState(ctx, t, sidecar.HarnessAttachAttached)
}

// The agents the desktop lists to this device, read live over the link. Dana's other app has registered a key too, so it
// is listed beside the desktop, and runs no endpoint that could answer.
func (self *userBot5Device) agents(t testing.TB) []sidecar.HarnessManageAgent {
	t.Helper()
	list := userBot4Decode[sidecar.RemoteHarnessList](t, func() (string, error) { return self.view.Harnesses(`{"live":true}`) })
	at := slices.IndexFunc(list.Harnesses, func(entry *sidecar.RemoteHarnessListEntry) bool { return entry.Id == self.harness })
	if at < 0 || !list.Harnesses[at].Live || slices.ContainsFunc(list.Harnesses, func(entry *sidecar.RemoteHarnessListEntry) bool {
		return entry.Id != self.harness && (entry.Live || 0 < len(entry.Agents))
	}) {
		t.Fatalf("the device does not list the desktop alone as live: %s; %s", userBot4Json(t, list), self.reach(list))
	}
	return list.Harnesses[at].Agents
}

// What the attach rule reads in this device's own verified config, for a list that is wrong.
func (self *userBot5Device) reach(list *sidecar.RemoteHarnessList) string {
	state := self.core.ConfigFollower().Client().State()
	acl, err := state.Acl()
	if err != nil {
		return err.Error()
	}
	now := time.UnixMilli(max(state.TimeMs(), time.Now().UnixMilli()))
	facts := []string{fmt.Sprintf("version %d, document %t, enclaves %t", state.Pin().GetVersion(), acl.HasDocument(), state.AuthFeatureOn(sidecar.AuthFeatureEnclaves))}
	describe := func(id sidecar.Id) {
		row := state.SidecarRow(id)
		facts = append(facts, fmt.Sprintf("%s capabilities %d, ephemeral %t, revoked %d, admitted %d, consented %t, attach %t", id, row.GetCapabilities(),
			row.GetEphemeral(), row.GetRevokedAt(), row.GetAdmittedTimeMs()-now.UnixMilli(), acl.Consented(id),
			acl.AllowsDeviceHarnessAttach(sidecar.AclSidecarSubject(self.id), sidecar.AclSidecarSubject(id), "agent", now)))
	}
	describe(self.id)
	for _, entry := range list.Harnesses {
		if id, err := sidecar.ParseId(strings.TrimPrefix(entry.Id, "device:")); err == nil {
			describe(id)
		}
	}
	return strings.Join(facts, "; ")
}
