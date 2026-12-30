//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// The rented computer that receives a Team's mail, as another member meets it (DESIGN-COMPUTE.md §11.10): that member's
// own device tells them of it at once, and asks the computer itself whether it is the one that was let in.
//
//	the computer   worldIndexerRoom, in place of the seller's: the core's own guest (EnclaveGuest) and daemon
//	               (EnclaveDaemon) on a device of the world, as a room that gives no evidence. It makes its own keys, waits
//	               for its bundle, enrolls with it, follows the log and answers EVIDENCE over the network's own links
//	the broker     the room's side of it, in memory: B, one nonce, and the bundle that the Owner's device sealed; and its
//	               word on whose computer the room is, which Cleo's device asks for (worldRoomBroker)
//	the Owner      lets the answered key in and seals the bundle by the core's EnclaveAdmitter, and names the enclave
//	               as the network's indexer by DesignateIndexerSidecar
//
// Not here: the seller, its price and our broker (sidecar/computeservice's tests), a mail receiver, and the enclave's own
// route for its key (POST /sidecar/enclave-invite, server/api's tests), which wants the broker's row: this key comes from
// the Owner's ordinary route, with the same two tags. No text of this computer may call it genuine, checked, verified or
// secure: it gives no evidence of what runs in it.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server/sidecart3"
)

// The Owner's requests to api, as an app sends them. It has no MintIndexerKey, so the key comes by the ordinary route.
type worldOwnerCommands struct {
	world *World
	root  string
}

func (self *worldOwnerCommands) RunAdminCommand(ctx context.Context, command *sidecar.AdminCommand) ([]byte, error) {
	status, answer, err := self.world.T3().Api().Call(ctx, command.Method, command.Path, self.root, json.RawMessage(command.Body))
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("%s %s: %d", command.Method, command.Path, status)
	}
	return answer, nil
}

// The room's packet filter, which reads back the table it was given: no packet of this world passes a kernel's.
type worldRoomFirewall struct {
	stateLock sync.Mutex
	listing   string
}

func (self *worldRoomFirewall) Apply(ctx context.Context, script string) error {
	// the table follows the lines that make it and drop the one before
	lines := strings.SplitN(script, "\n", 3)
	if len(lines) != 3 {
		return errors.New("a script with no table")
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.listing = lines[2]
	return ctx.Err()
}

func (self *worldRoomFirewall) List(ctx context.Context, family string, table string) (string, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.listing == "" {
		return "", sidecar.ErrEnclaveFirewallAbsent
	}
	return self.listing, ctx.Err()
}

// One room, and the broker's side of its evidence route. The file's header says what is real of it.
type worldIndexerRoom struct {
	team      *WorldTeam
	enclaveId sidecar.Id
	bootstrap []byte
	guest     *sidecar.EnclaveGuest
	// What answers EVIDENCE once the room serves: its own guest, or a test's stand-in.
	quote func(ctx context.Context, nonce []byte) (*protocol.EnclaveEvidenceAnswer, error)
	// Lets the answered key in and seals its bundle. Nil is a room that nobody lets in: it holds its keys and waits.
	admit func(ctx context.Context, answer *protocol.EnclaveEvidenceAnswer) ([]byte, error)

	// the boot's goroutine's alone
	handed bool
	// Closed once a room that nobody lets in has its keys, and once an admitted one serves; its device is set by then.
	ready  chan struct{}
	device *sidecart3.T3Device
	ended  chan error
}

// Our broker as every device of the Team asks it: which seller's computer a room runs on. It sells and starts nothing.
type worldRoomBroker struct {
	view atomic.Pointer[protocol.EnclaveView]
}

// Has the broker name room's computer.
func (self *worldRoomBroker) runs(room *worldIndexerRoom) {
	hash := sidecar.EnclaveBootstrapSha256(room.bootstrap)
	self.view.Store(&protocol.EnclaveView{
		EnclaveId: room.enclaveId.Bytes(), Incarnation: 1, State: protocol.EnclaveState_ENCLAVE_STATE_RUNNING, Provider: sidecar.EnclaveProviderCathedral,
		Label: string(sidecar.ComputeLabelNone), Role: protocol.EnclaveRole_ENCLAVE_ROLE_INDEXER, BootstrapSha256: hash[:],
	})
}

func (self *worldRoomBroker) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Body != nil {
		request.Body.Close()
	}
	status, contentType, body := http.StatusNotFound, "application/json", []byte(`{"code":"not_found"}`)
	view := self.view.Load()
	if view != nil && request.Method == http.MethodGet && request.URL.Path == "/v1/enclaves/"+sidecar.EvsKeyId(sidecar.Id(view.GetEnclaveId())) {
		encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(view)
		if err != nil {
			return nil, err
		}
		status, contentType, body = http.StatusOK, "application/x-protobuf", encoded
	}
	return &http.Response{StatusCode: status, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Header: http.Header{"Content-Type": {contentType}},
		ContentLength: int64(len(body)), Body: io.NopCloser(bytes.NewReader(body)), Request: request}, nil
}

