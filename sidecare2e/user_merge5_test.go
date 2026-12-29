//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MERGE-5 (QD-1620, QD-1622): Cleo's network holds as many sign-ins and clients as a small cap allows. She enrolls one
// client by an auth key and one by an API key, and each gives its place back when she removes it from her app's devices,
// while her own sign-in keeps its. A client that serves no egress takes no place of the cap for as long as it lives, but still one of the
// network's connected sidecars. Then two contracts that ended early wait for their return traffic, and only the one
// whose deadline passed is swept.

package sidecare2e

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	connectprotocol "github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/server/taskworker/work"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The bytes each side reports of each contract.
const merge5ContractBytes = 64 * 1024

// How long a screen of Cleo's app may take to load, or to answer what she asked of it.
const merge5ScreenTimeout = 30 * time.Second

// The device Cleo's app is on.
const merge5Phone = "Cleo's phone"

// Cleo's network as its owner reaches it.
type merge5Network struct {
	world     *World
	networkId server.Id
	// her app, signed in, and what it shows her; nil in a case that only asks the api
	api     *sdk.Api
	screens *sidecartest.CaseScreens
	// the token of her password sign-in
	bearer  string
	clients *controlPlaneClients
}

// A client of the network with the token it calls the api by.
type merge5Client struct {
	clientId server.Id
	bearer   string
}

// One contract between two clients.
type merge5Contract struct {
	name       string
	contractId server.Id
	from       *merge5Client
	to         *merge5Client
}

