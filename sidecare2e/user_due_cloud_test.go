//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// build1, the agents' enclave Dana launches in her own Google Cloud for DUE-27
// and DUE-28. Her app runs the real setup wizard, her phone approves the
// launch, and the guest boots, joins and serves in the steps of the image's own
// command (sidecar/cli/cmd_enclave_cloud_linux.go and cmd_enclave_daemon.go),
// without the mail, programs, model relay and tools socket no agent here uses.
// The runner has no cloud, no TDX machine and no network between two hosts:
// sidecartest's Google Cloud, a stand-in machine's quotes and userTeeRelay take
// their place, and due27System that of the guest's kernel.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	due27Enclave = "build1"
	due27Harness = "enclave:" + due27Enclave
	// What Dana reads of who runs the machine before she launches on it.
	due27Notice = "enclave:" + sidecar.EnclaveProviderGcp
	// The size she picks, and the machine with a TDX quote that Google sells for it.
	due27Shape   = "cpu-2"
	due27Machine = "c3-standard-4"
	due27Vcpus   = 4
	// The release her devices check the machine's image against.
	due27Release = "2026.12.27-1000"
)

// The published text of the notice, as this world's release signs it.
func readDue27Notice(t *testing.T) *sidecar.ComputePolicyDisclosure {
	t.Helper()
	for _, published := range readSafetyDisclosures(t) {
		if published.Id == due27Notice {
			return &sidecar.ComputePolicyDisclosure{Id: published.Id, Version: 1, GraceDays: published.GraceDays,
				SinceMs: time.Now().Add(-time.Hour).UnixMilli(), Locales: []*sidecar.ComputePolicyDisclosureText{published.English()}}
		}
	}
	t.Fatalf("no notice %s is published", due27Notice)
	return nil
}

// Dana's account at Google, the release her devices trust, and her two devices.
type due27Cloud struct {
	*userEnc5Sam
	closing  *caseClose
	enclaves *userTeeEnclaves
	// what Google signs of its machines' firmware
	google *computetest.FakeGce
	// the policy's profile of the agents' image there
	profile *sidecar.ComputePolicyProfile
	// her app's cloud setup on the laptop, once its daemon runs
	setup       *userEnc5Device
	mobile      *userEnc5Device
	record      *sidecar.SidecarRecord
	phoneRecord *sidecar.SidecarRecord
	gate        *sidecar.ApprovalGate
}

// Opens Dana's network, her laptop and her phone, both trusting a release that
// pins the agents' image on Google's machines.
func openDue27Cloud(ctx context.Context, t testing.TB, closing *caseClose, world *World, space *sdk.NetworkSpace, notice *sidecar.ComputePolicyDisclosure) *due27Cloud {
	t.Helper()
	self := &due27Cloud{closing: closing, enclaves: newUserTeeEnclavesOf(t, due27Release)}
	release := self.sign(t)
	adjust := func(_ string, settings *sidecar.SidecarSettings) {
		settings.Attest.FetchBaseUrls = nil
		settings.Cloud.Clouds[sidecar.CloudGcp].ShapeMachineTypes = map[string]string{due27Shape: due27Machine}
		source, err := release.Source()
		if err != nil {
			t.Fatal(err)
		}
		settings.Cloud.SetEnclaveReleaseForTest(source, release.Keys)
		collateral, err := self.google.CollateralClient(nil)
		if err != nil {
			t.Fatal(err)
		}
		settings.Cloud.SetEnclaveCollateralForTest(collateral)
	}
	self.userEnc5Sam = newUserEnc5Sam(ctx, t, world, space, "dana-build", false, adjust)
	if err := world.VerifyNetwork(ctx, self.network, true, nil); err != nil {
		t.Fatal(err)
	}
	self.mobile = self.openPhone(ctx, t, adjust)
	userVariantCleanup(t, func() { self.mobile.phone.close(t) })
	laptop := self.network.Owner()
	registration, err := userBotAgentsClient(t, laptop).RegisterMe(ctx, nil)
	if err != nil || registration == nil {
		t.Fatalf("prepare Dana's signed agents repo: %v", err)
	}
	awaitWorldRepoKeys(t, ctx, world, self.network, registration.AgentsRepoId, self.vaultId)
	userProgramWrite(ctx, t, laptop.Sidecar().EvsClient().Repo(self.vaultId), userBot5VaultPath, []byte(userBot5VaultNote))
	self.record = userProgramWriter(ctx, t, laptop)
	if self.gate, err = world.InstallApprovalGate(ctx, laptop); err != nil {
		t.Fatal(err)
	}
	self.phoneRecord = userBot5ApprovalReplica(ctx, t, self.mobile.app, laptop, self.vaultId)
	self.trust(ctx, t, notice, laptop.Sidecar(), self.mobile.core)
	return self
}

