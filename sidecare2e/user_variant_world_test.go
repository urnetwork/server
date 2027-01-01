//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// The hosted, store and island worlds a scenario takes by its variant's name (INTEGRATION.md 10.8, items 10 and 11):
//
//	hosted  Dana's network on a compute plan. A top-level device signs its genesis at api and admits her phone and
//	        laptop
//	store   Dana's Community network. Her NAS, a stock `ur daemon` with a disk, signs the genesis of its own island and
//	        becomes the store by `ur indexer add --store`; her laptop and phone find it by the listeners list, show the
//	        safety number the NAS shows, and join once the NAS admits them
//	island  Dana's Community network with one device, her phone or her laptop, which signs its own genesis and holds its
//	        own store. A case that opens both gets two islands, neither of which admits the other
//
// Dana signs up through the app's api, every `ur` is the stock binary in a process of its own, and every answer she
// gives is typed on a terminal. A test asks for what it needs and gets the same handles whatever the variant:
//
//	world := newUserVariantWorld(t, DefaultUserVariantSettings(userVariantOfEnv(t, "hosted", "store", "island")))
//	world.Phone, world.Laptop, world.Nas, world.Owner, world.Ingress, world.World, world.Space

package sidecare2e

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"

	operator "github.com/urnetwork/operator-core"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecarhost"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Dana's two `ur` devices, as the front's log names them.
const (
	userVariantLaptop = "laptop"
	userVariantNas    = "nas"
)

// What a case sets of a variant's world.
type userVariantSettings struct {
	// hosted, store or island
	Variant string
	// Which of Dana's devices the world opens. An island opens the phone alone by default.
	Phone  bool
	Laptop bool
	// The components of the phone's app, sockets always among them on Community, and how it opens, nil for openUserSdkApp.
	PhoneComponents []string
	OpenApp         func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar
	// The settings of the device each app opened from now on runs on, nil for the defaults.
	PhoneDevice func(t testing.TB) *sdk.DeviceLocalSettings
	// Each app keeps the sign-in it was opened with beside its device's own token, as the shipped apps do: with it alone
	// an app lists the account's devices. False leaves the apps with their device's token.
	KeepsSignIn bool
	// The world's blocks and further changes to its settings, the origins and the network's store aside.
	Blocks    []string
	Configure []func(settings *WorldSettings)
	Ingress   *userVariantIngressSettings
	// The network's compute plan on hosted.
	PlanDuration time.Duration
	// The data a new account has on Community, which its devices relay to each other with. pro.yml's free.data grants it,
	// and the container has no pro.yml.
	FreeDataByteCount model.ByteCount
	// How long opening every device may take, and one answer on a terminal.
	OpenTimeout     time.Duration
	TerminalTimeout time.Duration
	// The pass that a person gives the keychain of their computer (userOffComputer.SignIn). A laptop and a NAS of this world
	// have none until a case sets one: their key file opens the keychain.
	Pass string
	// How long a statement the phone files may take to land.
	StatementLife time.Duration
	// The folder a `ur` device's own lies in, by the device's name, for a case that fills one device's disk. A device
	// it does not name has the temp folder.
	NativeParents map[string]string
	// The first port of a `ur` device's local services, by the device's name, for a case that reaches one device's while
	// another's are up: the devices share the container's one loopback, and with it ur's own ports.
	FirstPorts map[string]int
	// The git of a `ur` device by its absolute path, by the device's name, for a case whose devices have different ones
	// (userStoreLaptopGit). A device it does not name has the worker's.
	GitBinaries map[string]string
	// The `ur` devices whose daemon may not ask the kernel for its clock's state, as a service under systemd's
	// ProtectClock may not. The container's kernel runs no time daemon and calls its clock unsynchronized, for which a
	// store a device holds deletes nothing. A daemon that may not ask watches the clock for steps alone.
	ClockGuarded []string
	// The `ur` devices whose daemon logs each collection of its memory, and what lived past it, as Go's runtime words it,
	// for a case that holds what a daemon keeps in memory while it works.
	CollectorTraced []string
	// each device's daemon has the ingress's private root among the system's from its first start, for what it asks with Go's
	// ordinary client: a front redeems its visitors' codes at the issuer so
	NativesTrustIngress bool
}

// The world of a case on variant, with a phone and, but on an island, a laptop.
func DefaultUserVariantSettings(variant string) *userVariantSettings {
	return &userVariantSettings{
		Variant:           variant,
		Phone:             true,
		Laptop:            variant != userVariantIsland,
		PhoneComponents:   []string{sdk.SidecarComponentEvs},
		Blocks:            []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets},
		Ingress:           DefaultUserVariantIngressSettings(),
		PlanDuration:      30 * 24 * time.Hour,
		FreeDataByteCount: 1024 * 1024 * 1024,
		OpenTimeout:       4 * time.Minute,
		TerminalTimeout:   90 * time.Second,
		Pass:              "Dana's synthetic device pass",
		StatementLife:     5 * time.Minute,
	}
}

// The variant the runner names, hosted by default. One the case does not list is a wrong row, not a skip.
func userVariantOfEnv(t testing.TB, served ...string) string {
	t.Helper()
	variant := os.Getenv("SIDECAR_E2E_VARIANT")
	if variant == "" {
		variant = userVariantHosted
	}
	if !slices.Contains(served, variant) {
		t.Fatalf("this case runs on %s, not on %q", strings.Join(served, ", "), variant)
	}
	return variant
}

// One of Dana's `ur` devices, on a disk profile that outlives its process.
type userVariantNative struct {
	*s5NativeUr
	// userVariantLaptop or userVariantNas
	Name    string
	Binding *sidecar.SidecarIdentityBinding
	world   *userVariantWorld
	profile *s5NativeUr
	// the machine's clock since the daemon last started, nil for a device that is not ClockGuarded
	clockWatch *userVariantClockWatch
	// what opens its keychain (userVariantWorld.pass)
	pass string
}

// Dana's network on one variant: hosted, or with its store on a device of hers.
type userVariantWorld struct {
	World    *World
	Space    *sdk.NetworkSpace
	Settings *userVariantSettings
	Ingress  *userVariantIngress
	Network  *sidecart3.T3Network
	// Dana's signed-in session, as her app holds it.
	Credential string
	// hosted alone: the top-level device that signed the genesis, nil where Dana's phone is the network's first.
	Owner *sidecart3.T3Device
	// nil where the variant or the settings leave the device out
	Phone  *userSdkPhone
	Laptop *userVariantNative
	// store alone: the device that holds the network's store.
	Nas *userVariantNative
	// The clock of the device or service that keeps the network's log.
	Now func() time.Time
	// How often Dana may press again what her phone says has failed as it starts its hosted network, for a case that cuts
	// the start's calls. Elsewhere a press that fails is a fault.
	StartRetries int

	binary  string
	mailbox *userStart1SignupMailbox
	// The pass Dana gives a new laptop whose ur is of the time before the key file, which asks for one at each start
	// (owner decision 1133); empty where ur opens its keychain by itself.
	pass string
}

// Gives the world's api the process Env its own main sets before it serves (core.SetProcessEnv), which the compute routes
// read a network's balance through. A world with a compute ledger sets one of its own in place of it.
func serveUserVariantApiEnv(t testing.TB, world *World) {
	t.Helper()
	if operator.GlobalEnv() != nil {
		return
	}
	env, err := core.NewProcessEnv("api", sidecarhost.NewServiceHost(world.t3.Context(), &sidecarhost.ServiceHostOptions{
		Postgres: true, Blobs: world.clusters(), ServiceTokens: world.t3.ServiceTokens(),
	}))
	if err != nil {
		t.Fatal(err)
	}
	operator.SetGlobalEnv(env)
	world.closes = append(world.closes, func() { operator.SetGlobalEnv(nil) })
}

// The world of settings.Variant with every device open and using its store.
func newUserVariantWorld(t testing.TB, settings *userVariantSettings) *userVariantWorld {
	t.Helper()
	world := newUserVariantBase(t, settings)
	ctx, cancel := world.World.StepContext(t.Context(), settings.OpenTimeout)
	defer cancel()
	world.SignUp(ctx, t)
	world.OpenDevices(ctx, t)
	return world
}

