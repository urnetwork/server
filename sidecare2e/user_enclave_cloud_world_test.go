//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Sam's cloud for ENC-5 and ENC-6: his phone's app and his laptop's daemon, each running the real setup wizard over the
// real Google Cloud and AWS adapters, against sidecartest's fake clouds. A test plays the person at the browser and the
// VM that boots: the VM is a device of its own that enrolls with the invite its cloud handed it and writes its boot line
// to its serial console. Nothing else stands in for a product part.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Sam's Google Cloud project, his app's sign-in client, and the release's AWS template, all synthetic.
const (
	userEnc5Project       = "sam-home-project"
	userEnc5ProjectNumber = "210987654321"
	userEnc5OauthClient   = "sam-app.apps.gcp.example"
	userEnc5Template      = "https://templates.example/ur-cloud/v1/cloud_aws_stack.json"
	// the release's template of a further device's own stack on AWS
	userEnc5DeviceTemplate = "https://templates.example/ur-cloud/v1/cloud_aws_device.json"
	userEnc5GcpRegion      = "us-central1"
	userEnc5AwsRegion      = "us-east-2"
)

// The release's AWS list prices the fixture publishes, in nano-USD an hour.
const (
	userEnc5AwsSmallNanoUsd = 86_400_000
	userEnc5AwsLargeNanoUsd = 172_800_000
	userEnc5AwsDiskNanoUsd  = 109_589
	// a public address, by the hour
	userEnc5AwsAddressNanoUsd = 5_000_000
)

// The code a cloud refusal carries, wherever its error or result passed through.
var userEnc5CodePattern = regexp.MustCompile(`CLOUD_[A-Z_]+`)

// The refusal's code, "" for none.
func userEnc5Code(err error) string {
	if err == nil {
		return ""
	}
	return userEnc5CodePattern.FindString(err.Error())
}

// The wizard's clock on Sam's devices: real time, moved on by what a test skips, so an invite's fifteen minutes or a
// sign-in's ten need not be lived.
type userEnc5Clock struct {
	ahead atomic.Int64
}

// Real time plus what was skipped.
func (self *userEnc5Clock) Now() time.Time {
	return time.Now().Add(time.Duration(self.ahead.Load()))
}

// A real wait.
func (self *userEnc5Clock) After(timeout time.Duration) <-chan time.Time {
	return sidecar.RealClock{}.After(timeout)
}

// A real timer.
func (self *userEnc5Clock) AfterFunc(timeout time.Duration, function func()) (stop func() bool) {
	return sidecar.RealClock{}.AfterFunc(timeout, function)
}

// Moves the clock on.
func (self *userEnc5Clock) Skip(duration time.Duration) {
	self.ahead.Add(int64(duration))
}

// Sam, his clouds, his network and the devices he manages them from.
type userEnc5Sam struct {
	world   *World
	space   *sdk.NetworkSpace
	network *WorldNetwork
	// his own vault, which keeps his stacks and his enclaves' settings
	vaultId sidecar.Id
	gcp     *sidecartest.FakeGcp
	aws     *sidecartest.FakeAws
	clock   *userEnc5Clock
	// the network is a Community one whose content is still in the hosted store (AddNetworkBeforeMove)
	before bool
	// the scheduled run, whose chaos adds an outage; nil for none
	stock *userParStock
	// what his steps did, for the case's close (user_enclave_cloud_close_test.go)
	notes *userEnc5Notes

	stateLock sync.Mutex
	// the text of each invite a VM read, a secret nothing but the VM's cloud may hold
	invites []string
	// every answer an app or a control session was given, scanned at the end
	answers bytes.Buffer
	// the newest create or resume of each stack, by its id
	creates map[string]*userEnc5Create
}

// What adjusts Sam's devices past the two clouds: ENC-6's enclaves; nil for none.
type userEnc5Adjust func(name string, settings *sidecar.SidecarSettings)

// Sam's network with one owner's device, his laptop, whose adapters reach the fake clouds. before joins the network as
// one whose content is still in the hosted store (AddNetworkBeforeMove).
func newUserEnc5Sam(ctx context.Context, t testing.TB, world *World, space *sdk.NetworkSpace, name string, before bool, adjust userEnc5Adjust) *userEnc5Sam {
	t.Helper()
	return newUserEnc5SamWith(ctx, t, world, space, name, 1, before, adjust)
}

