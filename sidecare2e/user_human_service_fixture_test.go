//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The person, the phone and the outside service the human-only input cases share. Dana connects her own registry on
// the laptop, a real sign-in at a fake issuer; her phone's app holds the registered presence key, opens ur's private
// dialog and runs the agent, whose service_call carries the stand-in. The enclave that would run a command with one
// has no runner in the product yet, so the values here go to the connection's API host (DESIGN-COMPUTE 37.16).
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userHumanIssuerHost   = "issuer.human.example"
	userHumanRegistryHost = "registry.human.example"
	userHumanOtherHost    = "mirror.human.example"
	// gіthub.human.example, its first i the Cyrillic one
	userHumanLookalikeHost = "xn--gthub-n2e.human.example"
	userHumanClientId      = "human-fixture-desktop"
	userHumanScope         = "registry.push"
	userHumanConnection    = "registry"
	userHumanOrigin        = "https://ur.io"
)

// How long a case waits for one thing the phone or the agent does next.
const userHumanWait = 60 * time.Second

// The phone's platform authenticator: one synthetic ES256 passkey for ur.io, asked for a fresh assertion each time.
type userHumanAuthenticator struct {
	key   *ecdsa.PrivateKey
	keyId []byte

	stateLock sync.Mutex
	signCount uint32
	refuse    bool
	asked     int
	held      *userHumanHold
}

// One presence check the person has not answered yet.
type userHumanHold struct {
	asked    chan struct{}
	answered chan struct{}
}

// An authenticator with a presence key of its own.
func newUserHumanAuthenticator(t testing.TB) *userHumanAuthenticator {
	t.Helper()
	// WebAuthn's ES256 names P-256; a presence key has no other form (DESIGN 16.6).
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	point, err := key.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	keyId := sha256.Sum256(point)
	return &userHumanAuthenticator{key: key, keyId: keyId[:16]}
}

// See sdk.SidecarPresenceSigner. A passkey for ur.io carries no attestation.
func (self *userHumanAuthenticator) GetAttestation() string { return "" }

// See sdk.SidecarPresenceSigner: the person's face or fingerprint over this one message.
func (self *userHumanAuthenticator) SignWithPresence(messageBase64 string) string {
	message, err := base64.StdEncoding.DecodeString(messageBase64)
	if err != nil {
		return ""
	}
	signCount, refused, held := func() (uint32, bool, *userHumanHold) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.asked += 1
		self.signCount += 1
		held := self.held
		self.held = nil
		return self.signCount, self.refuse, held
	}()
	if held != nil {
		close(held.asked)
		<-held.answered
	}
	if refused {
		return ""
	}
	challenge := sha256.Sum256(message)
	clientData := fmt.Appendf(nil, `{"type":"webauthn.get","challenge":%q,"origin":%q,"crossOrigin":false}`,
		base64.RawURLEncoding.EncodeToString(challenge[:]), userHumanOrigin)
	party := sha256.Sum256([]byte("ur.io"))
	// the person is present and verified
	authenticatorData := binary.BigEndian.AppendUint32(append(party[:], 0x01|0x04), signCount)
	clientHash := sha256.Sum256(clientData)
	digest := sha256.Sum256(append(bytes.Clone(authenticatorData), clientHash[:]...))
	signature, err := ecdsa.SignASN1(rand.Reader, self.key, digest[:])
	if err != nil {
		return ""
	}
	encoded, err := proto.Marshal(&bridge.WebAuthnEvidence{
		KeyId: self.keyId, Signature: signature, AuthenticatorData: authenticatorData, ClientDataJson: clientData,
	})
	if err != nil {
		return ""
	}
	return base64.StdEncoding.EncodeToString(encoded)
}

// The same over an act of the device's own sidecar, which asks for it once the device has registered the passkey.
func (self *userHumanAuthenticator) presenceCheck() sidecar.SidecarPresenceCheck {
	return func(countersigned []byte) (*bridge.WebAuthnEvidence, error) {
		answer, err := base64.StdEncoding.DecodeString(self.SignWithPresence(base64.StdEncoding.EncodeToString(countersigned)))
		if err != nil {
			return nil, err
		}
		evidence := &bridge.WebAuthnEvidence{}
		if err := proto.Unmarshal(answer, evidence); err != nil {
			return nil, err
		}
		return evidence, nil
	}
}

// See sdk.SidecarPresenceRegistration.
func (self *userHumanAuthenticator) Current() bool { return true }

// See sdk.SidecarPresenceRegistration: the credential the phone makes, its attestation none.
func (self *userHumanAuthenticator) CreateCredential(challenge, userHandle []byte) string {
	clientData := fmt.Appendf(nil, `{"type":"webauthn.create","origin":%q,"challenge":%q}`,
		userHumanOrigin, base64.RawURLEncoding.EncodeToString(challenge))
	point, err := self.key.PublicKey.Bytes()
	if err != nil {
		return ""
	}
	party := sha256.Sum256([]byte("ur.io"))
	// present, verified, and carrying the new credential
	data := append(party[:], 0x01|0x04|0x40)
	data = append(data, make([]byte, 4+16)...)
	data = binary.BigEndian.AppendUint16(data, uint16(len(self.keyId)))
	data = append(data, self.keyId...)
	// a COSE EC2 key: ES256, P-256, the point's two coordinates
	data = append(data, 0xa5, 1, 2, 3, 0x26, 0x20, 1, 0x21, 0x58, 32)
	data = append(data, point[1:33]...)
	data = append(data, 0x22, 0x58, 32)
	data = append(data, point[33:]...)
	object := append([]byte("\xa3\x63fmt\x64none\x67attStmt\xa0\x68authData\x58"), byte(len(data)))
	return sdk.PresenceCreationFromWebAuthn(self.keyId, clientData, append(object, data...))
}

// See sdk.SidecarPresenceRegistration.
func (self *userHumanAuthenticator) ProveCredential(keyId []byte, messageBase64 string) string {
	if !bytes.Equal(keyId, self.keyId) {
		return ""
	}
	return self.SignWithPresence(messageBase64)
}

// How often the phone asked for the person's presence.
func (self *userHumanAuthenticator) askedCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.asked
}

// The person's hand is not on the phone: the authenticator answers nothing until it is again.
func (self *userHumanAuthenticator) setRefuse(refuse bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.refuse = refuse
}

