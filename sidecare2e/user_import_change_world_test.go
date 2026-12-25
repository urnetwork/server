//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What IMP-11 to IMP-14 add to the world of user_import_room_world_test.go: a running import's way to the internet,
// upstream's next commits, the featured list of each test release, its daily scan and the policy that pulls a skill; and
// for the cases over that world's own rooms, a setup that reaches the hosts its review allowed, the source an update
// compares with, a room's next incarnation and the end of its snapshot.
package sidecare2e

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Runs a featured skill's reviewed steps (user_import_setup_world_test.go), and never its repository's own script.
func (self *userImportRoomGuest) SetupFeatured(ctx context.Context, request *sidecar.ProgramImportSetup, tools []sidecar.ProgramFeaturedTool) ([]sidecar.ProgramSha256, error) {
	if request.Script != "" {
		return nil, errUserImportRoomUnbuilt
	}
	if err := self.Setup(ctx, request); err != nil {
		return nil, err
	}
	return self.installPackages(ctx, request, tools)
}

// Opens a room's one way out: a proxy on its loopback that dials through the room's own exits. During a setup it asks the
// approved network for each name and each address, as the enclave daemon's resolver and connection gate do; with no
// network it is an installed import's, which has the network's default internet. Answers the program's environment.
func (self *userImportRoomGuest) openProxy(ctx context.Context, network *sidecar.ProgramImportNetwork) (map[string]string, func(), error) {
	resolve, permit := self.PublicAddresses, func(string, netip.AddrPort, uint64) bool { return true }
	if network != nil {
		resolve = network.Resolve
		permit = func(host string, target netip.AddrPort, count uint64) bool {
			return network.Permit(host, "tcp", target, count)
		}
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, nil, err
	}
	var tunnels sync.WaitGroup
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, port, err := net.SplitHostPort(r.Host)
		if r.Method != http.MethodConnect || err != nil || port != "443" {
			http.Error(w, "a room reaches HTTPS alone", http.StatusForbidden)
			return
		}
		addrs, err := resolve(r.Context(), host)
		if err != nil || len(addrs) == 0 || !permit(host, netip.AddrPortFrom(addrs[0], 443), 0) {
			http.Error(w, "the review allowed no such host", http.StatusForbidden)
			return
		}
		target, err := self.Tunnel(ctx, host, addrs[:1])
		if err != nil {
			http.Error(w, "the host did not answer", http.StatusBadGateway)
			return
		}
		defer target.Close()
		client, buffered, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		tunnels.Add(1)
		defer tunnels.Done()
		defer client.Close()
		if _, err := io.WriteString(client, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
			return
		}
		go func() {
			io.Copy(target, buffered)
			target.Close()
		}()
		count, _ := io.Copy(client, target)
		permit(host, netip.AddrPortFrom(addrs[0], 443), uint64(count))
	})}
	served := make(chan struct{})
	go func() {
		defer close(served)
		server.Serve(listener)
	}()
	address := "http://" + listener.Addr().String()
	return map[string]string{"HTTPS_PROXY": address, "https_proxy": address, "CURL_CA_BUNDLE": os.Getenv("SSL_CERT_FILE")}, func() {
		server.Close()
		<-served
		tunnels.Wait()
	}, nil
}

// An import's way to the internet while it runs, which an enclave has beside sidecar's tools: a proxy that opens TLS and
// keeps what passes, over the exits of the room's own device. A connection goes out only while the daemon's egress plan has
// the machine's default route open (installUserImportEgress). The route is the fixture's: the tun behind the shipped one
// (cli/enclave_egress_tun.go) needs a machine of its own.
type userImportRoomWay struct {
	room    *userImportRoom
	proxy   *sidecartest.InterceptingProxy
	address string
	ca      string
}

