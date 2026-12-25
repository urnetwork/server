//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// The laptop of the PAY cases with its three doors: the stock CLI, its MCP server and the desktop app.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server/session"
)

// The stock ur, its host table's settings and the World's domain on that table. The table must be synthetic: no
// name in it may resolve outside the fixture.
func userPayNativeHosts(t *testing.T, fixture string) (binary string, clientSettings *sidecar.SidecarSettings, domain string) {
	t.Helper()
	binary = os.Getenv(nativePublicTlsBinaryEnv)
	if binary == "" {
		t.Skip("set " + nativePublicTlsBinaryEnv + " to the private fixture's stock ur binary")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal(nativePublicTlsBinaryEnv + " must be an absolute path")
	}
	requireLoopbackOnly(t, fixture)
	hosts, err := sidecar.SidecarHostListV1()
	if err != nil {
		t.Fatal(err)
	}
	synthetic := func(host string) bool {
		return strings.HasSuffix(host, ".example") || strings.HasSuffix(host, ".localhost")
	}
	for _, host := range hosts.Hosts {
		if !synthetic(host.Host) {
			t.Fatalf("build the test and stock ur with the same synthetic host table, not one with %s", host.Host)
		}
	}
	clientSettings = sidecar.DefaultSidecarSettings()
	if err := hosts.ApplyServiceUrls(clientSettings); err != nil {
		t.Fatal(err)
	}
	// the stock daemon reads the broker from the same table
	clientSettings.Infer.ComputeServiceUrl = hosts.ComputeUrl()
	api, err := url.Parse(clientSettings.ApiUrl)
	if err != nil || !strings.HasPrefix(api.Host, "api.") || !synthetic(api.Hostname()) {
		t.Fatalf("%s requires a synthetic API origin", fixture)
	}
	return binary, clientSettings, strings.TrimPrefix(api.Host, "api.")
}

// Compute's World on the stock ur's host table, so the real CLI, its MCP server and a desktop app reach it.
func newUserPayDoorsWorld(clientSettings *sidecar.SidecarSettings, domain string) func(t testing.TB) *computeLedgerWorld {
	return func(t testing.TB) *computeLedgerWorld {
		t.Helper()
		settings := DefaultWorldSettings()
		settings.Hosts.DnsRoot = clientSettings.UserRoot + "."
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		configureComputeLedgerWorld(settings, domain)
		settings.T3.Sidecar.AuthOrigin = clientSettings.AuthUrl
		settings.CaseClose = caseCloseRunning.Load()
		world := attachComputeLedgerWorld(t, NewWorld(t, settings))
		if err := world.Start(worldBlockComputeLedger); err != nil {
			world.Close()
			t.Fatalf("start compute on the stock host table: %v", err)
		}
		return world
	}
}

// One person's laptop: the stock ur daemon enrolled in the network, its CLI and its MCP server, and the desktop app
// attached to it.
type userPayDoors struct {
	t       testing.TB
	profile *s5NativeUr
	native  *s5NativeUr
	binding *sidecar.SidecarIdentityBinding
	app     *sdk.Sidecar
	closes  []func()
}

const userPayDoorsPass = "pay-doors-fixture-passphrase"

// The signed-in session of the owner of a network of one person.
func userPayOwnerRoot(network *WorldNetwork) string {
	return "Bearer " + session.NewByJwt(network.NetworkId, network.OwnerUserId, network.Name, false, false).Testing_Sign()
}