// Google endorses the firmware of its machine, and the release lists the agents' image as the machine measures it: an app
// offers no enclave in a person's own cloud without both (sidecar's cloud_enclave_offer.go).
func (self *due27Cloud) sign(t testing.TB) *computetest.FakeGceRelease {
	t.Helper()
	var err error
	if self.google, err = self.enclaves.evidence.NewGce(nil); err != nil {
		t.Fatal(err)
	}
	profiles := self.enclaves.provider.Profiles()
	if len(profiles) != 1 || profiles[0].Cpu != sidecar.ComputePolicyCpuTdx {
		t.Fatalf("the machine measures to %d profiles", len(profiles))
	}
	self.profile = profiles[0]
	firmware := [48]byte{}
	if n, err := hex.Decode(firmware[:], []byte(self.profile.Mrtd)); err != nil || n != len(firmware) {
		t.Fatalf("the machine's firmware measures to %q: %v", self.profile.Mrtd, err)
	}
	if err := self.google.Endorse(&computetest.FakeGceFirmware{Tdx: [][48]byte{firmware}}); err != nil {
		t.Fatal(err)
	}
	self.profile.Mrtd, self.profile.Endorsement = "", sidecar.ComputePolicyEndorsementGce
	release, err := self.google.Release(&computetest.FakeGceReleaseArgs{Version: due27Release, Machines: []*computetest.FakeGceReleaseMachine{
		{Cloud: sidecar.CloudReleaseCloudGcp, MachineType: due27Machine, Vcpus: due27Vcpus, Profile: self.profile},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return release
}

// Has each device hold the release's signed policy and reach the CPU's vendor.
func (self *due27Cloud) trust(ctx context.Context, t testing.TB, notice *sidecar.ComputePolicyDisclosure, cores ...*sidecar.Sidecar) {
	t.Helper()
	release, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Seed: t.Name(), Clock: sidecar.RealClock{}})
	if err != nil {
		t.Fatal(err)
	}
	policy := release.NewPolicy(1)
	policy.Providers = append(policy.Providers, &sidecar.ComputePolicyProvider{
		Id: sidecar.EnclaveProviderGcp, Cpus: []string{self.enclaves.provider.Cpu()}, Label: sidecar.ComputeLabelA1,
		Schemes: []string{sidecar.ComputePolicySchemeEnclave, sidecar.ComputePolicySchemeEnclaveSession, sidecar.ComputePolicySchemeEnclaveSshSetup},
		Roots:   self.google.Roots(), Models: []*sidecar.ComputePolicyModel{}, Profiles: []*sidecar.ComputePolicyProfile{self.profile},
	})
	policy.Disclosures = append(slices.DeleteFunc(policy.Disclosures, func(line *sidecar.ComputePolicyDisclosure) bool { return line.Id == notice.Id }), notice)
	self.enclaves.evidence.ApplyPolicy(policy)
	signed, err := release.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := release.NewBatch(&computetest.FakeTicketBatchArgs{PolicyVersion: signed.Version, Revocation: true})
	if err != nil {
		t.Fatal(err)
	}
	tickets := release.NewTicketHost()
	tickets.Publish(signed)
	tickets.Sit(batch)
	for _, core := range cores {
		device, err := release.NewDevice(&computetest.FakePolicyDeviceArgs{Release: signed, Sources: []sidecar.ComputePolicySource{tickets}})
		if err != nil {
			t.Fatal(err)
		}
		if err := device.Fetcher.Fetch(ctx); err != nil {
			t.Fatalf("fetch the release's policy: %v", err)
		}
		if err := sidecar.InstallComputePolicyForTest(core, device.Store, device.Gate); err != nil {
			t.Fatal(err)
		}
		if err := core.InstallAttestCollateralEgressForTest(userTeeVendorRoute{net: self.enclaves.net}, self.enclaves.net.RootCAs()); err != nil {
			t.Fatal(err)
		}
	}
}

// What her laptop's daemon answers her app's cloud setup and notices with, one
// wizard for the daemon's life as ur keeps one.
func (self *due27Cloud) methods() []*sidecar.DaemonMethod {
	core := self.network.Owner().Sidecar()
	wizard := sync.OnceValues(func() (*sidecar.CloudWizard, error) { return userEnc5Wizard(core) })
	return append(sidecar.DaemonComputeDisclosureMethods(nil), sidecar.DaemonCloudMethods(&sidecar.DaemonCloudBackends{
		Wizard: func(*sidecar.Sidecar) (*sidecar.CloudWizard, error) { return wizard() },
	})...)
}

// Dana reads who runs the machine, signs in to Google, confirms the plan and
// approves it on her phone. Answers once build1 serves its agents.
func (self *due27Cloud) launch(ctx context.Context, t testing.TB, desk *due26Desk, system *due27System, model *computetest.ScriptedModel) *due27Guest {
	t.Helper()
	core := desk.laptop.Sidecar()
	self.setup = &userEnc5Device{sam: self.userEnc5Sam, name: "laptop", app: desk.app, core: core, socket: desk.socket,
		browser: &userEnc5Browser{sam: self.userEnc5Sam}, approvals: sdk.NewSidecarApprovalsForTest(t, core)}
	desk.app.SetConnectHost(self.setup.browser)
	self.setup.awaitVault(ctx, t)
	if list, err := desk.app.Disclosures(); err != nil || !strings.Contains(list, strconv.Quote(due27Notice)) {
		t.Fatalf("Dana's app shows no notice %s: %v", due27Notice, err)
	}
	if err := desk.app.AckDisclosure(due27Notice); err != nil {
		t.Fatalf("continue past %s: %v", due27Notice, err)
	}

	self.setup.signInGoogle(ctx, t)
	spec := &sdk.SidecarCloudSpec{Cloud: sidecar.CloudGcp, Kind: sidecar.CloudKindAgentsEnclave,
		Region: userEnc5GcpRegion, Size: due27Shape, Name: due27Enclave}
	// the first ask begins the read of the image's release, and offers nothing until it is in
	awaitPassiveVaultT3(t, ctx, "the release of the enclaves' image", func(ctx context.Context) (bool, error) {
		_, err := userEnc5Answer(ctx, t, self.setup, "plan the machine", func(callback connect.ApiCallback[*sdk.SidecarCloudPlan]) {
			self.setup.app.CloudSetup().Plan(spec, callback)
		})
		if userEnc5Code(err) == sidecar.CloudCodeNotReleased {
			return false, nil
		}
		return err == nil, err
	})
	plan := self.setup.plan(ctx, t, spec)
	if plan.MachineType != due27Machine {
		t.Fatalf("the plan is for a %s", plan.MachineType)
	}
	create := self.setup.create(ctx, t, plan.PlanId)
	live, cancel := create.live(ctx)
	defer cancel()
	self.approve(live, t)
	guest := self.boot(ctx, t, create, system, model)
	if resource := create.running(ctx, t); resource.SidecarId.String() != guest.id().String() {
		t.Fatalf("the app shows %s running, and build1 is %s", resource.SidecarId, guest.id())
	}
	guest.await(ctx, t)
	// The invite the machine enrolled by is api's own to mint and to take.
	for _, body := range []string{"api response body", "api request body"} {
		if err := self.closing.currentCapture().ExpectCredential("cloud_invite", sidecartest.PrivacyClassHandler, body); err != nil {
			t.Fatal(err)
		}
	}
	// One machine, whatever the create asked twice.
	self.closing.Effects().Did(due27Vm, "instance:"+guest.instance)
	self.closing.Effects().Read(due27Vm, func(context.Context) ([]string, error) {
		return slices.DeleteFunc(self.gcp.Resources(), func(resource string) bool { return !strings.HasPrefix(resource, "instance:") }), nil
	})

	// Her laptop reaches it by a key it registers and the relay carries its session.
	registerUserBot5DaemonKey(ctx, t, core)
	// build1 lets in no key it has not read of yet, and nothing tells it of this one before the dial
	syncUserBot5(ctx, t, core, guest.device.Sidecar())
	relay := &userTeeRelay{ctx: ctx, binding: guest.binding, phoneId: core.Identity().SidecarId, enclave: guest.id()}
	core.UseEnclaveSshDialForTest(t, relay.dial)
	if err := desk.view.Manage(due27Harness); err != nil {
		t.Fatalf("open %s in Dana's app: %v, relayed %s", due27Harness, err, relay.told())
	}
	return guest
}

// Dana reads the launch on her phone and approves it there.
func (self *due27Cloud) approve(ctx context.Context, t testing.TB) {
	t.Helper()
	approvals := self.mobile.app.GetApprovals()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		if err := self.record.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		pending := approvals.GetPending()
		for i := range pending.Len() {
			item := pending.Get(i)
			if item.Kind != sdk.SidecarApprovalKindRequest || item.ApprovalId == nil {
				continue
			}
			if item.Refused != "" || item.Uses != 1 || !strings.Contains(item.Text, "Create enclave "+due27Enclave+", stack ") ||
				!strings.Contains(item.Text, due27Machine) || !strings.Contains(item.Text, "billed by your cloud") || !strings.Contains(item.Text, userEnc5GcpRegion) {
				t.Fatalf("Dana's phone shows %s, %d uses, refused %q: %s", item.Action, item.Uses, item.Refused, item.Text)
			}
			due26Showed(self.closing, due26Phone, due26CardView, item.Text, "Create enclave "+due27Enclave)
			s12SdkResult(ctx, t, "approve build1 on the phone", func(callback sdk.SidecarResultCallback) {
				userDecideShown(approvals, item, sdk.SidecarDecisionApprove, callback)
			})
			if err := self.phoneRecord.Flush(ctx); err != nil {
				t.Fatal(err)
			}
			if err := self.gate.Inbox().Poll(ctx); err != nil {
				t.Fatal(err)
			}
			return
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("Dana's phone shows no launch: %v", context.Cause(ctx))
		}
	}
}