// Opens the way out of a running room.
func (self *userImportRoomWorld) openWay(ctx context.Context, t testing.TB, room *userImportRoom) *userImportRoomWay {
	t.Helper()
	public, err := sidecar.NewProgramImportPublicForTest(ctx, room.room.guest.Sidecar())
	if err != nil {
		t.Fatal(err)
	}
	roots, err := os.ReadFile(os.Getenv("SSL_CERT_FILE"))
	if err != nil {
		t.Fatal(err)
	}
	settings := sidecartest.DefaultInterceptingProxySettings()
	settings.TargetRoots = x509.NewCertPool()
	settings.TargetRoots.AppendCertsFromPEM(roots)
	settings.Dial = func(ctx context.Context, _ string, address string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		addrs, err := public.PublicAddresses(ctx, host)
		if err != nil || len(addrs) == 0 {
			return nil, fmt.Errorf("%s has no address: %w", host, err)
		}
		return public.Tunnel(ctx, host, addrs[:1])
	}
	// beside the settings its install sealed, as a file more among them holds the import's next turn
	way := &userImportRoomWay{room: room, ca: room.path("run/way.pem")}
	if way.proxy, err = sidecartest.NewInterceptingProxy(nil, settings); err != nil {
		t.Fatal(err)
	}
	if err := writeUserImportRoomFile(way.ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: way.proxy.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	way.address = "http://" + listener.Addr().String()
	served := make(chan struct{})
	go func() {
		defer close(served)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			if !room.routed() {
				conn.Close()
				continue
			}
			way.proxy.Serve(conn)
		}
	}()
	t.Cleanup(func() {
		listener.Close()
		<-served
		way.proxy.Close()
	})
	return way
}

// The egress mode the room's sponsor holds for its enclave.
func (self *userImportRoomWorld) egressOf(ctx context.Context, room *userImportRoom) (string, error) {
	store, err := self.desk.core.EnclaveSettingsStore()
	if err != nil {
		return "", err
	}
	room.stateLock.Lock()
	enclaveId := room.claim.EnclaveId
	room.stateLock.Unlock()
	read, err := store.Read(ctx, enclaveId)
	if err != nil {
		return "", err
	}
	if read.File == nil {
		return "", errors.New("the enclave has no settings")
	}
	return read.File.Egress, nil
}

// Applies to a room the egress mode its sponsor holds for it, as its daemon does before it serves: until then the
// product answers no file to an enclave's harness, since it can't say what the file could reach (DESIGN-COMPUTE 7.8).
func (self *userImportRoomWorld) applyEgress(ctx context.Context, t testing.TB, room *userImportRoom) {
	t.Helper()
	mode, err := self.egressOf(ctx, room)
	if err != nil {
		t.Fatal(err)
	}
	(&par15RoomEdge{}).installMode(ctx, t, room.room.guest.Sidecar(), sidecar.EnclaveEgressMode(mode))
}

// Has the import fetch a page as its harness's shell does.
func (self *userImportRoomWay) fetch(ctx context.Context, target string) (string, error) {
	return self.room.exec(ctx, map[string]string{"HTTPS_PROXY": self.address, "https_proxy": self.address, "CURL_CA_BUNDLE": self.ca},
		"curl", "-fsS", "-m", "30", target)
}

// The installed pack of a room, for the comparison an update shows.
func (self *userImportRoomWorld) ImportArchive(ctx context.Context, target sidecar.EnclaveLifecycleTarget, _ sidecar.Id, snapshot sidecar.ProgramSha256, limit int64) ([]byte, error) {
	room := self.roomAt(target)
	if room == nil {
		return nil, errors.New("the import has no room")
	}
	files := computetest.FakePackFiles{}
	err := func() error {
		room.stateLock.Lock()
		defer room.stateLock.Unlock()
		if room.archive == nil || room.snapshot != snapshot || room.pack == nil {
			return errors.New("the room keeps no such snapshot")
		}
		for name, data := range room.pack.Pack {
			files[name] = computetest.FakePackFile{Data: data, Executable: slices.Contains(room.pack.Executable, name)}
		}
		return nil
	}()
	if err != nil {
		return nil, err
	}
	archive, err := files.TarGz("")
	if err == nil && limit < int64(len(archive)) {
		err = fmt.Errorf("the pack is %d bytes", len(archive))
	}
	return archive, errors.Join(err, ctx.Err())
}