const worldIndexerRoomBroker = "https://compute.rooms.example"

// A room for enclaveId, not booted yet. ownerId is the device that its B names as the one that made it.
func newWorldIndexerRoom(team *WorldTeam, enclaveId sidecar.Id, ownerId sidecar.Id) (*worldIndexerRoom, error) {
	payload := sha256.Sum256([]byte("the room's image"))
	bootstrap, err := sidecar.NewEnclaveBootstrap(&sidecar.EnclaveBootstrapArgs{
		EnclaveId: enclaveId, Incarnation: 1, NetworkId: sidecar.Id(team.NetworkId), Role: protocol.EnclaveRole_ENCLAVE_ROLE_INDEXER,
		ImageVersion: "1.0.0", PayloadRootSha256: payload[:], BrokerUrl: worldIndexerRoomBroker, SidecarId: ownerId,
	}, sidecar.DefaultEnclaveFormatSettings())
	if err != nil {
		return nil, err
	}
	room := &worldIndexerRoom{team: team, enclaveId: enclaveId, bootstrap: bootstrap, ready: make(chan struct{}), ended: make(chan error, 1)}
	room.guest, err = sidecar.NewEnclaveGuest(&sidecar.EnclaveGuestArgs{
		Launch: room, Quoter: sidecar.EnclaveGuestUnattested{},
		Broker: func(target *sidecar.EnclaveGuestBrokerTarget, vmToken []byte) (sidecar.EnclaveGuestBroker, error) {
			return room, nil
		},
		Firewall:     sidecar.NewEnclaveHostFirewall(&sidecar.EnclaveHostFirewallArgs{System: &worldRoomFirewall{}}),
		TunInterface: "ur-room", Enroll: room.enroll, Join: room.join,
	})
	if err != nil {
		return nil, err
	}
	room.quote = room.guest.Evidence
	return room, nil
}

// What a room's environment holds: B comes from the broker.
func (self *worldIndexerRoom) ReadLaunch(ctx context.Context) (*sidecar.EnclaveLaunchInput, error) {
	return &sidecar.EnclaveLaunchInput{VmToken: []byte("the room's token"), EnclaveId: self.enclaveId.Bytes(), BrokerUrl: worldIndexerRoomBroker}, nil
}

// The broker's next to the room: B, then a nonce, then the bundle for the keys it answered with.
func (self *worldIndexerRoom) Exchange(ctx context.Context, post *protocol.EnclaveVmEvidencePost) (*protocol.EnclaveVmEvidencePoll, error) {
	if !self.handed {
		self.handed = true
		return &protocol.EnclaveVmEvidencePoll{Bootstrap: self.bootstrap}, nil
	}
	if len(post.GetAnswer()) == 0 {
		nonce := make([]byte, sidecar.DefaultEnclaveFormatSettings().NonceByteCount)
		if _, err := rand.Read(nonce); err != nil {
			return nil, err
		}
		return &protocol.EnclaveVmEvidencePoll{Nonce: nonce}, nil
	}
	if self.admit == nil {
		close(self.ready)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	answer := &protocol.EnclaveEvidenceAnswer{}
	err := proto.Unmarshal(post.GetAnswer(), answer)
	var sealed []byte
	if err == nil {
		sealed, err = self.admit(ctx, answer)
	}
	if err != nil {
		// for good: the boot ends with it, and posts nothing again
		return nil, fmt.Errorf("%w: %w", sidecar.ErrEnclaveGuestBrokerRefused, err)
	}
	return &protocol.EnclaveVmEvidencePoll{SealedBundle: sealed}, nil
}

// Enrolls the room as a device of the world, with the keys it answered with and its bundle's key and anchor.
func (self *worldIndexerRoom) enroll(ctx context.Context, credential *sidecar.SidecarEnrollCredential) error {
	allTag, ownTag := sidecar.EnclaveTagAtom(), sidecar.EnclaveIdTagAtom(self.enclaveId)
	devices, err := self.team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{
		Root: self.team.Owner.Root, Tags: []string{hex.EncodeToString(allTag.Bytes()), hex.EncodeToString(ownTag.Bytes())},
		Count: 1, Name: "room", Credential: credential,
	})
	if err != nil {
		return err
	}
	self.device = devices[0]
	return nil
}