// build1's guest: the image's processes on one of Google's machines.
type due27Guest struct {
	world     *World
	system    *due27System
	model     *computetest.ScriptedModel
	bootstrap *protocol.EnclaveBootstrap
	enclaveId sidecar.Id
	instance  string
	console   func(instance string, text string) error
	device    *sidecart3.T3Sidecar
	boot      *sidecar.EnclaveGuestCloud
	firewall  *sidecar.EnclaveHostFirewall
	egress    *sidecar.EnclaveEgressPlan
	// set before the guest serves, and read after it does
	binding *sidecar.EnclaveSshBinding
	replica *sidecar.MemberReplica
	// reads Dana's settings of build1, as the guest may
	settings func(context.Context) (*sidecar.EnclaveDaemonSponsorSettings, error)
	// ends what keeps the network's mode, once it runs
	unfollow func()

	sidecarId sidecar.Id
	served    chan struct{}
	// closed once the boot ended, with why in ended
	done  chan struct{}
	ended error
	// where it stood on the network's log as a failed test stopped it
	stood string
	stop  func()
}

// Boots the machine Google made for the create, with the metadata Google gives it.
func (self *due27Cloud) boot(ctx context.Context, t testing.TB, create *userEnc5Create, system *due27System, model *computetest.ScriptedModel) *due27Guest {
	t.Helper()
	stackId := userEnc5Id(t, create.stack)
	self.awaitStartup(ctx, t, sidecar.CloudGcp, stackId, "")
	guest := &due27Guest{world: self.world, system: system, model: model, instance: userEnc5Instance(stackId), console: self.gcp.WriteSerial,
		bootstrap: &protocol.EnclaveBootstrap{}, served: make(chan struct{}), done: make(chan struct{}),
		firewall: sidecar.NewEnclaveHostFirewall(&sidecar.EnclaveHostFirewallArgs{System: &enclaveRoomFirewall{}})}
	attributes := self.gcp.InstanceMetadata(guest.instance)
	bootstrap, err := base64.RawURLEncoding.DecodeString(attributes["ur-bootstrap"])
	if err != nil || len(bootstrap) == 0 {
		t.Fatalf("build1's machine holds no bootstrap: %v", err)
	}
	if err := proto.Unmarshal(bootstrap, guest.bootstrap); err != nil {
		t.Fatal(err)
	}
	if guest.enclaveId, err = sidecar.IdFromBytes(guest.bootstrap.GetEnclaveId()); err != nil {
		t.Fatal(err)
	}
	digest := sidecar.EnclaveBootstrapSha256(bootstrap)
	vm, err := self.enclaves.provider.CreateVm(ctx, &computeservice.ComputeVmSpec{EnclaveId: guest.enclaveId, Incarnation: guest.bootstrap.GetIncarnation(),
		ShapeId: due27Shape, ImageVersion: self.enclaves.image.Version, Bootstrap: bootstrap, BootstrapSha256: digest[:]})
	if err != nil {
		t.Fatalf("start build1's machine: %v", err)
	}
	machine, err := self.enclaves.provider.Guest(vm.VmId)
	if err != nil {
		t.Fatal(err)
	}

	settings := sidecar.DefaultSidecarSettings()
	settings.Attest.FetchBaseUrls = nil
	settings.Enclave.ReadinessPollInterval = 200 * time.Millisecond
	if err := settings.Harness.ReserveEnclaveProfile(); err != nil {
		t.Fatal(err)
	}
	t3 := self.world.T3()
	if guest.device, err = sidecart3.StartT3Sidecar(t3.Context(), t3.Net(), "build1-vm", t3.Api(), t3.Exchange(), settings); err != nil {
		t.Fatal(err)
	}
	guest.boot, err = sidecar.NewEnclaveGuestCloud(&sidecar.EnclaveGuestCloudArgs{
		Launch: &sidecar.EnclaveCloudMetadata{Cloud: sidecar.EnclaveProviderGcp,
			Client: &http.Client{Transport: &userEnc6Metadata{cloud: sidecar.CloudGcp, attributes: attributes, flavors: 1}}},
		Quoter: userTeeEnclaveQuoter{machine: machine}, Firewall: guest.firewall, TunInterface: enclaveWorldTun,
		Console: func(framed []byte) error { return guest.console(guest.instance, string(framed)) },
		Enroll:  guest.enroll,
		Serve: func(_ context.Context, server *sidecar.EnclaveSettingsServer) error {
			_, err := guest.device.Sidecar().AddComponent(server)
			return err
		},
		Current: func(ctx context.Context) error {
			return guest.device.Sidecar().CheckEnclaveCloudAdmission(ctx, guest.bootstrap, guest.id())
		},
		// an agents' enclave keeps nothing on a disk of its own
		MountDataDisk: func(context.Context, *protocol.EnclaveBootstrap) error { return nil },
		Join:          guest.join,
	})
	if err != nil {
		guest.device.Close()
		t.Fatal(err)
	}
	running, cancel := context.WithCancel(t3.Context())
	go func() {
		defer close(guest.done)
		guest.ended = guest.boot.Boot(running)
	}()
	guest.stop = sync.OnceFunc(func() {
		if t.Failed() {
			// why it stands where it does, asked while it still follows
			guest.stood = guest.follows(running)
		}
		cancel()
		<-guest.done
		if guest.replica != nil {
			guest.replica.Close()
		}
		guest.device.Close()
	})
	userVariantCleanup(t, guest.stop)
	laptop := self.network.Owner().Name
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("build1 logged:\n%s", guest.log())
			t.Logf("%s logged of keys:\n%s", laptop, strings.Join(due27Logged(guest.world, laptop, "[gkm]"), "\n"))
		}
	})
	return guest
}