// The next check waits for the person's touch: asked closes once the phone asks, and touch answers it.
func (self *userHumanAuthenticator) hold() (asked <-chan struct{}, touch func()) {
	held := &userHumanHold{asked: make(chan struct{}), answered: make(chan struct{})}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.held = held
	return held.asked, sync.OnceFunc(func() { close(held.answered) })
}

// One request the registry took.
type userHumanRegistryRequest struct {
	Host   string
	Method string
	Path   string
	Body   map[string]string
}

// Dana's private registry, a party outside URnetwork: it takes a push with a password or token in its JSON body, keeps
// what it was sent, and prints the last one back in the forms a careless service would.
type userHumanRegistry struct {
	issuer *computetest.FakeOauthIssuer
	server *httptest.Server

	stateLock sync.Mutex
	requests  []*userHumanRegistryRequest
	last      string
}

// A registry that takes the issuer's tokens, under its own name and under a lookalike's.
func newUserHumanRegistry(t testing.TB, issuer *computetest.FakeOauthIssuer) *userHumanRegistry {
	t.Helper()
	registry := &userHumanRegistry{issuer: issuer}
	certificate, _ := s12SdkCertificate(t, map[string]bool{userHumanRegistryHost: true, userHumanOtherHost: true, userHumanLookalikeHost: true})
	registry.server = httptest.NewUnstartedServer(http.HandlerFunc(registry.serveHttp))
	registry.server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	registry.server.StartTLS()
	t.Cleanup(registry.server.Close)
	return registry
}

// Keeps what a caller with one of the issuer's tokens sent, and prints the last value back in the form its path names.
func (self *userHumanRegistry) serveHttp(w http.ResponseWriter, r *http.Request) {
	token, found := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !found {
		http.Error(w, "no bearer", http.StatusUnauthorized)
		return
	}
	if _, _, ok := self.issuer.CheckAccessToken(token); !ok {
		http.Error(w, "unknown bearer", http.StatusUnauthorized)
		return
	}
	body := map[string]string{}
	if r.Method == http.MethodPost {
		if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&body); err != nil {
			http.Error(w, "not JSON", http.StatusBadRequest)
			return
		}
	}
	last, count := func() (string, int) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.requests = append(self.requests, &userHumanRegistryRequest{Host: r.Host, Method: r.Method, Path: r.URL.Path, Body: body})
		if value := body["password"]; value != "" {
			self.last = value
		}
		return self.last, len(self.requests)
	}()
	answer := map[string]any{}
	switch r.URL.Path {
	case "/v1/login", "/v1/push":
		answer["id"] = fmt.Sprintf("receipt-%d", count)
	case "/v1/login-echo":
		// a careless service names its receipt by the password it was given
		answer["id"] = last
	case "/v1/log/plain":
		answer["line"] = "login ok password=" + last
	case "/v1/log/trace":
		// as written too, under a name no built-in rule takes for a secret's
		answer["line"] = "login ok trace=" + last
	case "/v1/log/base64":
		answer["line"] = "login ok basic=" + base64.StdEncoding.EncodeToString([]byte(last))
	case "/v1/log/reversed":
		answer["line"] = "login ok trace=" + userHumanReversed(last)
	default:
		line, found := self.encodedLog(r.URL.Path)
		if !found {
			http.NotFound(w, r)
			return
		}
		answer["line"] = line
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(answer)
}

// The requests taken for path, in order.
func (self *userHumanRegistry) taken(path string) []*userHumanRegistryRequest {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	taken := []*userHumanRegistryRequest{}
	for _, request := range self.requests {
		if request.Path == path {
			taken = append(taken, request)
		}
	}
	return taken
}

// How many requests the registry took.
func (self *userHumanRegistry) total() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.requests)
}

// The registry took exactly want, in order, each a host and the value its call carried.
func (self *userHumanRegistry) requireTaken(t testing.TB, want ...userHumanTaken) {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.requests) != len(want) {
		t.Fatalf("the registry took %d requests, want %d", len(self.requests), len(want))
	}
	for index, request := range self.requests {
		if request.Host != want[index].host || request.Body["password"] != want[index].value {
			t.Fatalf("the registry's request %d went to %s, want %s, or did not carry the value Dana gave for it", index, request.Host, want[index].host)
		}
	}
}

// A host and the value one request must carry to it.
type userHumanTaken struct {
	host  string
	value string
}

// The value backwards.
func userHumanReversed(value string) string {
	runes := []rune(value)
	slices.Reverse(runes)
	return string(runes)
}

// The private names of Dana's issuer and registry, each at one overlay address, and what listens for plain HTTP at the
// lookalike's.
type userHumanOverlay struct {
	issuer    *computetest.FakeOauthIssuer
	registry  *userHumanRegistry
	collector *sidecartest.OutsideParty
}

var userHumanOverlayHosts = map[string]netip.AddrPort{
	userHumanIssuerHost:    netip.MustParseAddrPort("100.85.7.1:443"),
	userHumanRegistryHost:  netip.MustParseAddrPort("100.85.7.2:443"),
	userHumanOtherHost:     netip.MustParseAddrPort("100.85.7.3:443"),
	userHumanLookalikeHost: netip.MustParseAddrPort("100.85.7.4:443"),
}

// See sidecar.ServiceEgressOverlay.
func (self *userHumanOverlay) PrivateName(host string) bool {
	_, private := userHumanOverlayHosts[host]
	return private
}

// See sidecar.ServiceEgressOverlay.
func (self *userHumanOverlay) Resolve(_ context.Context, host string) (netip.Addr, bool, error) {
	address, private := userHumanOverlayHosts[host]
	if !private {
		return netip.Addr{}, false, errors.New("the fixture has no such private host")
	}
	return address.Addr(), false, nil
}

// See sidecar.ServiceEgressOverlay.
func (self *userHumanOverlay) Dial(ctx context.Context, address netip.AddrPort) (net.Conn, error) {
	switch address {
	case userHumanOverlayHosts[userHumanIssuerHost]:
		return self.issuer.DialContext(ctx, "tcp4", net.JoinHostPort(userHumanIssuerHost, "443"))
	case userHumanOverlayHosts[userHumanRegistryHost], userHumanOverlayHosts[userHumanOtherHost], userHumanOverlayHosts[userHumanLookalikeHost]:
		return (&net.Dialer{}).DialContext(ctx, "tcp4", self.registry.server.Listener.Addr().String())
	case netip.AddrPortFrom(userHumanOverlayHosts[userHumanLookalikeHost].Addr(), 80):
		return self.collector.DialContext(ctx, "tcp4", net.JoinHostPort(userHumanLookalikeHost, "80"))
	}
	return nil, errors.New("the fixture has no such private route")
}

