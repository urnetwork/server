//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// What TestE2eIndexerEnclaveReceivesAColleaguesFirstMail runs on (indexer_enclave_whole_test.go): a Team, our broker, the
// seller of computers and the computers that it starts.
//
//	the seller     aloneComputers, asked over the broker's own client. A computer that it makes starts at once, from the
//	               environment that it was given and from nothing else
//	the computer   the core's guest (EnclaveGuest) against our broker's routes, its daemon (EnclaveDaemon) and its indexer
//	               (Sidecar.StartEnclaveIndexer) on a device of the world, as `ur enclave boot` composes them. It gives no
//	               evidence of what runs in it, and no text calls it genuine, checked, verified or secure
//	the broker     computehost's, over the world's stores, with a policy of the test's keys
//	the people     the Owner on a laptop, who starts it, and on a phone, which says yes; Cleo, a member. The phone uses no
//	               compute of its own, so it holds no policy until it is asked, and then fetches it by itself

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server/computehost"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/sidecarhost"
	"github.com/urnetwork/server/sidecart3"
)

// One computer that the seller started.
type indexerWholeRoom struct {
	// from 1, in the order the seller made them
	number int
	// the seller's own name of it
	sellerId string
	// Closed once it ended; err is set by then.
	done chan struct{}
	err  error

	stateLock sync.Mutex
	// set once it enrolled, with the key that it enrolled by
	device *sidecart3.T3Device
	key    string
}

func (self *indexerWholeRoom) enrolled() (*sidecart3.T3Device, string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.device, self.key
}

type indexerWhole struct {
	t            testing.TB
	world        *World
	mailSettings *WorldMailSettings

	alone     *aloneCompute
	computers *aloneComputers
	signer    *computetest.FakeComputePolicy
	signed    *computetest.FakeSignedPolicy
	policy    *sidecar.ComputePolicy

	team   *WorldTeam
	laptop *sidecart3.T3Device
	phone  *sidecart3.T3Device
	gate   *sidecar.ApprovalGate
	// how many requests the phone said yes to
	answered atomic.Int64
	// whether the phone was asked anything yet
	phoneAsked atomic.Bool
	// a computer that was let in and named for nothing, once there is one
	unnamedId sidecar.Id

	roomsCtx    context.Context
	roomsCancel context.CancelFunc

	stateLock sync.Mutex
	rooms     []*indexerWholeRoom
	// how often the seller was asked for a computer
	asked int
	// runs before our broker is asked for a computer, nil for nothing
	beforeCreate func()
}

// A computer starts from the environment that the seller was given.
var indexerWholeVariables = []string{sidecar.EnclaveLaunchVmTokenVariable, sidecar.EnclaveLaunchEnclaveIdVariable, sidecar.EnclaveLaunchBrokerUrlVariable}

// The world of the test, without a network yet.
func newIndexerWhole(t testing.TB) *indexerWhole {
	t.Helper()
	self := &indexerWhole{t: t, mailSettings: DefaultWorldMailSettings()}
	settings := DefaultWorldSettings()
	settings.NetworkCount = 0
	settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockMxedge, WorldBlockDns, WorldBlockDnsedge}
	configureComputeLedgerWorld(settings, "")
	settings.T3.Sidecar.ComputeTransport = func(api *sidecart3.T3Api) http.RoundTripper {
		return aloneRoundTrip(func(request *http.Request) (*http.Response, error) {
			if request.Method == http.MethodPost && request.URL.Path == "/v1/enclaves" {
				self.stateLock.Lock()
				before := self.beforeCreate
				self.stateLock.Unlock()
				if before != nil {
					before()
				}
			}
			return api.Transport().RoundTrip(request)
		})
	}
	self.world = NewWorld(t, settings)
	self.roomsCtx, self.roomsCancel = context.WithCancel(self.world.T3().Context())
	return self
}

// Ends every computer and waits for it.
func (self *indexerWhole) close() {
	self.roomsCancel()
	for _, room := range self.started() {
		<-room.done
	}
}

func (self *indexerWhole) started() []*indexerWholeRoom {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.rooms)
}

func (self *indexerWhole) sellerAsked() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.asked
}

func (self *indexerWhole) setBeforeCreate(before func()) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.beforeCreate = before
}

// What every device of the Team and every computer that receives its mail runs with. A Team's mail begins to come in a day
// after the designation, here a second.
func (self *indexerWhole) configure(_ string, device *sidecar.SidecarSettings) {
	device.Infer.ComputeServiceUrl = self.world.T3().Api().ServiceOrigin(worldBlockComputeLedger)
	device.Attest.FetchBaseUrls = nil
	device.Enclave = sidecar.DefaultEnclaveSettings()
	// as ur daemon and the apps install it: without it a device makes rooms with no provider
	device.Enclave.Client.Provision = sidecar.EnclaveBrokerProvision
	device.Enclave.IndexerMail = true
	device.Enclave.ReadinessPollInterval = time.Second
	device.Enclave.IndexerTeamReceptionDelay = time.Second
}