// The guest's own sidecar, which it draws as it enrolls.
func (self *due27Guest) id() sidecar.Id {
	if identity := self.device.Sidecar().Identity(); identity != nil {
		return identity.SidecarId
	}
	return sidecar.Id{}
}

// Waits until build1 serves its agents with the network its settings give it,
// or its boot ended.
func (self *due27Guest) await(ctx context.Context, t testing.TB) {
	t.Helper()
	select {
	case <-self.served:
	case <-self.done:
		t.Fatalf("build1's boot ended: %v", self.ended)
	case <-ctx.Done():
		t.Fatalf("build1 does not serve: %v", ctx.Err())
	}
	awaitPassiveVaultT3(t, ctx, "build1's network", func(context.Context) (bool, error) {
		applied, ok := self.egress.Applied()
		return ok && applied.Mode == sidecar.EnclaveEgressAuto, nil
	})
}

// What a device logged under these heads, its newest 40 lines.
func due27Logged(world *World, name string, heads ...string) []string {
	lines := []string{}
	for _, body := range world.T3().Net().Capture().Bodies(sidecartest.PrivacyClassLog, "sidecar "+name) {
		line := strings.TrimSpace(string(body))
		if slices.ContainsFunc(heads, func(head string) bool { return strings.Contains(line, head) }) {
			lines = append(lines, line)
		}
	}
	return lines[max(0, len(lines)-40):]
}

