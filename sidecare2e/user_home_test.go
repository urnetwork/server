//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack

// HOME-9 exercises the shipped Community-tier mail path with a private MX,
// paired SDK control socket and native IMAP. This fixture uses the shared EVS
// mailbox, a signed listener grant and the existing mail indexer.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mxedgeservice"
	"github.com/urnetwork/sidecar/protocol"
)

// Saves one named inbound delivery and the exact bytes the sender will retry.
type home9MailMessage struct {
	delivery *WorldMailDelivery
	subject  string
	id       string
	body     string
}

// Makes a normal DKIM-signed message on the private sender's domain.
func newHome9MailMessage(t testing.TB, ctx context.Context, sender *worldInternetSender, route *WorldMailDns, from, to, label, subject, body string) home9MailMessage {
	t.Helper()
	id := label + "@" + sender.Domain()
	message, err := sender.Message(ctx, worldSenderAligned, from, to, subject, id, body)
	if err != nil {
		t.Fatal(err)
	}
	return home9MailMessage{
		delivery: &WorldMailDelivery{Dns: route, From: from, To: []string{to}, Message: message},
		subject:  subject, id: id, body: body,
	}
}

// Checks the reader's actual mail view and message body after a wire acceptance.
func readHome9MailMessage(t testing.TB, ctx context.Context, world *World, device *sidecart3.T3Device, client *sidecar.MailClient, message home9MailMessage,
	settings *WorldMailSettings) *WorldMailMessage {
	t.Helper()
	read, err := world.AwaitMailMessage(ctx, device, client, message.subject, nil, settings)
	if err != nil {
		t.Fatalf("read %q in Sam's mailbox: %v", message.subject, err)
	}
	worldSmokeMailCheck(t, device, read, message.delivery.From, message.id, message.body, sidecar.MailTrustUntrusted)
	return read
}

// The Inbox holds exactly one row per subject through the receiver's return and handoff.
func requireHome9Inbox(t testing.TB, ctx context.Context, client *sidecar.MailClient, subjects ...string) {
	t.Helper()
	page, err := client.List(ctx, &sidecar.MailListArgs{Folder: sidecar.MailFolderInbox, Limit: 25})
	if err != nil {
		t.Fatal(err)
	}
	var actual []string
	for _, row := range page.Entries {
		actual = append(actual, row.Entry.GetSubject())
	}
	slices.Sort(actual)
	want := slices.Clone(subjects)
	slices.Sort(want)
	if page.Next != nil || !slices.Equal(actual, want) {
		t.Fatalf("Sam's Inbox has %q, expected exactly %q", actual, want)
	}
}

// Gets the actual edge-side authorized dialer, not an observer's route guess.
func home9MailEdgeDialer(t testing.TB, ctx context.Context, ready <-chan *sidecar.SocketEdgeDialer) *sidecar.SocketEdgeDialer {
	t.Helper()
	select {
	case dialer := <-ready:
		return dialer
	case <-ctx.Done():
		t.Fatalf("wait for the MX dialer: %v", ctx.Err())
		return nil
	}
}

// Waits for a real mail operation's observable asynchronous state change.
func awaitHome9Mail(t testing.TB, ctx context.Context, settings *WorldMailSettings, phase string, ready func(context.Context) bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	for !ready(ctx) {
		select {
		case <-time.After(settings.RetryInterval):
		case <-ctx.Done():
			t.Fatalf("wait for %s: %v", phase, ctx.Err())
		}
	}
}

// Waits for the real socket service to stop returning the receiver, after its close or unlisten.
func awaitHome9MailNoReceiver(t testing.TB, ctx context.Context, dialer *sidecar.SocketEdgeDialer, route *model.MailRoute, settings *WorldMailSettings) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	request := &sidecar.SocketEdgeDialRequest{
		NetworkId: sidecar.Id(route.NetworkId), NetworkLabel: route.Label,
		Name: (&mxedgeservice.MailRoute{Host: route.Host}).SocketName(), Protocol: mxedgeservice.MxFindProtocol,
	}
	for {
		stream, err := dialer.Dial(ctx, request)
		if stream != nil {
			stream.Close()
		}
		if errors.Is(err, sidecar.ErrSocketNoListener) {
			return
		}
		if err != nil && !errors.Is(err, sidecar.ErrSocketUnavailable) {
			t.Fatalf("the MX could not observe the receiver's unlisten: %v", err)
		}
		select {
		case <-time.After(settings.RetryInterval):
		case <-ctx.Done():
			t.Fatalf("the MX kept finding the retired listener: %v", ctx.Err())
		}
	}
}