// The policy, our broker, and the seller behind it.
func (self *indexerWhole) startBroker(ctx context.Context) {
	t := self.t
	t.Helper()
	self.computers = newAloneComputers(&aloneServices{services: map[string]http.Handler{}})
	var err error
	if self.signer, err = computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Seed: alonePolicySeed, Clock: sidecar.RealClock{}}); err != nil {
		t.Fatal(err)
	}
	document := self.signer.NewPolicy(1)
	document.Direct.Providers = []*sidecar.ComputePolicyDirect{}
	document.Support = aloneSupportPolicy()
	self.computers.policy(t, document, self.signer.Disclosure("enclave:"+sidecar.EnclaveProviderCathedral, 2, time.UnixMilli(document.Disclosures[0].SinceMs)))
	alonePolicyRelease(t, document)
	if self.signed, err = self.signer.Sign(document, computetest.FakePolicySignerBuilder); err != nil {
		t.Fatal(err)
	}
	verifier, err := self.signer.Verifier(false)
	if err != nil {
		t.Fatal(err)
	}
	if self.policy, err = verifier.Verify(self.signed.Document, self.signed.Signature, time.Now()); err != nil {
		t.Fatal(err)
	}

	self.alone = &aloneCompute{world: self.world, computers: self.computers, ledger: computemodel.DefaultComputeLedgerSettings()}
	self.alone.attach(t)
	self.world.blocks[len(self.world.blocks)-1].run = self.runBroker
	db, now := self.alone.db(t), time.Now().UTC().Truncate(time.Millisecond)
	self.computers.publish(t, ctx, db, now)
	if err := computeservice.NewComputeCatalogStore(db, nil).Publish(ctx, &computeservice.ComputeCatalogVersion{Version: 1, PublishedTime: now, ExposureTime: now,
		Answer: &protocol.InferCatalogAnswer{Version: 1, PublishedMs: now.UnixMilli()}}); err != nil {
		t.Fatal(err)
	}
	if err := self.world.Start(worldBlockComputeLedger); err != nil {
		t.Fatalf("start our broker: %v", err)
	}
}

func (self *indexerWhole) runBroker(ctx context.Context, listeners *worldBlockListeners) error {
	defer listeners.close()
	settings := computehost.DefaultHostSettings()
	settings.Compute.Providers.Environment = "local"
	settings.Compute.Providers.ProviderEnvironments[computeservice.ComputeProviderIdCathedral] = []string{"local"}
	return computehost.RunHost(ctx, settings, &computehost.HostDeps{
		Clusters:           self.world.clusters(),
		Env:                self.alone.env,
		Policy:             func() *sidecar.ComputePolicy { return self.policy },
		RegionLookup:       aloneRegion{},
		ProviderHttpClient: &http.Client{Transport: self},
		SecretFile: func(name string) ([]byte, error) {
			if name == computeservice.ComputeProvidersSecretFileName {
				return []byte(self.computers.credentials()), nil
			}
			return nil, fmt.Errorf("this broker has no %s", name)
		},
		// the second Redis is the test stack's one, which keeps nothing
		AdmissionsRedis: sidecarhost.NewRedis(nil),
		AdmissionsPersistence: func(context.Context) (*computeservice.ComputeRedisPersistence, error) {
			return &computeservice.ComputeRedisPersistence{}, nil
		},
		ServiceTokens:  self.world.T3().ServiceTokens(),
		StatusListener: listeners.status,
		WarpStatus:     &router.WarpStatusState{},
	}, 0)
}

// The seller, as our broker's client reaches it. A computer that it makes starts at once.
func (self *indexerWhole) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Host != aloneComputersHost {
		return nil, fmt.Errorf("our broker asked %s for a computer", request.URL.Host)
	}
	served := request.Clone(request.Context())
	served.Body = http.NoBody
	given := &struct {
		EnvVars map[string]string `json:"env_vars"`
	}{}
	create := request.Method == http.MethodPost && request.URL.Path == "/v1/sandboxes"
	if request.Body != nil {
		body, err := io.ReadAll(io.LimitReader(request.Body, 1<<20))
		request.Body.Close()
		if err != nil {
			return nil, err
		}
		served.Body = io.NopCloser(bytes.NewReader(body))
		if create {
			if err := json.Unmarshal(body, given); err != nil {
				return nil, err
			}
		}
	}
	if create {
		self.stateLock.Lock()
		self.asked++
		self.stateLock.Unlock()
	}
	recorder := httptest.NewRecorder()
	self.computers.ServeHTTP(recorder, served)
	if create && recorder.Code == http.StatusCreated {
		made := &struct {
			Id string `json:"id"`
		}{}
		if err := json.Unmarshal(recorder.Body.Bytes(), made); err != nil {
			return nil, err
		}
		self.startRoom(made.Id, given.EnvVars)
	}
	response := recorder.Result()
	response.Request = request
	return response, nil
}