// Drops an import's snapshot, once its enclave has ended.
func (self *userImportRoomWorld) EraseImport(ctx context.Context, target sidecar.EnclaveLifecycleTarget, snapshot sidecar.ProgramSha256) error {
	room := self.roomAt(target)
	if room == nil {
		return errors.New("the import has no room")
	}
	if room.room.state() != "deleted" {
		return errors.New("the import's room still runs")
	}
	room.stateLock.Lock()
	defer room.stateLock.Unlock()
	if room.snapshot != snapshot {
		return errors.New("the room keeps no such snapshot")
	}
	room.archive = nil
	return ctx.Err()
}

// Puts a snapshot's files in an import's next room and starts its harness there, with no setup.
func (self *userImportRoomWorld) RestoreImport(ctx context.Context, target sidecar.EnclaveLifecycleTarget, snapshot sidecar.ProgramSha256) (sidecar.ProgramSha256, error) {
	next := self.roomAt(target)
	prior := self.roomKeeping(target.EnclaveId, snapshot)
	if next == nil || prior == nil {
		return sidecar.ProgramSha256{}, errors.New("no room keeps this snapshot")
	}
	if err := next.await(ctx); err != nil {
		return sidecar.ProgramSha256{}, err
	}
	func() {
		prior.stateLock.Lock()
		defer prior.stateLock.Unlock()
		next.stateLock.Lock()
		defer next.stateLock.Unlock()
		next.claim, next.target = prior.claim, target
		next.install, next.trust, next.pack = prior.install, prior.trust, prior.pack
		next.archive, next.snapshot, next.seal = prior.archive, prior.snapshot, prior.seal
		// what is observed of it from here on, a start the owner undoes included
		next.revision = sidecar.NewId()
	}()
	// the owner compares what is there with what Dana's import was installed with, and nothing of another starts
	if found := sidecar.ProgramSha256(sha256.Sum256(next.archive)); found != snapshot {
		return found, nil
	}
	// a gateway grant is the daemon's and in no snapshot, so this incarnation's makes its own before the files it names it
	// in are put back as they were
	if _, err := next.exec(ctx, next.install.Environment, next.install.Command...); err != nil {
		return sidecar.ProgramSha256{}, fmt.Errorf("the woken import's gateway grant: %w", err)
	}
	reader := tar.NewReader(bytes.NewReader(next.archive))
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return sidecar.ProgramSha256{}, err
		}
		data, err := io.ReadAll(reader)
		if err != nil {
			return sidecar.ProgramSha256{}, err
		}
		name := header.Name
		if !strings.HasPrefix(name, "home/") && !strings.HasPrefix(name, "etc/") {
			name = "trust/" + name
		}
		if err := writeUserImportRoomFile(next.path(name), data, 0o600); err != nil {
			return sidecar.ProgramSha256{}, err
		}
	}
	if err := next.linkSkills(); err != nil {
		return sidecar.ProgramSha256{}, err
	}
	return snapshot, next.start(ctx)
}

// The world whose host runs everybody's rooms.
func (self *userImportRoomWorld) root() *userImportRoomWorld {
	if self.host != nil {
		return self.host
	}
	return self
}

// Every person's rooms, ended ones among them.
func (self *userImportRoomWorld) everyRoom() []*userImportRoom {
	self = self.root()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Collect(maps.Values(self.rooms))
}

// Answers check under the room's lock.
func (self *userImportRoom) holds(check func() bool) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return check()
}

// The room whose snapshot an import's next incarnation starts from, or nil.
func (self *userImportRoomWorld) roomKeeping(enclaveId sidecar.Id, snapshot sidecar.ProgramSha256) *userImportRoom {
	for _, room := range self.everyRoom() {
		if room.holds(func() bool {
			return room.claim.EnclaveId == enclaveId && room.snapshot == snapshot && room.archive != nil
		}) {
			return room
		}
	}
	return nil
}