// See the file's comment.
func TestE2eUserMerge5(t *testing.T) {
	qualification := qualifyUserReview(t, "MERGE-5", 2)
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "MERGE-5", nil)
	closing.leaveOut("the case counts each session and origin row in the step that moves it, and sends no file", sidecartest.CaseCheckOnce)
	closing.leaveOut("the case charges nothing but the two contracts it closes itself", sidecartest.CaseCheckMoney)
	closing.leaveOut("sessions and contracts are the services' rows, which no signed log records", sidecartest.CaseCheckRecord)
	closing.settings.Privacy.NoCanaryReason = "Cleo writes nothing here: her sign-in, keys, clients and contracts are what the services themselves keep"
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, closing.join, func(settings *WorldSettings) { settings.NetworkCount = 0 })
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()

		defer session.Testing_SetSessionCreationEnabled(true)()
		network := newMerge5AppNetwork(ctx, t, world, space.GetApi(), closing.Screens())
		defer network.clients.close()
		network.requireSessions(ctx, t, "after the sign-in", 1, 0, 0)

		// both clients leave the count
		popCap := merge5SetCap(3)
		defer func() { popCap() }()
		sensorSidecar, err := network.clients.start(ctx, "sensor")
		if err != nil {
			t.Fatal(err)
		}
		if err := network.enroll(ctx, t, sensorSidecar, true); err != nil {
			t.Fatalf("enroll the sensor by its auth key: %v", err)
		}
		if err := sensorSidecar.AwaitState(ctx, sidecar.SidecarStateOnline); err != nil {
			t.Fatalf("the sensor never came Online: %v", err)
		}
		sensor := network.clientOf(t, sensorSidecar)
		apiKey := network.apiKey(ctx, t)
		runner, refusal := network.apiKeyClient(ctx, t, apiKey, "runner", false)
		if refusal != "" {
			t.Fatalf("the API key's client was refused: %s", refusal)
		}
		network.requireSessions(ctx, t, "with both clients", 1, 2, 0)
		network.awaitConnected(ctx, t, "with the sensor Online", 1)
		if _, refusal := network.apiKeyClient(ctx, t, apiKey, "one too many", false); refusal != "session_limit_reached" {
			t.Errorf("a fourth session under a cap of three was answered %q", refusal)
		}
		// the sensor's job is done, and its process has ended
		sensorSidecar.Close()
		network.removeLosing(ctx, t, sensor, func() func() {
			return qualification.disturb(t, world, sidecart3.T3ApiFault{Method: http.MethodPost, PathPrefix: "/network/remove-client", Count: 1})
		})
		network.requireSessions(ctx, t, "with the auth key's client removed", 1, 1, 0)
		// and its place among the network's connected sidecars at once, not once its connection's entry lapses
		if connected, err := worldSidecarConnectedCount(ctx, network.networkId); err != nil || connected != 0 {
			t.Errorf("%d sidecars count as connected once the only one is removed: %v", connected, err)
		}
		network.remove(ctx, t, runner)
		network.requireSessions(ctx, t, "with both clients removed", 1, 0, 0)
		// each place is free again
		again, refusal := network.apiKeyClient(ctx, t, apiKey, "runner again", false)
		if refusal != "" {
			t.Fatalf("the removed clients still hold their places: %s", refusal)
		}
		network.remove(ctx, t, again)
		network.requireSessions(ctx, t, "with the last client removed", 1, 0, 0)

		// the sign-in alone fills the next cap, which no client that serves no egress meets. It is a device like any other,
		// though, and the network has room for one that is connected (owner decision 1515)
		popCap()
		popCap = merge5SetCap(1)
		popLimit := merge5SetDevices(1)
		defer func() { popLimit() }()
		if _, refusal := network.apiKeyClient(ctx, t, apiKey, "exit", false); refusal != "session_limit_reached" {
			t.Errorf("a client that serves egress, with the cap full, was answered %q", refusal)
		}
		homeSidecar, err := network.clients.start(ctx, "home")
		if err != nil {
			t.Fatal(err)
		}
		if err := network.enroll(ctx, t, homeSidecar, false); err != nil {
			t.Fatalf("enroll the no-egress client with the cap full: %v", err)
		}
		if err := homeSidecar.AwaitState(ctx, sidecar.SidecarStateOnline); err != nil {
			t.Fatalf("the no-egress client never came Online: %v", err)
		}
		home := network.clientOf(t, homeSidecar)
		network.awaitConnected(ctx, t, "with the no-egress client Online", 1)
		network.requireSessions(ctx, t, "with the no-egress client", 1, 1, 1)
		secondSidecar, err := network.clients.start(ctx, "home-second")
		if err != nil {
			t.Fatal(err)
		}
		if err := network.enroll(ctx, t, secondSidecar, false); !controlPlaneClientsRefusedFull(err, 1) {
			t.Errorf("a second no-egress client past one connected device was answered %v", err)
		}
		network.requireSessions(ctx, t, "after the refused client", 1, 1, 1)
		popLimit()
		popLimit = func() {}

		// one of two early closes passes its deadline
		peer, refusal := network.apiKeyClient(ctx, t, apiKey, "peer", true)
		if refusal != "" {
			t.Fatalf("the API key's no-egress client was refused: %s", refusal)
		}
		network.requireSessions(ctx, t, "with both no-egress clients", 1, 2, 2)
		for _, client := range []*merge5Client{home, peer} {
			network.provide(ctx, t, client)
		}
		due := network.contract(ctx, t, "home to peer", home, peer)
		early := network.contract(ctx, t, "peer to home", peer, home)
		for _, contract := range []*merge5Contract{due, early} {
			if network.hasOrigin(ctx, contract) {
				t.Errorf("the open contract %s has an origin row", contract.name)
			}
			if contract == due {
				network.closeLosing(ctx, t, qualification, contract)
			}
			network.closeContract(ctx, t, contract)
			if err := controlPlaneAwait(ctx, 30*time.Second, 100*time.Millisecond, func() (bool, error) {
				return network.hasOrigin(ctx, contract), nil
			}); err != nil {
				t.Fatalf("the contract %s, closed before its deadline, has no origin row: %v", contract.name, err)
			}
		}
		network.sweep(ctx, t)
		for _, contract := range []*merge5Contract{due, early} {
			if !network.hasOrigin(ctx, contract) {
				t.Errorf("the sweep took the origin row of %s before its deadline", contract.name)
			}
		}
		network.passDeadline(ctx, t, due)
		if !network.hasOrigin(ctx, due) {
			t.Errorf("the origin row of %s went before any sweep", due.name)
		}
		network.sweep(ctx, t)
		if network.hasOrigin(ctx, due) {
			t.Errorf("the origin row of %s outlived its deadline", due.name)
		}
		if !network.hasOrigin(ctx, early) {
			t.Errorf("the origin row of %s went with another contract's", early.name)
		}
		for _, contract := range []*merge5Contract{due, early} {
			if !network.settled(ctx, contract) {
				t.Errorf("the sweep changed the settled contract %s", contract.name)
			}
		}
		network.requireSessions(ctx, t, "at the end", 1, 2, 2)

		qualification.finish(t)
		closing.finish(ctx, t)
	})
}