// The services, their front and Dana's network space, before she has an account: a case that watches the sign-up or a
// device's first use goes on with SignUp, OpenDevices or one device's Open.
func newUserVariantBase(t testing.TB, settings *userVariantSettings) *userVariantWorld {
	t.Helper()
	if !slices.Contains([]string{userVariantHosted, userVariantStore, userVariantIsland}, settings.Variant) {
		t.Fatalf("no such variant: %q", settings.Variant)
	}
	if os.Getenv("UR_S12_PUBLIC_SDK") != "1" {
		t.Skip("requires the private SDK loopback fixture")
	}
	binary := os.Getenv(nativePublicTlsBinaryEnv)
	if binary == "" && (settings.Laptop || settings.Variant == userVariantStore) {
		t.Skip("requires the stock ur binary via " + nativePublicTlsBinaryEnv)
	}
	requireLoopbackOnly(t, "the variant world")
	// api's one long poll of the process, which a phone reads its hints by while its tunnel is down
	userVariantCleanup(t, controller.Testing_CloseSidecarSyncLongPoll)

	table, err := sidecar.SidecarHostListV1()
	if err != nil {
		t.Fatal(err)
	}
	client := sidecar.DefaultSidecarSettings()
	if err := table.ApplyServiceUrls(client); err != nil {
		t.Fatal(err)
	}
	apiHost, ok := strings.CutPrefix(client.ApiUrl, "https://api.")
	if !ok {
		t.Fatal("the host table's api origin is not an api. name")
	}
	ingress := newUserVariantIngress(t, client, settings.Ingress)
	ingress.requireHosts(t)

	worldSettings := DefaultWorldSettings()
	worldSettings.Blocks = slices.Clone(settings.Blocks)
	worldSettings.NetworkCount = 0
	worldSettings.T3 = sidecart3.DefaultT3WorldSettings()
	worldSettings.CaseClose = caseCloseRunning.Load()
	// one root for the networks' names, the one the devices' host table names, as production has: a zone answered under
	// another leaves each device a second row of its own network, and a start with no network then knows no address
	worldSettings.Hosts.DnsRoot = client.UserRoot + "."
	worldSettings.Hosts.TlsEdgeRoot, worldSettings.Hosts.MxRouteRoot = client.UserRoot, client.UserRoot
	worldSettings.Hosts.MxPlatformRoot, worldSettings.Hosts.SmtpRoot = client.UserRoot, client.UserRoot
	for _, configure := range settings.Configure {
		configure(worldSettings)
	}
	worldSettings.T3.Domain = apiHost
	worldSettings.T3.Sidecar.ApiOrigin = client.ApiUrl
	worldSettings.T3.Sidecar.AuthOrigin = client.AuthUrl
	worldSettings.T3.Sidecar.ServiceOriginFormat = "https://%s." + apiHost
	if settings.Variant != userVariantHosted {
		worldSettings.T3.NetworkStore = sidecart3.T3WorldStoreLocal
		// Community's rules at api, which are off by default and which no block's config turns on: without them the
		// exchange looks for this network's log at api and gives its devices no token. Restored once the world closed.
		userVariantCleanup(t, model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{MoveHome: true}))
	}
	world := NewWorld(t, worldSettings)
	userVariantCleanup(t, world.Close)
	serveUserVariantApiEnv(t, world)
	if err := ingress.serve(world.T3().Api().Transport(), world.T3().Exchange().PlatformUrl()); err != nil {
		t.Fatal(err)
	}

	// a url-only space otherwise looks for extenders in public DNS
	previousExtenders := sdk.SetExtenderNetworkClientEnabled(false)
	userVariantCleanup(t, func() { sdk.SetExtenderNetworkClientEnabled(previousExtenders) })
	strategy := connect.DefaultClientStrategySettings()
	strategy.EnableResilient = false
	space := sdk.NewNetworkSpaceWithUrls(t.Context(), client.ApiUrl, client.PlatformUrl, strategy)
	// as an app's space has one: a phone's VPN component keeps its posture there
	sdk.SetNetworkSpaceStorageForTest(t, space, t.TempDir())
	userVariantCleanup(t, space.Close)
	return &userVariantWorld{World: world, Space: space, Settings: settings, Ingress: ingress, Now: time.Now, binary: binary, mailbox: newUserStart1SignupMailbox(t)}
}

// Dana's new account, through the app's api. Its network starts on Community; hosted puts it on a compute plan.
func (self *userVariantWorld) SignUp(ctx context.Context, t testing.TB) {
	t.Helper()
	self.Network, self.Credential = signUpUserStart1(ctx, t, self.World, self.Space, self.mailbox)
	if tier := model.NetworkTierOfFresh(ctx, self.Network.NetworkId); tier != model.NetworkTierFree {
		t.Fatalf("a new account started on %s", tier)
	}
	if self.Settings.Variant != userVariantHosted {
		now := server.NowUtc()
		if err := model.AddBasicTransferBalance(ctx, self.Network.NetworkId, self.Settings.FreeDataByteCount, now, now.Add(self.Settings.PlanDuration)); err != nil {
			t.Fatalf("give Dana's account its free data: %v", err)
		}
		return
	}
	if err := sidecart3.GrantComputePlan(ctx, self.Network.NetworkId, self.Settings.PlanDuration); err != nil {
		t.Fatalf("put Dana's network on a compute plan: %v", err)
	}
}

// Opens the variant's devices in the order Dana would: the one that holds or signs first.
func (self *userVariantWorld) OpenDevices(ctx context.Context, t testing.TB) {
	t.Helper()
	switch self.Settings.Variant {
	case userVariantHosted:
		self.Owner = bootstrapUserStart1(ctx, t, self.Network)
	case userVariantStore:
		self.OpenNas(ctx, t)
	}
	if self.Settings.Laptop {
		self.OpenLaptop(ctx, t)
	}
	if self.Settings.Phone {
		self.OpenPhone(ctx, t)
	}
}

// The NAS: its island first, then the network's store by Dana's yes on its terminal.
func (self *userVariantWorld) OpenNas(ctx context.Context, t testing.TB) {
	t.Helper()
	self.OpenNasIsland(ctx, t)
	self.DesignateNas(ctx, t)
}

// The NAS while it is a device like another, with an island of its own: a case where Dana makes it the store later,
// from a settled phone or laptop, opens those with an island and calls DesignateNas when she does.
func (self *userVariantWorld) OpenNasIsland(ctx context.Context, t testing.TB) {
	t.Helper()
	self.Nas = self.openNative(ctx, t, userVariantNas)
	self.Nas.AwaitStorage(ctx, t, sidecar.StorageModeIsland)
}

// `ur indexer add --store` on the NAS, with Dana's yes.
func (self *userVariantWorld) DesignateNas(ctx context.Context, t testing.TB) {
	t.Helper()
	terminal := self.Nas.Terminal(ctx, t, "indexer", "add", "--store")
	terminal.Await("[y/N] ")
	terminal.Answer("yes")
	terminal.Finish()
	// a store must be there after its device restarts
	if calls := self.Nas.ServiceCalls(t); !slices.ContainsFunc(calls, func(call string) bool { return strings.HasPrefix(call, "systemctl --user enable ") }) {
		t.Fatalf("the NAS's daemon is not set to start with the device: %q", calls)
	}
	self.Nas.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
}

// The laptop, enrolled and using the variant's store.
func (self *userVariantWorld) OpenLaptop(ctx context.Context, t testing.TB) {
	t.Helper()
	self.Laptop = self.AddNative(ctx, t, userVariantLaptop)
}

// One more `ur` device of Dana's, a desktop beside the laptop, enrolled and using the variant's store: hosted's, the
// NAS's, or on an island its own.
func (self *userVariantWorld) AddNative(ctx context.Context, t testing.TB, name string) *userVariantNative {
	t.Helper()
	native := self.openNative(ctx, t, name)
	switch self.Settings.Variant {
	case userVariantHosted:
		approveUserStartSelectionDevice(ctx, t, self.Owner, native.Binding, self.Network.MemberId())
		native.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
	case userVariantStore:
		self.JoinNative(ctx, t, native)
	default:
		native.AwaitStorage(ctx, t, sidecar.StorageModeIsland)
	}
	return native
}