// The room of the enclave a program's reference names.
func (self *userImportRoomWorld) roomNamed(t testing.TB, enclave string) *userImportRoom {
	t.Helper()
	for _, room := range self.everyRoom() {
		if room.holds(func() bool { return room.claim.EnclaveId.String() == enclave }) {
			return room
		}
	}
	t.Fatalf("no room is enclave %s's", enclave)
	return nil
}

// The person whose desk device is, this world's own where nobody added one.
func (self *userImportRoomWorld) personOf(device *sidecart3.T3Device) *userImportRoomWorld {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, person := range self.people {
		if person.desk.device == device {
			return person
		}
	}
	return self
}

// Signs the person's desktop app in and opens it on her network at the desk's daemon, as the installed one finds it. Her
// harnesses and her approvals' settings are her network's: an app nobody signed in on shows neither. The desk's own list
// then holds her enclaves as well, over the overlay's dial that ur daemon's bridge gives it.
func (self *userImportRoomWorld) signInDesk(ctx context.Context, t testing.TB) {
	t.Helper()
	desk := self.desk
	for _, method := range []*sidecar.DaemonMethod{sidecar.DaemonSidecarEnrollmentMethod(), sidecar.DaemonSafetyApprovalSettingsMethod()} {
		if err := desk.daemon.RegisterMethod(method); err != nil {
			t.Fatalf("answer %s at the desk: %v", method.Name, err)
		}
	}
	desk.core.UseEnclaveSshDialForTest(t, self.roomDial(desk.core))
	index := slices.IndexFunc(desk.cli.env, func(entry string) bool { return strings.HasPrefix(entry, "XDG_RUNTIME_DIR=") })
	_, directory, _ := strings.Cut(desk.cli.env[index], "=")
	// the installed app looks for the daemon of the default instance
	if err := os.Symlink(desk.cli.instance+".sock", filepath.Join(directory, "ur", sdk.DefaultSidecarSettings().Instance+".sock")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", directory)
	api := self.space.GetApi()
	previous := api.GetByJwt()
	defer api.SetByJwt(previous)
	api.SetByJwt(session.NewByJwt(self.network.NetworkId, self.network.OwnerUserId, self.network.Name, false, false).Testing_Sign())
	signedIn, err := api.AuthNetworkClientSyncWithContext(ctx, &sdk.AuthNetworkClientArgs{DeviceDescription: "a laptop", DeviceSpec: "synthetic laptop"})
	if err != nil || signedIn == nil || signedIn.Error != nil || signedIn.ByClientJwt == "" {
		t.Fatalf("sign the desk's app in: %+v, %v", signedIn, err)
	}
	api.SetByJwt(signedIn.ByClientJwt)
	app := api.OpenDesktopSidecar(nil)
	if app == nil {
		t.Fatalf("the signed-in app does not open the desk's daemon, whose device is %+v and enrolled as %+v", desk.core.Status(), desk.core.Enrollment())
	}
	t.Cleanup(app.Close)
	desk.app.Close()
	desk.show(app)
}

// The overlay's dial from a device of the person's to an enclave of hers: its room's SSH server, once it serves one.
func (self *userImportRoomWorld) roomDial(core *sidecar.Sidecar) sidecar.SshDeviceDial {
	return func(ctx context.Context, networkId sidecar.Id, sidecarId sidecar.Id) (net.Conn, error) {
		room := self.enclaves.rooms.of(sidecarId)
		if room == nil || networkId != core.Identity().NetworkId {
			return nil, errors.New("no such room on this overlay")
		}
		room.stateLock.Lock()
		address := room.sshAddress
		room.stateLock.Unlock()
		if address == "" {
			return nil, errors.New("the room serves no ssh yet")
		}
		return (&net.Dialer{}).DialContext(ctx, "tcp", address)
	}
}

// Adds a person with a network, a desk, a phone and credits of their own, whose imports run at the same provider. Close
// the phone before the world ends.
func (self *userImportRoomWorld) addPerson(ctx context.Context, t testing.TB, name string) *userImportRoomWorld {
	t.Helper()
	tool := &userToolWorld{computeLedgerWorld: self.computeLedgerWorld, space: self.space, public: self.public}
	person := &userImportRoomWorld{userToolWorld: tool, t: t, settings: self.settings, compute: self.compute, enclaves: self.enclaves, tee: self.tee,
		git: self.git, executable: self.executable, markers: self.markers, host: self}
	tool.network = self.addNetwork(ctx, name, 1, func(name string, device *sidecar.SidecarSettings) {
		self.configureDevice(name, device)
		device.Attest.FetchBaseUrls = nil
		self.configureComputer(name, device)
	})
	computer := tool.network.Owner()
	tool.phone = openUserSdkPhone(ctx, t, self.space, tool.network.NetworkId, tool.network.OwnerUserId, sdk.SidecarComponentEvs)
	userFindAdmitPhone(ctx, t, computer, tool.phone.app)
	var err error
	if tool.vaultId, err = createUserToolVault(ctx, tool.network); err != nil {
		t.Fatalf("create %s's vault: %v", name, err)
	}
	awaitWorldRepoKeys(t, ctx, self.World, tool.network, tool.vaultId)
	phone := tool.phone.app.Core()
	if _, err := phone.ConfigFollower().Client().WaitFor(ctx, computer.Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatalf("follow the vault on %s's phone: %v", name, err)
	}
	tool.phoneRecord = prepareUserBotFileRecord(ctx, t, phone)
	for _, core := range []*sidecar.Sidecar{computer.Sidecar(), phone} {
		self.public.awaitPolicy(ctx, core)
	}
	tool.desk = openUserToolDesk(ctx, t, self.World, computer, self.executable)
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.people = append(self.people, person)
	}()
	person.openImports(ctx, t)
	return person
}