// The network's cap of live sessions.
func merge5SetCap(live int) (pop func()) {
	return session.Testing_SetSessionCapPolicy(session.SessionCapPolicy{
		Live: live, Retained: session.DefaultNetworkSessionSettings().RetainedLimit, Enforce: true,
	})
}

// How many devices a network of her plan may have connected at once, enforced (owner decision 1515).
func merge5SetDevices(count int) (pop func()) {
	popEnforced, popLimit := model.Testing_SetEnforceConcurrentClients(true), model.Testing_SetConcurrentClientsLimit(count, 0)
	return func() {
		popLimit()
		popEnforced()
	}
}

// Cleo's network, with her signed in by her password and no app.
func newMerge5Network(ctx context.Context, t testing.TB, world *World) *merge5Network {
	t.Helper()
	return openMerge5Network(ctx, t, world, func(person *WorldPerson) string {
		var signedIn model.AuthLoginWithPasswordResult
		site1LoginCall(t, ctx, world.T3().Api(), http.MethodPost, "/auth/login-with-password", "",
			&model.AuthLoginWithPasswordArgs{UserAuth: person.Email, Password: "password"}, &signedIn)
		if signedIn.Error != nil || signedIn.Network == nil || signedIn.Network.ByJwt == nil {
			t.Fatal("Cleo did not sign in")
		}
		return *signedIn.Network.ByJwt
	})
}

// Cleo's network, with her signed in to her app by her password. What the app shows goes to screens.
func newMerge5AppNetwork(ctx context.Context, t testing.TB, world *World, api *sdk.Api, screens *sidecartest.CaseScreens) *merge5Network {
	t.Helper()
	network := openMerge5Network(ctx, t, world, func(person *WorldPerson) string {
		signedIn := userHomeAnswer(ctx, t, "sign Cleo in", func(callback connect.ApiCallback[*sdk.AuthLoginWithPasswordResult]) {
			api.AuthLoginWithPassword(&sdk.AuthLoginWithPasswordArgs{UserAuth: person.Email, Password: "password"}, callback)
		})
		if signedIn.Error != nil || signedIn.Network == nil || signedIn.Network.ByJwt == "" {
			t.Fatal("Cleo did not sign in to her app")
		}
		api.SetByJwt(signedIn.Network.ByJwt)
		return signedIn.Network.ByJwt
	})
	network.api, network.screens = api, screens
	return network
}

// The network of a new person, Cleo, by the token her sign-in answers.
func openMerge5Network(ctx context.Context, t testing.TB, world *World, signIn func(person *WorldPerson) string) *merge5Network {
	t.Helper()
	person, err := world.NewPerson(ctx, "cleo")
	if err != nil {
		t.Fatal(err)
	}
	bearer := "Bearer " + signIn(person)
	if _, err := world.T3().AddNetworkOf(ctx, &sidecart3.T3NetworkOf{
		Name:          "cleo",
		NetworkId:     person.PersonalNetworkId,
		OwnerUserId:   person.UserId,
		OwnerMemberId: sidecar.Id(person.UserId),
		Root:          bearer,
	}); err != nil {
		t.Fatalf("Cleo's network: %v", err)
	}
	return &merge5Network{
		world: world, networkId: person.PersonalNetworkId, bearer: bearer,
		clients: &controlPlaneClients{world: world, root: bearer},
	}
}