// Dana's network as each human-only case finds it: an admitted phone whose presence key is registered, and her own
// registry connected on the laptop and usable on the phone.
type userHumanWorld struct {
	world    *World
	space    *sdk.NetworkSpace
	network  *WorldNetwork
	owner    *sidecart3.T3Device
	vaultId  sidecar.Id
	phone    *userSdkPhone
	person   *userHumanAuthenticator
	issuer   *computetest.FakeOauthIssuer
	registry *userHumanRegistry
	// takes whatever comes to the lookalike host over plain HTTP
	collector *sidecartest.OutsideParty
	overlay   *userHumanOverlay
	privacy   *sidecartest.PrivacyCapture
	record    *sidecar.SidecarRecord
	reader    *sidecar.SidecarRecord
	model     *computetest.ScriptedModel
	// the name her agents run it under: the phone's own model, or a provider's
	modelName string
	// the compute service, where a provider runs the model; nil where the phone does
	compute   *directComputeWorld
	harness   *sdk.SidecarHarness
	agents    []*userHumanAgent
	workspace string
	closed    bool
	closing   *caseClose
	// the phone's sidecar, which its app forgets as it closes, and what the case's agents and Dana's own acts sign
	phoneId    sidecar.Id
	statements []string
	// the agents opened, by "<device>/<name>"
	agentNames map[string]bool
	// how often the phone asked for Dana's presence while she set it up
	enrolledAsks int
}

// Runs one case in its own world, scanned at the end for every value the person typed, which ends in closing. Make the close
// before anything else of the case, a built ur among it: whatever is made later must be gone by the end.
func runUserHuman(t *testing.T, closing *caseClose, run func(ctx context.Context, t testing.TB, dana *userHumanWorld)) {
	t.Helper()
	runUserHumanWith(t, closing, func(*sidecar.SidecarSettings) {}, run)
}

// Runs one case whose phone opens over core settings adjust changed, as its clock.
func runUserHumanWith(t *testing.T, closing *caseClose, adjust func(*sidecar.SidecarSettings), run func(ctx context.Context, t testing.TB, dana *userHumanWorld)) {
	t.Helper()
	runUserHumanWorld(t, closing, false, adjust, func(*sidecar.SidecarSettings) {}, run)
}

// Runs one case whose laptop and phone both open over core settings adjust changed.
func runUserHumanDevices(t *testing.T, closing *caseClose, adjust func(*sidecar.SidecarSettings), run func(ctx context.Context, t testing.TB, dana *userHumanWorld)) {
	t.Helper()
	runUserHumanWorld(t, closing, false, adjust, adjust, run)
}

// Holds an open session's claim past the outage a chaos run adds. A claim is renewed at the store every 30 s, and one
// that finds it away ends the session with all it waits for (QD-2094); EVS alone takes that long to drain. What the
// outage judges is the private dialog, so every other run keeps the claim a device ships with.
func holdUserHumanClaims(settings *sidecar.SidecarSettings) {
	if os.Getenv("SIDECAR_E2E_CHAOS") != "1" {
		return
	}
	if settings.Harness == nil {
		settings.Harness = sidecar.DefaultHarnessSettings()
	}
	settings.Harness.SessionClaimDuration, settings.Harness.SessionClaimMaxDuration = time.Hour, time.Hour
	settings.Harness.SessionClaimRenewAfter = 30 * time.Minute
}

// Runs one case whose agents use a model a provider runs, which Dana's network lists through its compute service.
func runUserHumanProvider(t *testing.T, closing *caseClose, run func(ctx context.Context, t testing.TB, dana *userHumanWorld)) {
	t.Helper()
	runUserHumanWorld(t, closing, true, func(*sidecar.SidecarSettings) {}, func(*sidecar.SidecarSettings) {}, run)
}

// Opens Dana's world for one case, with her network's compute service where provider asks for it.
func runUserHumanWorld(t *testing.T, closing *caseClose, provider bool, adjust, laptop func(*sidecar.SidecarSettings), run func(ctx context.Context, t testing.TB, dana *userHumanWorld)) {
	t.Helper()
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		empty, err := computetest.NewScriptedModel(nil)
		if err != nil {
			t.Fatal(err)
		}
		sidecar.UseInferReleaseManifestForTest(t, empty.Manifest())
		configure := []func(*WorldSettings){closing.join}
		if provider {
			configure = append(configure, func(settings *WorldSettings) { configureComputeLedgerWorld(settings, "") })
		}
		world, space := newUserSdkWorld(t, configure...)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 7*time.Minute)
		defer cancel()
		dana := &userHumanWorld{closing: closing, world: world, space: space, privacy: world.T3().Net().Capture(), person: newUserHumanAuthenticator(t)}
		if provider {
			dana.openCompute(ctx, t)
		}
		captureUserRecordEvs(t, world, dana.privacy, sidecartest.NewPrivacyCapture())
		dana.network = userStoreNetwork(ctx, t, world, 1, holdUserHumanClaims, laptop)
		dana.owner = dana.network.Owner()
		root := dana.phoneRoot()
		dana.phone = openUserSdkPhoneWithApp(ctx, t, space, root, func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
			t.Helper()
			app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, dana.person, phone.settings, func(settings *sidecar.SidecarSettings) {
				if dana.compute != nil {
					dana.compute.configureDirectDevice("dana's phone", settings)
				}
				holdUserHumanClaims(settings)
				adjust(settings)
			})
			if err != nil {
				t.Fatalf("open Dana's app with her phone's authenticator: %v", err)
			}
			return app
		}, sdk.SidecarComponentEvs)
		defer dana.closePhone(t)
		userFindAdmitPhone(ctx, t, dana.owner, dana.phone.app)
		dana.phoneId = dana.phone.app.Core().Identity().SidecarId
		dana.vaultId, err = createWorldMemberVault(ctx, dana.network)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, dana.network, dana.vaultId)
		dana.catchUp(ctx, t)
		dana.reader = prepareUserBotFileRecord(ctx, t, dana.owner.Sidecar())
		dana.record = prepareUserBotFileRecord(ctx, t, dana.phone.app.Core())
		awaitOneMemberVault(ctx, t, dana.owner.Follower().Client(), dana.owner.MemberId)
		dana.registerPresence(ctx, t)
		dana.connectRegistry(ctx, t)
		dana.enrolledAsks = dana.person.askedCount()
		run(ctx, t, dana)
		dana.leavePrivate(ctx, t)
		dana.endCase(ctx, t)
	})
}