// Has each of the person's devices read the newest signed policy, as their own refresh does.
func (self *userImportRoomWorld) readPolicy(ctx context.Context, t testing.TB) {
	t.Helper()
	for _, device := range self.policies {
		if err := device.Fetcher.Fetch(ctx); err != nil {
			t.Fatalf("a device's policy refresh: %v", err)
		}
	}
}

// Signs and serves the policy update that pulls featured commits, written by its holders' own builder.
func (self *userImportRoomWorld) delist(t testing.TB, delistings ...sidecar.ProgramFeaturedDelisting) {
	t.Helper()
	self.delistBy(t, computetest.FakePolicySignerPolicy, delistings...)
}

// As delist, with the update and its tickets signed by signer.
func (self *userImportRoomWorld) delistBy(t testing.TB, signer computetest.FakePolicySigner, delistings ...sidecar.ProgramFeaturedDelisting) {
	t.Helper()
	fake := self.compute.fakePolicy
	verifier, err := fake.Verifier(false)
	if err != nil {
		t.Fatal(err)
	}
	current, err := verifier.Verify(self.compute.policy.Document, self.compute.policy.Signature, fake.Clock().Now())
	if err != nil {
		t.Fatalf("the policy the devices hold: %v", err)
	}
	line, err := json.Marshal(delistings)
	if err != nil {
		t.Fatal(err)
	}
	settings := sidecar.DefaultComputePolicyBuildSettings()
	// held off until every supported release reads the lines, as this test's do: the delistings, and the rooms' pins,
	// which the policy the devices hold already has
	settings.FeaturedDelistingsSignable, settings.EnclavesSignable = true, true
	build, err := sidecar.NewComputePolicyBuilder(&sidecar.ComputePolicyBuilderArgs{Settings: settings, ReleaseKeys: []ssh.PublicKey{fake.Keys().Release.PublicKey()},
		Clock: fake.Clock()}).Build(&sidecar.ComputePolicyBuildArgs{Previous: current, Changes: &sidecar.ComputePolicyChangeSet{FeaturedDelistings: line}})
	if err != nil {
		t.Fatalf("build the policy update: %v", err)
	}
	signature, err := fake.SignBytes(build.Document, signer)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := fake.NewBatch(&computetest.FakeTicketBatchArgs{PolicyVersion: build.Policy.Version, Revocation: true, Signer: signer})
	if err != nil {
		t.Fatal(err)
	}
	self.compute.tickets.Publish(&computetest.FakeSignedPolicy{Version: build.Policy.Version, Policy: build.Policy, Document: build.Document,
		Signature: signature, Signer: signer})
	self.compute.tickets.Sit(batch)
}