// Serves as the enclave's daemon does until ctx ends, with an indexer that says its mail and its search are up.
func (self *worldIndexerRoom) join(ctx context.Context, joined *sidecar.EnclaveGuestJoined) error {
	running := self.device.Sidecar()
	daemon, err := sidecar.NewEnclaveDaemon(&sidecar.EnclaveDaemonArgs{
		Joined: joined,
		JoinNetwork: func(ctx context.Context) (netip.Addr, error) {
			// no device of this world has a tun, and nothing here is reached by the address
			return netip.MustParseAddr("100.64.0.9"), self.team.Follow(ctx, []*sidecart3.T3Device{self.device})
		},
		AttachEvidence: func(evidence *sidecar.EnclaveEvidenceServer) (func(), error) {
			return running.AddComponent(evidence)
		},
		Quote: func(ctx context.Context, nonce []byte) (*protocol.EnclaveEvidenceAnswer, error) {
			return self.quote(ctx, nonce)
		},
		AuthorizeEvidence: running.EnclaveEvidencePeer, Logout: running.Logout,
		Lifecycle: func(ctx context.Context) (protocol.EnclaveState, error) {
			return protocol.EnclaveState_ENCLAVE_STATE_RUNNING, nil
		},
		StartIndexer: func(ctx context.Context, address netip.Addr) (*sidecar.EnclaveDaemonIndexer, error) {
			done := make(chan struct{})
			close(self.ready)
			return &sidecar.EnclaveDaemonIndexer{
				Service: &sidecar.EnclaveDaemonService{Done: done, Close: sync.OnceFunc(func() { close(done) })},
				Health: func() sidecar.EnclaveReadiness {
					return sidecar.EnclaveReadiness{MailReceiverUp: true, SearchUp: true, MailReceiving: true}
				},
			}, nil
		},
	})
	if err != nil {
		return err
	}
	return daemon.Run(ctx)
}

// Boots the room and answers once it is ready. stop ends it and waits for its boot.
func (self *worldIndexerRoom) boot(ctx context.Context, t testing.TB) (stop func()) {
	t.Helper()
	bootCtx, cancel := context.WithCancel(ctx)
	go func() {
		self.ended <- self.guest.Boot(bootCtx)
	}()
	select {
	case <-self.ready:
	case err := <-self.ended:
		cancel()
		t.Fatalf("the room's boot: %v", err)
	case <-ctx.Done():
		cancel()
		<-self.ended
		t.Fatalf("the room isn't ready: %v", ctx.Err())
	}
	return func() {
		cancel()
		<-self.ended
	}
}