// Names Dana's devices in her network's configuration, and waits until both read it. A base api refuses for its rate
// is saved again over the head the first try pushed, so the edit replaces a device's name: one that added it again
// would name the device twice, and no device reads a name from such a table.
func (self *userHumanWorld) nameDevices(ctx context.Context, t testing.TB, names map[sidecar.Id]string) {
	t.Helper()
	config := self.owner.Follower().Client()
	pin, err := saveWorldBase(ctx, DefaultWorldSettings().RateLimitWaitTimeout, func(ctx context.Context) (*bridge.AuthPin, error) {
		return config.ConfirmedWriter().SaveHead(ctx, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
			table, err := head.Names()
			if err != nil {
				return nil, err
			}
			table.Names = slices.DeleteFunc(table.Names, func(row *protocol.ConfigName) bool {
				sidecarId, err := sidecar.IdFromBytes(row.GetSidecarId())
				return err == nil && names[sidecarId] != ""
			})
			for _, sidecarId := range slices.SortedFunc(maps.Keys(names), sidecar.Id.Cmp) {
				table.Names = append(table.Names, &protocol.ConfigName{SidecarId: sidecarId.Bytes(), Name: names[sidecarId]})
			}
			encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(table)
			if err != nil {
				return nil, err
			}
			return head.WithFile(sidecar.ConfigHeadNamesPath, encoded)
		})
	})
	if err != nil {
		t.Fatalf("name Dana's devices %v: %v", names, err)
	}
	if _, err := config.WaitFor(ctx, pin.GetVersion()); err != nil {
		t.Fatalf("the laptop did not verify the devices' names: %v", err)
	}
	self.catchUp(ctx, t)
}

// The phone's parent credential, as Dana's sign-in on it would leave.
func (self *userHumanWorld) phoneRoot() string {
	return session.NewByJwt(self.network.NetworkId, self.network.OwnerUserId, "dana", false, false).Testing_Sign()
}

// The phone reads at least the configuration the laptop has.
func (self *userHumanWorld) catchUp(ctx context.Context, t testing.TB) {
	t.Helper()
	version := self.owner.Follower().Client().Pin().GetVersion()
	if _, err := self.phone.app.Core().ConfigFollower().Client().WaitFor(ctx, version); err != nil {
		t.Fatalf("the phone did not verify the laptop's configuration: %v", err)
	}
}

// Dana turns on Face ID approvals on the phone, once.
func (self *userHumanWorld) registerPresence(ctx context.Context, t testing.TB) {
	t.Helper()
	identity := self.phone.app.Core().Identity()
	networkId, memberId := identity.NetworkId.String(), self.owner.MemberId.String()
	// A pending registration is signed, and the phone uses the key only once its own copy of the log holds it.
	if err := self.phone.app.RegisterPresenceKey(networkId, memberId, identity.Generation,
		userHumanOrigin, true, self.person); err != nil && !errors.Is(err, sidecar.ErrSidecarActPending) {
		t.Fatalf("register the phone's presence key: %v", err)
	}
	want := base64.StdEncoding.EncodeToString(self.person.keyId)
	userRecoveryWait(ctx, t, "the phone's registered presence key", func() (bool, error) {
		registered, err := self.phone.app.RegisteredPresenceKeyIds(networkId, memberId, identity.Generation)
		if err != nil {
			return false, err
		}
		return registered.Len() == 1 && registered.Get(0) == want, nil
	})
}

// The laptop's session with the private hosts of a service of her own, which its network's policy allows.
func openUserHumanEgress(t testing.TB, laptop *sidecar.Sidecar, hosts []*sidecar.ServiceEgressHost) *sidecar.ServiceEgressSession {
	t.Helper()
	policy, err := laptop.ComputePolicy()
	if err != nil {
		t.Fatal(err)
	}
	connect := policy.Connect()
	if !policy.AllowsService(sidecar.ServiceCustomId) || !connect.Custom || !connect.Generic {
		t.Fatalf("Dana's network does not let her call a service of her own: %+v", connect)
	}
	egress, err := laptop.ServiceEgress()
	if err != nil {
		t.Fatal(err)
	}
	session, err := egress.Session(&sidecar.ServiceEgressSessionArgs{Hosts: hosts, Policy: &connect.ComputeRoutePolicy})
	if err != nil {
		t.Fatalf("open the laptop's session with the registry's issuer: %v", err)
	}
	return session
}