// Requires what Cleo's Sessions screen shows her, her sign-ins and the clients her keys made, and what the api counts
// for the cap, which leaves out exempt of those clients.
func (self *merge5Network) requireSessions(ctx context.Context, t testing.TB, when string, signins int, keyClients int, exempt int) {
	t.Helper()
	var result session.NetworkSessionsResult
	site1LoginCall(t, ctx, self.world.T3().Api(), http.MethodGet, "/network/sessions", self.bearer, nil, &result)
	counts := result.Counts
	if counts == nil {
		t.Fatalf("%s, the sessions list has no counts", when)
	}
	if counts.Live != signins+keyClients || counts.Signin != signins || counts.ApiKey != keyClients ||
		counts.Provider != exempt || counts.Capped != signins+keyClients-exempt {
		t.Errorf("%s, the sessions list counts %+v; want %d sign-ins and %d clients of a key, %d of them exempt", when, *counts, signins, keyClients, exempt)
	}
	current := 0
	for _, row := range result.Sessions {
		if row.Current && row.SessionKind == session.SessionKindSignin {
			current++
		}
	}
	if len(result.Sessions) != counts.Live || current != 1 {
		t.Errorf("%s, the list holds %d sessions of %d, with Cleo's own sign-in %d times", when, len(result.Sessions), counts.Live, current)
	}
	if self.api == nil {
		return
	}
	self.screens.Showed(merge5Phone, "sessions "+when, self.sessionsScreen(ctx, t, when))
	self.screens.Says(merge5Phone, "sessions "+when, merge5SessionsText(signins, true, keyClients, 0))
}

// Opens the Sessions screen of Cleo's app, and answers what its first reading says.
func (self *merge5Network) sessionsScreen(ctx context.Context, t testing.TB, when string) string {
	t.Helper()
	screen := sdk.NewClientSessionViewControllerWithApi(ctx, self.api)
	defer screen.Close()
	screen.Start()
	var snapshot *sdk.ClientSessionSnapshot
	if err := controlPlaneAwait(ctx, merge5ScreenTimeout, 20*time.Millisecond, func() (bool, error) {
		snapshot = screen.GetSnapshot()
		if snapshot.Error != nil {
			return false, fmt.Errorf("the screen says %q", snapshot.Error.Message)
		}
		return snapshot.Loaded, nil
	}); err != nil {
		t.Fatalf("%s, Cleo's Sessions screen did not load: %v", when, err)
	}
	keyClients, others := 0, 0
	for i := range snapshot.Groups.Len() {
		if group := snapshot.Groups.Get(i); group.Kind == sdk.ClientSessionGroupApiClients {
			keyClients += group.Count
		} else {
			others += group.Count
		}
	}
	return merge5SessionsText(snapshot.SessionCount, 0 < snapshot.Sessions.Len() && snapshot.Sessions.Get(0).Current, keyClients, others)
}

// What a Sessions screen with these rows says.
func merge5SessionsText(signins int, currentFirst bool, keyClients int, others int) string {
	return fmt.Sprintf("%d signed in, this device first: %t; %d API clients; %d other clients", signins, currentFirst, keyClients, others)
}

// Waits until the network has want sidecars connected.
func (self *merge5Network) awaitConnected(ctx context.Context, t testing.TB, when string, want int64) {
	t.Helper()
	connected := int64(0)
	if err := controlPlaneAwait(ctx, time.Minute, 100*time.Millisecond, func() (done bool, err error) {
		connected, err = worldSidecarConnectedCount(ctx, self.networkId)
		return connected == want, err
	}); err != nil {
		t.Errorf("%s, %d sidecars count as connected, want %d: %v", when, connected, want, err)
	}
}