// What build1 logged of its Harness, SSH and boot, and of the network's log and
// keys, which it needs before it takes Dana's settings, and how its boot ended.
func (self *due27Guest) log() string {
	lines := append(due27Logged(self.world, self.device.Name, "[config]", "[gkm]"), due27Logged(self.world, self.device.Name, "[harness]", "[ssh]", "[enclave]")...)
	select {
	case <-self.done:
		lines = append(lines, self.stood)
		lines = append(lines, fmt.Sprintf("the boot ended: %v", self.ended))
	default:
	}
	return strings.Join(lines, "\n")
}

// Where build1 stands on the network's log, with what one more read of it answers.
func (self *due27Guest) follows(ctx context.Context) string {
	follower := self.device.Sidecar().ConfigFollower()
	if follower == nil {
		return "it follows no log"
	}
	var err error
	if client := follower.Client(); client != nil {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		err = client.CatchUp(ctx)
	}
	status := follower.Status()
	return fmt.Sprintf("it follows the network's log as %s (%s), admitted %t, the next read: %v", status.State, status.Reason, self.device.Sidecar().Admitted(), err)
}

// Enrolls the guest with the keys its evidence bound, follows the network's log
// and writes the boot line Dana's laptop matches the evidence to.
func (self *due27Guest) enroll(ctx context.Context, credential *sidecar.SidecarEnrollCredential) error {
	if err := self.device.EnrollOnline(ctx, credential); err != nil {
		return err
	}
	core := self.device.Sidecar()
	replica, err := core.OpenMemberReplica(ctx)
	if err != nil {
		return fmt.Errorf("follow the network's log: %w", err)
	}
	self.replica = replica
	if err := core.SetInferLocalEngine(self.model); err != nil {
		return err
	}
	safety, err := core.SafetyNumber()
	if err != nil {
		return err
	}
	id := self.id()
	return self.console(self.instance, fmt.Sprintf("ur-cloud-v1 boot sidecar_id=%x safety=%s\n", id[:], safety))
}