// What the Owner's device does with the room's answer: it lets the answered key in under the enclave's two tags, as a
// sidecar that it draws, has its key made and seals the bundle to the room.
func (self *worldIndexerRoom) admitBy(world *World, owner *sidecart3.T3Device) error {
	admitter, err := sidecar.NewEnclaveAdmitter(&sidecar.EnclaveAdmitterArgs{
		Sidecar: owner.Sidecar(),
		State: func() (*sidecar.ConfigState, error) {
			return owner.Follower().VerifiedState(), nil
		},
		AdminCommands: &worldOwnerCommands{world: world, root: self.team.Owner.Root},
	})
	if err != nil {
		return err
	}
	self.admit = func(ctx context.Context, answer *protocol.EnclaveEvidenceAnswer) ([]byte, error) {
		sidecarId := sidecar.NewId()
		if _, err := admitter.Admit(ctx, &sidecar.EnclaveAdmitArgs{
			Bootstrap: self.bootstrap, SidecarId: sidecarId, IdentityPublicKey: answer.GetIdentityPublicKey(),
			ProfileExpiresMs: time.Now().Add(30 * 24 * time.Hour).UnixMilli(), Origin: sidecar.SidecarActConfirmed,
		}); err != nil {
			return nil, err
		}
		if err := self.syncTo(ctx, owner); err != nil {
			return nil, err
		}
		authKey, err := admitter.MintAuthKey(ctx, self.bootstrap)
		if err != nil {
			return nil, err
		}
		return admitter.SealBundle(&sidecar.EnclaveSealArgs{
			Bootstrap: self.bootstrap, ProvisioningPublicKey: answer.GetKeys().GetProvisioningPublicKey(), SidecarId: sidecarId, AuthKey: authKey,
		})
	}
	return nil
}

// Every device of the Team at the newest entry that device reads.
func (self *worldIndexerRoom) syncTo(ctx context.Context, device *sidecart3.T3Device) error {
	client := device.Follower().Client()
	if err := client.CatchUp(ctx); err != nil {
		return err
	}
	return self.team.Sync(ctx, client.Pin().GetVersion())
}