// Enrolls running from a one-use auth key.
func (self *merge5Network) enroll(ctx context.Context, t testing.TB, running *sidecart3.T3Sidecar, egress bool) error {
	t.Helper()
	key, err := controlPlaneAuthKey(ctx, self.world, self.bearer, 1, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	return running.Sidecar().Enroll(ctx, &sidecar.SidecarEnrollCredential{AuthKey: key, DeclaresEgress: egress})
}

// The client running enrolled as, with the token api answered it.
func (self *merge5Network) clientOf(t testing.TB, running *sidecart3.T3Sidecar) *merge5Client {
	t.Helper()
	identity := running.Sidecar().Identity()
	if identity == nil {
		t.Fatal("the enrolled sidecar has no identity")
	}
	token := self.world.T3().Api().ClientToken(identity.ClientId)
	if token == "" {
		t.Fatal("the api holds no token of the enrolled client")
	}
	return &merge5Client{clientId: server.Id(identity.ClientId), bearer: "Bearer " + token}
}

// An API key Cleo makes, in her app where she has one.
func (self *merge5Network) apiKey(ctx context.Context, t testing.TB) string {
	t.Helper()
	if self.api == nil {
		var result model.CreateApiKeyResult
		site1LoginCall(t, ctx, self.world.T3().Api(), http.MethodPost, "/account/api-key", self.bearer, &model.CreateApiKeyArgs{Name: "runners"}, &result)
		if result.Error != nil || result.ApiKey == "" {
			t.Fatalf("the API key was refused: %+v", result.Error)
		}
		return result.ApiKey
	}
	result := userHomeAnswer(ctx, t, "make the API key", func(callback connect.ApiCallback[*sdk.CreateApiKeyResult]) {
		self.api.CreateApiKey(&sdk.CreateApiKeyArgs{Name: "runners"}, callback)
	})
	if result.Error != nil || result.ApiKey == "" {
		t.Fatalf("the API key was refused: %+v", result.Error)
	}
	return result.ApiKey
}

// A client a script makes with the API key alone, or the code of its refusal. One that serves no egress is strict_exp, as every sidecar's
// is (QD-1699).
func (self *merge5Network) apiKeyClient(ctx context.Context, t testing.TB, apiKey string, name string, noEgress bool) (client *merge5Client, refusal string) {
	t.Helper()
	status, body, err := self.world.T3().Api().Call(ctx, http.MethodPost, "/network/auth-client", "Bearer "+apiKey,
		&model.AuthNetworkClientArgs{Description: name, DeviceSpec: "synthetic", StrictExp: noEgress, DeclaresNoEgress: noEgress})
	if err != nil {
		t.Fatalf("make %s with the API key: %v", name, err)
	}
	if status == http.StatusConflict {
		answer := struct {
			Code string `json:"code"`
		}{}
		if err := json.Unmarshal(body, &answer); err != nil || answer.Code == "" {
			t.Fatalf("%s's refusal names no code: %v", name, err)
		}
		return nil, answer.Code
	}
	var result model.AuthNetworkClientResult
	if status != http.StatusOK || json.Unmarshal(body, &result) != nil || result.Error != nil || result.ClientId == nil || result.ByClientJwt == nil {
		t.Fatalf("make %s with the API key: HTTP %d, %+v", name, status, result.Error)
	}
	return &merge5Client{clientId: *result.ClientId, bearer: "Bearer " + *result.ByClientJwt}, ""
}

// Cleo removes client from the devices her app lists.
func (self *merge5Network) remove(ctx context.Context, t testing.TB, client *merge5Client) {
	t.Helper()
	self.removeLosing(ctx, t, client, nil)
}

// remove at a point of the case, whose fault loses puts on the removal: where api's answer to it is lost, Cleo's app says
// that it failed and lists the client still. She taps again, and the client, which the first tap ended, leaves the list.
func (self *merge5Network) removeLosing(ctx context.Context, t testing.TB, client *merge5Client, loses func() (over func())) {
	t.Helper()
	clientId, err := sdk.ParseId(client.clientId.String())
	if err != nil {
		t.Fatal(err)
	}
	devices := self.api.OpenManageDevicesViewController()
	defer devices.Close()
	await := func(what string, listed bool) {
		t.Helper()
		if err := controlPlaneAwait(ctx, merge5ScreenTimeout, 20*time.Millisecond, func() (bool, error) {
			snapshot := devices.GetSnapshot()
			// the screen says what the last try came to until this one ends
			if snapshot.ErrorId != sdk.ManageDevicesErrorNone && snapshot.RemovingClientId == nil {
				return false, fmt.Errorf("the screen says %q", snapshot.ErrorId)
			}
			found := false
			for i := range snapshot.Devices.Len() {
				found = found || snapshot.Devices.Get(i).ClientId.Cmp(clientId) == 0
			}
			return snapshot.Loaded && snapshot.RemovingClientId == nil && found == listed, nil
		}); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	devices.Start()
	await("Cleo's devices do not list the client", true)
	if loses != nil {
		over := loses()
		devices.RemoveDevice(clientId)
		if err := controlPlaneAwait(ctx, merge5ScreenTimeout, 20*time.Millisecond, func() (bool, error) {
			return devices.GetSnapshot().RemovingClientId == nil, nil
		}); err != nil {
			t.Fatalf("Cleo's removal of a client never ended: %v", err)
		}
		over()
		if devices.GetSnapshot().ErrorId == sdk.ManageDevicesErrorNone {
			await("Cleo's devices still list the client she removed", false)
			return
		}
		snapshot := devices.GetSnapshot()
		if snapshot.ErrorId != sdk.ManageDevicesErrorRemoveFailed || model.GetNetworkClient(ctx, client.clientId) != nil {
			t.Fatalf("Cleo's removal, whose answer was lost, says %q", snapshot.ErrorId)
		}
	}
	devices.RemoveDevice(clientId)
	await("Cleo's devices still list the client she removed", false)
	if model.GetNetworkClient(ctx, client.clientId) != nil {
		t.Error("the removed client is still active")
	}
}

// Sends one control message as client, and answers its frames.
func (self *merge5Network) control(ctx context.Context, t testing.TB, client *merge5Client, message proto.Message) []*connectprotocol.Frame {
	t.Helper()
	var result controller.ConnectControlResult
	if status, err := self.send(ctx, t, client, message, &result); err != nil || status != http.StatusOK {
		t.Fatalf("POST /connect/control returned status %d: %v", status, err)
	}
	if result.Error != nil {
		t.Fatalf("the client's %T was refused: %+v", message, result.Error)
	}
	encoded, err := base64.StdEncoding.DecodeString(result.Pack)
	if err != nil {
		t.Fatal(err)
	}
	answered := &connectprotocol.Pack{}
	if err := proto.Unmarshal(encoded, answered); err != nil {
		t.Fatal(err)
	}
	return answered.Frames
}

// Opens client to its own network, as it does when it connects.
func (self *merge5Network) provide(ctx context.Context, t testing.TB, client *merge5Client) {
	t.Helper()
	secret := make([]byte, 32)
	rand.Read(secret)
	self.control(ctx, t, client, &connectprotocol.Provide{Keys: []*connectprotocol.ProvideKey{{
		Mode: connectprotocol.ProvideMode_Network, ProvideSecretKey: secret,
	}}})
}

// Asks for a contract as from, which names to alone.
func (self *merge5Network) contract(ctx context.Context, t testing.TB, name string, from *merge5Client, to *merge5Client) *merge5Contract {
	t.Helper()
	frames := self.control(ctx, t, from, &connectprotocol.CreateContract{
		DestinationId: to.clientId.Bytes(), TransferByteCount: 1024 * 1024,
	})
	if len(frames) != 1 {
		t.Fatalf("the request for %s was answered with %d frames", name, len(frames))
	}
	message, err := connect.FromFrame(frames[0])
	if err != nil {
		t.Fatal(err)
	}
	result, ok := message.(*connectprotocol.CreateContractResult)
	if !ok || result.Error != nil || result.Contract == nil {
		t.Fatalf("the request for %s was answered %T %v", name, message, message)
	}
	stored := &connectprotocol.StoredContract{}
	if err := proto.Unmarshal(result.Contract.StoredContractBytes, stored); err != nil {
		t.Fatal(err)
	}
	contractId, err := server.IdFromBytes(stored.ContractId)
	if err != nil {
		t.Fatal(err)
	}
	return &merge5Contract{name: name, contractId: contractId, from: from, to: to}
}

// Both ends report the contract closed, with the same bytes.
func (self *merge5Network) closeContract(ctx context.Context, t testing.TB, contract *merge5Contract) {
	t.Helper()
	for _, client := range []*merge5Client{contract.from, contract.to} {
		self.control(ctx, t, client, &connectprotocol.CloseContract{ContractId: contract.contractId.Bytes(), AckedByteCount: merge5ContractBytes})
	}
}

// Sends one message of client to the platform, and reads the answer into result unless that is nil.
func (self *merge5Network) send(ctx context.Context, t testing.TB, client *merge5Client, message proto.Message, result *controller.ConnectControlResult) (int, error) {
	t.Helper()
	frame, err := connect.ToFrame(message, connect.DefaultProtocolVersion)
	if err != nil {
		t.Fatal(err)
	}
	pack, err := proto.Marshal(&connectprotocol.Pack{Frames: []*connectprotocol.Frame{frame}})
	if err != nil {
		t.Fatal(err)
	}
	status, body, err := self.world.T3().Api().Call(ctx, http.MethodPost, "/connect/control", client.bearer,
		&controller.ConnectControlArgs{Pack: base64.StdEncoding.EncodeToString(pack)})
	if err != nil || result == nil {
		return status, err
	}
	return status, json.Unmarshal(body, result)
}

// The next point of the case, the first end's report that the contract closed. Where a chaos run loses the answer to it,
// that end reports the same close again with closeContract, and the contract settles by the two reports of one close.
func (self *merge5Network) closeLosing(ctx context.Context, t testing.TB, qualification *userReviewQualification, contract *merge5Contract) {
	t.Helper()
	if !qualification.falls() {
		return
	}
	over := qualification.put(t, self.world, sidecart3.T3ApiFault{Method: http.MethodPost, PathPrefix: "/connect/control", Count: 1})
	status, err := self.send(ctx, t, contract.from, &connectprotocol.CloseContract{ContractId: contract.contractId.Bytes(), AckedByteCount: merge5ContractBytes}, nil)
	over()
	if err == nil {
		t.Fatalf("the lost answer to the close of %s arrived: HTTP %d", contract.name, status)
	}
	if self.hasOrigin(ctx, contract) || self.settled(ctx, contract) {
		t.Fatalf("one end's report alone settled %s", contract.name)
	}
}

// Whether the contract still anchors its return traffic.
func (self *merge5Network) hasOrigin(ctx context.Context, contract *merge5Contract) bool {
	count := 0
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `
			SELECT count(*) FROM contract_origin_linger WHERE source_id = $1 AND destination_id = $2 AND contract_id = $3
		`, contract.from.clientId, contract.to.clientId, contract.contractId).Scan(&count))
	})
	return count == 1
}