// Joins and serves until the guest stops, as the image's daemon does.
func (self *due27Guest) join(ctx context.Context, joined *sidecar.EnclaveGuestJoined) error {
	core := self.device.Sidecar()
	egress, err := sidecar.NewEnclaveEgressPlan(&sidecar.EnclaveEgressPlanArgs{Tun: &par15RoomEdge{}, Firewall: self.firewall})
	if err != nil {
		return err
	}
	self.egress = egress
	remove, err := core.InstallWebFetchEnclaveEgress(egress)
	if err != nil {
		return err
	}
	defer remove()
	binding, err := core.NewEnclaveSshBinding(ctx, self.boot, joined)
	if err != nil {
		return err
	}
	defer binding.Close()
	self.binding = binding
	if self.settings, err = core.EnclaveDaemonSponsorReader(self.enclaveId, joined.SidecarId); err != nil {
		return err
	}
	self.unfollow = func() {}
	defer func() { self.unfollow() }()
	settings := sidecar.DefaultEnclaveDaemonSettings()
	settings.LivenessInterval, settings.ReadinessPollInterval = time.Second, 200*time.Millisecond
	daemon, err := sidecar.NewEnclaveDaemon(&sidecar.EnclaveDaemonArgs{
		Joined: joined, Formats: sidecar.DefaultEnclaveFormatSettings(), Settings: settings, OwnerOperated: true,
		JoinNetwork: func(joining context.Context) (netip.Addr, error) { return self.joinNetwork(joining, ctx) }, Quote: self.boot.Evidence, AuthorizeEvidence: core.EnclaveEvidencePeer, Logout: core.Logout,
		AttachEvidence: func(evidence *sidecar.EnclaveEvidenceServer) (func(), error) { return core.AddComponent(evidence) },
		Agents:         self.agents(joined),
	})
	if err != nil {
		return err
	}
	return daemon.Run(ctx)
}