// Joins native to the NAS's store as a person does it, a terminal open on each device: `ur storage join` on one names
// what to run on the other, both show one number, and each gets its yes. A join that kept the person waiting longer than
// userVariantJoinPatience says how long each step took, with what both daemons logged. It answers what the join showed:
// what native keeps of its own comes along by the same yes (DESIGN 11.13.1, owner decision 1593).
func (self *userVariantWorld) JoinNative(ctx context.Context, t testing.TB, native *userVariantNative) string {
	t.Helper()
	started, steps, shown := time.Now(), []string{}, ""
	last := started
	step := func(name string) {
		now := time.Now()
		steps, last = append(steps, fmt.Sprintf("%s %s", name, now.Sub(last).Round(10*time.Millisecond))), now
	}
	defer func() {
		if took := time.Since(started); userVariantJoinPatience < took {
			t.Logf("%s joined the NAS in %s: %s\nits terminal showed:\n%s\n%s's log:\n%s\nthe NAS's log:\n%s", native.Name, took.Round(time.Second), strings.Join(steps, ", "),
				shown, native.Name, native.recentLog(), self.Nas.recentLog())
		}
	}()
	joining := native.Terminal(ctx, t, "storage", "join")
	screen := joining.Await("[y/N] ")
	shown = screen
	named := userVariantApproveLine.FindStringSubmatch(screen)
	if named == nil || named[1] != native.Binding.SidecarId.String() || !strings.Contains(screen, self.Nas.Binding.SidecarId.String()) {
		t.Fatalf("%s's join does not name the store's device and the command to run there: %q", native.Name, screen)
	}
	step("the question")
	approving, number := self.previewAdmission(ctx, t, named[1])
	step("the NAS's question")
	if own := userVariantNumber(t, screen); own != number {
		t.Fatalf("%s shows %s and the NAS %s", native.Name, own, number)
	}
	approving.Answer("yes")
	approving.Finish()
	step("the NAS's yes")
	joining.Answer("yes")
	words := joining.Finish()
	shown += words
	step("the yes")
	if !strings.Contains(words, self.Nas.Binding.SidecarId.String()) {
		t.Fatalf("%s's join does not say which device holds the store: %q", native.Name, words)
	}
	native.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
	step("the storage")
	return screen + words
}

// How long a join may take before it says where its time went. No bound of a case's.
const userVariantJoinPatience = 20 * time.Second

// The command `ur storage join` tells a person to run on the store's device.
var userVariantApproveLine = regexp.MustCompile(`ur approve device ([0-9a-f-]{36})`)

// `ur approve device` on the NAS up to its question, with the number it shows.
func (self *userVariantWorld) previewAdmission(ctx context.Context, t testing.TB, sidecarId string) (*userVariantTerminal, string) {
	t.Helper()
	approving := self.Nas.Terminal(ctx, t, "approve", "device", sidecarId)
	if wait, err := time.ParseDuration(os.Getenv(userVariantApproveStacksEnv)); err == nil {
		// what the daemon waits for shows in its stacks alone, and taking them ends it
		stalled := time.AfterFunc(wait, func() {
			logFeatStacks(t, self.Nas, "approvals", "Approval", "Admission", "DaemonCall", "sync.(*Mutex).Lock", "sync.(*RWMutex)")
		})
		defer stalled.Stop()
	}
	return approving, userVariantNumber(t, approving.Await("[y/N] "))
}

// Set to a duration by whoever looks for the cause of a stall: a NAS that shows no question of `ur approve device` for as long
// logs what its daemon waits for, which ends the daemon and so the case. Unset in every pass.
const userVariantApproveStacksEnv = "UR_E2E_APPROVE_STACKS"

// One group of a safety number, which stands by itself: a page's address on the same screen can have a port of five
// digits.
var userVariantNumberGroup = regexp.MustCompile(`(?:^|\s)([0-9]{5})\b`)

// The 60 digits a screen shows in their twelve groups.
func userVariantNumber(t testing.TB, screen string) string {
	t.Helper()
	number, groups := "", userVariantNumberGroup.FindAllStringSubmatch(screen, -1)
	for _, group := range groups {
		number += group[1]
	}
	// a line may stand in from the edge, as under ur login's "waiting:"
	lines := strings.Split(strings.ReplaceAll(screen, "\r", ""), "\n")
	for index, line := range lines {
		lines[index] = strings.TrimLeft(line, " ")
	}
	if len(groups) != 12 || !strings.Contains(strings.Join(lines, "\n"), sidecar.FormatSafetyNumber(number)) {
		t.Fatalf("the screen shows no safety number: %q", screen)
	}
	return number
}

// The phone's app, enrolled with Dana's session and using the variant's store.
func (self *userVariantWorld) OpenPhone(ctx context.Context, t testing.TB) {
	t.Helper()
	self.settleApp(ctx, t, self.NewPhone(ctx, t))
}

// The phone's app, signed in and unlocked, before Dana enrolls it: a case that watches the first use enrolls it itself
// and then calls StandPhone. It closes with the test, whichever app it runs by then.
func (self *userVariantWorld) NewPhone(ctx context.Context, t testing.TB) *userSdkPhone {
	t.Helper()
	self.Phone = self.newApp(ctx, t)
	return self.Phone
}

// One more app of Dana's, a new phone or a tablet, enrolled and using the variant's store; on an island, its own. The
// front counts its calls as the phone's: every app runs in this process.
func (self *userVariantWorld) AddPhone(ctx context.Context, t testing.TB) *userSdkPhone {
	t.Helper()
	phone := self.newApp(ctx, t)
	self.settleApp(ctx, t, phone)
	return phone
}

// Has the case's close look through what the apps log, which is where this process does: a case whose every device is an
// app has no other device's log.
func (self *userVariantWorld) hearAppsLog(t testing.TB) {
	t.Helper()
	closing := caseCloseRunning.Load()
	if closing == nil {
		return
	}
	self.World.T3().Net().Capture().AddSource(func() []*sidecartest.PrivacyItem {
		log, err := closing.readServiceLog()
		if err != nil {
			t.Errorf("read the apps' log: %v", err)
			return nil
		}
		return []*sidecartest.PrivacyItem{{Class: sidecartest.PrivacyClassLog, Name: "the apps", Body: log}}
	})
}

// Opens an app of Dana's on a new device, with the components the settings ask for.
func (self *userVariantWorld) newApp(ctx context.Context, t testing.TB) *userSdkPhone {
	t.Helper()
	openApp := self.Settings.OpenApp
	if openApp == nil {
		openApp = openUserSdkApp
	}
	if self.Phone == nil {
		self.hearAppsLog(t)
	}
	components := slices.Clone(self.Settings.PhoneComponents)
	if self.Settings.Variant != userVariantHosted && !slices.Contains(components, sdk.SidecarComponentSockets) {
		// the shipped app always runs sockets, through which it finds and reaches a store on another device
		components = append(components, sdk.SidecarComponentSockets)
	}
	deviceSettings := sdk.DefaultDeviceLocalSettings()
	if self.Settings.PhoneDevice != nil {
		deviceSettings = self.Settings.PhoneDevice(t)
	}
	if self.Settings.KeepsSignIn {
		// signing the device in puts back what the Api held before, and its device then keeps that beside its own token
		self.Space.GetApi().SetByJwt(self.Credential)
	}
	device := signInUserSdkDeviceWith(ctx, t, self.Space, self.Credential, deviceSettings)
	phone := newUserSdkPhoneOn(ctx, t, self.Space, self.Credential, device, func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
		phone.presence = newUserHumanAuthenticator(t)
		return openApp(t, phone)
	}, components...)
	if closing := caseCloseRunning.Load(); closing != nil {
		// once the app has closed below
		userVariantCleanup(t, func() { closing.readHeldStores("the phone", phone.settings.StateDir) })
	}
	userVariantCleanup(t, func() { phone.close(t) })
	return phone
}

// Has the app join the network as the variant has it.
func (self *userVariantWorld) settleApp(ctx context.Context, t testing.TB, phone *userSdkPhone) {
	t.Helper()
	enrollUserSdkPhone(ctx, t, phone)
	switch self.Settings.Variant {
	case userVariantHosted:
		userFindAdmitPhone(ctx, t, self.Owner, phone.app)
	case userVariantStore:
		self.JoinApp(ctx, t, phone)
	}
	self.standApp(ctx, t, phone)
}