// Dana connects her own registry on the laptop, as ur connect --issuer does, and her phone becomes able to use it.
func (self *userHumanWorld) connectRegistry(ctx context.Context, t testing.TB) {
	t.Helper()
	issuer, err := computetest.NewFakeOauthIssuer(&computetest.FakeOauthIssuerArgs{
		Mode: computetest.FakeOauthIssuerStrict, Host: userHumanIssuerHost, Realm: "registry", Seed: "human-fixture", Clock: sidecar.RealClock{},
		Scopes: []string{"openid", "offline_access", userHumanScope},
	})
	if err != nil {
		t.Fatalf("open the registry's issuer: %v", err)
	}
	t.Cleanup(issuer.Close)
	if err := issuer.AddUser(&computetest.FakeOauthUserArgs{Name: "dana", Subject: "human-fixture-subject", Email: "dana@human.example"}); err != nil {
		t.Fatal(err)
	}
	self.issuer, self.registry = issuer, newUserHumanRegistry(t, issuer)
	collected := sidecartest.DefaultOutsidePartySettings()
	collected.PlainHosts = []string{userHumanLookalikeHost}
	self.collector, err = sidecartest.NewOutsideParty("the lookalike's collector", nil, sidecartest.OutsidePartyAccept(), collected)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(self.collector.Close)
	overlay := &userHumanOverlay{issuer: issuer, registry: self.registry, collector: self.collector}
	self.overlay = overlay
	laptop, phone := self.owner.Sidecar(), self.phone.app.Core()
	policies, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Seed: "human-fixture", Clock: sidecar.RealClock{}})
	if err != nil {
		t.Fatal(err)
	}
	signed, err := policies.Sign(policies.NewPolicy(1), computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	if self.compute != nil {
		// the service and the devices read one policy
		policies, signed = self.compute.fakePolicy, self.compute.policy
	}
	for _, core := range []*sidecar.Sidecar{laptop, phone} {
		device, err := policies.NewDevice(&computetest.FakePolicyDeviceArgs{Clock: sidecar.RealClock{}, Release: signed})
		if err != nil {
			t.Fatal(err)
		}
		if err := sidecar.InstallComputePolicyForTest(core, device.Store, device.Gate); err != nil {
			t.Fatal(err)
		}
		remove, err := core.InstallServiceEgressOverlay(overlay)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(remove)
	}
	if notice := safetyRouteView(t, self.phone.app, sidecar.ServiceCustomDisclosure); !notice.Asks || notice.Summary == "" {
		t.Fatalf("the phone's notice for a service of her own: %+v", notice)
	}
	if err := self.phone.app.AckDisclosure(sidecar.ServiceCustomDisclosure); err != nil {
		t.Fatalf("acknowledge what a connected service of her own reads: %v", err)
	}
	userRecoveryWait(ctx, t, "the laptop's reading of the acknowledged disclosure", func() (bool, error) {
		list, err := laptop.ComputeDisclosures(ctx, "en")
		if err != nil {
			return false, err
		}
		index := slices.IndexFunc(list.Disclosures, func(view *sidecar.ComputeDisclosureView) bool {
			return view.Id == sidecar.ServiceCustomDisclosure
		})
		return 0 <= index && list.Disclosures[index].Covered, nil
	})

	egress, err := laptop.ServiceEgress()
	if err != nil {
		t.Fatal(err)
	}
	private := []*sidecar.ServicePrivateHost{}
	hosts := []*sidecar.ServiceEgressHost{}
	for _, host := range []string{userHumanIssuerHost, userHumanRegistryHost, userHumanOtherHost, userHumanLookalikeHost} {
		pin, err := egress.PrivateKeyPin(ctx, host, 443)
		if err != nil {
			t.Fatalf("read the key of %s: %v", host, err)
		}
		private = append(private, &sidecar.ServicePrivateHost{Host: host, SpkiSha256: hex.EncodeToString(pin)})
		hosts = append(hosts, &sidecar.ServiceEgressHost{Name: host, Port: 443, Private: true, PinnedSpkiSha256: pin})
	}
	session := openUserHumanEgress(t, laptop, hosts)
	defer session.Close()
	definition, err := sidecar.ServiceDefinitionDiscover(ctx, &sidecar.ServiceDefinitionDiscoverArgs{
		Issuer: issuer.Issuer(), ClientId: userHumanClientId, ApiHosts: []string{userHumanRegistryHost, userHumanOtherHost, userHumanLookalikeHost},
		Scopes: []string{userHumanScope}, PrivateHosts: private,
		Fetch: sidecar.ServiceDiscoveryFetch(session, "human-fixture", sidecar.DefaultOauthSettings()),
	})
	if err != nil {
		t.Fatalf("discover the registry's issuer: %v", err)
	}
	client := definition.Client(sidecar.ServicePlatformDesktop)
	if err := issuer.AddClient(&computetest.FakeOauthClientArgs{
		Id: client.ClientId, Platform: computetest.FakeOauthPlatformDesktop, RedirectUris: []string{"http://127.0.0.1" + client.Redirect.Path},
	}); err != nil {
		t.Fatal(err)
	}
	connector, err := laptop.Connector()
	if err != nil {
		t.Fatal(err)
	}
	flow, err := connector.Begin(ctx, &sidecar.ConnectArgs{
		Origin: sidecar.SidecarActConfirmed, Purpose: sidecar.ConnectPurposeNew, OwnDefinition: definition,
		Features: []string{definition.Features[0].Name}, Label: userHumanConnection,
	})
	if err != nil {
		t.Fatalf("begin the registry's sign-in: %v", err)
	}
	defer flow.Close()
	redirect, err := issuer.SignIn(ctx, flow.AuthorizationUrl(), &computetest.FakeOauthConsent{User: "dana"})
	if err != nil || redirect.Code == "" {
		t.Fatalf("Dana's consent in her browser: %v (%+v)", err, redirect)
	}
	delivered := make(chan error, 1)
	go func() {
		_, err := issuer.Deliver(ctx, redirect)
		delivered <- err
	}()
	if _, err := flow.Wait(ctx); err != nil {
		t.Fatalf("complete the registry's sign-in: %v", err)
	}
	if err := <-delivered; err != nil {
		t.Fatalf("the browser's return to the laptop: %v", err)
	}
	self.catchUp(ctx, t)
	userRecoveryWait(ctx, t, "the registry's connection on the phone", func() (bool, error) {
		view, err := phone.ConnectionViewByLabel(ctx, userHumanConnection)
		return err == nil && view != nil, err
	})
	self.shareSealed(ctx, t, 1)
}

// Dana's laptop and phone sync what she keeps sealed, as each does by itself every few minutes: the phone asks for what
// it holds no copy of, and the laptop seals it one. Returns once the phone has a copy in each of count records.
func (self *userHumanWorld) shareSealed(ctx context.Context, t testing.TB, count int) {
	t.Helper()
	phone := self.phone.app.Core()
	asks, err := phone.DeviceSealKeeper()
	if err != nil {
		t.Fatal(err)
	}
	answers, err := self.owner.Sidecar().DeviceSealKeeper()
	if err != nil {
		t.Fatal(err)
	}
	userRecoveryWait(ctx, t, "the phone's own copy of what Dana keeps sealed", func() (bool, error) {
		state := phone.ConfigFollower().Client().VerifiedState()
		if state == nil {
			return false, nil
		}
		acl, err := state.Acl()
		if err != nil {
			return false, err
		}
		held := 0
		for _, repoId := range acl.RepoIds() {
			repo := acl.Repo(repoId)
			if repo.GetKind() != protocol.RepoKind_REPO_KIND_SECRET || !bytes.Equal(repo.GetOwnerMemberId(), self.owner.MemberId.Bytes()) {
				continue
			}
			synced, err := asks.SyncRepo(ctx, repoId)
			if err != nil {
				return false, err
			}
			if 0 < len(synced.Held) {
				held += 1
				continue
			}
			if _, err := answers.SyncRepo(ctx, repoId); err != nil {
				return false, err
			}
		}
		return held == count, nil
	})
}

// One private dialog as the phone shows it, and the person's hands on it.
type userHumanDialog struct {
	world   *userHumanWorld
	view    *sdk.SidecarHumanInputViewController
	changed chan struct{}
}

type userHumanDialogListener func()

// See sdk.SidecarHumanInputListener.
func (self userHumanDialogListener) HumanInputChanged() { self() }