// Whether the contract's own row stands as it settled.
func (self *merge5Network) settled(ctx context.Context, contract *merge5Contract) bool {
	settled := false
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `
			SELECT count(*) = 1 FROM transfer_contract WHERE contract_id = $1 AND outcome = $2 AND NOT dispute
		`, contract.contractId, model.ContractOutcomeSettled).Scan(&settled))
	})
	return settled
}

// The sweep reads the database's own clock, so the contract's deadline moves instead, to just after its close: what a
// closed contract may not change is its close, and the row that close wrote takes the new deadline by the same trigger.
func (self *merge5Network) passDeadline(ctx context.Context, t testing.TB, contract *merge5Contract) {
	t.Helper()
	moved := int64(0)
	server.Tx(ctx, func(tx server.PgTx) {
		moved = server.RaisePgResult(tx.Exec(ctx, `
			UPDATE transfer_contract SET expiration_time = close_time + interval '1 millisecond' WHERE contract_id = $1
		`, contract.contractId)).RowsAffected()
	})
	if moved != 1 {
		t.Fatalf("the contract %s has %d rows", contract.name, moved)
	}
}

// One run of the task worker's sweep.
func (self *merge5Network) sweep(ctx context.Context, t testing.TB) {
	t.Helper()
	worker := session.NewLocalClientSession(ctx, "", nil)
	defer worker.Cancel()
	result, err := work.RemoveExpiredContractOriginLinger(&work.RemoveExpiredContractOriginLingerArgs{}, worker)
	if err != nil || result.More {
		t.Fatalf("the origin sweep answered %+v: %v", result, err)
	}
}