// Enrolls a new laptop of the network's owner, whose session root is. Their first device admits it, as they would from
// a device they already hold.
func newUserPayDoors(ctx context.Context, world *computeLedgerStripeFixture, binary string, clientSettings *sidecar.SidecarSettings,
	network *WorldNetwork, root string,
) *userPayDoors {
	t := world.t
	t.Helper()
	profile := newUserStartSelectionProfile(t, binary, world.World, clientSettings, t.TempDir())
	self := &userPayDoors{t: t, profile: profile}
	self.native = startUserStartSelectionDaemon(ctx, t, profile)
	self.closes = append(self.closes, func() { self.native.close() })
	if err := self.native.waitReady(ctx); err != nil {
		self.close()
		t.Fatalf("start the stock ur daemon: %v", err)
	}
	runUserStartSelectionTerminal(ctx, t, self.native, profile.dir, "unlock", "pass: ", userPayDoorsPass)
	self.binding = enrollUserStartSelectionNetwork(ctx, t, self.native, world.World, network, root)
	approver := network.Owner()
	approveUserStartSelectionDevice(ctx, t, approver, self.binding, approver.MemberId)
	awaitUserStartSelectionNetworks(ctx, t, self.native, self.binding)
	if err := approver.Follower().Client().CatchUp(ctx); err != nil {
		t.Fatalf("read the laptop's signed admission: %v", err)
	}
	world.awaitApiProjection(ctx, approver)

	t.Setenv("XDG_RUNTIME_DIR", self.native.dir)
	settings := sdk.DefaultSidecarSettings()
	settings.Instance = "s5"
	app, err := sdk.NewSidecarRemote(nil, settings)
	if err != nil {
		self.close()
		t.Fatalf("open the desktop app on the stock ur daemon: %v", err)
	}
	self.app = app
	self.closes = append(self.closes, func() { closeUserStartSelectionRemote(t, app) })
	if err := s5Wait(ctx, func() error {
		if id := app.GetSidecarId(); id == nil || id.String() != self.binding.SidecarId.String() {
			return errors.New("the desktop app has not read the laptop's identity")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return self
}

// The device behind the doors.
func (self *userPayDoors) deviceId() sidecar.Id { return self.binding.SidecarId }

// Closes the doors, the last first.
func (self *userPayDoors) close() {
	for _, close := range slices.Backward(self.closes) {
		close()
	}
	self.closes = nil
}

// Ends the daemon and starts it again on the same laptop, unlocked.
func (self *userPayDoors) restart(ctx context.Context) {
	self.t.Helper()
	self.native.close()
	self.native = startUserStartSelectionDaemon(ctx, self.t, self.profile)
	if err := self.native.waitReady(ctx); err != nil {
		self.t.Fatalf("restart the stock ur daemon: %v", err)
	}
	runUserStartSelectionTerminal(ctx, self.t, self.native, self.profile.dir, "unlock", "pass: ", userPayDoorsPass)
	awaitUserStartSelectionNetworks(ctx, self.t, self.native, self.binding)
}

// ur compute with args, its output; fails the test on an exit other than 0.
func (self *userPayDoors) compute(ctx context.Context, args ...string) string {
	self.t.Helper()
	callCtx, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	output, err := self.native.run(callCtx, append([]string{"compute"}, args...)...)
	if err != nil {
		self.t.Fatalf("ur compute %s: %v\n%s", strings.Join(args, " "), err, output)
	}
	return output
}

// ur compute with args and --json, decoded into into.
func (self *userPayDoors) computeJson(ctx context.Context, into any, args ...string) {
	self.t.Helper()
	callCtx, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	command := self.native.command(callCtx, append(append([]string{"compute"}, args...), "--json")...)
	output, err := command.Output()
	if err != nil {
		self.t.Fatalf("ur compute %s --json: %v\n%s", strings.Join(args, " "), err, output)
	}
	if err := json.Unmarshal(output, into); err != nil {
		self.t.Fatalf("ur compute %s --json printed no JSON of its shape: %v\n%s", strings.Join(args, " "), err, output)
	}
}

// Calls an MCP tool of the laptop's stock ur, as a consented coding tool on the device does.
func (self *userPayDoors) mcp(ctx context.Context, tool string, args map[string]any, into any) {
	self.t.Helper()
	if refusal, err := callUserStartSelectionMcp(ctx, self.native, self.native.dir, tool, args, into); err != nil || refusal != nil {
		self.t.Fatalf("MCP %s: %v (%+v)", tool, err, refusal)
	}
}

// Reads the app's Compute answer as JSON into into, failing on a refusal.
func (self *userPayDoors) appAnswer(answer string, err error, into any) {
	self.t.Helper()
	refusal := &sidecar.DaemonComputeRefusalReply{}
	if err != nil {
		self.t.Fatalf("the desktop app: %v", err)
	}
	if json.Unmarshal([]byte(answer), refusal) == nil && refusal.Refusal != nil && refusal.Refusal.Code != "" {
		self.t.Fatalf("the desktop app was refused: %s", refusal.Refusal.Code)
	}
	if err := json.Unmarshal([]byte(answer), into); err != nil {
		self.t.Fatalf("the desktop app answered %s: %v", answer, err)
	}
}