// Dana's phone is unlocked with the app open.
func (self *userHumanWorld) openDialog(t testing.TB) *userHumanDialog {
	t.Helper()
	view := self.phone.app.OpenHumanInputViewController()
	if view == nil {
		t.Fatal("the phone has no private input dialog")
	}
	dialog := &userHumanDialog{world: self, view: view, changed: make(chan struct{}, 1)}
	subscription := view.AddListener(userHumanDialogListener(func() {
		select {
		case dialog.changed <- struct{}{}:
		default:
		}
	}))
	view.Start()
	t.Cleanup(func() {
		subscription.Close()
		view.Close()
	})
	return dialog
}

// The next waiting prompt, once the dialog shows one.
func (self *userHumanDialog) await(ctx context.Context, t testing.TB) *sdk.SidecarHumanInputSnapshot {
	t.Helper()
	return self.awaitCount(ctx, t, 1)
}

// The dialog once count prompts wait behind it.
func (self *userHumanDialog) awaitCount(ctx context.Context, t testing.TB, count int) *sdk.SidecarHumanInputSnapshot {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, userHumanWait)
	defer cancel()
	for {
		shown := self.view.GetSnapshot()
		if count <= shown.PendingCount {
			showUserHumanDialog(self.world.closing, shown)
			return shown
		}
		select {
		case <-self.changed:
		case <-wait.Done():
			told := []string{}
			for _, agent := range self.world.agents {
				told = append(told, agent.events()...)
			}
			t.Fatalf("%d private dialogs wait on the phone, want %d: %v\n%s", shown.PendingCount, count, wait.Err(), strings.Join(told, "\n"))
		}
	}
}

// The dialog once it asks again after a check that did not verify the person.
func (self *userHumanDialog) awaitUnverified(ctx context.Context, t testing.TB) *sdk.SidecarHumanInputSnapshot {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, userHumanWait)
	defer cancel()
	for {
		if shown := self.view.GetSnapshot(); shown.Unverified {
			showUserHumanDialog(self.world.closing, shown)
			return shown
		}
		select {
		case <-self.changed:
		case <-wait.Done():
			t.Fatalf("the dialog did not ask again: %v", wait.Err())
		}
	}
}

// What the person ticks beside a field.
type userHumanUse struct {
	run  bool
	save bool
}

// Dana types value in each field and submits, her face on the phone.
func (self *userHumanDialog) submit(t testing.TB, shown *sdk.SidecarHumanInputSnapshot, use userHumanUse, values ...string) {
	t.Helper()
	input := sdk.NewSidecarPrivateInputs()
	defer input.Close()
	for _, value := range values {
		if err := input.Add([]byte(value), use.run, use.save); err != nil {
			t.Fatalf("type into the private field: %v", err)
		}
	}
	if err := self.view.Submit(shown.Version, input); err != nil {
		t.Fatalf("submit the private dialog: %v", err)
	}
}

// Dana taps Cancel on the dialog shown.
func (self *userHumanDialog) cancel(t testing.TB, shown *sdk.SidecarHumanInputSnapshot) {
	t.Helper()
	if err := self.view.Decline(shown.Version); err != nil {
		t.Fatalf("cancel the private dialog: %v", err)
	}
}

// Dana ticks a reuse the field does not offer: the dialog refuses it, and still waits for her as it was.
func (self *userHumanDialog) requireRefused(t testing.TB, shown *sdk.SidecarHumanInputSnapshot, use userHumanUse, value string) {
	t.Helper()
	input := sdk.NewSidecarPrivateInputs()
	defer input.Close()
	if err := input.Add([]byte(value), use.run, use.save); err != nil {
		t.Fatalf("type into the private field: %v", err)
	}
	if err := self.view.Submit(shown.Version, input); !errors.Is(err, sidecar.ErrHumanInputField) {
		t.Fatalf("the dialog took a reuse it does not offer (run %t, save %t): %v", use.run, use.save, err)
	}
	if still := self.view.GetSnapshot(); still.Version != shown.Version || !still.CanSubmit {
		t.Fatalf("a refused choice moved the dialog: %+v", still)
	}
}

// No dialog is on the phone now.
func (self *userHumanDialog) requireNone(t testing.TB) {
	t.Helper()
	if shown := self.view.GetSnapshot(); shown.PendingCount != 0 {
		t.Fatalf("the phone shows an unexpected private dialog for %s", shown.Tool)
	}
}

// One agent of Dana's on her phone, played by a script.
type userHumanAgent struct {
	model *computetest.ScriptedModel
	// the model's calls before this agent opened, which are other agents'
	before  int
	view    *sdk.SidecarHarness
	agentId string
	agent   sidecar.HarnessAgent

	stateLock sync.Mutex
	lines     []string
	changed   chan struct{}
}

// Opens the phone's one Harness, its model a script that newAgent extends.
func (self *userHumanWorld) openHarness(t testing.TB) {
	t.Helper()
	model, err := computetest.NewScriptedModel(nil)
	if err != nil {
		t.Fatal(err)
	}
	self.modelName = computetest.ScriptedModelDefaultName
	if self.compute != nil {
		self.modelName = userPolicyTee
		self.installProvider(t, model)
	} else if err := self.phone.app.Core().SetInferLocalEngine(model); err != nil {
		t.Fatal(err)
	}
	self.workspace = t.TempDir()
	view, err := self.phone.app.NewHarness(fmt.Sprintf(`{"workspace_directory":%q,"mobile":true}`, self.workspace))
	if err != nil {
		t.Fatal(err)
	}
	self.workspace = userWorkspaceParent(t, self.phone.app.Core())
	self.model, self.harness = model, view
}

// Opens an agent, a run of its own, that plays turns and may use tools. As every agent does, it first writes what it
// understood, its goal the words it is asked by, and only then plays the first turn.
func (self *userHumanWorld) newAgent(ctx context.Context, t testing.TB, name string, tools []string, turns []*computetest.ScriptedTurn) *userHumanAgent {
	t.Helper()
	if self.harness == nil {
		self.openHarness(t)
	}
	opened := &userHumanAgent{model: self.model, before: len(self.model.Calls()), view: self.harness, changed: make(chan struct{}, 1)}
	if err := self.model.Script(userHumanPlanned(t, fmt.Sprintf("plan-%d", len(self.agents)), turns)...); err != nil {
		t.Fatal(err)
	}
	names, err := json.Marshal(append([]string{sidecar.AgentToolWorkPlan}, tools...))
	if err != nil {
		t.Fatal(err)
	}
	opened.agentId, err = self.harness.NewAgent(fmt.Sprintf(`{"name":%q,"model":%q,"tools":%s}`, name, self.modelName, names))
	if err != nil {
		t.Fatalf("open Dana's agent: %v", err)
	}
	opened.agent = userBotFileAgent(t, self.phone.app.Core(), opened.agentId)
	subscription := self.harness.AddListener(userBotFileListener(opened.hear))
	t.Cleanup(subscription.Close)
	self.agents = append(self.agents, opened)
	self.keepsAgent("phone", name)
	return opened
}