// The daily scan of the release's pins, whose skill scanner finds a problem at commit: what it asks its reader to review.
func (self *userImportRoomWorld) scan(ctx context.Context, t testing.TB, commit string) []sidecar.ProgramFeaturedReviewItem {
	t.Helper()
	pins, err := sidecar.ProgramFeaturedSources()
	if err != nil {
		t.Fatal(err)
	}
	scanners := computetest.NewFakeSkillScanners(&computetest.FakeSkillScannersArgs{Clock: sidecar.RealClock{}})
	scanners.Find(computetest.FakeScannerSkills, commit)
	observations := []*computetest.FakeObservation{}
	for _, pin := range pins {
		var pack *computetest.FakePack
		for _, name := range self.settings.Packs {
			if made := self.pack(t, name); made.Repo == pin.Repository {
				pack = made
			}
		}
		if pack == nil || self.head(ctx, t, pin.Repository) != pin.Commit {
			t.Fatalf("the release pins %s at %s, which is not its head", pin.Repository, pin.Commit)
		}
		observation, err := scanners.Observe(pin, pack.At(0), &computetest.FakeDefaultBranch{Commit: pin.Commit, Files: pack.At(0)})
		if err != nil {
			t.Fatal(err)
		}
		observations = append(observations, observation)
	}
	bundle, err := computetest.FakeObservationBundle(observations...)
	if err != nil {
		t.Fatal(err)
	}
	queue, err := sidecar.ReviewProgramFeaturedSkills(bundle, pins, time.Now())
	if err := errors.Join(err, scanners.Err()); err != nil {
		t.Fatal(err)
	}
	return queue
}

// Every card an import's own acts put on the phone, in order, for how many approvals each took.
func (self *userImportRoomWorld) keepCard(item *sdk.SidecarApprovalItem) error {
	whileAsked := func() func() error {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.asked = append(self.asked, item)
		return self.whileAsked
	}()
	if item.Action == userImportDeleteCard {
		// a failed setup's room is gone once this card is answered, and the case learns of it only then
		for _, room := range self.everyRoom() {
			select {
			case <-room.served:
				room.noteClient()
			default:
			}
		}
	}
	// a Get that failed asks for its room's removal too, which is no approval of the import
	if whileAsked != nil && item.Action == userImportAction {
		return whileAsked()
	}
	return nil
}

// Answers the cards asked since the last call, and fails where another one still waits.
func (self *userImportRoomWorld) takeCards(t testing.TB, want ...string) []*sdk.SidecarApprovalItem {
	t.Helper()
	cards := func() []*sdk.SidecarApprovalItem {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		cards := self.asked
		self.asked = nil
		return cards
	}()
	kinds := []string{}
	for _, card := range cards {
		kinds = append(kinds, card.Action)
	}
	if !slices.Equal(kinds, want) {
		t.Fatalf("the phone was asked for %v, want %v", kinds, want)
	}
	if items := self.phone.app.GetApprovals().GetPending(); items != nil && items.Len() != 0 {
		t.Fatalf("%d approvals still wait: %+v", items.Len(), items.Get(0))
	}
	return cards
}

// What the next Get is named, so its room is told apart.
func (self *userImportRoomWorld) importsNext(name string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.importing = name
}

// Gets another source at the desk once both notices were read, and answers the import's running room.
func (self *userImportRoomWorld) getMore(ctx context.Context, t testing.TB, name string, source string, flags ...string) *userImportRoom {
	t.Helper()
	self.importsNext(name)
	ended := self.desk.cli.converse(ctx, []userFlAnswer{{question: "Import " + name + " into its own enclave?", reply: "y"}},
		append([]string{"import", source}, flags...)...)
	if ended.err != nil || !strings.Contains(ended.output, "ready") {
		t.Fatalf("ur import %s: %v\n%s\n%s", source, ended.err, ended.output, self.enclaves.rooms.describe())
	}
	return self.roomNamed(t, self.installed(t, name).Reference.Enclave)
}