// As newUserEnc5Sam, with that many computers of his, his laptop the first.
func newUserEnc5SamWith(ctx context.Context, t testing.TB, world *World, space *sdk.NetworkSpace, name string, computerCount int, before bool, adjust userEnc5Adjust) *userEnc5Sam {
	t.Helper()
	sam := newUserEnc5Clouds(world, space)
	sam.before = before
	add := world.AddNetwork
	if before {
		add = world.AddNetworkBeforeMove
	}
	network, err := add(ctx, name, computerCount, func(name string, settings *sidecar.SidecarSettings) {
		sam.configure(settings)
		if adjust != nil {
			adjust(name, settings)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	sam.notes.admit(network.Owner().Sidecar().Identity().SidecarId, "laptop")
	for range network.Clients[1:] {
		// the network's first device admitted each further one as the network was made
		sam.notes.sign("sidecar_admit", "laptop")
	}
	sam.join(ctx, t, network)
	return sam
}

// A person with an account at each fake cloud and no network yet.
func newUserEnc5Clouds(world *World, space *sdk.NetworkSpace) *userEnc5Sam {
	sam := &userEnc5Sam{
		world: world, space: space, clock: &userEnc5Clock{}, creates: map[string]*userEnc5Create{}, notes: newUserEnc5Notes(),
		gcp: sidecartest.NewFakeGcp(&sidecartest.FakeGcpArgs{
			Project: userEnc5Project, ProjectNumber: userEnc5ProjectNumber, OauthClientId: userEnc5OauthClient, Clock: sidecar.RealClock{},
		}),
		aws: sidecartest.NewFakeAws(time.Now, userEnc5Template),
	}
	sam.aws.SetDeviceTemplateUrl(userEnc5DeviceTemplate)
	return sam
}

// Makes network theirs, its first device a computer of theirs, and gives them the vault that keeps their stacks.
func (self *userEnc5Sam) join(ctx context.Context, t testing.TB, network *WorldNetwork) {
	t.Helper()
	vaultId, err := createWorldMemberVault(ctx, network)
	if err != nil {
		t.Fatal(err)
	}
	self.network, self.vaultId = network, vaultId
	awaitWorldRepoKeys(t, ctx, self.world, network, vaultId)
}

// Points a device's wizard and its removal of a revoked device's cloud access at the fake clouds, as a release's
// settings point them at the real ones.
func (self *userEnc5Sam) configure(settings *sidecar.SidecarSettings) {
	cloud := settings.Cloud
	cloud.Gcp.OauthClientId = userEnc5OauthClient
	cloud.Gcp.OauthIssuer = sidecartest.FakeGcpOauthIssuer
	cloud.Gcp.KindImages = map[string]string{
		sidecar.CloudKindIndexer:        "projects/ur-images-test/global/images/family/ur-indexer",
		sidecar.CloudKindIndexerEnclave: "projects/ur-images-test/global/images/family/ur-enclave",
		sidecar.CloudKindAgentsEnclave:  "projects/ur-images-test/global/images/family/ur-enclave",
	}
	cloud.Gcp.OperationPollInterval = time.Millisecond
	cloud.Clouds[sidecar.CloudGcp].EndpointUrls = self.gcp.EndpointUrls()
	cloud.Clouds[sidecar.CloudAws].EndpointUrls = self.aws.EndpointUrls()
	cloud.Aws.TemplateUrl = userEnc5Template
	cloud.Aws.DeviceTemplateUrl = userEnc5DeviceTemplate
	cloud.Aws.StopPollInterval = 200 * time.Millisecond
	cloud.Aws.PriceTable = sidecar.CloudPriceTable{
		Date: "2026-12-01",
		VmNanoUsdPerHour: map[string]map[string]int64{userEnc5AwsRegion: {
			"m6a.large": userEnc5AwsSmallNanoUsd, "m6a.xlarge": userEnc5AwsLargeNanoUsd,
		}},
		DiskGibNanoUsdPerHour: map[string]int64{userEnc5AwsRegion: userEnc5AwsDiskNanoUsd},
		AddressNanoUsdPerHour: map[string]int64{userEnc5AwsRegion: userEnc5AwsAddressNanoUsd},
	}
	cloud.ConsolePollInterval = 200 * time.Millisecond
	cloud.SetTransportsForTest(self.gcp.Transport(), self.gcp.MtlsTransport, self.aws.Transport())
	cloud.SetWizardClockForTest(self.clock)
}

// Keeps what an app or a control session was answered, for the scan at the end.
func (self *userEnc5Sam) hear(value any) {
	data, err := json.Marshal(value)
	if err != nil {
		data = fmt.Appendf(nil, "%+v", value)
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.answers.Write(data)
	self.answers.WriteByte('\n')
}

// Under chaos, takes down once the store that keeps the records of Sam's machines, and goes on when each device reads them
// again.
func (self *userEnc5Sam) outage(ctx context.Context, t testing.TB, devices ...*userEnc5Device) {
	t.Helper()
	if self.stock == nil || !self.stock.chaos || self.stock.cuts != 0 {
		return
	}
	block := self.world.Block(WorldBlockEvs)
	runCount := block.RunCount()
	if err := self.world.Stop(WorldBlockEvs); err != nil {
		t.Fatal(err)
	}
	if err := self.world.Start(WorldBlockEvs); err != nil {
		t.Fatal(err)
	}
	if block.RunCount() != runCount+1 {
		t.Fatalf("the store ran %d times across its outage", block.RunCount()-runCount)
	}
	for _, device := range devices {
		device.awaitVault(ctx, t)
	}
	self.stock.cuts++
}

// One device Sam sets his clouds up from: an app, on its own local core (the phone) or over a daemon's control session
// (the laptop).
type userEnc5Device struct {
	sam     *userEnc5Sam
	name    string
	app     *sdk.Sidecar
	core    *sidecar.Sidecar
	browser *userEnc5Browser
	// the phone whose app this is, nil for the laptop
	phone *userSdkPhone
	// the laptop daemon's socket, "" for the phone
	socket string
	// the laptop core's approvals, nil for the phone, whose app's are used
	approvals *sdk.SidecarApprovals
}

// Sam's phone, enrolled in his network and approved from his laptop.
func (self *userEnc5Sam) openPhone(ctx context.Context, t testing.TB, adjust userEnc5Adjust) *userEnc5Device {
	t.Helper()
	root := session.NewByJwt(self.network.NetworkId, self.network.OwnerUserId, "sam", false, false).Testing_Sign()
	device := &userEnc5Device{sam: self, name: "phone", browser: &userEnc5Browser{sam: self}}
	device.phone = openUserSdkPhoneWithApp(ctx, t, self.space, root, func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
		t.Helper()
		app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, phone.presence, phone.settings,
			func(settings *sidecar.SidecarSettings) {
				self.configure(settings)
				if adjust != nil {
					adjust("phone", settings)
				}
			})
		if err != nil {
			t.Fatalf("open Sam's app: %v", err)
		}
		hearCaseApp(t, app)
		app.SetConnectHost(device.browser)
		return app
	}, sdk.SidecarComponentEvs)
	device.app, device.core = device.phone.app, device.phone.app.Core()
	userFindAdmitPhone(ctx, t, self.network.Owner(), device.app)
	self.notes.admit(device.core.Identity().SidecarId, device.name)
	self.notes.sign("sidecar_admit", "laptop")
	device.awaitVault(ctx, t)
	return device
}

// Closes the phone's app as the system does, and opens it again on the same storage and keychain. held is called once
// the app is closing, to let go of what it waits for: a step it interrupts goes no further.
func (self *userEnc5Device) reopen(ctx context.Context, t testing.TB, held func()) {
	t.Helper()
	self.app.Close()
	if held != nil {
		held()
	}
	if err := self.app.CloseAndWait(ctx); err != nil {
		t.Fatalf("close Sam's app: %v", err)
	}
	self.phone.app = nil
	app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, self.phone.space, self.phone.keyStore, self.phone.presence, self.phone.settings, self.sam.configure)
	if err != nil {
		t.Fatalf("open Sam's app again: %v", err)
	}
	hearCaseApp(t, app)
	app.SetConnectHost(self.browser)
	self.phone.app, self.app, self.core = app, app, app.Core()
	awaitUserSdkState(ctx, t, app, sidecar.SidecarStateOnline, "")
	if _, err := self.core.ConfigFollower().WaitStanding(ctx); err != nil {
		t.Fatalf("the reopened app's configuration does not stand: %v", err)
	}
	self.awaitVault(ctx, t)
}

// Sam's laptop, the network owner's device, its daemon serving the cloud methods as ur's does.
func (self *userEnc5Sam) openLaptop(ctx context.Context, t testing.TB) *userEnc5Device {
	t.Helper()
	return self.openComputer(ctx, t, self.network.Owner(), "laptop")
}

// The computer device is, its daemon and the app on it, called name.
func (self *userEnc5Sam) openComputer(ctx context.Context, t testing.TB, computer *sidecart3.T3Device, name string) *userEnc5Device {
	t.Helper()
	directory, err := os.MkdirTemp("", "enc5-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	instance := "sam-" + name
	core := computer.Sidecar()
	socket := filepath.Join(directory, sidecar.DaemonAppGroupSocketName(instance))
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: instance, StateDirectory: directory, Version: sidecar.Version, SocketPath: socket,
		Local: sidecar.DefaultSidecarSettings().LocalSettings,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	t.Cleanup(func() {
		daemon.Close()
		if err := <-done; err != nil {
			t.Errorf("close the %s's daemon: %v", name, err)
		}
	})
	if err := daemon.AddSidecar(core.Identity().NetworkId, core); err != nil {
		t.Fatal(err)
	}
	// one wizard for the daemon's life, as ur keeps one for each network it hosts
	wizard := sync.OnceValues(func() (*sidecar.CloudWizard, error) { return userEnc5Wizard(core) })
	methods := slices.Concat(sidecar.DaemonCloudMethods(&sidecar.DaemonCloudBackends{
		Wizard: func(*sidecar.Sidecar) (*sidecar.CloudWizard, error) { return wizard() },
	}), sidecar.DaemonStorageMethods(daemon), sidecar.DaemonStorageDesignateMethods(daemon))
	for _, method := range methods {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	settings := sdk.DefaultSidecarSettings()
	settings.Instance, settings.DaemonSocketDir = instance, directory
	app, err := sdk.NewSidecarRemote(nil, settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	device := &userEnc5Device{
		sam: self, name: name, app: app, core: core, socket: socket, browser: &userEnc5Browser{sam: self},
		approvals: sdk.NewSidecarApprovalsForTest(t, core),
	}
	app.SetConnectHost(device.browser)
	self.notes.admit(core.Identity().SidecarId, name)
	device.awaitVault(ctx, t)
	return device
}

// A wizard over both clouds' adapters on core.
func userEnc5Wizard(core *sidecar.Sidecar) (*sidecar.CloudWizard, error) {
	gcp, err := core.NewCloudGcpAdapterOn(nil)
	if err != nil {
		return nil, err
	}
	aws, err := core.NewCloudAwsAdapterOn(nil)
	if err != nil {
		return nil, err
	}
	return core.NewCloudWizardOn(&sidecar.CloudWizardHostArgs{Adapters: map[string]sidecar.CloudAdapter{
		sidecar.CloudGcp: gcp, sidecar.CloudAws: aws,
	}})
}

// Waits until the device reads its member's stack records: a stack nobody made is then unknown, not unreadable.
func (self *userEnc5Device) awaitVault(ctx context.Context, t testing.TB) {
	t.Helper()
	var last error
	waitCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	for {
		_, last = self.resource(waitCtx, t, sdk.NewId())
		if userEnc5Code(last) == sidecar.CloudCodeUnknownStack {
			return
		}
		select {
		case <-time.After(100 * time.Millisecond):
		case <-waitCtx.Done():
			t.Fatalf("Sam's %s does not read his stack records: %v", self.name, last)
		}
	}
}

// One call's one answer, kept for the scan.
func userEnc5Answer[R any](ctx context.Context, t testing.TB, device *userEnc5Device, what string, call func(callback connect.ApiCallback[R])) (R, error) {
	t.Helper()
	callback, answers := connect.NewBlockingApiCallback[R](ctx)
	call(callback)
	select {
	case answer := <-answers:
		device.sam.hear(answer.Result)
		if answer.Error != nil {
			device.sam.hear(answer.Error.Error())
		}
		device.sam.notes.show(device.name, what, userEnc5Text(answer.Result, answer.Error))
		return answer.Result, answer.Error
	case <-ctx.Done():
		t.Fatalf("%s on Sam's %s did not answer: %v", what, device.name, ctx.Err())
		panic("unreachable")
	}
}

// An act that answers a result, its refusal as an error naming the code and the words.
func (self *userEnc5Device) act(ctx context.Context, t testing.TB, what string, call func(setup *sdk.SidecarCloudSetup, callback sdk.SidecarResultCallback)) error {
	t.Helper()
	result, err := userEnc5Answer(ctx, t, self, what, func(callback connect.ApiCallback[*sdk.SidecarResult]) {
		call(self.app.CloudSetup(), callback)
	})
	switch {
	case err != nil:
		return err
	case result == nil:
		return errors.New("no result")
	case !result.Ok:
		return fmt.Errorf("%s: %s", result.Code, result.Message)
	}
	return nil
}

// An act that must succeed.
func (self *userEnc5Device) do(ctx context.Context, t testing.TB, what string, call func(setup *sdk.SidecarCloudSetup, callback sdk.SidecarResultCallback)) {
	t.Helper()
	if err := self.act(ctx, t, what, call); err != nil {
		t.Fatalf("%s on Sam's %s: %v", what, self.name, err)
	}
}

// An act that must be refused with code.
func (self *userEnc5Device) refused(ctx context.Context, t testing.TB, what string, code string, call func(setup *sdk.SidecarCloudSetup, callback sdk.SidecarResultCallback)) error {
	t.Helper()
	err := self.act(ctx, t, what, call)
	if userEnc5Code(err) != code {
		t.Fatalf("%s on Sam's %s answered %v, want %s", what, self.name, err, code)
	}
	self.sam.notes.say(self.name, what, code)
	return err
}

// The stack as the app shows it.
func (self *userEnc5Device) resource(ctx context.Context, t testing.TB, stack *sdk.Id) (*sdk.SidecarCloudResource, error) {
	t.Helper()
	return userEnc5Answer(ctx, t, self, "read a machine", func(callback connect.ApiCallback[*sdk.SidecarCloudResource]) {
		self.app.CloudSetup().Resource(stack, callback)
	})
}

// The stack, read and in state.
func (self *userEnc5Device) requireState(ctx context.Context, t testing.TB, stack *sdk.Id, state string) *sdk.SidecarCloudResource {
	t.Helper()
	resource, err := self.resource(ctx, t, stack)
	if err != nil || resource == nil || resource.State != state {
		t.Fatalf("Sam's %s shows the machine as %+v, %v, want %s", self.name, resource, err, state)
	}
	return resource
}

// Every stack this device manages, by id.
func (self *userEnc5Device) inventory(ctx context.Context, t testing.TB) map[string]*sdk.SidecarCloudResource {
	t.Helper()
	list, err := userEnc5Answer(ctx, t, self, "list the machines", func(callback connect.ApiCallback[*sdk.SidecarCloudResourceList]) {
		self.app.CloudSetup().Status(callback)
	})
	if err != nil || list == nil {
		t.Fatalf("Sam's %s lists no machines: %v", self.name, err)
	}
	found := map[string]*sdk.SidecarCloudResource{}
	for i := range list.Len() {
		resource := list.Get(i)
		found[resource.ResourceId.String()] = resource
	}
	return found
}

// The picker of an open Google sign-in, as Projects answers it.
type userEnc5Picker struct {
	SignInId  *sdk.Id `json:"sign_in_id"`
	ExpiresMs int64   `json:"expires_ms"`
	Projects  []struct {
		Id             string `json:"id"`
		Name           string `json:"name"`
		BillingEnabled *bool  `json:"billing_enabled"`
	} `json:"projects"`
}

// Sam signs in to Google in the browser and sees his projects. The answer holds nothing but the list.
func (self *userEnc5Device) projects(ctx context.Context, t testing.TB) *userEnc5Picker {
	t.Helper()
	answer, err := userEnc5Answer(ctx, t, self, "sign in to Google Cloud", func(callback connect.ApiCallback[*sdk.SidecarBytes]) {
		self.app.CloudSetup().Projects(callback)
	})
	if err != nil || answer == nil || !answer.Ok {
		t.Fatalf("Sam's %s lists no projects: %+v, %v", self.name, answer, err)
	}
	picker := &userEnc5Picker{}
	decoder := json.NewDecoder(bytes.NewReader(answer.Data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(picker); err != nil || picker.SignInId == nil || len(picker.Projects) != 1 ||
		picker.Projects[0].Id != userEnc5Project || picker.Projects[0].BillingEnabled == nil {
		t.Fatalf("the projects the app shows: %s, %v", answer.Data, err)
	}
	self.sam.notes.show(self.name, "the projects", string(answer.Data))
	self.sam.notes.say(self.name, "the projects", userEnc5Project)
	for _, private := range []string{"redirect", "token", "127.0.0.1", "code="} {
		if bytes.Contains(bytes.ToLower(answer.Data), []byte(private)) {
			t.Fatalf("the projects list names the sign-in's %s", private)
		}
	}
	return picker
}

// Sam signs in to Google for a new machine and picks his project.
func (self *userEnc5Device) signInGoogle(ctx context.Context, t testing.TB) {
	t.Helper()
	picker := self.projects(ctx, t)
	self.do(ctx, t, "pick the project", func(setup *sdk.SidecarCloudSetup, callback sdk.SidecarResultCallback) {
		setup.SignInProject(picker.SignInId, userEnc5Project, callback)
	})
}

// What Sam chooses on each cloud.
func userEnc5Spec(cloud string) *sdk.SidecarCloudSpec {
	region := userEnc5GcpRegion
	if cloud == sidecar.CloudAws {
		region = userEnc5AwsRegion
	}
	return &sdk.SidecarCloudSpec{Cloud: cloud, Kind: sidecar.CloudKindIndexer, Region: region, Size: "cpu-2"}
}

// The plan the app shows before Create.
func (self *userEnc5Device) plan(ctx context.Context, t testing.TB, spec *sdk.SidecarCloudSpec) *sdk.SidecarCloudPlan {
	t.Helper()
	plan, err := userEnc5Answer(ctx, t, self, "plan the machine", func(callback connect.ApiCallback[*sdk.SidecarCloudPlan]) {
		self.app.CloudSetup().Plan(spec, callback)
	})
	if err != nil || plan == nil || plan.PlanId == nil || plan.MachineType == "" {
		t.Fatalf("Sam's %s has no plan: %+v, %v", self.name, plan, err)
	}
	return plan
}

// What the app heard of one create.
type userEnc5Create struct {
	device *userEnc5Device
	heard  chan *sdk.SidecarCloudResource
	// the first callback's stack, which the app keeps to resume by
	stack *sdk.Id
	steps []string
	// done once the create failed, its cause the refusal
	over context.Context
	fail context.CancelCauseFunc
}

// A create device hears of, of a stack once one is named.
func newUserEnc5Create(device *userEnc5Device, stack *sdk.Id) *userEnc5Create {
	create := &userEnc5Create{device: device, heard: make(chan *sdk.SidecarCloudResource, 1024), stack: stack}
	create.over, create.fail = context.WithCancelCause(context.Background())
	return create
}

// Keeps each step.
func (self *userEnc5Create) CloudProgress(resource *sdk.SidecarCloudResource) {
	if resource.State == "failed" {
		self.fail(fmt.Errorf("the create on Sam's %s failed: %s %s", self.device.name, resource.Code, resource.Message))
	}
	self.heard <- resource
}

// ctx, done as well once the create failed, so a wait for what the create does next ends with the refusal.
func (self *userEnc5Create) live(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	stop := context.AfterFunc(self.over, func() { cancel(context.Cause(self.over)) })
	return ctx, func() {
		stop()
		cancel(nil)
	}
}

// Makes create the newest one of its stack.
func (self *userEnc5Sam) keepCreate(create *userEnc5Create) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.creates[create.stack.String()] = create
}

// The next step heard.
func (self *userEnc5Create) next(ctx context.Context, t testing.TB) *sdk.SidecarCloudResource {
	t.Helper()
	select {
	case resource := <-self.heard:
		self.device.sam.hear(resource)
		self.device.sam.notes.show(self.device.name, "a machine being made", userEnc5Text(resource, nil))
		if resource.ResourceId != nil && self.stack == nil {
			self.stack = resource.ResourceId
		}
		if resource.ResourceId != nil && resource.ResourceId.String() != self.stack.String() {
			t.Fatalf("the create on Sam's %s changed its machine: %+v", self.device.name, resource)
		}
		if resource.State == "creating" && !slices.Contains(self.steps, resource.Step) {
			self.steps = append(self.steps, resource.Step)
		}
		return resource
	case <-ctx.Done():
		t.Fatalf("the create on Sam's %s stopped telling its steps at %v: %v", self.device.name, self.steps, ctx.Err())
		return nil
	}
}

// The last callback, running or failed.
func (self *userEnc5Create) end(ctx context.Context, t testing.TB) *sdk.SidecarCloudResource {
	t.Helper()
	for {
		if resource := self.next(ctx, t); resource.State != "creating" {
			return resource
		}
	}
}

// The end of a create that must run.
func (self *userEnc5Create) running(ctx context.Context, t testing.TB) *sdk.SidecarCloudResource {
	t.Helper()
	resource := self.end(ctx, t)
	if resource.State != "running" || resource.Code != "" || resource.SidecarId == nil {
		t.Fatalf("the create on Sam's %s ended as %+v after %v", self.device.name, resource, self.steps)
	}
	notes := self.device.sam.notes
	notes.make(resource.Cloud, userEnc5Id(t, self.stack))
	// a machine is an indexer of the network from the moment its setup ends
	notes.sign("indexer_set", self.device.name)
	notes.say(self.device.name, "a machine being made", `"state":"running"`)
	return resource
}

// The end of a create that must be refused with code.
func (self *userEnc5Create) failed(ctx context.Context, t testing.TB, code string) *sdk.SidecarCloudResource {
	t.Helper()
	resource := self.end(ctx, t)
	if resource.State != "failed" || resource.Code != code {
		t.Fatalf("the create on Sam's %s ended as %+v after %v, want %s", self.device.name, resource, self.steps, code)
	}
	self.device.sam.notes.say(self.device.name, "a machine being made", code)
	return resource
}

// Sam confirms a plan. The first callback names the stack.
func (self *userEnc5Device) create(ctx context.Context, t testing.TB, planId *sdk.Id) *userEnc5Create {
	t.Helper()
	create := newUserEnc5Create(self, nil)
	self.app.CloudSetup().Create(planId, create)
	if first := create.next(ctx, t); first.ResourceId == nil || first.State != "creating" {
		t.Fatalf("the create on Sam's %s began with %+v", self.name, first)
	}
	self.sam.keepCreate(create)
	return create
}

// Sam picks up a create by the stack its first callback named.
func (self *userEnc5Device) resume(stack *sdk.Id) *userEnc5Create {
	resumed := newUserEnc5Create(self, stack)
	self.sam.keepCreate(resumed)
	self.app.CloudSetup().Resume(stack, resumed)
	return resumed
}

// Sam at his browser: he signs in to Google and consents, or approves the stack AWS's quick-create page describes and
// takes its Return to the app.
type userEnc5Browser struct {
	sam *userEnc5Sam

	stateLock sync.Mutex
	opened    []string
	// the Return to the app of each stack he approved, by its name, which its outputs page keeps offering
	returns map[string]string
	// what runs once the page did its work and before its answer reaches the app
	before func()
}

// The name of the stack a console page is about: a machine's, or one device's own beside it.
var userEnc5StackName = regexp.MustCompile(`ur-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}(-[0-9a-f]{16})?`)

// Runs one page. Google's redirect goes to the device's own loopback, and AWS's link comes back as the answer.
func (self *userEnc5Browser) Open(requestJson string) (string, error) {
	request := &struct {
		Url string `json:"url"`
	}{}
	if err := json.Unmarshal([]byte(requestJson), request); err != nil {
		return "", err
	}
	self.stateLock.Lock()
	self.opened = append(self.opened, request.Url)
	before := self.before
	self.stateLock.Unlock()
	answer, err := self.answer(request.Url)
	if err == nil && before != nil {
		before()
	}
	return answer, err
}

// The page's work.
func (self *userEnc5Browser) answer(page string) (string, error) {
	if !strings.Contains(page, "console.aws.amazon.com") {
		redirect, err := self.sam.gcp.Approve(page)
		if err != nil {
			return "", err
		}
		response, err := http.Get(redirect)
		if err != nil {
			return "", err
		}
		return "", response.Body.Close()
	}
	name := userEnc5StackName.FindString(page)
	self.stateLock.Lock()
	kept := self.returns[name]
	self.stateLock.Unlock()
	if kept != "" {
		// the stack stands already: the console says so, and its outputs offer the same link
		return kept, nil
	}
	link, err := self.sam.aws.ApproveQuickCreate(page)
	if err != nil {
		return "", err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.returns == nil {
		self.returns = map[string]string{}
	}
	self.returns[name] = link
	return link, nil
}

// Android's token call, which cloud setup never makes.
func (self *userEnc5Browser) Authorize(requestJson string) (string, error) {
	return "", errors.New("cloud setup asked for an access token")
}

// How many pages were opened.
func (self *userEnc5Browser) count() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.opened)
}

// Sets what runs before each page's answer reaches the app; nil for nothing.
func (self *userEnc5Browser) setBefore(before func()) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.before = before
}

// The core's form of an sdk id.
func userEnc5Id(t testing.TB, id *sdk.Id) sidecar.Id {
	t.Helper()
	parsed, err := sidecar.ParseId(id.String())
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

// The name Google Cloud's VM of the stack carries.
func userEnc5Instance(stackId sidecar.Id) string {
	return "ur-" + hex.EncodeToString(stackId[:])
}

// What the stack's cloud hands its VM as it starts: the invite, "" while the cloud holds no such VM.
func (self *userEnc5Sam) startup(cloud string, stackId sidecar.Id) string {
	if cloud == sidecar.CloudAws {
		data, _ := self.aws.UserData(stackId)
		return data
	}
	return self.gcp.InstanceMetadata(userEnc5Instance(stackId))["ur-invite"]
}

// Waits for the stack's VM and what it starts with, other than a value already read.
func (self *userEnc5Sam) awaitStartup(ctx context.Context, t testing.TB, cloud string, stackId sidecar.Id, already string) string {
	t.Helper()
	self.stateLock.Lock()
	create := self.creates[stackId.String()]
	self.stateLock.Unlock()
	if create != nil {
		live, cancel := create.live(ctx)
		defer cancel()
		ctx = live
	}
	for {
		if text := self.startup(cloud, stackId); text != "" && text != already {
			func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				if !slices.Contains(self.invites, text) {
					self.invites = append(self.invites, text)
				}
			}()
			return text
		}
		select {
		case <-time.After(50 * time.Millisecond):
		case <-ctx.Done():
			t.Fatalf("%s started no VM of the stack with an invite: %v", cloud, context.Cause(ctx))
		}
	}
}

// The credential an invite is: its bearer and the network's anchor beside it.
func userEnc5Credential(invite string) (*sidecar.SidecarEnrollCredential, error) {
	bearer, encoded, found := strings.Cut(strings.TrimSpace(invite), "#")
	if !found || bearer == "" {
		return nil, errors.New("the VM's startup data holds no invite")
	}
	data, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return nil, errors.New("the invite's bundle does not decode")
	}
	bundle := &protocol.AuthKeyBundle{}
	if err := proto.Unmarshal(data, bundle); err != nil || bundle.GetHead() == nil {
		return nil, errors.New("the invite's bundle does not decode")
	}
	return &sidecar.SidecarEnrollCredential{AuthKey: bearer, Anchor: &sidecar.SidecarEnrollAnchor{
		GenesisSha256: bytes.Clone(bundle.GetGenesisSha256()), HeadVersion: bundle.GetHead().GetVersion(),
		HeadChain: bytes.Clone(bundle.GetHead().GetChain()),
	}}, nil
}

// The VM of a stack: the device URnetwork's image runs in it.
type userEnc5Vm struct {
	device *sidecart3.T3Sidecar
	id     sidecar.Id
	safety string
}

// The stack's VM starts: its device enrolls with the invite and writes its boot line to the VM's serial console.
func (self *userEnc5Sam) boot(ctx context.Context, t testing.TB, cloud string, stack *sdk.Id, invite string) *userEnc5Vm {
	t.Helper()
	stackId := userEnc5Id(t, stack)
	if invite == "" {
		invite = self.awaitStartup(ctx, t, cloud, stackId, "")
	}
	credential, err := userEnc5Credential(invite)
	if err != nil {
		t.Fatal(err)
	}
	t3 := self.world.T3()
	// an Id begins with the time it was made, which two machines of one minute share
	name := stackId.String()
	device, err := sidecart3.StartT3Sidecar(t3.Context(), t3.Net(), cloud+"-vm-"+name[len(name)-8:], t3.Api(), t3.Exchange(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(device.Close)
	if self.before {
		// a VM joins the store that a plan names, as the network's first device did (AddNetworkBeforeMove)
		if err := worldNameHostedStore(ctx, self.network.NetworkId, true); err != nil {
			t.Fatal(err)
		}
	}
	if err := device.EnrollOnline(ctx, credential); err != nil {
		t.Fatalf("the VM's enrollment with its invite: %v", err)
	}
	userEnc5Follow(ctx, t, device)
	if self.before {
		if err := worldNameHostedStore(ctx, self.network.NetworkId, false); err != nil {
			t.Fatal(err)
		}
	}
	identity := device.Sidecar().Identity()
	safety, err := device.Sidecar().SafetyNumber()
	if identity == nil || err != nil || safety == "" {
		t.Fatalf("the VM's device has no identity: %v", err)
	}
	if device.Sidecar().Admitted() {
		t.Fatal("the VM was admitted by its invite alone")
	}
	vm := &userEnc5Vm{device: device, id: identity.SidecarId, safety: safety}
	if cloud == sidecar.CloudAws {
		err = self.aws.Boot(stackId, vm.id, vm.safety)
	} else {
		err = self.gcp.WriteSerial(userEnc5Instance(stackId), fmt.Sprintf("ur-cloud-v1 boot sidecar_id=%x safety=%s\n", vm.id[:], vm.safety))
	}
	if err != nil {
		t.Fatal(err)
	}
	return vm
}

// The enrolled VM follows its network's log, as ur's daemon in it does, so it learns there that it was admitted.
func userEnc5Follow(ctx context.Context, t testing.TB, device *sidecart3.T3Sidecar) {
	t.Helper()
	replica, err := device.Sidecar().OpenMemberReplica(ctx)
	if err != nil {
		t.Fatalf("follow the network's log on the VM: %v", err)
	}
	t.Cleanup(replica.Close)
}

// The approvals Sam decides on this device.
func (self *userEnc5Device) decisions() *sdk.SidecarApprovals {
	if self.approvals != nil {
		return self.approvals
	}
	return self.app.GetApprovals()
}

// Waits for the VM's own admission card, whose safety number is the one on its serial console, and approves it.
func (self *userEnc5Device) approve(ctx context.Context, t testing.TB, vm *userEnc5Vm) {
	t.Helper()
	approvals := self.decisions()
	for {
		pending := approvals.GetPending()
		for i := range pending.Len() {
			item := pending.Get(i)
			if item.Kind != sdk.SidecarApprovalKindAdmission || item.SidecarId == nil || item.SidecarId.String() != vm.id.String() {
				continue
			}
			if item.SafetyNumber != vm.safety || vm.device.Sidecar().Admitted() {
				t.Fatalf("the VM's card on Sam's %s shows another number, or came after its admission", self.name)
			}
			s12SdkResult(ctx, t, "approve the VM on Sam's "+self.name, func(callback sdk.SidecarResultCallback) {
				userDecideShown(approvals, item, sdk.SidecarDecisionApprove, callback)
			})
			self.sam.notes.admit(vm.id, vm.device.Name)
			self.sam.notes.sign("sidecar_admit", self.name)
			self.sam.notes.show(self.name, "a machine's card", item.SafetyNumber)
			self.sam.notes.say(self.name, "a machine's card", vm.safety)
			return
		}
		select {
		case <-time.After(100 * time.Millisecond):
		case <-ctx.Done():
			waitingCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			waiting, err := self.core.WaitingDevices(waitingCtx)
			t.Fatalf("Sam's %s shows no card for the VM, of %d items: %v. Of the devices that wait, the VM %s among them, it reads %d (%v)",
				self.name, pending.Len(), ctx.Err(), vm.id, len(waiting), err)
		}
	}
}

// Sam removes a device on this one, by the preview he saw.
func (self *userEnc5Device) revoke(ctx context.Context, t testing.TB, sidecarId sidecar.Id) {
	t.Helper()
	approvals := self.decisions()
	var target *sdk.Id
	for target == nil {
		devices := approvals.GetDevices()
		for i := range devices.Len() {
			if device := devices.Get(i); device.SidecarId != nil && device.SidecarId.String() == sidecarId.String() {
				target = device.SidecarId
			}
		}
		if target == nil {
			select {
			case <-time.After(100 * time.Millisecond):
			case <-ctx.Done():
				t.Fatalf("Sam's %s does not list the device he removes: %v", self.name, ctx.Err())
			}
		}
	}
	plan, err := userEnc5Answer(ctx, t, self, "preview the removal", func(callback connect.ApiCallback[*sdk.SidecarRevokePlan]) {
		approvals.PreviewRevokeDevice(target, sdk.SidecarRevokeLost, 0, 0, callback)
	})
	if err != nil || plan == nil || plan.Code != "" {
		t.Fatalf("the removal's preview on Sam's %s: %+v, %v", self.name, plan, err)
	}
	s12SdkResult(ctx, t, "remove a device on Sam's "+self.name, func(callback sdk.SidecarResultCallback) {
		approvals.RevokeDevice(plan.PlanId, nil, callback)
	})
	self.sam.notes.sign("sidecar_revoke", self.name)
}

// A raw control call to the laptop's daemon, its reply kept for the scan.
func (self *userEnc5Device) control(ctx context.Context, t testing.TB, method string, params any, confirm bool) (json.RawMessage, error) {
	t.Helper()
	client, err := sidecar.DialDaemon(ctx, self.socket, &sidecar.DaemonHello{
		UrLocal: 1, Version: sidecar.Version, Mode: sidecar.DaemonModeControl, Pid: int64(os.Getpid()), Cwd: filepath.Dir(self.socket),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	var reply json.RawMessage
	err = client.Call(ctx, method, params, confirm, &reply)
	self.sam.hear(string(reply))
	if err != nil {
		self.sam.hear(err.Error())
	}
	return reply, err
}

// Every secret Sam's clouds gave his devices, by what to call it: Google's tokens, and the secret key and the token of
// each AWS session.
func (self *userEnc5Sam) cloudSecrets() map[string]string {
	secrets := map[string]string{}
	for i, token := range self.gcp.IssuedTokens() {
		secrets[fmt.Sprintf("Google token %d", i)] = token
	}
	for i, secret := range self.aws.IssuedSecrets() {
		secrets[fmt.Sprintf("AWS session secret %d", i)] = secret
	}
	return secrets
}

// Nothing Sam's clouds gave his devices leaves them: neither a secret of cloudSecrets nor an invite is in an app's answer,
// a control reply, a device's log or the phone's keychain. The close's scan looks for each secret in all that URnetwork's
// servers took, stored or logged.
func (self *userEnc5Sam) requirePrivate(t testing.TB, devices ...*userEnc5Device) {
	t.Helper()
	secrets := self.cloudSecrets()
	capture := self.world.T3().Net().Capture()
	for name, secret := range secrets {
		capture.Forbid(name, []byte(secret))
	}
	self.stateLock.Lock()
	answers, invites := self.answers.String(), slices.Clone(self.invites)
	self.stateLock.Unlock()
	places := map[string]string{"an app's or a control session's answer": answers}
	for _, device := range devices {
		if device.phone != nil {
			func() {
				device.phone.keyStore.mu.Lock()
				defer device.phone.keyStore.mu.Unlock()
				places["the phone's keychain"] = fmt.Sprint(device.phone.keyStore.values)
			}()
		}
	}
	for _, client := range self.network.Clients {
		places["the log of "+client.Name] = strings.Join(self.world.SidecarLogLines(client.Name), "\n")
	}
	for place, text := range places {
		for name, secret := range secrets {
			if strings.Contains(text, secret) {
				t.Errorf("%s is in %s", name, place)
			}
		}
		for i, invite := range invites {
			bearer, _, _ := strings.Cut(invite, "#")
			if strings.Contains(text, bearer) {
				t.Errorf("invite %d is in %s", i, place)
			}
		}
	}
}

// Waits until check holds, or fails naming what was awaited.
func userEnc5Await(ctx context.Context, t testing.TB, what string, check func() bool) {
	t.Helper()
	if err := s5Wait(ctx, func() error {
		if !check() {
			return errors.New("not yet")
		}
		return nil
	}); err != nil {
		t.Fatalf("wait until %s: %v", what, err)
	}
}