// Starts the seller's computer once. It ends when the seller is told to take it away, and at the test's end.
func (self *indexerWhole) startRoom(id string, given map[string]string) {
	self.computers.stateLock.Lock()
	defer self.computers.stateLock.Unlock()
	at := slices.IndexFunc(self.computers.computers, func(each *aloneComputer) bool { return each.Id == id })
	if at < 0 || self.computers.computers[at].State == "running" {
		return
	}
	made := self.computers.computers[at]
	ctx, cancel := context.WithCancel(self.roomsCtx)
	stop := made.stop
	made.State, made.stop = "running", func() {
		cancel()
		stop()
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	room := &indexerWholeRoom{number: len(self.rooms) + 1, sellerId: id, done: make(chan struct{})}
	self.rooms = append(self.rooms, room)
	go func() {
		defer close(room.done)
		room.err = self.runRoom(ctx, room, given)
	}()
}

// One computer's life. The broker may refuse it before it kept what the seller answered, so until the computer has its
// bundle it starts anew, with new keys.
func (self *indexerWhole) runRoom(ctx context.Context, room *indexerWholeRoom, given map[string]string) error {
	environ := []string{}
	for _, name := range indexerWholeVariables {
		environ = append(environ, name+"="+given[name])
	}
	enclaveId, err := hex.DecodeString(given[sidecar.EnclaveLaunchEnclaveIdVariable])
	if err != nil {
		return err
	}
	id, err := sidecar.IdFromBytes(enclaveId)
	if err != nil {
		return err
	}
	for {
		guest, err := self.newGuest(room, id, environ)
		if err != nil {
			return err
		}
		err = guest.Boot(ctx)
		if device, _ := room.enrolled(); device != nil || ctx.Err() != nil || !errors.Is(err, sidecar.ErrEnclaveGuestBrokerRefused) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func (self *indexerWhole) newGuest(room *indexerWholeRoom, enclaveId sidecar.Id, environ []string) (*sidecar.EnclaveGuest, error) {
	settings := sidecar.DefaultEnclaveGuestSettings()
	settings.PollRetryInterval = 500 * time.Millisecond
	client := &http.Client{Transport: self.world.T3().Api().Transport()}
	var guest *sidecar.EnclaveGuest
	guest, err := sidecar.NewEnclaveGuest(&sidecar.EnclaveGuestArgs{
		Settings: settings,
		Launch:   &sidecar.EnclaveLaunchEnvironment{Environ: environ, Settings: settings},
		Quoter:   sidecar.EnclaveGuestUnattested{},
		Broker: func(target *sidecar.EnclaveGuestBrokerTarget, vmToken []byte) (sidecar.EnclaveGuestBroker, error) {
			return sidecar.NewEnclaveGuestBrokerHttp(target, vmToken, client, settings)
		},
		Firewall:     sidecar.NewEnclaveHostFirewall(&sidecar.EnclaveHostFirewallArgs{System: &worldRoomFirewall{}}),
		TunInterface: "ur-room",
		Enroll: func(ctx context.Context, credential *sidecar.SidecarEnrollCredential) error {
			return self.enroll(ctx, room, enclaveId, credential)
		},
		Join: func(ctx context.Context, joined *sidecar.EnclaveGuestJoined) error {
			return self.join(ctx, room, guest, joined, client)
		},
	})
	return guest, err
}

// The computer as a device of the world, with the keys that it answered with and the key of its bundle.
func (self *indexerWhole) enroll(ctx context.Context, room *indexerWholeRoom, enclaveId sidecar.Id, credential *sidecar.SidecarEnrollCredential) error {
	allTag, ownTag := sidecar.EnclaveTagAtom(), sidecar.EnclaveIdTagAtom(enclaveId)
	key := credential.AuthKey
	devices, err := self.team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{
		Root: self.team.Owner.Root, Tags: []string{hex.EncodeToString(allTag.Bytes()), hex.EncodeToString(ownTag.Bytes())},
		Count: 1, Name: fmt.Sprintf("receiver-%d", room.number), Credential: credential, Settings: self.configure,
	})
	if err != nil {
		return err
	}
	room.stateLock.Lock()
	defer room.stateLock.Unlock()
	room.device, room.key = devices[0], key
	return nil
}

// Serves as `ur enclave boot` does: its evs client, its mail and its search on the world's settings, and then the indexer,
// which brings its own sockets and its own gate.
func (self *indexerWhole) join(ctx context.Context, room *indexerWholeRoom, guest *sidecar.EnclaveGuest, joined *sidecar.EnclaveGuestJoined, client *http.Client) error {
	device, _ := room.enrolled()
	running := device.Sidecar()
	lifecycle, err := running.EnclaveIncarnationLifecycle(joined.Bootstrap, client)
	if err != nil {
		return err
	}
	settings := sidecar.DefaultEnclaveDaemonSettings()
	settings.ReadinessPollInterval, settings.LivenessInterval = time.Second, 2*time.Second
	daemon, err := sidecar.NewEnclaveDaemon(&sidecar.EnclaveDaemonArgs{
		Joined: joined, Settings: settings,
		JoinNetwork: func(ctx context.Context) (netip.Addr, error) {
			// no device of this world has a tun, and nothing here is reached by the address
			address := netip.MustParseAddr("100.64.0.9")
			if err := self.team.Follow(ctx, []*sidecart3.T3Device{device}); err != nil {
				return address, err
			}
			// as a follower of the released program does
			running.InstallConfigKeys(&itBridgeConfigKeys{follower: device.Follower()})
			return address, nil
		},
		AttachEvidence: func(evidence *sidecar.EnclaveEvidenceServer) (func(), error) {
			return running.AddComponent(evidence)
		},
		Quote: guest.Evidence, AuthorizeEvidence: running.EnclaveEvidencePeer, Logout: running.Logout, Lifecycle: lifecycle,
		StartIndexer: func(ctx context.Context, address netip.Addr) (*sidecar.EnclaveDaemonIndexer, error) {
			// a device of this world lists its evs client's component where it builds the client
			if _, err := device.EvsClient(); err != nil {
				return nil, err
			}
			running.BindMemberSearch(ctx, device.EvsClient)
			mailSettings, err := self.world.deviceMailSettings(device.Name, true, self.mailSettings)
			if err != nil {
				return nil, err
			}
			if _, err := running.MailWith(mailSettings); err != nil {
				return nil, err
			}
			return running.StartEnclaveIndexer(ctx, joined, address)
		},
	})
	if err != nil {
		return err
	}
	return daemon.Run(ctx)
}

// The Team with the Owner's laptop and phone. Both hold the policy, the Team's mail is on, and a request that it
// files reaches the phone.
func (self *indexerWhole) addTeam(ctx context.Context) {
	t, world := self.t, self.world
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name = "studio-first-mail"
	settings.OwnerDeviceCount = 2
	settings.SidecarLimits["config_bases_per_min"] = 6000
	// nobody may listen for mail by the document: what the computer gets it gets by the designation
	settings.Grants = []string{
		`{"src": ["autogroup:member"], "dst": ["compute:enclave"], "allow": ["create"]}`,
		`{"src": ["autogroup:member"], "dst": ["mail:autogroup:self"], "allow": ["send", "listen"]}`,
	}
	settings.OwnerDeviceSettings, settings.MemberDeviceSettings = self.configure, self.configure
	team, err := world.AddTeamNetwork(ctx, settings)
	if err != nil {
		world.FailProgress(t, "the Team", err, nil)
	}
	self.team, self.laptop, self.phone = team, team.Owner.Devices()[0], team.Owner.Devices()[1]
	if err := worldAgeNetwork(ctx, team.NetworkId, defaultWorldSmokeMailSettings().SenderNetworkAge); err != nil {
		t.Fatal(err)
	}
	if err := self.alone.credit(ctx, sidecar.Id(team.NetworkId), 100_000_000_000); err != nil {
		t.Fatal(err)
	}

	batch, err := self.signer.NewBatch(&computetest.FakeTicketBatchArgs{PolicyVersion: self.signed.Version, Revocation: true, Signer: computetest.FakePolicySignerBuilder,
		Expires: time.Now().Add(sidecar.DefaultAttestSettings().BuilderTicketBatchMaxLifetime)})
	if err != nil {
		t.Fatal(err)
	}
	tickets := self.signer.NewTicketHost()
	tickets.Publish(self.signed)
	tickets.Sit(batch)
	// the laptop's to plan and launch with
	device, err := self.signer.NewDevice(&computetest.FakePolicyDeviceArgs{Release: self.signed, Clock: sidecar.RealClock{}, Sources: []sidecar.ComputePolicySource{tickets}})
	if err != nil {
		t.Fatal(err)
	}
	if err := device.Fetcher.Fetch(ctx); err != nil {
		t.Fatal(err)
	}
	if err := sidecar.InstallComputePolicyForTest(self.laptop.Sidecar(), device.Store, device.Gate); err != nil {
		t.Fatal(err)
	}
	// the phone gets no policy, only the place to fetch it from: it lacks the provider's line that opens the request's
	// card until it is asked (yes)
	verifier, err := self.signer.Verifier(false)
	if err != nil {
		t.Fatal(err)
	}
	if err := sidecar.InstallComputePolicySourcesForTest(self.phone.Sidecar(), verifier, nil, nil, tickets); err != nil {
		t.Fatal(err)
	}

	if self.gate, err = world.InstallApprovalGate(ctx, self.laptop); err != nil {
		t.Fatal(err)
	}
	client, err := world.StartMail(ctx, self.laptop, false, self.mailSettings)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := world.EnableMail(ctx, self.laptop, client, self.mailSettings); err != nil {
		t.Fatal(err)
	}
	vaultId, err := createWorldMemberVault(ctx, team.WorldNetwork)
	if err != nil {
		t.Fatal(err)
	}
	for _, device := range team.Owner.Devices() {
		evs, err := device.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := worldKeysAwaitGeneration(ctx, device, vaultId, 1, defaultWorldKeysSettings()); err != nil {
			world.FailProgress(t, "the vault's key on "+device.Name, err, nil)
		}
		record, err := device.Sidecar().Record()
		if err != nil {
			t.Fatal(err)
		}
		if err := record.BindMemberReplica(device.Follower().Client(), evs); err != nil {
			t.Fatal(err)
		}
	}
	world.T3().OnClose(self.laptop.Sidecar().InstallConfigKeys(&itBridgeConfigKeys{follower: self.laptop.Follower()}))
}

// What the Owner reads and accepts on the laptop before the first computer.
func (self *indexerWhole) acknowledge(ctx context.Context) {
	t := self.t
	t.Helper()
	acks, err := self.laptop.Sidecar().ComputeDisclosureAcks()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{sidecar.ComputeDisclosureIdModelTiers, "enclave:" + sidecar.EnclaveProviderCathedral} {
		text := self.policy.Disclosure(id)
		if text == nil {
			t.Fatalf("the policy has no text for %s", id)
		}
		awaitIndexerNotice(ctx, t, "the Owner accepts "+id, func(ctx context.Context) (bool, error) {
			err := acks.Ack(ctx, &sidecar.ComputeDisclosureAckArgs{Id: id, Version: text.Version, Origin: sidecar.SidecarActConfirmed})
			return err == nil, err
		})
	}
}

// The phone's yes to what the laptop asks for, as the laptop's screen waits for it (sidecar.EnclaveAsk). The first request
// finds a phone with no policy: its card takes a no alone, the phone fetches the policy for it, and only the event that says
// so has the card read again, which then takes a yes.
func (self *indexerWhole) yes(ctx context.Context, approvalId sidecar.Id, requestSha256 string) error {
	flush := func(device *sidecart3.T3Device) error {
		record, err := device.Sidecar().Record()
		if err != nil {
			return err
		}
		return flushCaseRecord(ctx, record)
	}
	if err := flush(self.laptop); err != nil {
		return fmt.Errorf("the laptop's request: %w", err)
	}
	approver, err := self.phone.Sidecar().ApprovalApprover()
	if err != nil {
		return err
	}
	policies, err := self.phone.Sidecar().ComputePolicyStore()
	if err != nil {
		return err
	}
	first := !self.phoneAsked.Swap(true)
	if first && policies.Newest() != nil {
		return errors.New("the phone held a policy before anything asked for it")
	}
	fetched := make(chan struct{}, 1)
	defer self.phone.Sidecar().AddEventCallback(func(event sidecar.SidecarEvent) {
		if event.Kind == sidecar.SidecarEventComputePolicyChanged {
			select {
			case fetched <- struct{}{}:
			default:
			}
		}
	})()
	undisclosed := false
	for {
		items, err := approver.Pending(ctx)
		at := -1
		if err == nil {
			at = slices.IndexFunc(items, func(item *sidecar.SidecarRequestItem) bool {
				return item.ApprovalId == approvalId && item.RequestSha256 == requestSha256
			})
		}
		if 0 <= at && slices.Contains(items[at].Decisions, sidecar.SidecarDecisionApprove) {
			if first && !undisclosed {
				return errors.New("a phone with no policy offered a yes to a card without its provider's line")
			}
			break
		}
		look := time.After(200 * time.Millisecond)
		if first && 0 <= at && items[at].Render != nil && items[at].Render.Compute != nil {
			undisclosed = undisclosed || slices.ContainsFunc(items[at].Render.Compute.Withheld, func(note *sidecar.ApprovalNote) bool {
				return note.Id == sidecar.ApprovalNoteDisclosureMissing
			})
			if items[at].Render.AwaitsDisclosure() {
				// nothing else keeps the yes away, so the event has to come
				look = nil
			}
		}
		select {
		case <-ctx.Done():
			// the laptop's act ends at the same deadline and need not say this
			shown := ""
			for _, item := range items {
				if item.ApprovalId == approvalId && item.Render != nil && item.Render.Compute != nil {
					shown = fmt.Sprintf("it offers %v", item.Decisions)
					for _, note := range item.Render.Compute.Withheld {
						shown += ", withheld " + note.Id
					}
				}
			}
			self.t.Logf("the phone could not say yes: %d requests, %s, it holds a policy: %t, %v", len(items), shown, policies.Newest() != nil, err)
			if undisclosed {
				return fmt.Errorf("the phone's own fetch of the policy that opens the request: %w", errors.Join(ctx.Err(), err))
			}
			return fmt.Errorf("the request doesn't reach the phone: %w", errors.Join(ctx.Err(), err))
		case <-fetched:
		case <-look:
		}
	}
	if err := approver.Decide(ctx, approvalId, &sidecar.SidecarRequestDecision{Decision: sidecar.SidecarDecisionApprove, RequestSha256: requestSha256},
		sidecar.SidecarActConfirmed, nil); err != nil {
		return fmt.Errorf("the phone's yes: %w", err)
	}
	if err := flush(self.phone); err != nil {
		return fmt.Errorf("the phone's yes: %w", err)
	}
	self.answered.Add(1)
	return self.gate.Inbox().Poll(ctx)
}

// Every device of the Team and every gate at the newest entry that the laptop reads.
func (self *indexerWhole) sync(ctx context.Context) {
	self.t.Helper()
	client := self.laptop.Follower().Client()
	err := client.CatchUp(ctx)
	if err == nil {
		err = self.team.Sync(ctx, client.Pin().GetVersion())
	}
	if err != nil {
		self.world.FailProgress(self.t, "the Team at the newest entry", err, nil)
	}
}

// Launches what the Owner reviewed, and answers with the computer that runs then: the newest one, enrolled.
func (self *indexerWhole) launch(ctx context.Context, launcher *sidecar.EnclaveLauncher, spec sidecar.EnclaveLaunchSpec, review *sidecar.EnclaveLaunchReview) *indexerWholeRoom {
	t := self.t
	t.Helper()
	yeses := self.answered.Load()
	if err := launcher.Launch(sidecar.WithEnclaveAsk(ctx, self.yes), spec, *review, sidecar.SidecarActConfirmed); err != nil {
		for _, room := range self.started() {
			select {
			case <-room.done:
				t.Logf("computer %d ended: %v", room.number, room.err)
			default:
				device, _ := room.enrolled()
				t.Logf("computer %d runs, enrolled %t", room.number, device != nil)
			}
		}
		t.Fatalf("the launch: %v", err)
	}
	if self.answered.Load() == yeses {
		t.Fatal("a computer runs that nobody said yes to on the phone")
	}
	rooms := self.started()
	if len(rooms) == 0 {
		t.Fatal("the launch is through and the seller made no computer")
	}
	room := rooms[len(rooms)-1]
	if device, _ := room.enrolled(); device == nil {
		t.Fatalf("computer %d runs and never enrolled", room.number)
	}
	self.sync(ctx)
	return room
}

// Waits for a computer that was stopped or removed: until our broker told the seller to take it back, since the Team pays for
// it that long, whatever the computer itself does, and until it ended. Takes its device out of the Team's syncs.
func (self *indexerWhole) awaitEnd(ctx context.Context, room *indexerWholeRoom) {
	self.t.Helper()
	device, _ := room.enrolled()
	self.team.Retire(device)
	select {
	case <-room.done:
	case <-ctx.Done():
		self.t.Fatalf("computer %d goes on: %v", room.number, ctx.Err())
	}
	awaitIndexerNotice(ctx, self.t, fmt.Sprintf("the seller takes computer %d back", room.number), func(ctx context.Context) (bool, error) {
		held := self.sellerHolds()
		return len(held) == 0, fmt.Errorf("the seller still runs %v, and computer %d is %s", held, room.number, room.sellerId)
	})
}

// The computers that the seller made and that nobody told it to take back.
func (self *indexerWhole) sellerHolds() []string {
	self.computers.stateLock.Lock()
	defer self.computers.stateLock.Unlock()
	held := []string{}
	for _, each := range self.computers.computers {
		if !each.Deleted {
			held = append(held, each.Id)
		}
	}
	return held
}

// The network's own mail settings, each member's mailbox and vault, as the laptop's verified log has them.
type indexerWholeRepos struct {
	config    sidecar.Id
	mailcfg   sidecar.Id
	mailboxes []sidecar.Id
	vaults    []sidecar.Id
}

func (self *indexerWhole) repos() *indexerWholeRepos {
	t := self.t
	t.Helper()
	state := self.laptop.Follower().VerifiedState()
	configId, err := sidecar.IdFromBytes(state.Genesis().GetConfigRepoId())
	if err != nil {
		t.Fatal(err)
	}
	acl, err := state.Acl()
	if err != nil {
		t.Fatal(err)
	}
	found := &indexerWholeRepos{config: configId}
	for _, repoId := range acl.RepoIds() {
		switch acl.Repo(repoId).GetKind() {
		case protocol.RepoKind_REPO_KIND_MAILCFG:
			found.mailcfg = repoId
		case protocol.RepoKind_REPO_KIND_MAILBOX:
			found.mailboxes = append(found.mailboxes, repoId)
		case protocol.RepoKind_REPO_KIND_VAULT:
			found.vaults = append(found.vaults, repoId)
		}
	}
	if found.mailcfg == (sidecar.Id{}) || len(found.mailboxes) < 2 || len(found.vaults) == 0 {
		t.Fatalf("the Team's mail settings, two mailboxes and a vault: %+v", found)
	}
	return found
}

// What a computer is to the Team.
type indexerWholeStanding int

const (
	// It was let in, and stopped or taken away since.
	indexerWholeEnded indexerWholeStanding = iota
	// It was let in, and nobody named it.
	indexerWholeUnnamed
	// It is the one that receives the Team's mail.
	indexerWholeNamed
)

// Whether repoId is the Owner's own: the Owner's laptop let both computers in.
func (self *indexerWhole) sponsorOwns(acl *sidecar.AclState, repoId sidecar.Id) bool {
	return bytes.Equal(acl.Repo(repoId).GetOwnerMemberId(), self.team.Owner.MemberId.Bytes())
}

// What the Team's log gives the computer, exactly, in every repo of the network. The named one may listen for the network's
// mail, reads its mail settings and deposits into each mailbox and vault; elsewhere it holds what the unnamed one holds. The
// unnamed one holds what every device holds that was let in, and administers nothing: of the mailboxes and vaults it
// deposits into those of the member who let it in alone, as each tagged computer of that member does (DESIGN 8.6), and
// reads none. One that ended holds nothing.
func (self *indexerWhole) checkLog(what string, sidecarId sidecar.Id, standing indexerWholeStanding) {
	t := self.t
	t.Helper()
	acl, err := self.laptop.Follower().VerifiedState().Acl()
	if err != nil {
		t.Fatal(err)
	}
	subject, unnamed, now := sidecar.AclSidecarSubject(sidecarId), sidecar.AclSidecarSubject(self.unnamedId), time.Now()
	if standing != indexerWholeEnded && self.unnamedId == (sidecar.Id{}) {
		t.Fatal("no unnamed computer stands beside it yet")
	}
	named := standing == indexerWholeNamed
	if listens := acl.MayListen(subject, sidecar.AclSocketName{PublicName: "smtp/25/mx"}, now).Allowed; listens != named {
		t.Fatalf("%s may listen for the network's mail: %t", what, listens)
	}
	for _, repoId := range acl.RepoIds() {
		repo := acl.Repo(repoId)
		for _, audience := range []sidecar.AclTokenAudience{sidecar.AclTokenAudienceEvs, sidecar.AclTokenAudienceGkm} {
			rights := acl.EvsAccess(subject, repoId, audience, now).Rights
			want := sidecar.AclEvsRights(0)
			switch kind := repo.GetKind(); {
			case standing == indexerWholeEnded:
			case kind == protocol.RepoKind_REPO_KIND_MAILCFG:
				if named {
					want = sidecar.AclEvsRead
				}
			case kind == protocol.RepoKind_REPO_KIND_MAILBOX, kind == protocol.RepoKind_REPO_KIND_VAULT:
				if named || self.sponsorOwns(acl, repoId) {
					want = sidecar.AclEvsDeposit
				}
			case kind == protocol.RepoKind_REPO_KIND_CONFIG:
				want = sidecar.AclEvsRead
			case kind == protocol.RepoKind_REPO_KIND_DIRECTORY, kind == protocol.RepoKind_REPO_KIND_LISTENERS,
				kind == protocol.RepoKind_REPO_KIND_TEAM_RECORD, sidecar.AclRepoIsTeamInbox(repo):
				// open to every device that was let in, each kind by its own rule: the named one has no more of it
				want = acl.EvsAccess(unnamed, repoId, audience, now).Rights
				if want.Has(sidecar.AclEvsAdmin) {
					t.Fatalf("a computer that nobody named administers a repo of %s", kind)
				}
			}
			if rights != want {
				t.Fatalf("%s in a repo of %s at audience %v: rights %b, not %b", what, repo.GetKind(), audience, rights, want)
			}
		}
	}
}

// The same as the server's own exchange answers the device, which asks for the config repo of its own network beside them,
// so that an answer without the others is still an answer. It writes and administers nothing of the Team's.
func (self *indexerWhole) checkExchange(ctx context.Context, what string, device *sidecart3.T3Device, ownConfigId sidecar.Id, named bool) {
	t := self.t
	t.Helper()
	repos := self.repos()
	want := map[string]bool{}
	for _, repoId := range slices.Concat([]sidecar.Id{repos.config, repos.mailcfg}, repos.mailboxes, repos.vaults) {
		for _, role := range []string{"r", "rw", "admin", "deposit"} {
			want[controlPlaneRepoScope(repoId, role)] = false
		}
	}
	want[controlPlaneRepoScope(repos.mailcfg, "r")] = named
	for _, repoId := range slices.Concat(repos.mailboxes, repos.vaults) {
		want[controlPlaneRepoScope(repoId, "deposit")] = named
	}
	if device.Sidecar().Identity().SidecarId == self.unnamedId {
		acl, err := self.laptop.Follower().VerifiedState().Acl()
		if err != nil {
			t.Fatal(err)
		}
		for _, repoId := range slices.Concat(repos.mailboxes, repos.vaults) {
			want[controlPlaneRepoScope(repoId, "deposit")] = self.sponsorOwns(acl, repoId)
		}
	}
	want[controlPlaneRepoScope(ownConfigId, "r")] = true
	asked := []string{}
	for scope := range want {
		asked = append(asked, scope)
	}
	slices.Sort(asked)
	granted, err := controlPlaneGrantedScopes(ctx, self.world, device, WorldBlockEvs, asked)
	if err != nil {
		t.Fatalf("%s's scopes: %v", what, err)
	}
	for _, scope := range asked {
		if granted[scope] != want[scope] {
			t.Fatalf("%s: the server granted %s: %t", what, scope, granted[scope])
		}
	}
	for scope := range granted {
		if !want[scope] {
			t.Fatalf("%s: the server granted %s, which nobody asked for", what, scope)
		}
	}
}

// A request to api by the device's own identity, with its proof, and the answer's status.
func (self *indexerWhole) post(ctx context.Context, device *sidecart3.T3Device, path string, body any) (int, error) {
	encoded, err := json.Marshal(body)
	if err != nil {
		return 0, err
	}
	target := self.world.apiOrigin() + path
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(encoded))
	if err != nil {
		return 0, err
	}
	token := self.world.T3().Api().ClientToken(device.Sidecar().Identity().ClientId)
	signer, err := device.Sidecar().DpopSigner()
	if err != nil {
		return 0, err
	}
	digest := sha256.Sum256([]byte(token))
	proof, err := signer(request.Method, target, base64.RawURLEncoding.EncodeToString(digest[:]))
	if err != nil {
		return 0, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("DPoP", proof)
	request.Header.Set("Content-Type", "application/json")
	response, err := self.world.apiClient().Do(request)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	_, err = io.Copy(io.Discard, io.LimitReader(response.Body, 1<<14))
	return response.StatusCode, err
}

// While our own device asks for the computer's key, stranger, a device of another network, asks for one to the same
// computer first. The answer says what api said to it.
func (self *indexerWhole) intrude(ctx context.Context, stranger *sidecart3.T3Device, enclaveId sidecar.Id) (answered func() (int, error)) {
	var asked atomic.Bool
	var lock sync.Mutex
	status, failure := 0, errors.New("our own device asked for no key")
	self.world.T3().Api().SetApiHook(func(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
		if request.Method == http.MethodPost && request.URL.Path == "/sidecar/enclave-invite" && asked.CompareAndSwap(false, true) {
			got, err := self.post(ctx, stranger, "/sidecar/enclave-invite", map[string]any{"duration_seconds": 900, "enclave_id": enclaveId.String(), "incarnation": 1})
			lock.Lock()
			status, failure = got, err
			lock.Unlock()
		}
		return serve()
	})
	return func() (int, error) {
		self.world.T3().Api().SetApiHook(nil)
		lock.Lock()
		defer lock.Unlock()
		return status, failure
	}
}

// Waits until the network's connected devices are count, as the device limit counts them.
func (self *indexerWhole) awaitConnected(ctx context.Context, count int64) {
	self.t.Helper()
	awaitIndexerNotice(ctx, self.t, fmt.Sprintf("%d connected devices", count), func(ctx context.Context) (bool, error) {
		room := model.NetworkDeviceRoom(ctx, self.team.NetworkId, nil)
		return room.Known && room.Connected == count, fmt.Errorf("connected %d, known %t", room.Connected, room.Known)
	})
}

func (self *indexerWhole) limitDevices(ctx context.Context, limit int) {
	self.t.Helper()
	if err := model.SetNetworkTopLevelClientLimit(ctx, self.team.NetworkId, limit); err != nil {
		self.t.Fatal(err)
	}
}

// A mail from a stranger to the member, taken by the computer and read on the member's own device.
func (self *indexerWhole) deliver(ctx context.Context, room *indexerWholeRoom, member *sidecart3.T3Device, mail *sidecar.MailClient,
	to *sidecar.MailAddressLookup, subject string, body string) *WorldMailDelivery {
	t := self.t
	t.Helper()
	device, _ := room.enrolled()
	key, err := device.Sidecar().TlsDeviceKey()
	if err != nil {
		t.Fatal(err)
	}
	_, domain, found := strings.Cut(to.Address, "@")
	if !found {
		t.Fatalf("%q is no address", to.Address)
	}
	spki := key.SpkiSha256()
	dns, err := self.world.AwaitMailDns(ctx, domain, [][]byte{spki[:]}, nil)
	if err != nil {
		t.Fatalf("the mail domain names computer %d's key: %v", room.number, err)
	}
	const sender = "notices@first-mail-sender.example"
	delivery := &WorldMailDelivery{Dns: dns, From: sender, To: []string{to.Address},
		Message: worldMailMessageBytes(sender, to.Address, subject, fmt.Sprintf("first-mail-%d@first-mail-sender.example", room.number), body)}
	deliverOfflineMailBeforeDataRetries(t, ctx, self.world, delivery, self.mailSettings)
	read, err := self.world.AwaitMailMessage(ctx, member, mail, subject, nil, self.mailSettings)
	if err != nil || read == nil || read.Read.RepoId != to.MailboxRepoId || strings.TrimSpace(read.Read.Text) != body || read.Read.Trust != sidecar.MailTrustUntrusted {
		t.Fatalf("%s reads the mail that computer %d took: %v", member.Name, room.number, err)
	}
	return delivery
}

// Another member of the Team, with a mailbox and an address of their own.
func (self *indexerWhole) addMember(ctx context.Context, name string) (*sidecart3.T3Device, *sidecar.MailClient, *sidecar.MailAddressLookup) {
	self.t.Helper()
	_, device := enrollUserTeam4Member(ctx, self.t, self.world, self.team, self.laptop, name, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	// as `ur daemon` and the apps do: the designation's services are sealed to the config repo's key
	self.world.T3().OnClose(device.Sidecar().InstallConfigKeys(&itBridgeConfigKeys{follower: device.Follower()}))
	mail, address := openUserEnc4Mailbox(ctx, self.t, self.world, device, name, self.mailSettings)
	return device, mail, address
}

// Waits until the member is told that this computer receives the Team's mail now: the member's device asks it, as the apps do.
func (self *indexerWhole) awaitReceiving(ctx context.Context, member *sidecart3.T3Device, enclaveId sidecar.Id, sidecarId sidecar.Id) {
	self.t.Helper()
	awaitIndexerNotice(ctx, self.t, member.Name+" is told that the mail is received", func(ctx context.Context) (bool, error) {
		if err := member.Sidecar().AskEnclaveIndexer(ctx); err != nil {
			return false, err
		}
		notice, err := member.Sidecar().EnclaveIndexerNotice(ctx)
		if err != nil || notice == nil {
			return false, err
		}
		return notice.Receiving && notice.EnclaveId == enclaveId && notice.SidecarId == sidecarId, fmt.Errorf("the notice: %+v", notice)
	})
}

// The computer opens the network's mail settings and no mailbox and no vault: it has none of their keys.
func (self *indexerWhole) checkKeys(ctx context.Context, device *sidecart3.T3Device) {
	t := self.t
	t.Helper()
	repos := self.repos()
	if key, err := device.Gkm.CurrentRepoKey(ctx, repos.mailcfg); err != nil || key == nil {
		t.Fatalf("%s has no key of the network's mail settings: %v", device.Name, err)
	}
	for _, repoId := range slices.Concat(repos.mailboxes, repos.vaults) {
		if key, err := device.Gkm.CurrentRepoKey(ctx, repoId); err == nil && key != nil {
			t.Fatalf("%s has a key of a member's mailbox or vault", device.Name)
		}
	}
}