// The import as the desktop app's page reads it (T57).
func (self *userImportRoomWorld) installed(t testing.TB, name string) *sidecar.ProgramImportProgress {
	t.Helper()
	rows := []*sidecar.ProgramImportProgress{}
	raw, err := self.desk.app.Programs().InstalledPacks(name)
	if err == nil {
		err = json.Unmarshal([]byte(raw), &rows)
	}
	if err != nil || len(rows) != 1 || rows[0].Reference == nil {
		t.Fatalf("the page of %s: %v\n%s", name, err, raw)
	}
	return rows[0]
}

// What an accessor answered as JSON, which the named read must have given.
func decodeUserImport[V any](t testing.TB, what string, raw string, err error) *V {
	t.Helper()
	value := new(V)
	if err == nil {
		err = json.Unmarshal([]byte(raw), value)
	}
	if err != nil {
		t.Fatalf("%s: %v\n%s", what, err, raw)
	}
	return value
}

// The runs of a fixture's own scripts so far, by script.
func (self *userImportRoomWorld) ran(t testing.TB, pack string, script string) int {
	t.Helper()
	markers, err := computetest.FakePackMarkers(self.markers)
	if err != nil {
		t.Fatal(err)
	}
	for _, marker := range markers {
		if marker.Pack == pack && marker.Script == script {
			return len(marker.Runs)
		}
	}
	return 0
}

// Pushes a fixture's next commits upstream, as its owner does, and answers each one's id.
func (self *userImportRoomWorld) push(ctx context.Context, t testing.TB, name string, from int, to int) []string {
	t.Helper()
	pack := self.pack(t, name)
	commits := []string{}
	for _, next := range pack.Upstream[from:to] {
		files, modes := next.Files.GitFiles()
		commit, err := self.git.Commit(ctx, &computetest.FakeGitCommitArgs{Repository: pack.Repo, Message: next.Message, Files: files, Modes: modes})
		if err != nil {
			t.Fatalf("push %q to %s: %v", next.Message, pack.Repo, err)
		}
		commits = append(commits, commit)
	}
	return commits
}

// A pack of the world's by its name.
func (self *userImportRoomWorld) pack(t testing.TB, name string) *computetest.FakePack {
	t.Helper()
	pack, err := computetest.NewFakePack(name, &computetest.FakePackArgs{Markers: self.markers})
	if err != nil {
		t.Fatal(err)
	}
	return pack
}

// The commit a repository's default branch is at.
func (self *userImportRoomWorld) head(ctx context.Context, t testing.TB, repository string) string {
	t.Helper()
	commit, err := self.git.Head(ctx, repository, "")
	if err != nil {
		t.Fatal(err)
	}
	return commit
}

// What a policy grants a person beside their mail, so that they import and their devices share repos.
func userImportPersonGrants() []string {
	return []string{
		`{"src": ["autogroup:member", "autogroup:untagged"], "dst": ["*"], "allow": ["*"]}`,
		`{"src": ["autogroup:member"], "dst": ["evs:*"], "allow": ["write", "admin"]}`,
		`{"src": ["autogroup:member"], "dst": ["model:*"], "allow": ["infer"]}`,
		`{"src": ["autogroup:member"], "dst": ["compute:search"], "allow": ["query"]}`,
		`{"src": ["autogroup:member"], "dst": ["compute:enclave"], "allow": ["create"]}`,
	}
}