// Waits until the app the phone runs now has verified its configuration on the variant's store.
func (self *userVariantWorld) StandPhone(ctx context.Context, t testing.TB) {
	t.Helper()
	self.standApp(ctx, t, self.Phone)
}

// Has the app stand as the world's own mode has it. See standAppOn.
func (self *userVariantWorld) standApp(ctx context.Context, t testing.TB, phone *userSdkPhone) {
	t.Helper()
	self.standAppOn(ctx, t, phone, self.mode())
}

// Waits until the app keeps its own store and follows that store's log, which its person starts there once: "Set up" on
// the app's set-up page, on their account's sign-in. No app starts it unasked.
func (self *userVariantWorld) startIsland(ctx context.Context, t testing.TB, phone *userSdkPhone) {
	t.Helper()
	core := phone.app.Core()
	if err := s5Wait(ctx, func() error {
		if mode := core.StorageMode(); mode != sidecar.StorageModeIsland || core.ConfigFollower() == nil {
			return fmt.Errorf("its storage is %q", mode)
		}
		return nil
	}); err != nil {
		t.Fatalf("the app's own store: %v", err)
	}
	if _, err := core.Anchor(); errors.Is(err, sidecar.ErrSidecarStoreAbsent) {
		self.pressSetUp(ctx, t, phone, true)
	}
	if _, err := core.ConfigFollower().WaitStanding(ctx); err != nil {
		t.Fatalf("the app's own island did not stand: %v", err)
	}
}