// Restarts the enrolled device and discards the world's registration marker for its old run.
func restartHome9MailDevice(t testing.TB, ctx context.Context, world *World, device *sidecart3.T3Device, acts ...sidecar.SidecarActionKind) {
	t.Helper()
	if err := device.Restart(ctx); err != nil {
		t.Fatal(err)
	}
	world.socketsLock.Lock()
	delete(world.socketsStarted, device)
	world.socketsLock.Unlock()
	if len(acts) > 0 {
		if _, err := world.InstallDeviceGate(ctx, device, acts...); err != nil {
			t.Fatal(err)
		}
	} else if _, err := world.InstallApprovalGate(ctx, device); err != nil {
		t.Fatal(err)
	}
}

// The native app group pairs only the hosted laptop selected by the child's network.
type home9MailPairTarget struct {
	core          *sidecar.Sidecar
	retryInterval time.Duration
}

// Reuses native Pair and returns the real credential generation the core bound.
func (self *home9MailPairTarget) PairChild(ctx context.Context, childJwt string) (*sidecar.DaemonPairReply, error) {
	networkId, ok := sidecar.DaemonPairNetwork(childJwt)
	if !ok || networkId != self.core.Identity().NetworkId {
		return nil, sidecar.ErrSidecarPairToken
	}
	if err := self.core.Pair(ctx, childJwt); err != nil {
		return nil, err
	}
	generation := self.core.BoundGeneration()
	for {
		status := self.core.Status()
		if status.State == sidecar.SidecarStateOnline && status.Generation == generation {
			return &sidecar.DaemonPairReply{NetworkId: networkId, Generation: generation}, nil
		}
		select {
		case <-time.After(self.retryInterval):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// Uses the native control socket, pair method, send methods and local mail listeners.
// The CLI's status and indexer delivery are wired to the underlying enrolled core.
func openHome9MailDaemon(t testing.TB, ctx context.Context, directory, instance string, core *sidecar.Sidecar) (*sidecar.Daemon, func()) {
	t.Helper()
	local := sidecar.DefaultSidecarSettings().LocalSettings
	local.FirstPort = 0
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: instance, StateDirectory: directory, Version: sidecar.Version,
		SocketPath: filepath.Join(directory, sidecar.DaemonAppGroupSocketName(instance)), Local: local, Listen: []string{"127.0.0.1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	stop := sync.OnceFunc(func() {
		daemon.Close()
		if err := <-done; err != nil {
			t.Errorf("close Sam's local mail service: %v", err)
		}
	})
	t.Cleanup(stop)
	if err := daemon.AddSidecar(core.Identity().NetworkId, core); err != nil {
		t.Fatal(err)
	}
	pairTarget := &home9MailPairTarget{core: core, retryInterval: DefaultWorldMailSettings().RetryInterval}
	methods := append(sidecar.DaemonMailSendMethods(nil), sidecar.DaemonPairMethod(pairTarget), sidecar.DaemonEventsMethod(daemon.Events()),
		&sidecar.DaemonMethod{Name: "status", Handler: func(context.Context, *sidecar.DaemonCall) (any, error) {
			state, identity := core.Status(), core.Identity()
			if identity == nil {
				return map[string]any{"state": state.State, "reason": state.Reason, "generation": state.Generation}, nil
			}
			row := map[string]any{
				"network_id": identity.NetworkId, "sidecar_id": identity.SidecarId, "state": state.State, "reason": state.Reason, "generation": state.Generation,
			}
			return map[string]any{"state": state.State, "reason": state.Reason, "generation": state.Generation, "networks": []any{row}}, nil
		}},
		&sidecar.DaemonMethod{Name: "indexer.designate", Network: true, Confirm: true, Handler: home9MailDesignation(true)},
		&sidecar.DaemonMethod{Name: "indexer.retire_scope", Network: true, Confirm: true, Handler: home9MailDesignation(false)},
	)
	for _, method := range methods {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	return daemon, stop
}

// The SDK's two confirmed indexer methods reach the real mail designation on the hosted Sidecar.
func home9MailDesignation(enabled bool) func(context.Context, *sidecar.DaemonCall) (any, error) {
	return func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
		var args struct {
			Scope    protocol.IndexerScope     `json:"scope"`
			Services []protocol.IndexerService `json:"services"`
		}
		if err := json.Unmarshal(call.Params, &args); err != nil {
			return nil, err
		}
		if args.Scope != protocol.IndexerScope_INDEXER_SCOPE_MEMBER ||
			(enabled && !slices.Equal(args.Services, []protocol.IndexerService{protocol.IndexerService_INDEXER_SERVICE_MAIL})) ||
			(!enabled && len(args.Services) != 0) {
			return nil, errors.New("expected the SDK's member mail designation")
		}
		client, err := call.Sidecar.Mail()
		if err != nil {
			return nil, err
		}
		return map[string]any{}, client.SetReceiverEnabled(ctx, enabled, sidecar.SidecarActConfirmed, nil)
	}
}

// Mints the actual SDK parent device and pairs its child to Sam's existing laptop identity.
func pairHome9MailPhone(t testing.TB, ctx context.Context, world *World, space *sdk.NetworkSpace, app *sdk.Sidecar, network *WorldNetwork,
	laptop *sidecart3.T3Device) *sdk.DeviceLocal {
	t.Helper()
	root, signIn, err := model.MintNetworkSignIn(ctx, network.OwnerUserId, network.NetworkId, "password", false)
	if err != nil || signIn == nil || root == "" {
		t.Fatalf("open Sam's synthetic account session: %v", err)
	}
	api := space.GetApi()
	previous := api.GetByJwt()
	api.SetByJwt(root)
	parent, err := api.AuthNetworkClientSyncWithContext(ctx, &sdk.AuthNetworkClientArgs{DeviceDescription: "Sam's phone", DeviceSpec: "private mail fixture"})
	api.SetByJwt(previous)
	if err != nil || parent == nil || parent.Error != nil || parent.ClientId == nil || parent.ByClientJwt == "" {
		t.Fatalf("open Sam's SDK phone parent: %v", err)
	}
	settings := sdk.DefaultDeviceLocalSettings()
	settings.AllowProvider, settings.ProvideExtenderEnabled, settings.EnableRpc = false, false, false
	device, err := sdk.NewDeviceLocal(space, parent.ByClientJwt, "Sam's phone", "private mail fixture", "home-mail", sdk.NewId(), settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(device.Close)
	before := laptop.Sidecar().Identity()
	s12SdkResult(ctx, t, "pair Sam's SDK app through the native daemon", func(callback sdk.SidecarResultCallback) {
		app.EnrollWithDevice(device, callback)
	})
	if paired := app.GetSidecarId(); paired == nil || paired.String() != before.SidecarId.String() {
		t.Fatal("the phone did not pair to Sam's existing laptop")
	}
	bindings, err := model.GetSidecarCurrentClients(ctx, []server.Id{server.Id(before.SidecarId)})
	if err != nil {
		t.Fatal(err)
	}
	binding := bindings[server.Id(before.SidecarId)]
	if binding == nil || binding.Generation != before.Generation+1 || binding.ClientId == server.Id(before.ClientId) {
		t.Fatal("the laptop did not bind the phone's new child client generation")
	}
	parentId, err := server.ParseId(parent.ClientId.String())
	if err != nil {
		t.Fatal(err)
	}
	claims, err := session.ParseByJwt(ctx, world.T3().Api().ClientToken(sidecar.Id(binding.ClientId)))
	if err != nil || claims.RootClientId == nil || *claims.RootClientId != parentId || claims.NetworkId != network.NetworkId ||
		claims.ClientId == nil || *claims.ClientId != binding.ClientId ||
		!claims.AdminRefused || !claims.StrictExp {
		t.Fatal("the paired laptop's new client did not keep the phone parent's scope")
	}
	return device
}

// An unsent draft remains with the app when the receiver cannot be reached.
func home9MailDraft(from, to, subject, body string) *sdk.SidecarDraft {
	recipients := sdk.NewStringList()
	recipients.Add(to)
	return &sdk.SidecarDraft{From: from, To: recipients, Subject: subject, Body: body}
}

// Takes the SDK's terminal send result without converting a temporary offline result into a successful send.
func sendHome9MailSdk(t testing.TB, ctx context.Context, mail *sdk.SidecarMail, draft *sdk.SidecarDraft) *sdk.SidecarResult {
	t.Helper()
	type answer struct {
		result *sdk.SidecarResult
		err    error
	}
	answers := make(chan answer, 1)
	mail.Send(draft, s12SdkCallback(func(result *sdk.SidecarResult, err error) {
		answers <- answer{result: result, err: err}
	}))
	select {
	case got := <-answers:
		if got.err != nil || got.result == nil {
			t.Fatalf("the SDK did not return a send result: %v", got.err)
		}
		return got.result
	case <-ctx.Done():
		t.Fatalf("wait for the SDK send result: %v", ctx.Err())
		return nil
	}
}