// Saves the policy of a person whose mail is on: the rules a network starts with, which the ones that opened the mail
// replaced, beside those and more. Without them no enclave may be created (DESIGN-COMPUTE §16.5). Answers the log's
// version that holds it.
func (self *userImportRoomWorld) saveMailPolicy(ctx context.Context, t testing.TB, more ...string) uint64 {
	t.Helper()
	grants := slices.Concat(defaultWorldSmokeSettings().Mail.AclGrants, userImportPersonGrants(), more)
	pin, err := self.SaveAclPolicy(ctx, self.network, self.desk.device, worldAclPolicy(grants...))
	if err != nil {
		t.Fatalf("save the network's policy: %v", err)
	}
	self.awaitApiProjection(ctx, self.desk.device)
	for name, follower := range map[string]*sidecar.SidecarConfigFollower{"desk": self.desk.device.Follower(), "phone": self.phone.app.Core().ConfigFollower()} {
		if _, err := follower.Client().WaitFor(ctx, pin.GetVersion()); err != nil {
			t.Fatalf("follow the network's policy at the %s: %v", name, err)
		}
	}
	return pin.GetVersion()
}

// Has this process's devices run a release that features skills, until the next one. The release's own signature is
// IMP-23's and the release cases'; here the list is what the running ur carries.
func (self *userImportRoomWorld) release(t testing.TB, version string, skills ...*computetest.FakeFeaturedSkill) {
	t.Helper()
	release, err := computetest.NewFakeFeaturedRelease(&computetest.FakeFeaturedArgs{Release: version, ReadOn: time.Now().UTC(), Skills: skills})
	if err != nil {
		t.Fatal(err)
	}
	restore, err := release.Install()
	if err != nil {
		t.Fatalf("release %s: %v", version, err)
	}
	t.Cleanup(restore)
}

// Keeps the client of the room's enclave, which a stopped guest no longer has, and answers it.
func (self *userImportRoom) noteClient() sidecar.Id {
	identity := self.room.guest.Sidecar().Identity()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if identity != nil {
		self.clientId = identity.ClientId
	}
	return self.clientId
}

// The one room made beside those the case knows, which a failed setup leaves no page to find.
func (self *userImportRoomWorld) roomBeside(t testing.TB, known ...*userImportRoom) *userImportRoom {
	t.Helper()
	others := slices.DeleteFunc(self.everyRoom(), func(room *userImportRoom) bool { return slices.Contains(known, room) })
	if len(others) != 1 {
		t.Fatalf("%d rooms were made beside the case's %d", len(others), len(known))
	}
	return others[0]
}

// Whether a snapshot's file still stands.
func (self *userImportRoom) kept() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.archive != nil
}

// Keeps what the approved commit holds, before its script can change a file of it.
func (self *userImportRoom) keepPack(request *sidecar.ProgramImportSetup) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.pack = request
}

// Fails unless Dana's vault holds nothing of the import whose enclave room was, once its machine is gone.
func (self *userImportRoomWorld) requireErased(ctx context.Context, t testing.TB, room *userImportRoom) {
	t.Helper()
	awaitUserImportGone(ctx, t, room)
	archives, err := self.productArchives(ctx, room.at().EnclaveId.String())
	if err != nil {
		t.Fatal(err)
	}
	if len(archives) != 0 {
		t.Fatalf("the vault still holds %q of the enclave that ended", slices.Sorted(maps.Keys(archives)))
	}
}

// Every file under the room's folders whose bytes hold one of values, for what must not enter a container.
func (self *userImportRoom) holding(t testing.TB, values ...string) []string {
	t.Helper()
	found := []string{}
	// "" is the container's root itself, where an agent's commands run, without the folders that are named or the host's
	for _, folder := range []string{"", "home", "work", "etc", "trust", "state", "config", "run"} {
		root := filepath.Clean(self.path(folder))
		if err := filepath.Walk(root, func(name string, info os.FileInfo, err error) error {
			if err == nil && folder == "" && info.IsDir() && name != root {
				return filepath.SkipDir
			}
			if errors.Is(err, os.ErrNotExist) || err == nil && !info.Mode().IsRegular() {
				return nil
			}
			if err != nil {
				return err
			}
			data, err := os.ReadFile(name)
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			for _, value := range values {
				if bytes.Contains(data, []byte(value)) {
					found = append(found, path.Join(folder, strings.TrimPrefix(filepath.ToSlash(name), filepath.ToSlash(root)+"/")))
				}
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	return found
}