// Has the first device of a hosted network start its log, which no app does unasked (owner decision 1148): its person
// presses "Set up" on their account's sign-in. The start goes on a client of the account's own, and then the app's host
// enrolls the device's child again. A device whose network has a log already starts nothing.
func (self *userVariantWorld) startHosted(ctx context.Context, t testing.TB, phone *userSdkPhone) {
	t.Helper()
	core := phone.app.Core()
	absent := func() bool { return core.NetworkStart() == sidecar.SidecarNetworkStartAbsent }
	if err := s5Wait(ctx, func() error {
		if _, err := core.Anchor(); err != nil && !absent() {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("the phone never learned whether its network has a log: %v", err)
	}
	if !absent() {
		return
	}
	self.pressSetUp(ctx, t, phone, false)
	if start := core.NetworkStart(); start != sidecar.SidecarNetworkStartReturn {
		t.Fatalf("the phone that started its network stands at %q, not on the client made for the start", start)
	}
	enrollUserStart1Phone(ctx, t, phone, 1+self.StartRetries)
	if err := s5Wait(ctx, func() error {
		start, identity := core.NetworkStart(), core.Identity()
		if start != sidecar.SidecarNetworkStartNone || !core.Paired() || identity == nil || identity.Generation != core.BoundGeneration() {
			return fmt.Errorf("it stands at %q on %+v", start, identity)
		}
		return nil
	}); err != nil {
		t.Fatalf("the phone is not its app's own client again after the start: %v", err)
	}
	awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateOnline, "")
}

// Dana's press, and the page's word that her network is set up: its store is the app's own where ownStore says so, and
// elsewhere the page shows her a recovery code first, which she leaves for later. What the page says has failed she
// presses again only where a case cuts the start's calls (StartRetries).
func (self *userVariantWorld) pressSetUp(ctx context.Context, t testing.TB, phone *userSdkPhone, ownStore bool) {
	t.Helper()
	account, signOut := openUserSdkAccountApi(ctx, t, self.Space, self.Credential)
	defer signOut()
	page := phone.app.OpenSetUpViewController(account)
	defer page.Close()
	// as an app does when it shows the page, which reads nothing before
	page.Start()
	pressed, failures := "", 0
	if err := s5Wait(ctx, func() error {
		shown := page.GetSnapshot()
		if shown.StateId == sdk.SidecarSetUpDone {
			return nil
		}
		if shown.StateId == sdk.SidecarSetUpIntro && shown.ErrorId != "" && pressed != "" {
			if failures += 1; self.StartRetries < failures {
				t.Fatalf("the set-up page says that the start failed: %+v", shown)
			}
			pressed = ""
		}
		switch {
		case shown.StateId == pressed:
		case shown.StateId == sdk.SidecarSetUpIntro:
			if shown.OwnStore != ownStore {
				t.Fatalf("the set-up page says of a store that is the app's own, %t: %+v", ownStore, shown)
			}
			pressed = shown.StateId
			page.SetUp()
		case shown.StateId == sdk.SidecarSetUpWords:
			pressed = shown.StateId
			page.Later()
		}
		return fmt.Errorf("it shows %q %q", shown.StateId, shown.ErrorId)
	}); err != nil {
		t.Fatalf("the app's set-up page: %v", err)
	}
}

// Waits until the app the phone runs now has verified its configuration on a store of mode want.
func (self *userVariantWorld) standAppOn(ctx context.Context, t testing.TB, phone *userSdkPhone, want sidecar.StorageMode) {
	t.Helper()
	if want == sidecar.StorageModeIsland {
		self.startIsland(ctx, t, phone)
	}
	core := phone.app.Core()
	// an app just opened has no follower until its replica starts
	var follower *sidecar.SidecarConfigFollower
	if err := s5Wait(ctx, func() error {
		if follower = core.ConfigFollower(); follower == nil {
			return errors.New("the phone follows no configuration")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if want == sidecar.StorageModeHosted {
		self.startHosted(ctx, t, phone)
		follower = core.ConfigFollower()
	}
	if _, err := follower.WaitStanding(ctx); err != nil {
		t.Fatalf("the phone's verified configuration did not stand: %v", err)
	}
	if core.StorageMode() != want {
		t.Fatalf("the phone's storage is %s, not %s", core.StorageMode(), want)
	}
}

// Joins an enrolled app to the NAS's store: the number it shows for that store is the one the NAS shows for the app.
func (self *userVariantWorld) JoinApp(ctx context.Context, t testing.TB, phone *userSdkPhone) {
	t.Helper()
	joinUserVariantApp(ctx, t, phone, self.Nas.Binding.SidecarId, func(sidecarId string) (string, func()) {
		approving, number := self.previewAdmission(ctx, t, sidecarId)
		return number, func() {
			approving.Answer("yes")
			approving.Finish()
		}
	})
}

// The stacks of this process's goroutines that name one of parts, for a wait that did not end.
func userVariantStacks(parts ...string) string {
	all := make([]byte, 16*1024*1024)
	all = all[:runtime.Stack(all, true)]
	named := []string{}
	for _, stack := range strings.Split(string(all), "\n\n") {
		if slices.ContainsFunc(parts, func(part string) bool { return strings.Contains(stack, part) }) {
			named = append(named, stack)
		}
	}
	return strings.Join(named, "\n\n")
}

// JoinApp for any device that holds the network's store: preview runs `ur approve device` there up to its question, and
// answers the number it shows and the person's yes to it.
func joinUserVariantApp(ctx context.Context, t testing.TB, phone *userSdkPhone, holderId sidecar.Id, preview func(sidecarId string) (string, func())) {
	t.Helper()
	core := phone.app.Core()
	// each coming back to the app lists again, as `ur storage join` does: a store just made is not in the first lists
	var status *sidecar.StorageJoinStatus
	if err := s5Wait(ctx, func() error {
		core.RefreshStoreJoin()
		listCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		listed, err := core.WaitStoreJoin(listCtx, func(status *sidecar.StorageJoinStatus) bool {
			candidate := status.Candidate(holderId)
			return candidate != nil && candidate.SafetyNumber != ""
		})
		status = listed
		return err
	}); err != nil {
		t.Fatalf("the phone found no store to join: %v (%+v)", err, status)
	}
	number, approve := preview(core.Identity().SidecarId.String())
	if shown := status.Candidate(holderId).SafetyNumber; shown != number {
		t.Fatalf("the phone shows %s and the store's device %s", shown, number)
	}
	approve()
	if err := core.ConfirmStoreJoin(holderId, number, sidecar.SidecarActConfirmed); err != nil {
		t.Fatalf("confirm the store on the phone: %v", err)
	}
	if status, err := core.WaitStoreJoin(ctx, func(status *sidecar.StorageJoinStatus) bool { return status.Joined != nil }); err != nil {
		followed := "none"
		if follower := core.ConfigFollower(); follower != nil {
			followed = fmt.Sprintf("%+v", follower.Status())
		}
		t.Fatalf("the phone did not join the store: %v (%+v)\nits follower: %s\n%s", err, status, followed, userVariantStacks("torageJoin", "MemberReplica", "ConfigFollower", "ConfigClient"))
	}
}

// The storage mode each device of the variant shows.
func (self *userVariantWorld) mode() sidecar.StorageMode {
	switch self.Settings.Variant {
	case userVariantStore:
		return sidecar.StorageModeNetwork
	case userVariantIsland:
		return sidecar.StorageModeIsland
	}
	return sidecar.StorageModeHosted
}

// The sidecar that holds this variant's content, nil on hosted. Of two islands it is the laptop's; the phone's holds the
// phone's own.
func (self *userVariantWorld) Holder() *sidecar.Id {
	switch {
	case self.Settings.Variant == userVariantHosted:
		return nil
	case self.Nas != nil:
		return &self.Nas.Binding.SidecarId
	case self.Laptop != nil:
		return &self.Laptop.Binding.SidecarId
	}
	identity := self.Phone.app.Core().Identity()
	return &identity.SidecarId
}

// A stock `ur` device: NewNative's, enrolled by a one-use key of Dana's session.
func (self *userVariantWorld) openNative(ctx context.Context, t testing.TB, name string) *userVariantNative {
	t.Helper()
	native := self.NewNative(ctx, t, name)
	native.Binding = enrollUserStartSelectionNetwork(ctx, t, native.s5NativeUr, self.World, &WorldNetwork{T3Network: self.Network}, "Bearer "+self.Credential)
	return native
}

// A stock `ur` device before Dana signs in on it: a new disk profile, its daemon, and its keychain opened on a
// terminal. LoginNative or OpenLaptop's own key enrolls it. The front's log and faults know it by name.
func (self *userVariantWorld) NewNative(ctx context.Context, t testing.TB, name string) *userVariantNative {
	t.Helper()
	dir, err := os.MkdirTemp(self.Settings.NativeParents[name], "ur-variant-")
	if err != nil {
		t.Fatal(err)
	}
	userVariantCleanup(t, func() { os.RemoveAll(dir) })
	path := os.Getenv("PATH")
	if gitBinary := self.Settings.GitBinaries[name]; gitBinary != "" {
		path = userStoreGitPath(gitBinary)
	}
	native := &userVariantNative{Name: name, world: self, pass: self.pass, profile: &s5NativeUr{binary: self.binary, dir: dir, log: filepath.Join(dir, "daemon.log"), env: []string{
		"PATH=" + writeUserVariantServiceManager(t, dir) + string(os.PathListSeparator) + path, "HOME=" + t.TempDir(), "TMPDIR=" + dir, "UR_INSTANCE=s5",
		"XDG_RUNTIME_DIR=" + dir, "XDG_STATE_HOME=" + dir, "XDG_CONFIG_HOME=" + dir, "XDG_CACHE_HOME=" + dir,
		"HTTPS_PROXY=" + self.Ingress.proxyFor(t, name), connect.ExtraRootCAFileEnv + "=" + self.Ingress.RootPath,
		"DBUS_SESSION_BUS_ADDRESS=unix:path=" + filepath.Join(dir, "no-session-bus"),
	}}}
	if self.Settings.NativesTrustIngress {
		native.profile.env = append(native.profile.env, "SSL_CERT_FILE="+self.Ingress.RootPath)
	}
	native.profile.firstPort, native.profile.clockGuarded = self.Settings.FirstPorts[name], slices.Contains(self.Settings.ClockGuarded, name)
	native.profile.collectorTraced = slices.Contains(self.Settings.CollectorTraced, name)
	if caseCloseRunning.Load() != nil {
		// what the device's daemon logs is looked through with the rest of the case, and may hold no word of Dana's either
		self.World.T3().Net().Capture().AddSource(func() []*sidecartest.PrivacyItem {
			return []*sidecartest.PrivacyItem{{Class: sidecartest.PrivacyClassLog, Name: name + "'s `ur` daemon", Open: func() (io.ReadCloser, error) {
				return os.Open(native.profile.log)
			}}}
		})
	}
	if closing := caseCloseRunning.Load(); closing != nil {
		// after the daemon's end below and before its folder's above
		userVariantCleanup(t, func() { closing.readHeldStores("the "+name, dir) })
	}
	native.Start(ctx, t)
	userVariantCleanup(t, func() { native.close() })
	return native
}

// The systemctl and loginctl a device's `ur` finds: the container has no systemd session, and a machine with one must
// keep its own units. It takes what installing and restarting ur's units asks, keeps each call, and refuses any other.
const userVariantServiceManagerScript = `#!/bin/sh
call="${0##*/} $*"
printf '%s\n' "$call" >> "${0%/*}/calls.log"
case "$call" in
"systemctl --user daemon-reload" | "systemctl --user enable "* | "systemctl --user disable "*) exit 0 ;;
"systemctl --user stop "* | "systemctl --user restart "* | "systemctl --user --no-block restart "* | "loginctl enable-linger") exit 0 ;;
esac
echo "the variant world's service manager was not scripted for: $call" >&2
exit 64
`

// Writes the stand-in under dir and answers its directory, for the head of PATH.
func writeUserVariantServiceManager(t testing.TB, dir string) string {
	t.Helper()
	commands := filepath.Join(dir, "commands")
	if err := os.Mkdir(commands, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"systemctl", "loginctl"} {
		if err := os.WriteFile(filepath.Join(commands, name), []byte(userVariantServiceManagerScript), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// a browser that opens and shows nothing: the case answers the page at the address the terminal shows
	if err := os.WriteFile(filepath.Join(commands, "xdg-open"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return commands
}

// What the device's `ur` asked of its service manager, oldest first.
func (self *userVariantNative) ServiceCalls(t testing.TB) []string {
	t.Helper()
	kept, err := os.ReadFile(filepath.Join(self.profile.dir, "commands", "calls.log"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(kept)), "\n")
}

// Starts the device's daemon on its profile, at first or again after Stop, and opens its keychain. ctx bounds the start
// alone: the daemon runs until Stop or the test's end, whichever step opened it.
func (self *userVariantNative) Start(ctx context.Context, t testing.TB) {
	t.Helper()
	if self.profile.clockGuarded {
		self.clockWatch = watchUserVariantClock(t)
	}
	self.s5NativeUr = startUserStartSelectionDaemon(context.WithoutCancel(ctx), t, self.profile)
	if err := self.waitReady(ctx); err != nil {
		t.Fatalf("the %s's daemon did not start: %v\n%s", self.Name, err, self.recentLog())
	}
	if self.pass == "" {
		unlockUserStartSelectionKeyFile(ctx, t, self.s5NativeUr, self.dir)
	} else if err := userStartReturnTerminal(ctx, self.s5NativeUr, []string{"unlock"}, userStartReturnPrompt{prompt: "pass: ", answer: self.pass}); err != nil {
		t.Fatalf("open the %s's keychain by its pass: %v\n%s", self.Name, err, self.recentLog())
	}
}

// Stops the daemon, as a person quitting it or shutting the device down does. Its disk stays. A `ur` command or a git
// push on the device after it starts a daemon again by itself (§5.9), which EndSpawned ends.
func (self *userVariantNative) Stop() {
	self.close()
}

// Ends the daemon a `ur` command or a git push on this device started by itself, and waits for it. False for none.
func (self *userVariantNative) EndSpawned(ctx context.Context, t testing.TB) bool {
	t.Helper()
	entries, err := filepath.Glob("/proc/[0-9]*/exe")
	if err != nil {
		t.Fatal(err)
	}
	ended := false
	for _, entry := range entries {
		directory := filepath.Dir(entry)
		target, err := os.Readlink(entry)
		if err != nil || target != self.binary {
			continue
		}
		command, commandErr := os.ReadFile(filepath.Join(directory, "cmdline"))
		environ, environErr := os.ReadFile(filepath.Join(directory, "environ"))
		if commandErr != nil || environErr != nil {
			continue // it ended meanwhile
		}
		if !slices.Contains(strings.Split(string(command), "\x00"), "--auto-spawned") ||
			!slices.Contains(strings.Split(string(environ), "\x00"), "XDG_STATE_HOME="+self.dir) {
			continue
		}
		pid, err := strconv.Atoi(filepath.Base(directory))
		if err != nil {
			t.Fatal(err)
		}
		if err := syscall.Kill(pid, syscall.SIGINT); err != nil && !errors.Is(err, syscall.ESRCH) {
			t.Fatal(err)
		}
		ended = true
		if err := s5Wait(ctx, func() error {
			// one that has ended keeps its number until its parent asks, with no program behind it
			if _, err := os.Readlink(entry); err == nil {
				return fmt.Errorf("the %s's own daemon %d still runs", self.Name, pid)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	return ended
}

// Starts a ClockGuarded device's daemon again where the machine's clock stepped since it started: the store it holds
// deletes nothing and answers no dry run for an hour then (§11.13.1's work row; QD-1726), and the next daemon saw no
// step. back waits for the devices that ask that store. False, with nothing done, where the clock did not step, and for
// the nil device of a hosted store.
func (self *userVariantNative) ReopenAfterClockStep(ctx context.Context, t testing.TB, back func()) bool {
	t.Helper()
	if self == nil || self.clockWatch == nil {
		return false
	}
	step, stepped := self.clockWatch.stepped()
	if !stepped {
		return false
	}
	t.Logf("the machine's clock stepped by %s, so the %s's store deletes nothing for an hour: it opens again", step, self.Name)
	self.Stop()
	self.EndSpawned(ctx, t)
	self.Start(ctx, t)
	self.AwaitStorage(ctx, t, self.world.mode())
	// the store's own check is unsure until its second reading, which a dry run waits for and a sweep too
	back()
	return true
}

// What a refused dry run says on every surface: its code in an app, its words at a terminal and to an agent.
var userVariantClockRefusal = regexp.MustCompile(`EVS_DROP_PREVIEW_FAILED|its clock is not known to be right`)

// Runs ask, which the store on this device answers by a dry run. Where the machine's clock stepped before it, the store
// opens again first, as ReopenAfterClockStep says. Where it stepped meanwhile and the store refused the dry run for it,
// the store opens again and ask runs once more. Any other failure is ask's own.
func (self *userVariantNative) AskPastClockStep(ctx context.Context, t testing.TB, back func(), ask func() error) error {
	t.Helper()
	self.ReopenAfterClockStep(ctx, t, back)
	err := ask()
	if self == nil || self.clockWatch == nil || err == nil || !userVariantClockRefusal.MatchString(err.Error()) {
		return err
	}
	// the daemon may have seen the step a reading before the watch does
	self.clockWatch.awaitReading(ctx)
	if !self.ReopenAfterClockStep(ctx, t, back) {
		return err
	}
	t.Logf("asked once more past the step, after: %v", err)
	return ask()
}

// Waits until Dana's phone and each of natives read the repo from the store again, whose device has just come back. One
// may ask on a stream that device left, and gives it up once it has been silent.
func (self *userVariantWorld) awaitStoreAgain(ctx context.Context, t testing.TB, repoId *sdk.Id, natives ...*userVariantNative) {
	t.Helper()
	evs := self.Phone.app.Core().EvsClient()
	userRecoveryWait(ctx, t, "Dana's repo on the phone", func() (bool, error) {
		_, err := evs.Repo(sidecar.Id(repoId.Bytes())).List(ctx, &sidecar.EvsReadArgs{Fresh: true, NoWait: true})
		return err == nil, err
	})
	for _, native := range natives {
		(&userStore1Journey{repoId: repoId}).awaitRepo(ctx, t, native)
	}
}

// Waits until the device's configuration stands and `ur storage status` shows mode.
func (self *userVariantNative) AwaitStorage(ctx context.Context, t testing.TB, mode sidecar.StorageMode) {
	t.Helper()
	if err := s5Wait(ctx, func() error {
		networks, err := readUserStartSelectionNetworks(ctx, self.s5NativeUr)
		if err != nil {
			return err
		}
		if len(networks) != 1 || networks[0].Config != string(sidecar.SidecarConfigFollowerStanding) {
			return fmt.Errorf("the configuration does not stand: %+v", networks)
		}
		callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		client, err := self.dial(callCtx)
		if err != nil {
			return err
		}
		defer client.Close()
		reply := &sidecar.DaemonStorageReply{}
		if err := client.Call(callCtx, sidecar.DaemonMethodStorageStatus, &sidecar.DaemonStorageStatusParams{}, false, reply); err != nil {
			return err
		}
		if reply.Refusal != nil || reply.Storage == nil {
			return fmt.Errorf("the storage status was refused: %+v", reply.Refusal)
		}
		if reply.Storage.Mode != string(mode) {
			return fmt.Errorf("the storage is %s, not %s", reply.Storage.Mode, mode)
		}
		return nil
	}); err != nil {
		t.Fatalf("the %s: %v\n%s\n%s", self.Name, err, self.world.recentCalls(self.Name), self.recentLog())
	}
}

// Waits until the device has followed its network's log to version.
func (self *userVariantNative) AwaitConfig(ctx context.Context, t testing.TB, version uint64) {
	t.Helper()
	if err := s5Wait(ctx, func() error {
		networks, err := readUserStartSelectionNetworks(ctx, self.s5NativeUr)
		if err != nil {
			return err
		}
		if len(networks) != 1 || networks[0].Config != string(sidecar.SidecarConfigFollowerStanding) || networks[0].ConfigPin < version {
			return fmt.Errorf("the configuration is not at %d: %+v", version, networks)
		}
		return nil
	}); err != nil {
		t.Fatalf("the %s: %v\n%s", self.Name, err, self.recentLog())
	}
}

// recentLog of this device and of the store's, with their last calls to the services.
func (self *userVariantNative) recentLogs() string {
	devices := []*userVariantNative{self}
	if nas := self.world.Nas; nas != nil && nas != self {
		devices = append(devices, nas)
	}
	lines := []string{}
	for _, device := range devices {
		lines = append(lines, "the "+device.Name+"'s daemon:", device.recentLog(), device.world.recentCalls(device.Name))
	}
	return strings.Join(lines, "\n")
}

// The last lines its daemon logged, or where it crashed, for a failure's message.
func (self *userVariantNative) recentLog() string {
	kept, err := os.ReadFile(self.profile.log)
	if err != nil {
		return err.Error()
	}
	lines := strings.Split(strings.TrimSpace(string(kept)), "\n")
	// a crash says what it is at its head, above every goroutine's stack
	if crash := slices.IndexFunc(lines, func(line string) bool {
		return strings.HasPrefix(line, "panic: ") || strings.HasPrefix(line, "fatal error: ")
	}); 0 <= crash {
		return strings.Join(lines[max(0, crash-20):min(len(lines), crash+60)], "\n")
	}
	return strings.Join(lines[max(0, len(lines)-60):], "\n")
}

// The device's control socket, as its own `ur` command dials it.
func (self *userVariantNative) dial(ctx context.Context) (*sidecar.DaemonClient, error) {
	return sidecar.DialDaemon(ctx, filepath.Join(self.dir, "ur", "s5.sock"), &sidecar.DaemonHello{
		UrLocal: 1, Version: cmp.Or(self.version, sidecar.Version), Mode: sidecar.DaemonModeControl, Pid: int64(os.Getpid()), Cwd: self.dir,
	})
}

// The device's last calls to the services, for a failure's message.
func (self *userVariantWorld) recentCalls(device string) string {
	calls := self.Ingress.Calls(device, "", "")
	lines := []string{}
	for _, call := range calls[max(0, len(calls)-40):] {
		lines = append(lines, fmt.Sprintf("%s to %s %s %s %s %d %s", call.At.UTC().Format("15:04:05.000"), call.Over.UTC().Format("05.000"),
			call.Service, call.Method, call.Path, call.Status, call.Fault))
	}
	return strings.Join(lines, "\n")
}

// A command of a device's stock `ur` on a terminal a person reads and types at.
type userVariantTerminal struct {
	t       testing.TB
	native  *userVariantNative
	name    string
	ctx     context.Context
	command *exec.Cmd
	file    *os.File
	done    chan struct{}

	stateLock sync.Mutex
	output    bytes.Buffer
	changed   chan struct{}
	// what Await already answered with
	seen    int
	waitErr error
}

// Runs `ur arguments...` on the device. It is stopped at the test's end if it still runs.
func (self *userVariantNative) Terminal(ctx context.Context, t testing.TB, arguments ...string) *userVariantTerminal {
	t.Helper()
	callCtx, cancel := context.WithTimeout(ctx, self.world.Settings.TerminalTimeout)
	command := self.command(callCtx, arguments...)
	file, err := pty.Start(command)
	if err != nil {
		cancel()
		t.Fatalf("run ur %s on the %s: %v", strings.Join(arguments, " "), self.Name, err)
	}
	terminal := &userVariantTerminal{t: t, native: self, name: fmt.Sprintf("ur %s on the %s", strings.Join(arguments, " "), self.Name), ctx: callCtx,
		command: command, file: file, done: make(chan struct{}), changed: make(chan struct{}, 1)}
	go terminal.read()
	userVariantCleanup(t, func() {
		cancel()
		<-terminal.done
	})
	return terminal
}

// What `ur devices revoke` asks after "no" (userRevokeAsks): since when a lost or stolen device is gone (DESIGN-UI D-UI-109).
const userRevokeGoneSince = "What it did after that no longer counts: "

// Runs `ur devices revoke deviceId` on the device up to its plan. Its person last had the device at lostAt, zero where
// they still have it: that is the ordinary removal, by which what the device signed stands.
func (self *userVariantNative) Revoke(ctx context.Context, t testing.TB, deviceId string, lostAt time.Time) *userVariantTerminal {
	t.Helper()
	terminal := self.Terminal(ctx, t, "devices", "revoke", deviceId)
	if lostAt.IsZero() {
		terminal.AnswerOrdinaryRemoval()
		return terminal
	}
	terminal.Await(userRevokeAsks)
	terminal.Await(userRevokeAnswers)
	terminal.Answer("no")
	terminal.Await(userRevokeGoneSince)
	terminal.Answer(lostAt.UTC().Format(time.RFC3339Nano))
	return terminal
}

// Keeps the terminal's output until its command ends.
func (self *userVariantTerminal) read() {
	defer close(self.done)
	buffer := make([]byte, 4096)
	for {
		n, err := self.file.Read(buffer)
		self.stateLock.Lock()
		self.output.Write(buffer[:n])
		if err != nil {
			// the terminal's end is EIO on Linux
			if !errors.Is(err, io.EOF) && !errors.Is(err, syscall.EIO) {
				self.waitErr = err
			}
			self.stateLock.Unlock()
			casePrinted(self.command, self.screen())
			self.waitErr = errors.Join(self.waitErr, self.command.Wait())
			self.file.Close()
			return
		}
		self.stateLock.Unlock()
		select {
		case self.changed <- struct{}{}:
		default:
		}
	}
}

// What the terminal has shown.
func (self *userVariantTerminal) screen() string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.output.String()
}

// What the screen showed since the last Await, once it shows text.
func (self *userVariantTerminal) Await(text string) string {
	self.t.Helper()
	shown, err := self.await(text)
	if err != nil {
		self.t.Fatal(err)
	}
	return shown
}

// Await for a command that may be refused before it shows text.
func (self *userVariantTerminal) await(text string) (string, error) {
	for {
		screen := self.screen()
		if at := strings.Index(screen[self.seen:], text); 0 <= at {
			shown := screen[self.seen : self.seen+at+len(text)]
			self.seen += at + len(text)
			return shown, nil
		}
		select {
		case <-self.changed:
		case <-self.done:
			if !strings.Contains(self.screen()[self.seen:], text) {
				return "", fmt.Errorf("%s ended before it showed %q: %v\n%s\n%s", self.name, text, self.waitErr, self.screen(), self.native.recentLogs())
			}
		case <-self.ctx.Done():
			return "", fmt.Errorf("%s did not show %q: %v\n%s\n%s", self.name, text, self.ctx.Err(), self.screen(), self.native.recentLogs())
		}
	}
}

// Types a line.
func (self *userVariantTerminal) Answer(line string) {
	self.t.Helper()
	if _, err := self.file.WriteString(line + "\n"); err != nil {
		self.t.Fatalf("%s: type an answer: %v\n%s", self.name, err, self.screen())
	}
}

// Answers ur devices revoke that the device goes the ordinary way.
func (self *userVariantTerminal) AnswerOrdinaryRemoval() {
	self.t.Helper()
	self.Await(userRevokeAsks)
	self.Await(userRevokeAnswers)
	self.Answer("yes")
}

// Waits for the command to end well, and answers what it showed after the last Await.
func (self *userVariantTerminal) Finish() string {
	self.t.Helper()
	words, err := self.End()
	if err != nil {
		self.t.Fatalf("%s: %v\n%s\n%s", self.name, err, self.screen(), self.native.recentLogs())
	}
	return words
}

// Finish of a command that may ask some of offers on its way, each with a [y/N] the person answers no. Which are asked
// depends on what the device knows by then: a login on Community offers the recovery code's binding once the device's
// own island stands (D-CORE-25). Any other question is left standing, and fails by the command's own limit.
func (self *userVariantTerminal) FinishDeclining(offers ...string) string {
	self.t.Helper()
	declined := 0
	for {
		screen := self.screen()
		shown := screen[min(self.seen+declined, len(screen)):]
		if slices.ContainsFunc(offers, func(offer string) bool { return strings.HasSuffix(shown, offer+" [y/N] ") }) {
			declined += len(shown)
			self.Answer("no")
			continue
		}
		select {
		case <-self.changed:
		case <-self.done:
			return self.Finish()
		}
	}
}

// Waits for the command to end, whichever way.
func (self *userVariantTerminal) End() (string, error) {
	self.t.Helper()
	<-self.done
	return self.screen()[self.seen:], self.waitErr
}

// The mail world of a variant: newUserMailWorld's blocks behind the same handles.
func newUserVariantMailWorld(t testing.TB, settings *userVariantSettings) *userVariantWorld {
	t.Helper()
	settings.Blocks = userMailWorldBlocks()
	world := newUserVariantWorld(t, settings)
	ctx, cancel := world.World.StepContext(t.Context(), settings.OpenTimeout)
	defer cancel()
	world.AllowMail(ctx, t)
	return world
}

// Dana turns on approvals by her face on her phone, once: what lets the phone answer a request of its own, such as an
// address she asks for there (§16.6). Another of her devices could answer it with no such key. A Settings.OpenApp of a
// case's own passes phone.presence to sdk.NewSidecarLocal for this, as openUserSdkApp does.
func (self *userVariantWorld) AllowPhoneApprovals(ctx context.Context, t testing.TB) {
	t.Helper()
	allowUserSdkPresence(ctx, t, self.Phone, self.Network.MemberId())
}

// AllowPhoneApprovals for any member's phone.
func allowUserSdkPresence(ctx context.Context, t testing.TB, phone *userSdkPhone, presenceMemberId sidecar.Id) {
	t.Helper()
	person, ok := phone.presence.(*userHumanAuthenticator)
	if !ok {
		t.Fatal("the phone has no passkey")
	}
	identity := phone.app.Core().Identity()
	networkId, memberId := identity.NetworkId.String(), presenceMemberId.String()
	want := base64.StdEncoding.EncodeToString(person.keyId)
	registered := func() (bool, error) {
		keyIds, err := phone.app.RegisteredPresenceKeyIds(networkId, memberId, identity.Generation)
		if err != nil {
			return false, err
		}
		for i := range keyIds.Len() {
			if keyIds.Get(i) == want {
				return true, nil
			}
		}
		return false, nil
	}
	if done, err := registered(); err == nil && done {
		return
	}
	// one that waits is signed, and the phone uses the key once its own copy of the log holds it
	if err := phone.app.RegisterPresenceKey(networkId, memberId, identity.Generation, userHumanOrigin, true, person); err != nil && !errors.Is(err, sidecar.ErrSidecarActPending) {
		t.Fatalf("register the phone's presence key: %v", err)
	}
	userRecoveryWait(ctx, t, "the phone's registered presence key", registered)
}

// Dana's written policy: what a network without one allows, and that her devices take and send mail at any address. A
// network's own policy has to say the second, whatever its plan, before a device may make an address (D-ACL-12). Her
// phone may then approve the addresses she makes on it.
func (self *userVariantWorld) AllowMail(ctx context.Context, t testing.TB) {
	t.Helper()
	const grants = `{ "grants": [`
	implicit := string(sidecar.AclImplicitPolicySource())
	if strings.Count(implicit, grants) != 1 {
		t.Fatal("the starting policy has another shape")
	}
	if self.Settings.Variant != userVariantHosted {
		implicit = userVariantCommunityPolicy(t, implicit)
	}
	policy := []byte(strings.Replace(implicit, grants, grants+strings.Join(defaultWorldSmokeMailSettings().AclGrants, ", ")+",", 1))
	version := self.savePolicy(ctx, t, policy)
	if self.Phone != nil && self.Phone.app.Core().StorageMode() == self.mode() {
		if _, err := self.Phone.app.Core().ConfigFollower().Client().WaitFor(ctx, version); err != nil {
			t.Fatalf("the phone follows Dana's policy: %v", err)
		}
	}
	for _, native := range []*userVariantNative{self.Nas, self.Laptop} {
		if native != nil && (self.Settings.Variant != userVariantIsland || native == self.policyDevice()) {
			native.AwaitConfig(ctx, t, version)
		}
	}
	if self.Phone != nil {
		self.AllowPhoneApprovals(ctx, t)
	}
}

// The starting policy as a Community document may say it: its first grant names every action but publish, which a
// standing rule takes on Pro and Team alone, and no rule names another network.
func userVariantCommunityPolicy(t testing.TB, implicit string) string {
	t.Helper()
	const everything = `"dst": ["*"], "allow": ["*"] }`
	shares := regexp.MustCompile(`(?s)\{ "src": \["network:\*"\].*?\},[^\n]*\n`)
	if strings.Count(implicit, everything) != 1 || len(shares.FindAllString(implicit, -1)) != 1 {
		t.Fatal("the starting policy has another shape")
	}
	named := `"dst": ["*"], "allow": ["dial", "listen", "route", "read", "write", "admin", "deposit", "send"] }`
	return shares.ReplaceAllString(strings.Replace(implicit, everything, named, 1), "")
}

// The `ur` device Dana saves a policy on: the one that holds the store, or an island that is a laptop's. Nil on hosted,
// whose first device is Owner, and where the phone is the island.
func (self *userVariantWorld) policyDevice() *userVariantNative {
	switch {
	case self.Settings.Variant == userVariantHosted:
		return nil
	case self.Nas != nil:
		return self.Nas
	case self.Phone == nil:
		return self.Laptop
	}
	return nil
}

// What `ur acl push` asks before it saves.
const userPolicySaveQuestion = "sign and save this policy as the network's? [y/N] "

// Says yes to what pushing, a `ur acl push`, asks of its own about the access that the policy takes away, until it asks
// whether to save.
func awaitUserPolicySave(t testing.TB, pushing *userVariantTerminal) {
	t.Helper()
	for asked := pushing.Await("[y/N] "); !strings.HasSuffix(asked, userPolicySaveQuestion); asked = pushing.Await("[y/N] ") {
		question := asked[strings.LastIndex(asked, "\n")+1:]
		if !strings.HasPrefix(question, "You lose access that you have now.") &&
			!strings.HasPrefix(question, "No Owner, Admin or Network admin reaches these any more: ") {
			t.Fatalf("%s asks a question that its policy has no reason for: %q\n%s", pushing.name, asked, pushing.native.recentLogs())
		}
		t.Logf("%s: yes to %s", pushing.name, question)
		pushing.Answer("yes")
	}
}

// Saves Dana's policy as the network's and answers the log's position it is in force from: with `ur acl push` and her
// yes on the terminal of the device that holds the log, on hosted by the network's first device, and on a phone's own
// island by the phone.
func (self *userVariantWorld) savePolicy(ctx context.Context, t testing.TB, policy []byte) uint64 {
	t.Helper()
	if native := self.policyDevice(); native != nil {
		path := filepath.Join(native.dir, "policy.hujson")
		if err := os.WriteFile(path, policy, 0o600); err != nil {
			t.Fatal(err)
		}
		words := ""
		for {
			pushing := native.Terminal(ctx, t, "acl", "push", path)
			// as Community's first policy takes publish from her
			awaitUserPolicySave(t, pushing)
			pushing.Answer("yes")
			said, err := pushing.End()
			if err != nil && strings.Contains(said, "Run the ACL preview again") && ctx.Err() == nil {
				// a statement of another of her devices came between the preview and her yes, and she does as it says
				continue
			}
			if err != nil {
				t.Fatalf("ur acl push on the %s: %v %q\n%s", native.Name, err, said, native.recentLogs())
			}
			words = said
			break
		}
		saved := regexp.MustCompile(`in force from the base at ([0-9]+)`).FindStringSubmatch(words)
		if saved == nil {
			t.Fatalf("ur acl push on the %s saved no policy: %q", native.Name, words)
		}
		version, err := strconv.ParseUint(saved[1], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		return version
	}
	if self.Owner != nil {
		pin, err := self.World.SaveAclPolicy(ctx, &WorldNetwork{T3Network: self.Network}, self.Owner, string(policy))
		if err != nil {
			t.Fatalf("save Dana's policy: %v", err)
		}
		return pin.GetVersion()
	}
	core := self.Phone.app.Core()
	// api takes one base a minute, and the phone's genesis may have been this minute's
	pin, err := saveWorldBase(ctx, self.World.Settings().RateLimitWaitTimeout, func(ctx context.Context) (*bridge.AuthPin, error) {
		for {
			plan, err := core.PlanAclPolicy(ctx, policy)
			if err != nil {
				err = fmt.Errorf("preview: %w", err)
			}
			var pin *bridge.AuthPin
			if err == nil {
				pin, err = core.SaveAclPolicy(ctx, policy, plan.Digest, sidecar.SidecarActConfirmed)
			}
			if errors.Is(err, sidecar.ErrStorageServiceClosed) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) {
				// a device just made the network's store closes its island's service and opens the network's: what it asked
				// meanwhile is cut off, and she saves again
				select {
				case <-ctx.Done():
					return nil, errors.Join(err, ctx.Err())
				case <-time.After(userMailReopenInterval):
				}
				continue
			}
			if controlPlaneHeadMoved(err) && ctx.Err() == nil {
				// her app makes her vault in its own time after she signs up, and a save beside it asks her to look again
				continue
			}
			return pin, err
		}
	})
	if err != nil {
		t.Fatalf("save Dana's policy: %v", err)
	}
	return pin.GetVersion()
}

// The recovery world of a variant: every device open, and newUserRecoveryWorld's movable calendar under api's log. An
// island's or a store's log keeps its holder's own clock, which no calendar here moves.
func newUserVariantRecoveryWorld(t testing.TB, settings *userVariantSettings) (*userVariantWorld, *caseWorldClock) {
	t.Helper()
	world, clock := newUserVariantRecoveryBase(t, settings)
	ctx, cancel := world.World.StepContext(t.Context(), settings.OpenTimeout)
	defer cancel()
	world.SignUp(ctx, t)
	world.OpenDevices(ctx, t)
	return world, clock
}

// newUserVariantRecoveryWorld before Dana signs up.
func newUserVariantRecoveryBase(t testing.TB, settings *userVariantSettings) (*userVariantWorld, *caseWorldClock) {
	t.Helper()
	world := newUserVariantBase(t, settings)
	clock := installUserRecoveryClock(t, world.World)
	if settings.Variant == userVariantHosted {
		world.Now = clock.Now
	}
	return world, clock
}

// The network's own id as the sidecar package names it.
func (self *userVariantWorld) NetworkId() sidecar.Id {
	return sidecar.Id(self.Network.NetworkId)
}

// The hosted log's position, nil where api holds no log: on a store and an island its own holder keeps it.
func (self *userVariantWorld) HostedTip(ctx context.Context, t testing.TB) uint64 {
	t.Helper()
	tip, err := model.ConfigTip(ctx, server.Id(self.NetworkId()))
	if err != nil {
		t.Fatal(err)
	}
	return tip.GetVersion()
}
