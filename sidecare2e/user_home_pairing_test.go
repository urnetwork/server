//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_native_s5

// The HOME-2 app-to-daemon slice uses the shipped pairing in §5.8. The SDK requests a real child client,
// and a stock native daemon binds and later replaces that credential. A second process reopens the same on-disk
// profile. The authorized service uses the actual hosted socket relay. Independent islands remain a separate leg.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
)

// The daemon that Sam pairs through his desktop app, as HOME-2's close names it.
const home2PairWorkshop = "the workshop's computer"

// The Owner verifies the daemon's signed binding history and private socket reach
// across credential replacement and a cold restart of the same Personal profile. With chaos api first fails the request
// that takes the replaced child away, or the first one of the restarted daemon.
func TestE2eUserHome2DaemonBinding(t *testing.T) {
	run := newUserVariantRun(t, "HOME-2", userVariantHosted)
	closing := newCaseClose(t, run.Case, nil)
	binary := os.Getenv(nativePublicTlsBinaryEnv)
	if binary == "" {
		t.Skip("set " + nativePublicTlsBinaryEnv + " to the private fixture's ur binary")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal(nativePublicTlsBinaryEnv + " must be an absolute path")
	}
	requireLoopbackOnly(t, "the native pairing fixture")
	hostTable, err := sidecar.SidecarHostListV1()
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range hostTable.Hosts {
		if !strings.HasSuffix(entry.Host, ".example") {
			t.Fatal("build the test and ur with the same synthetic .example host table")
		}
	}
	clientSettings := sidecar.DefaultSidecarSettings()
	if err := hostTable.ApplyServiceUrls(clientSettings); err != nil {
		t.Fatal(err)
	}
	apiOrigin, err := url.Parse(clientSettings.ApiUrl)
	if err != nil || !strings.HasPrefix(apiOrigin.Host, "api.") || !strings.HasSuffix(apiOrigin.Host, ".example") {
		t.Fatal("the native fixture requires a synthetic API origin")
	}

	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		closing.join(settings)
		settings.Hosts.DnsRoot = clientSettings.UserRoot + "."
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		settings.T3.Domain = strings.TrimPrefix(apiOrigin.Host, "api.")
		settings.T3.Sidecar.ApiOrigin = clientSettings.ApiUrl
		settings.T3.Sidecar.AuthOrigin = clientSettings.AuthUrl
		settings.T3.Sidecar.ServiceOriginFormat = "https://%s." + settings.T3.Domain
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets}
		features := strings.Join(sidecar.AuthFeaturesImplemented().Names(), ", ")
		settings.SidecarYamlLines = []string{
			"  auth_features:",
			"    api: [" + features + "]",
			"    evs: [" + features + "]",
			"    gkm: [" + features + "]",
			"    mxedge: [" + features + "]",
		}
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "sam", 1, nil)
		if err != nil {
			t.Fatalf("open Sam's private network: %v", err)
		}
		ownerSession, signIn, err := model.MintNetworkSignIn(ctx, network.OwnerUserId, network.NetworkId, "password", false)
		if err != nil || signIn == nil || ownerSession == "" {
			t.Fatalf("open Sam's existing account session: %v", err)
		}
		const devicePass = "sam-fixture-device-pass"
		profile := newUserStartSelectionProfile(t, binary, world, clientSettings, t.TempDir())
		native := startUserStartSelectionDaemon(ctx, t, profile)
		defer native.close()
		if err := native.waitReady(ctx); err != nil {
			t.Fatal(err)
		}
		runUserStartSelectionTerminal(ctx, t, native, native.dir, "unlock", "pass: ", devicePass)

		space := home2PairNetworkSpace(t, world, apiOrigin)
		defer space.Close()
		api := space.GetApi()
		api.SetByJwt(ownerSession)
		parent, err := api.AuthNetworkClientSyncWithContext(ctx, &sdk.AuthNetworkClientArgs{
			DeviceDescription: "Sam's desktop app", DeviceSpec: "synthetic desktop",
		})
		api.SetByJwt("")
		if err != nil || parent == nil || parent.Error != nil || parent.ClientId == nil || parent.ByClientJwt == "" {
			t.Fatalf("register Sam's desktop app: %v", err)
		}
		parentId, err := server.ParseId(parent.ClientId.String())
		if err != nil {
			t.Fatal(err)
		}
		deviceSettings := sdk.DefaultDeviceLocalSettings()
		deviceSettings.AllowProvider = false
		deviceSettings.ProvideExtenderEnabled = false
		deviceSettings.EnableRpc = false
		device, err := sdk.NewDeviceLocal(space, parent.ByClientJwt, "Sam's desktop app", "synthetic desktop", "home-pair", sdk.NewId(), deviceSettings)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			closeCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err := device.CloseAndWait(closeCtx); err != nil {
				t.Errorf("close Sam's desktop device: %v", err)
			}
		}()
		t.Setenv("XDG_RUNTIME_DIR", native.dir)
		appSettings := sdk.DefaultSidecarSettings()
		appSettings.Instance = "s5"
		app, err := sdk.NewSidecarRemote(nil, appSettings)
		if err != nil {
			t.Fatal(err)
		}
		closeApp := func() {
			closeCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err := app.CloseAndWait(closeCtx); err != nil {
				t.Errorf("close Sam's desktop app: %v", err)
			}
		}
		defer closeApp()
		type pairingResult struct {
			response *sdk.SidecarResult
			err      error
		}
		paired := make(chan pairingResult, 1)
		app.EnrollWithDevice(device, home2PairResult(func(result *sdk.SidecarResult, err error) {
			paired <- pairingResult{response: result, err: err}
		}))
		var pairedId string
		select {
		case result := <-paired:
			if result.err != nil || result.response == nil {
				t.Fatalf("complete the SDK's remote pairing: %v", result.err)
			}
			if !result.response.Ok {
				t.Fatalf("the SDK's remote pairing was refused: %s", result.response.Message)
			}
			pairedId = result.response.Value
		case <-ctx.Done():
			t.Fatalf("wait for the SDK's remote pairing: %v", ctx.Err())
		}
		appId := app.GetSidecarId()
		if appId == nil || appId.String() != pairedId {
			t.Fatal("the paired app's current identity disagrees with the pairing result")
		}
		pairedSidecarId, err := server.ParseId(appId.String())
		if err != nil {
			t.Fatal(err)
		}
		bindings, err := model.GetSidecarCurrentClients(ctx, []server.Id{pairedSidecarId})
		if err != nil || bindings[pairedSidecarId] == nil || bindings[pairedSidecarId].Generation != 1 {
			t.Fatalf("read the daemon's first binding: %v", err)
		}
		pairedBinding := bindings[pairedSidecarId]
		claims, err := session.ParseByJwt(ctx, world.T3().Api().ClientToken(sidecar.Id(pairedBinding.ClientId)))
		if err != nil || claims.RootClientId == nil || *claims.RootClientId != parentId || claims.ClientId == nil ||
			*claims.ClientId != pairedBinding.ClientId || claims.NetworkId != network.NetworkId || !claims.StrictExp || !claims.AdminRefused {
			t.Fatal("the daemon's paired credential has the wrong parent or scope")
		}
		t.Log("The native daemon bound the actual SDK app's scoped child.")

		listener, pin := home2PairPrivateService(ctx, t, world, network, pairedSidecarId)
		defer listener.Close()
		if err := s5Wait(ctx, func() error { return native.status(ctx, pin) }); err != nil {
			t.Fatal(err)
		}
		firstEvidence := home2PairReadIdentity(ctx, t, world, network, sidecar.Id(pairedSidecarId), sidecar.Id(pairedBinding.ClientId))
		pairedSocket := &home2PairSocketWitness{
			binding: firstEvidence.bindings[0], listenerId: network.Owner().Sidecar().Identity().ClientId, policyVersion: pin,
		}
		home2PairVisit(ctx, t, native, listener, "paired", pairedSocket)

		over := run.Disturb(t, world, 0, 2, sidecart3.T3ApiFault{Method: http.MethodPost, PathPrefix: "/network/remove-client", Status: run.faultStatus(2), Count: 1})
		independent, observedReplacement := home2PairReplaceOnDisk(ctx, t, native, world, network, "Bearer "+ownerSession)
		if independent.SidecarId != sidecar.Id(pairedSidecarId) || independent.Generation != pairedBinding.Generation+1 ||
			independent.ClientId == sidecar.Id(pairedBinding.ClientId) {
			t.Fatal("native re-enrollment did not retain the Sidecar and advance its binding")
		}
		if err := s5Wait(ctx, func() error {
			if model.GetNetworkClient(ctx, pairedBinding.ClientId) != nil || model.GetNetworkClient(ctx, parentId) == nil {
				return errors.New("the former child is still active or the desktop app's parent was removed")
			}
			current, err := model.GetSidecarCurrentClients(ctx, []server.Id{pairedSidecarId})
			if err != nil {
				return err
			}
			binding := current[pairedSidecarId]
			if binding == nil || binding.Generation != independent.Generation || binding.ClientId != server.Id(independent.ClientId) {
				return errors.New("the new generation is not the daemon's active binding")
			}
			return native.status(ctx, pin)
		}); err != nil {
			t.Fatal(err)
		}
		over()
		topLevel, err := session.ParseByJwt(ctx, world.T3().Api().ClientToken(independent.ClientId))
		if err != nil || topLevel.ClientId == nil || topLevel.RootClientId == nil || *topLevel.RootClientId != *topLevel.ClientId ||
			*topLevel.ClientId != server.Id(independent.ClientId) || topLevel.NetworkId != network.NetworkId ||
			!topLevel.StrictExp || !topLevel.AdminRefused {
			t.Fatal("the daemon's replacement credential is not top-level on Sam's network")
		}
		t.Log("Native reconnect removed the paired child and kept the desktop app's parent.")
		history := home2PairReadIdentity(ctx, t, world, network, sidecar.Id(pairedSidecarId), independent.ClientId, sidecar.Id(pairedBinding.ClientId))
		if history.admissionSha256 != firstEvidence.admissionSha256 ||
			!bytes.Equal(history.signedBindings[1], firstEvidence.signedBindings[0]) ||
			!bytes.Equal(history.signedBindings[0], observedReplacement) {
			t.Fatal("the Owner's identity history must preserve the admission, child binding, and accepted signed replacement")
		}
		latest := history.bindings[0]
		if latest.Generation != independent.Generation || !latest.IssuedAt.Equal(independent.IssuedAt) ||
			!bytes.Equal(latest.IdentityPublicKey, independent.IdentityPublicKey) ||
			!bytes.Equal(latest.ClientPublicKey, independent.ClientPublicKey) ||
			bytes.Equal(latest.ClientPublicKey, firstEvidence.bindings[0].ClientPublicKey) {
			t.Fatal("the persisted second binding differs from the native reconnect or reused the retired client key")
		}
		reconnectedSocket := &home2PairSocketWitness{
			binding: latest, listenerId: network.Owner().Sidecar().Identity().ClientId, policyVersion: pin,
		}
		t.Log("The independent Owner verified both persisted client signatures and the same identity key and signed admission after retirement.")
		home2PairVisit(ctx, t, native, listener, "independent", reconnectedSocket)

		closeApp()
		native.close()
		// The API observes the fresh process from startup through the socket
		// visit. Every request still reaches the normal handler.
		var enrollmentRequests atomic.Int64
		apiHook := world.T3().Api()
		apiHook.SetApiHook(func(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
			if request.Method == http.MethodPost {
				switch request.URL.Path {
				case "/network/auth-keys", "/network/enroll", "/sidecar/bind":
					enrollmentRequests.Add(1)
				}
			}
			return serve()
		})
		defer apiHook.SetApiHook(nil)
		over = run.Disturb(t, world, 1, 2, sidecart3.T3ApiFault{Status: run.faultStatus(2), Count: 1, Match: userAskedBy(independent.ClientId)})
		restarted := startUserStartSelectionDaemon(ctx, t, profile)
		defer restarted.close()
		if err := restarted.waitReady(ctx); err != nil {
			t.Fatalf("start the returning workshop client: %v", err)
		}
		runUserStartSelectionTerminal(ctx, t, restarted, restarted.dir, "unlock", "pass: ", devicePass)
		awaitUserStartSelectionNetworks(ctx, t, restarted, independent)
		over()
		if err := s5Wait(ctx, func() error { return restarted.status(ctx, pin) }); err != nil {
			t.Fatal(err)
		}
		reopened := home2PairReadIdentity(ctx, t, world, network, independent.SidecarId, independent.ClientId, sidecar.Id(pairedBinding.ClientId))
		if reopened.admissionSha256 != history.admissionSha256 || !slices.EqualFunc(reopened.signedBindings, history.signedBindings, bytes.Equal) {
			t.Fatal("the Owner did not verify the same admission and both signed bindings after the restart")
		}
		if model.GetNetworkClient(ctx, pairedBinding.ClientId) != nil || model.GetNetworkClient(ctx, parentId) == nil {
			t.Fatal("the restarted process must preserve the retired child and the standing desktop app parent")
		}
		home2PairVisit(ctx, t, restarted, listener, "restarted", reconnectedSocket)
		if count := enrollmentRequests.Load(); count != 0 {
			t.Fatalf("the restarted workshop client made %d enrollment or binding requests", count)
		}
		t.Log("A fresh process reopened Sam's Personal profile without enrolling. The Owner verified the unchanged signed admission and both binding byte strings.")
		owner := network.Owner()
		closing.expect(&caseNetwork{
			network: network.T3Network, client: owner.Follower().Client(), reached: true,
			deviceNames: map[sidecar.Id]string{owner.Sidecar().Identity().SidecarId: "Sam's laptop", sidecar.Id(pairedSidecarId): home2PairWorkshop},
			draws:       map[string]int64{sidecar.QuotaMeterEvs: 1},
			// one admission for both of its bindings
			statements: []string{"sidecar_admit by Sam's laptop"},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Observes the actual accepted signed bind request around the stock persistent
// connect. The Owner later reads the stored history independently.
func home2PairReplaceOnDisk(ctx context.Context, t testing.TB, native *s5NativeUr, world *World, network *WorldNetwork, bearer string) (*sidecar.SidecarIdentityBinding, []byte) {
	t.Helper()
	type acceptedBind struct {
		binding *sidecar.SidecarIdentityBinding
		signed  []byte
	}
	observed := make(chan acceptedBind, 1)
	api := world.T3().Api()
	api.SetApiHook(func(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
		response, err := serve()
		if err == nil && response.StatusCode == http.StatusOK && request.Method == http.MethodPost && request.URL.Path == "/sidecar/bind" {
			args := &controller.SidecarBindArgs{}
			if json.NewDecoder(request.Body).Decode(args) == nil {
				binding, err := sidecar.VerifySidecarIdentityBinding(args.Binding)
				if err == nil && binding.NetworkId == sidecar.Id(network.NetworkId) {
					select {
					case observed <- acceptedBind{binding: binding, signed: bytes.Clone(args.Binding)}:
					default:
					}
				}
			}
		}
		return response, err
	})
	defer api.SetApiHook(nil)
	enrollUserStartSelectionNetwork(ctx, t, native, world, network, bearer)
	select {
	case result := <-observed:
		return result.binding, result.signed
	default:
		t.Fatal("persistent connect completed without an accepted signed binding")
		return nil, nil
	}
}

type home2PairIdentityEvidence struct {
	admissionSha256 [sha256.Size]byte
	bindings        []*sidecar.SidecarIdentityBinding
	signedBindings  [][]byte
}

// The Owner's verified admission pins the key that the API's stored bindings must use.
func home2PairReadIdentity(ctx context.Context, t testing.TB, world *World, network *WorldNetwork, sidecarId sidecar.Id, clientIds ...sidecar.Id) *home2PairIdentityEvidence {
	t.Helper()
	owner := network.Owner()
	ownerId := owner.Sidecar().Identity().SidecarId
	if ownerId == sidecarId {
		t.Fatal("binding history requires an independent Owner device")
	}
	config := owner.Follower().Client()
	if err := config.CatchUp(ctx); err != nil {
		t.Fatalf("follow the Owner's signed admissions: %v", err)
	}
	state := config.State()
	admission := state.SidecarRow(sidecarId)
	if admission == nil || len(admission.GetAdmissionSha256()) != sha256.Size ||
		admission.GetRevokedAt() != 0 || admission.GetParkedAt() != 0 ||
		!bytes.Equal(admission.GetMemberId(), network.MemberId().Bytes()) ||
		!slices.ContainsFunc(admission.GetAdmissionSigners(), func(id []byte) bool { return bytes.Equal(id, ownerId.Bytes()) }) {
		t.Fatal("the Owner's verified configuration did not contain the daemon's live signed admission")
	}
	status, body, err := world.T3().Api().Call(ctx, http.MethodGet, "/sidecar/identity/"+sidecarId.String(), owner.Bearer(), nil)
	if err != nil || status != http.StatusOK {
		t.Fatalf("read the daemon's persisted binding history as the Owner: HTTP %d (%v)", status, err)
	}
	var identity controller.GetSidecarIdentityResult
	if err := json.Unmarshal(body, &identity); err != nil {
		t.Fatalf("decode the daemon's binding history: %v", err)
	}
	// The admission stores only a digest. Resolve the full key from that same verified state.
	admittedKey := state.IdentityKey(sidecarId)
	if identity.SidecarId != server.Id(sidecarId) || identity.Status != model.SidecarIdentityStatusActive ||
		identity.IdentityAlg != model.SidecarIdentityAlgDouble ||
		!worldAdmissionKeyEqual(admittedKey, identity.IdentityPublicKey) ||
		len(identity.Bindings) == 0 || len(identity.Bindings) != len(clientIds) || !bytes.Equal(identity.Binding, identity.Bindings[0]) {
		t.Fatal("the stored active identity or its current binding disagrees with the signed admission")
	}
	evidence := &home2PairIdentityEvidence{
		admissionSha256: [sha256.Size]byte(admission.GetAdmissionSha256()),
		signedBindings:  identity.Bindings,
	}
	for index, signed := range identity.Bindings {
		generation := int64(len(clientIds) - index)
		binding, err := sidecar.VerifySidecarIdentityBinding(signed)
		if err != nil || binding == nil || binding.Generation != generation || binding.SidecarId != sidecarId ||
			binding.ClientId != clientIds[index] || binding.NetworkId != sidecar.Id(network.NetworkId) ||
			!worldAdmissionKeyEqual(admittedKey, binding.IdentityPublicKey) {
			t.Fatalf("the stored signed binding for generation %d disagrees with the admitted identity or client: %v", generation, err)
		}
		evidence.bindings = append(evidence.bindings, binding)
	}
	return evidence
}

// The private HTTPS ingress lets the SDK reach the same real T3 API as the native daemon.
func home2PairNetworkSpace(t testing.TB, world *World, apiOrigin *url.URL) *sdk.NetworkSpace {
	t.Helper()
	const host = "api.s12.localhost"
	certificate, rootPath := newS5PlatformCertificate(t, t.TempDir(), map[string]bool{host: true})
	ingress := httptest.NewUnstartedServer(&httputil.ReverseProxy{
		Rewrite:   func(request *httputil.ProxyRequest) { request.SetURL(apiOrigin) },
		Transport: world.T3().Api().Transport(),
	})
	ingress.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	ingress.StartTLS()
	t.Cleanup(ingress.Close)
	t.Setenv(connect.ExtraRootCAFileEnv, rootPath)
	previousExtenders := sdk.SetExtenderNetworkClientEnabled(false)
	t.Cleanup(func() { sdk.SetExtenderNetworkClientEnabled(previousExtenders) })
	strategy := connect.DefaultClientStrategySettings()
	strategy.EnableResilient = false
	apiUrl := fmt.Sprintf("https://%s:%d", host, ingress.Listener.Addr().(*net.TCPAddr).Port)
	return sdk.NewNetworkSpaceWithUrls(t.Context(), apiUrl, world.T3().Exchange().PlatformUrl(), strategy)
}

// Adapts the public SDK's completion callback to the pairing's terminal result.
type home2PairResult func(*sdk.SidecarResult, error)

func (self home2PairResult) Result(value *sdk.SidecarResult, err error) {
	self(value, err)
}

const home2PairSocketName = "workshop/notes"

// The existing network owner's consent admits the daemon and a signed policy grants ordinary private socket reach.
func home2PairPrivateService(ctx context.Context, t testing.TB, world *World, network *WorldNetwork, pairedSidecarId server.Id) (*sidecar.SocketListener, uint64) {
	t.Helper()
	owner := network.Owner()
	identity := model.GetSidecarIdentity(ctx, network.NetworkId, pairedSidecarId, 0)
	if identity == nil {
		t.Fatal("the network owner cannot read the paired Sidecar's public identity")
	}
	approval, err := owner.Sidecar().OpenAdmission(&sidecar.SidecarAdmissionRequest{
		SidecarId: sidecar.Id(pairedSidecarId), MemberId: network.MemberId(), IdentityPublicKey: identity.IdentityPublicKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.Sidecar().DecideApproval(ctx, approval, sidecar.SidecarDecisionApprove, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatal(err)
	}
	config := owner.Follower().Client()
	writer := config.ConfirmedWriter()
	if writer == nil {
		t.Fatal("the owner has no verified configuration writer")
	}
	key := sidecar.NewSocketKeyFile()
	defer clear(key.GetCurrentKey())
	wire, err := sidecar.MarshalSocketKeyFile(key)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(wire)
	pin := saveWorldSocketKey(ctx, t, world, writer, wire)
	if err := network.Sync(ctx, pin.GetVersion()); err != nil {
		t.Fatal(err)
	}
	policy := fmt.Sprintf(`{"grants":[{"src":["autogroup:member"],"dst":["sock:%s"],"allow":["listen","dial"]}]}`, home2PairSocketName)
	if _, err := world.SaveAclPolicy(ctx, network, owner, policy); err != nil {
		t.Fatal(err)
	}
	if err := world.StartSockets(ctx, owner); err != nil {
		t.Fatal(err)
	}
	listener, err := world.Listen(ctx, owner, home2PairSocketName, &sidecar.SocketListenSettings{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return listener, config.Pin().GetVersion()
}

type home2PairSocketWitness struct {
	binding       *sidecar.SidecarIdentityBinding
	listenerId    sidecar.Id
	policyVersion uint64
}

// Brings a normal socket visit from the native daemon to the other device's service and verifies the bytes both ways.
func home2PairVisit(ctx context.Context, t testing.TB, native *s5NativeUr, listener *sidecar.SocketListener, phase string, witness *home2PairSocketWitness) {
	t.Helper()
	visitCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	request := "Sam's " + phase + " note request"
	response := "Sam's workshop notes"
	closing := caseCloseRunning.Load()
	closing.Plant(closing.currentCapture(), "notes on a socket", response)
	closing.Plant(closing.currentCapture(), "a request on a socket", request)
	closing.settings.Privacy.UnshownKindReasons["a request on a socket"] = "the terminal shows the answer to what Sam asked"
	served := make(chan error, 1)
	go func() {
		served <- func() error {
			conn, err := listener.AcceptSocket(visitCtx)
			if err != nil {
				return err
			}
			defer conn.Close()
			if witness != nil {
				// The stock listener verifies the relay's signature before accepting a connection.
				ticket := conn.Ticket()
				if ticket == nil || len(conn.SignedTicket()) == 0 || ticket.GetPolicyVersion() < witness.policyVersion ||
					!bytes.Equal(ticket.GetNetworkId(), witness.binding.NetworkId.Bytes()) ||
					!bytes.Equal(ticket.GetDialerNetworkId(), witness.binding.NetworkId.Bytes()) ||
					!bytes.Equal(ticket.GetDialerClientId(), witness.binding.ClientId.Bytes()) ||
					!bytes.Equal(ticket.GetListenerClientId(), witness.listenerId.Bytes()) {
					return errors.New("the verified relay ticket did not name the expected client, listener, or signed policy")
				}
				// A blinded application service may omit the Sidecar ID. The client ID still binds the identity.
				if id := ticket.GetDialerSidecarId(); len(id) != 0 && !bytes.Equal(id, witness.binding.SidecarId.Bytes()) {
					return errors.New("the relay ticket named another Sidecar identity")
				}
			}
			deadline, _ := visitCtx.Deadline()
			if err := conn.SetDeadline(deadline); err != nil {
				return err
			}
			body := make([]byte, len(request))
			if _, err := io.ReadFull(conn, body); err != nil || string(body) != request {
				return fmt.Errorf("the workshop received an incomplete note request: %v", err)
			}
			_, err = io.WriteString(conn, response)
			return err
		}()
	}()
	command := native.command(visitCtx, "socket", "dial", home2PairSocketName)
	command.Stdin = strings.NewReader(request)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err := command.Output()
	if err != nil {
		t.Fatalf("reach the workshop while %s: %v (%s)", phase, err, strings.TrimSpace(stderr.String()))
	}
	if err := <-served; err != nil || string(output) != response {
		t.Fatalf("the %s daemon did not receive the complete workshop response: %v", phase, err)
	}
	showUserNet(closing, home2PairWorkshop, "ur socket dial", string(output), response)
	t.Logf("The %s daemon exchanged the complete note through the private socket.", phase)
	if witness != nil {
		t.Logf("The %s socket's signed ticket named the client at verified binding generation %d.", phase, witness.binding.Generation)
	}
}