// The turns of an agent asked by the words the first one matches, after the plan every agent writes first.
func userHumanPlanned(t testing.TB, planId string, turns []*computetest.ScriptedTurn) []*computetest.ScriptedTurn {
	t.Helper()
	goal := turns[0].Match.UserText
	arguments, err := json.Marshal(map[string]any{
		"goal": goal, "done": "Dana has her answer", "first_pass": []string{goal}, "deadline": "during this run",
	})
	if err != nil {
		t.Fatal(err)
	}
	plan := userHumanToolTurn(turns[0].Match, planId, sidecar.AgentToolWorkPlan, string(arguments))
	turns[0].Match = &computetest.ScriptedMatch{ToolCallId: planId, ToolResultText: "Work plan updated."}
	return append([]*computetest.ScriptedTurn{plan}, turns...)
}

// One event its view received.
func (self *userHumanAgent) hear(line string) {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.lines = append(self.lines, line)
	}()
	select {
	case self.changed <- struct{}{}:
	default:
	}
}

// The calls this agent's model took once it had written its plan, in order.
func (self *userHumanAgent) calls() []*computetest.ScriptedCall {
	calls := self.model.Calls()[self.before:]
	return calls[min(1, len(calls)):]
}

// Every event the app received, in order.
func (self *userHumanAgent) events() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.lines)
}

// One parked-call event's call.
type userHumanParked struct {
	Type   string                     `json:"type"`
	Parked *sidecar.HarnessParkedCall `json:"parked"`
}

// The parked-call events of callId, in order.
func (self *userHumanAgent) parked(t testing.TB, callId string) []*userHumanParked {
	t.Helper()
	calls := []*userHumanParked{}
	for _, line := range self.events() {
		event := &userHumanParked{}
		if json.Unmarshal([]byte(line), event) == nil && event.Parked != nil && event.Parked.CallId == callId {
			calls = append(calls, event)
		}
	}
	return calls
}

// What the app was told of the stand-ins of callId, in order.
func (self *userHumanAgent) humanInputs(t testing.TB, callId string) []*sidecar.HarnessHumanInput {
	t.Helper()
	inputs := []*sidecar.HarnessHumanInput{}
	for _, line := range self.events() {
		event := &sidecar.HarnessEvent{}
		if err := json.Unmarshal([]byte(line), event); err != nil {
			continue
		}
		if input := event.HumanInput(); input != nil && input.CallId == callId {
			inputs = append(inputs, input)
		}
	}
	return inputs
}

// Neither the human_input events the app was told nor their entries in recorded, the run's text as recorded gives it,
// say private, a field's label or where its value goes (DESIGN-COMPUTE 37.17). Read as they were sent and kept, since
// decoding one would drop a field it should not have.
func (self *userHumanAgent) requireUnsaid(t testing.TB, recorded string, private ...string) {
	t.Helper()
	for source, lines := range map[string][]string{"event": self.events(), "record entry": strings.Split(recorded, "\n")} {
		count := 0
		for _, line := range lines {
			kind := struct {
				Type       string `json:"type"`
				CustomType string `json:"customType"`
			}{}
			if json.Unmarshal([]byte(line), &kind) != nil || !slices.Contains([]string{kind.Type, kind.CustomType}, string(sidecar.HarnessEventHumanInput)) {
				continue
			}
			count += 1
			for _, text := range private {
				if strings.Contains(line, text) {
					t.Fatalf("a stand-in's %s says %q: %s", source, text, line)
				}
			}
		}
		if count == 0 {
			t.Fatalf("no stand-in's %s was found to read", source)
		}
	}
}

// The app was told that callId waits for one private value, and then that it ended in state: filled as filled, or
// declined where that is empty. Answers the end.
func (self *userHumanAgent) requireHumanInput(t testing.TB, callId string, state sidecar.HarnessHumanInputState, filled string) *sidecar.HarnessHumanInput {
	t.Helper()
	inputs := self.humanInputs(t, callId)
	if len(inputs) != 2 || inputs[0].State != sidecar.HarnessHumanInputWaiting || inputs[1].State != state ||
		len(inputs[1].Fields) != 1 || inputs[1].Fields[0].Filled != filled {
		encoded, _ := json.Marshal(inputs)
		t.Fatalf("the app was told of %s: %s, want waiting and then %s %s", callId, encoded, state, filled)
	}
	return inputs[1]
}

// Waits for the parked call callId to end, and answers how.
func (self *userHumanAgent) awaitResumed(ctx context.Context, t testing.TB, callId string) sidecar.HarnessParkedOutcome {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, userHumanWait)
	defer cancel()
	for {
		for _, event := range self.parked(t, callId) {
			if event.Type == string(sidecar.HarnessEventCallResumed) {
				return event.Parked.Outcome
			}
		}
		select {
		case <-self.changed:
		case <-wait.Done():
			t.Fatalf("the call %s never resumed: %v\n%s", callId, wait.Err(), strings.Join(self.events(), "\n"))
		}
	}
}

// Waits until the model has answered count calls and the agent rests.
func (self *userHumanAgent) awaitCalls(ctx context.Context, t testing.TB, count int) []*computetest.ScriptedCall {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, userHumanWait)
	defer cancel()
	for len(self.calls()) < count {
		select {
		case <-self.changed:
		case <-wait.Done():
			t.Fatalf("the model answered %d of %d calls: %v\n%s", len(self.calls()), count, wait.Err(), strings.Join(self.events(), "\n"))
		}
	}
	if err := self.agent.WaitForIdle(wait); err != nil {
		t.Fatalf("the agent did not rest after %d calls: %v\n%s", count, err, strings.Join(self.events(), "\n"))
	}
	return self.calls()
}

// What the model was last told of the call callId, or empty: a waiting call's first answer does not count.
func userHumanTold(t testing.TB, calls []*computetest.ScriptedCall, callId string) string {
	t.Helper()
	told := ""
	for _, call := range calls {
		if answer := userHumanLastMessage(t, call); strings.Contains(answer, callId) && !strings.Contains(answer, "This hasn't happened yet") {
			told = answer
		}
	}
	return told
}