// Asks until done says so, for at most a minute: a component attaches, and a head opens, a moment after the call that
// brought it. The last error stands in the failure.
func awaitIndexerNotice(ctx context.Context, t testing.TB, what string, done func(ctx context.Context) (bool, error)) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for {
		ok, err := done(ctx)
		if ok {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%s: %v", what, errors.Join(ctx.Err(), err))
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// An Owner sets the Team's mail up on a rented computer. Cleo, who did nothing, is told at once: who did it, who can read
// the mail there and from when. Cleo's device asks the computer itself. While another computer's keys come back from its
// place it says no, and the notice stays as it was; the one that was let in is said with the time, beside the same warning.
func TestE2eIndexerEnclaveTellsAnotherMember(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		worldSettings := DefaultWorldSettings()
		worldSettings.NetworkCount = 0
		configureComputeLedgerWorld(worldSettings, "")
		broker := &worldRoomBroker{}
		worldSettings.T3.Sidecar.ComputeTransport = func(_ *sidecart3.T3Api) http.RoundTripper { return broker }
		world := NewWorld(t, worldSettings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		settings := DefaultWorldTeamSettings()
		settings.Name = "studio-rented-mail"
		settings.OwnerDeviceCount = 1
		settings.SidecarLimits["config_bases_per_min"] = 6000
		settings.OwnerDeviceSettings = func(_ string, device *sidecar.SidecarSettings) {
			device.Enclave = sidecar.DefaultEnclaveSettings()
			device.Enclave.IndexerMail = true
		}
		// which computer it runs on is our broker's word, so Cleo's device has the broker's address, as every app does
		settings.MemberDeviceSettings = func(_ string, device *sidecar.SidecarSettings) {
			device.Infer.ComputeServiceUrl = world.T3().Api().ServiceOrigin(worldBlockComputeLedger)
		}
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			world.FailProgress(t, "the Team", err, nil)
		}
		owner := team.Owner.Devices()[0]
		ownerId := owner.Sidecar().Identity().SidecarId
		_, cleo := enrollUserTeam4Member(ctx, t, world, team, owner, "cleo", bridge.MemberRole_MEMBER_ROLE_MEMBER)
		// as `ur daemon` and the apps do: the designation's services are sealed to the config repo's key
		defer cleo.Sidecar().InstallConfigKeys(&itBridgeConfigKeys{follower: cleo.Follower()})()

		enclaveId := sidecar.NewEnclaveId()
		room, err := newWorldIndexerRoom(team, enclaveId, ownerId)
		if err != nil {
			t.Fatal(err)
		}
		if err := room.admitBy(world, owner); err != nil {
			t.Fatal(err)
		}
		// another computer that was given the same B and that nobody let in: it has keys of its own
		other, err := newWorldIndexerRoom(team, enclaveId, ownerId)
		if err != nil {
			t.Fatal(err)
		}
		defer other.boot(ctx, t)()
		var inItsPlace atomic.Bool
		inItsPlace.Store(true)
		room.quote = func(ctx context.Context, nonce []byte) (*protocol.EnclaveEvidenceAnswer, error) {
			if inItsPlace.Load() {
				return other.guest.Evidence(ctx, nonce)
			}
			return room.guest.Evidence(ctx, nonce)
		}
		defer room.boot(ctx, t)()
		broker.runs(room)
		roomId := room.device.Sidecar().Identity().SidecarId

		// let in, and not the network's indexer yet: there is nothing to tell and nothing to ask
		if notice, err := cleo.Sidecar().EnclaveIndexerNotice(ctx); err != nil || notice != nil {
			t.Fatalf("before the Owner names it: %+v, %v", notice, err)
		}
		if err := cleo.Sidecar().AskEnclaveIndexer(ctx); err != nil {
			t.Fatalf("nothing to ask: %v", err)
		}
		if err := owner.Sidecar().DesignateIndexerSidecar(ctx, &sidecar.IndexerDesignation{
			Scope: protocol.IndexerScope_INDEXER_SCOPE_NETWORK, EnclaveId: &enclaveId, ConfigKey: owner.Follower().CurrentConfigKey,
			Services: []protocol.IndexerService{protocol.IndexerService_INDEXER_SERVICE_MAIL, protocol.IndexerService_INDEXER_SERVICE_SEARCH},
		}, sidecar.SidecarActConfirmed, nil); err != nil {
			t.Fatalf("the Owner names the enclave: %v", err)
		}
		if err := room.syncTo(ctx, owner); err != nil {
			t.Fatal(err)
		}

		// what Cleo is told, whatever the computer answered
		var notice *sidecar.EnclaveIndexerNotice
		told := func(when string) {
			t.Helper()
			awaitIndexerNotice(ctx, t, when, func(ctx context.Context) (ok bool, err error) {
				notice, err = cleo.Sidecar().EnclaveIndexerNotice(ctx)
				return err == nil && notice != nil, err
			})
			if notice.EnclaveId != enclaveId || notice.Key() != enclaveId.String() || notice.SidecarId != roomId ||
				notice.SignerId != ownerId || notice.SignerMemberId != team.Owner.MemberId || notice.StarterId != ownerId ||
				notice.Mine || notice.Administrator || notice.Restarted {
				t.Fatalf("%s, who set it up: %+v", when, notice)
			}
			if notice.ReadAt.Sub(notice.Designated) != 24*time.Hour || notice.Receiving {
				t.Fatalf("%s, from when it receives: %+v", when, notice)
			}
			if notice.Provider != sidecar.EnclaveProviderCathedral || notice.Disclosure == "" ||
				!strings.Contains(notice.MailAccess, "can read this mail, including password reset messages") {
				t.Fatalf("%s, who can read the mail there: %+v", when, notice)
			}
			for _, word := range []string{"genuine", "verified", "checked", "secure"} {
				if strings.Contains(strings.ToLower(notice.MailAccess+notice.Disclosure), word) {
					t.Errorf("%s, the notice says %q of a computer that gives no evidence", when, word)
				}
			}
		}
		told("at once")
		if !notice.Answered.IsZero() {
			t.Fatalf("it answered before Cleo's device asked: %+v", notice)
		}

		awaitIndexerNotice(ctx, t, "another computer's keys in its place", func(ctx context.Context) (bool, error) {
			err := cleo.Sidecar().AskEnclaveIndexer(ctx)
			if err == nil {
				t.Fatal("Cleo's device took another computer for the one that was let in")
			}
			return errors.Is(err, sidecar.ErrEnclaveIndexerGrant), err
		})
		told("with another computer in its place")
		if !notice.Answered.IsZero() {
			t.Fatalf("another computer's answer counted as its own: %+v", notice)
		}

		inItsPlace.Store(false)
		asked := time.Now()
		if err := cleo.Sidecar().AskEnclaveIndexer(ctx); err != nil {
			t.Fatalf("the computer that was let in: %v", err)
		}
		told("once it answered")
		if notice.Answered.Before(asked) {
			t.Fatalf("its answer isn't said with its time: %+v", notice)
		}
	})
}