// Claims the guest's address with its network closed, and from then on until
// life ends keeps the network to the mode of Dana's settings.
func (self *due27Guest) joinNetwork(ctx, life context.Context) (netip.Addr, error) {
	core := self.device.Sidecar()
	follower := core.ConfigFollower()
	client, err := follower.WaitStanding(ctx)
	if err != nil {
		return netip.Addr{}, err
	}
	filer, err := sidecar.NewBridgeFiler(&sidecar.BridgeFilerArgs{Sidecar: core, Config: client, Heads: follower.Heads(), AclLocal: follower.AclLocal})
	if err != nil {
		return netip.Addr{}, err
	}
	filing, err := filer.ClaimAddress(ctx, &sidecar.BridgeFileOrigin{Act: sidecar.SidecarActUnconfirmed}, netip.Addr{})
	if err != nil {
		return netip.Addr{}, err
	}
	if err := self.egress.Apply(ctx, &sidecar.EnclaveEgressState{Mode: sidecar.EnclaveEgressNone}); err != nil {
		return netip.Addr{}, err
	}
	following, err := sidecar.NewEnclaveEgressFollower(&sidecar.EnclaveEgressFollowerArgs{
		EnclaveId: self.enclaveId, IncarnationId: core.Identity().SidecarId, Specs: filer.EgressSpecs, Plan: self.egress,
		File: func(ctx context.Context) (*sidecar.EnclaveSettingsFile, error) {
			read, err := self.settings(ctx)
			if err != nil {
				return nil, err
			}
			return read.Enclave, nil
		},
	})
	if err != nil {
		return netip.Addr{}, err
	}
	life, cancel := context.WithCancel(life)
	done := make(chan struct{})
	go func() {
		defer close(done)
		following.Run(life)
	}()
	self.unfollow = func() {
		cancel()
		<-done
	}
	return filing.Address, nil
}

// The agents' role: the registered host key, SSH, the container and the Harness.
func (self *due27Guest) agents(joined *sidecar.EnclaveGuestJoined) *sidecar.EnclaveDaemonAgents {
	core := self.device.Sidecar()
	hostKey := ed25519.PrivateKey(bytes.Clone(joined.SshHostKey))
	return &sidecar.EnclaveDaemonAgents{
		ReadSettings: self.settings,
		RegisterHostKey: func(ctx context.Context, public ed25519.PublicKey) error {
			return core.RegisterEnclaveHostKey(ctx, self.enclaveId, joined.SidecarId, public)
		},
		StartSSH: func(ctx context.Context, _ netip.Addr, _ *sidecar.EnclaveHostKeySigner) (*sidecar.EnclaveDaemonService, error) {
			return self.binding.Start(ctx, hostKey)
		},
		StartHarness: self.startHarness, TakeOverCards: self.binding.TakeOverCards,
	}
}

// Starts the agents' container and gives it to the Harness, then lets Dana's devices in.
func (self *due27Guest) startHarness(ctx context.Context, _ netip.Addr, read func(context.Context) (*sidecar.EnclaveDaemonSponsorSettings, error)) (*sidecar.EnclaveDaemonService, error) {
	settings := sidecar.DefaultEnclaveContainerSettings()
	// No user namespace here: the container's root is the runner's own user.
	settings.Agents.UidBase, settings.Agents.UidCount = uint32(os.Getuid()), 1
	container, err := sidecar.NewEnclaveContainer(&sidecar.EnclaveContainerArgs{
		Settings: settings, Role: sidecar.EnclaveContainerRoleAgents, System: self.system, Firewall: self.system,
	})
	if err != nil {
		return nil, fmt.Errorf("plan build1's container: %w", err)
	}
	if err := container.Start(ctx); err != nil {
		return nil, fmt.Errorf("start build1's container: %w", err)
	}
	stop := sync.OnceFunc(func() {
		stopping, cancel := context.WithTimeout(context.Background(), settings.StopTimeout)
		defer cancel()
		container.Stop(stopping)
	})
	supervisor, err := container.SupervisorDone()
	if err != nil {
		stop()
		return nil, err
	}
	service, err := self.binding.StartHarness(ctx, container, read, func() {})
	if err != nil {
		stop()
		return nil, fmt.Errorf("start build1's Harness: %w", err)
	}
	if err := self.binding.Enable(); err != nil {
		service.Close()
		stop()
		return nil, fmt.Errorf("open build1 to Dana's devices: %w", err)
	}
	close(self.served)
	return &sidecar.EnclaveDaemonService{Done: service.Done, Dependencies: append([]<-chan struct{}{supervisor}, service.Dependencies...),
		Close: func() {
			self.binding.Close()
			service.Close()
			stop()
		}}, nil
}