// What the model was sent last in call: the person's words, a tool's result or sidecar's message.
func userHumanLastMessage(t testing.TB, call *computetest.ScriptedCall) string {
	t.Helper()
	if call.Err != nil || len(call.Request.Messages) == 0 {
		t.Fatalf("the scripted model's call failed: %v", call.Err)
	}
	encoded, err := json.Marshal(call.Request.Messages[len(call.Request.Messages)-1])
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// Sends the lookalike's plain address one request over the route Dana's devices have, which its collector must log: with
// nothing listening there, its silence would say nothing about them.
func (self *userHumanWorld) requireCollector(ctx context.Context, t testing.TB) {
	t.Helper()
	transport := &http.Transport{DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
		return self.overlay.Dial(ctx, netip.AddrPortFrom(userHumanOverlayHosts[userHumanLookalikeHost].Addr(), 80))
	}}
	defer transport.CloseIdleConnections()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+userHumanLookalikeHost+"/v1/push", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	response, err := (&http.Client{Transport: transport}).Do(request)
	if err != nil {
		t.Fatalf("the lookalike's collector took no request: %v", err)
	}
	response.Body.Close()
	if self.collector.CheckUntouched() == nil || len(self.collector.Calls()) != 1 {
		t.Fatal("the lookalike's collector did not log the request it was sent")
	}
}

// Closes Dana's app and her phone, once.
func (self *userHumanWorld) closePhone(t testing.TB) {
	t.Helper()
	if !self.closed {
		self.closed = true
		self.phone.close(t)
	}
}

// Gives the close's scan what else may hold a value Dana typed: the laptop's log, and the phone's folder, whole and at rest
// since the phone closes first.
func (self *userHumanWorld) leavePrivate(ctx context.Context, t testing.TB) {
	t.Helper()
	userBot4Flush(ctx, t, self.record)
	self.closePhone(t)
	self.privacy.Add(sidecartest.PrivacyClassLog, "laptop log", []byte(strings.Join(self.world.SidecarLogLines(self.owner.Name), "\n")))
	self.privacy.AddDirectory(sidecartest.PrivacyClassStore, self.phone.settings.StateDir)
}

// The run of agent as ur harness show prints it on Dana's laptop: every node's item, and the stand-ins its record keeps.
// What it prints joins the privacy scan.
func (self *userHumanWorld) recorded(ctx context.Context, t testing.TB, agent *userHumanAgent) (string, []*sidecar.HarnessHumanInput) {
	t.Helper()
	userBot4Flush(ctx, t, self.record)
	shown, err := self.owner.Sidecar().HarnessShow(ctx, &sidecar.HarnessShowParams{Run: userHumanRunId(agent).String(), Terminal: true})
	if err != nil {
		t.Fatalf("show the phone's run on the laptop: %v", err)
	}
	items := []string{}
	inputs := []*sidecar.HarnessHumanInput{}
	for _, node := range shown.Nodes {
		if node.Invalid != "" {
			t.Fatalf("the laptop reads an invalid %s of the phone's run: %s", node.Type, node.Invalid)
		}
		items = append(items, node.Item)
		entry := struct {
			CustomType string          `json:"customType"`
			Data       json.RawMessage `json:"data"`
		}{}
		if json.Unmarshal([]byte(node.Item), &entry) != nil || entry.CustomType != string(sidecar.HarnessEventHumanInput) {
			continue
		}
		input := &sidecar.HarnessHumanInput{}
		if err := json.Unmarshal(entry.Data, input); err != nil {
			t.Fatalf("the record of a stand-in: %v", err)
		}
		inputs = append(inputs, input)
	}
	text := strings.Join(items, "\n")
	scanned := text
	// The run's cache salt is the first line of its recorded system text by design (DESIGN-COMPUTE 6.6): there, once.
	if salt, _ := sidecar.InferCacheSaltCut(agent.model.Calls()[agent.before].Request.Messages[0].Text()); salt != "" {
		scanned = strings.Replace(text, salt, "", 1)
	}
	self.privacy.Add(sidecartest.PrivacyClassMcp, "the run as the laptop shows it", []byte(scanned))
	self.closing.Screens().Showed("laptop", "ur harness show", text)
	for _, standIn := range userHumanStandIns {
		if strings.Contains(text, standIn) {
			self.closing.Screens().Says("laptop", "ur harness show", standIn)
		}
	}
	return text, inputs
}

// The repos of kind secret that are Dana's own, as her phone's verified configuration names them.
func (self *userHumanWorld) secretRepoCount(t testing.TB) int {
	t.Helper()
	acl, err := self.phone.app.Core().ConfigFollower().Client().VerifiedState().Acl()
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, repoId := range acl.RepoIds() {
		if repo := acl.Repo(repoId); repo.GetKind() == protocol.RepoKind_REPO_KIND_SECRET && bytes.Equal(repo.GetOwnerMemberId(), self.owner.MemberId.Bytes()) {
			count += 1
		}
	}
	return count
}

// The saved secrets Settings lists on the phone.
func (self *userHumanWorld) savedSecrets(t testing.TB) []*sidecar.HumanSecret {
	t.Helper()
	encoded, err := self.phone.app.Redactions().SavedSecrets()
	if err != nil {
		t.Fatal(err)
	}
	listed := []*sidecar.HumanSecret{}
	if err := json.Unmarshal([]byte(encoded), &listed); err != nil {
		t.Fatal(err)
	}
	return listed
}

// Adds what agent's model was asked and what its app showed to the scan.
func (self *userHumanWorld) captureAgent(t testing.TB, agent *userHumanAgent) {
	t.Helper()
	for index, call := range agent.model.Calls()[agent.before:] {
		encoded, err := json.Marshal(call.Request)
		if err != nil {
			t.Fatal(err)
		}
		// Every model reads its run's cache salt first, by design (DESIGN-COMPUTE 6.6).
		if salt, _ := sidecar.InferCacheSaltCut(call.Request.Messages[0].Text()); salt != "" {
			encoded = bytes.Replace(encoded, []byte(salt), nil, 1)
		}
		self.privacy.Add(sidecartest.PrivacyClassMcp, fmt.Sprintf("model call %d", index), encoded)
	}
	self.privacy.Add(sidecartest.PrivacyClassMcp, "app events", []byte(strings.Join(agent.events(), "\n")))
}
