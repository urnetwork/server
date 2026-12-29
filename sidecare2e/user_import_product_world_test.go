//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The world of user_import_room_world_test.go with the product's own import rooms (userImportRoomWorldSettings.Product):
// the person's device hosts imports by the wrapping its launch source gets in a release (EnclaveClientSettings.Provision
// and ImportRoomsImage), and in each room the guest hosts the import's room as sidecar/cli/cmd_enclave_import.go does. So
// the fetch, the setup's one way out, the placing, the seal, the snapshot in the person's vault, the restore, the idle stop
// and the wake are the product's.
//
// The runner has no user or network namespaces, no root and no image, so this file stands in for:
//
//   - the container's kernel: its root is a folder, each path of the container's own that the daemon names is mapped into
//     it, and its loopback is the runner's
//   - its resolv.conf: `curl` and node ask the setup's resolver, at the address the container's file would name
//   - what the image holds: pip3, `claude plugin` and `codex plugin`, which here only place a plugin's files
//   - the driver of the import's harness: the recorded harness of user_fl_harness_process_test.go, which the test types
//     into. The product's driver is sidecar's harness_driven.go, whose own cases run it
//   - the guest's firewall: the egress its settings name is what the room observes
//
// An import's root folder has one name for all its starts, since an installed harness's files name their own paths. Each
// start gets it empty.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
)

const (
	// The names this test binary runs under as the container's resolver client and as a harness's own `plugin` command.
	userImportResolveName = "ur-resolve"
	userImportPluginName  = "ur-plugin"
	// Where a program of the container's finds the container's root.
	userImportRootEnv = "UR_IMPORT_ROOM_ROOT"
)

// The container's own folders that the daemon's commands name.
var userImportContainerFolders = []string{"/work", "/home/agent", "/var/lib/ur-import", "/etc/claude-code"}

// The programs of the image that the runner lacks or that need the container's resolver.
var userImportImagePrograms = map[string]string{
	// one lookup for each address the command line names, as the container's library makes them
	"curl": `#!/bin/sh
if [ -n "${HTTPS_PROXY:-}" ]; then
	exec /usr/bin/curl "$@"
fi
for argument; do
	case "$argument" in
	https://*)
		host=${argument#https://}
		host=${host%%/*}
		address=$("${0%/*}/` + userImportResolveName + `" "$host") || exit 6
		set -- --resolve "$host:443:$address" "$@"
		;;
	esac
done
exec /usr/bin/curl "$@"
`,
	"pip3": `#!/bin/sh
set -e
for last; do :; done
case "$1" in
download)
	name=${last%%==*}
	version=${last##*==}
	address=$("${0%/*}/curl" -fsS "https://pypi.org/simple/$name/" | tr '"' '\n' | grep "^https://.*-$version-.*[.]whl" | head -n 1)
	exec "${0%/*}/curl" -fsSO "${address%%#*}"
	;;
install)
	exec python3 -m zipfile -e "$last" "$` + userImportRootEnv + `/usr/local/lib/python3/dist-packages"
	;;
esac
exit 2
`,
}

// The program that a harness's publisher has at the registry (publishHarnesses): its `plugin` command, or its session,
// which this test binary is under the harness's own name, beside the image's programs.
const userImportHarnessProgram = `#!/bin/sh
programs="${` + userImportRootEnv + `%/*}/programs"
if [ "$1" = plugin ]; then
	exec "$programs/` + userImportPluginName + `" "${0##*/}" "$@"
fi
exec "$programs/session/${0##*/}" "$@"
`

// Has node look names up at the container's resolver, by datagrams, where curl asks over a stream.
const userImportNodeResolver = `'use strict';
const dns = require('dns');
const net = require('net');
const resolver = new dns.Resolver();
resolver.setServers([process.env.UR_IMPORT_ROOM_RESOLVER]);
const lookup = dns.lookup;
dns.lookup = (host, options, done) => {
	if (typeof options === 'function') {
		done = options;
		options = {};
	}
	if (net.isIP(host) || host === 'localhost') {
		return lookup(host, options, done);
	}
	resolver.resolve4(host, (error, addresses) => {
		if (error) {
			return done(Object.assign(new Error('getaddrinfo ENOTFOUND ' + host), { code: 'ENOTFOUND', hostname: host }));
		}
		if (options && options.all) {
			return done(null, addresses.map((address) => ({ address, family: 4 })));
		}
		done(null, addresses[0], 4);
	});
};
`

// A test binary started under one of the two names is that command, before the testing package reads a flag.
func init() {
	var err error
	switch filepath.Base(os.Args[0]) {
	case userImportResolveName:
		err = runUserImportResolve(os.Args[1:])
	case userImportPluginName:
		err = runUserImportPlugin(os.Args[1:])
	default:
		return
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", filepath.Base(os.Args[0]), err)
		os.Exit(1)
	}
	os.Exit(0)
}

// Prints the address the setup's resolver gives a name.
func runUserImportResolve(args []string) error {
	if len(args) != 1 {
		return errors.New("one name")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	resolver := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp4", net.JoinHostPort(os.Getenv("UR_IMPORT_ROOM_RESOLVER"), "53"))
	}}
	addresses, err := resolver.LookupNetIP(ctx, "ip4", args[0]+".")
	if err != nil {
		return err
	}
	fmt.Println(addresses[0])
	return nil
}

// `<harness> plugin marketplace add <folder>` and `<harness> plugin install|add <name>@<marketplace>`: the plugin's files
// where the harness of this name keeps them, and its row in the harness's own settings.
func runUserImportPlugin(args []string) error {
	home := os.Getenv("HOME")
	if len(args) < 4 || args[1] != "plugin" || home == "" {
		return fmt.Errorf("no such command: %v", args)
	}
	harness, listing := args[0], ".claude-plugin/marketplace.json"
	if harness == userFlCodex {
		listing = ".agents/plugins/marketplace.json"
	}
	plugins := filepath.Join(home, "."+harness, "plugins")
	known := filepath.Join(plugins, "known_marketplaces.json")
	markets := map[string]string{}
	if data, err := os.ReadFile(known); err == nil {
		if err := json.Unmarshal(data, &markets); err != nil {
			return err
		}
	}
	type market struct {
		Name    string `json:"name"`
		Plugins []struct {
			Name   string          `json:"name"`
			Source json.RawMessage `json:"source"`
		} `json:"plugins"`
	}
	read := func(folder string) (*market, error) {
		data, err := os.ReadFile(filepath.Join(folder, listing))
		if err != nil {
			return nil, err
		}
		listed := &market{}
		return listed, json.Unmarshal(data, listed)
	}
	last := args[len(args)-1]
	if args[2] == "marketplace" {
		listed, err := read(last)
		if err != nil {
			return err
		}
		markets[listed.Name] = last
		data, err := json.Marshal(markets)
		if err != nil {
			return err
		}
		return writeUserImportRoomFile(known, data, 0o600)
	}
	name, from, _ := strings.Cut(last, "@")
	listed, err := read(markets[from])
	if err != nil {
		return err
	}
	for _, plugin := range listed.Plugins {
		if plugin.Name != name {
			continue
		}
		var source string
		if json.Unmarshal(plugin.Source, &source) != nil {
			var local struct {
				Path string `json:"path"`
			}
			if err := json.Unmarshal(plugin.Source, &local); err != nil {
				return err
			}
			source = local.Path
		}
		if err := os.CopyFS(filepath.Join(plugins, name), os.DirFS(filepath.Join(markets[from], source))); err != nil {
			return err
		}
		if harness == userFlCodex {
			config, err := os.OpenFile(filepath.Join(home, ".codex", "config.toml"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(config, "\n[plugins.%q]\nenabled = true\n", last)
			return errors.Join(err, config.Close())
		}
		settingsPath, settings := filepath.Join(home, ".claude", "settings.json"), map[string]any{}
		if data, err := os.ReadFile(settingsPath); err == nil {
			if err := json.Unmarshal(data, &settings); err != nil {
				return err
			}
		}
		enabled, _ := settings["enabledPlugins"].(map[string]any)
		if enabled == nil {
			enabled = map[string]any{}
		}
		enabled[last] = true
		settings["enabledPlugins"] = enabled
		data, err := json.Marshal(settings)
		if err != nil {
			return err
		}
		return writeUserImportRoomFile(settingsPath, data, 0o600)
	}
	return fmt.Errorf("the marketplace %s has no %s", from, name)
}

// What a device launches its enclaves from, once its world has it.
type userImportProvision struct {
	source   sidecar.EnclaveProvisionSource
	controls *sidecar.EnclaveLifecycle
}

// The device's EnclaveClientSettings.Provision: the world's source and controls, as a release's native host gives its own.
func (self *userImportRoomWorld) provision(device *sidecar.Sidecar) (sidecar.EnclaveProvisionSource, *sidecar.EnclaveLifecycle, error) {
	self = self.root()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	held := self.provisions[device]
	if held == nil {
		return nil, nil, sidecar.ErrEnclaveNoProvider
	}
	return held.source, held.controls, nil
}

// What a stop answers while the broker answers none.
var errUserImportUnanswered = errors.New("the broker did not answer")

// Keeps what provision answers for a device.
func (self *userImportRoomWorld) holdProvision(device *sidecar.Sidecar, source sidecar.EnclaveProvisionSource, controls *sidecar.EnclaveLifecycle) (func(), error) {
	self = self.root()
	// a stop first asks what the broker knows of the enclave, and only a failed setup's is asked of one in this phase
	observe := controls.Keeper.Observe
	controls.Keeper.Observe = func(ctx context.Context, target sidecar.EnclaveLifecycleTarget) (*sidecar.EnclaveKeeperObservation, error) {
		if self.stopsUnanswered.Load() {
			if record, err := userImportRoomRecord(device, target.EnclaveId.String()); err == nil && string(record["phase"]) == `"rollback"` {
				self.stopsRefused.Add(1)
				return nil, errUserImportUnanswered
			}
		}
		return observe(ctx, target)
	}
	retire := controls.Retire
	controls.Retire = func(ctx context.Context, target sidecar.EnclaveLifecycleTarget, effectKey []byte) error {
		if retiring := self.retiring.Load(); retiring != nil {
			(*retiring)()
		}
		return retire(ctx, target, effectKey)
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.provisions == nil {
		self.provisions = map[*sidecar.Sidecar]*userImportProvision{}
	}
	self.provisions[device] = &userImportProvision{source: source, controls: controls}
	return func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		delete(self.provisions, device)
	}, nil
}

// What a device keeps of an import's enclave, as its record's fields.
func userImportRoomRecord(device *sidecar.Sidecar, enclave string) (map[string]json.RawMessage, error) {
	store, err := device.LocalStore().Directory("program-import-rooms", "program-import-rooms")
	if err != nil {
		return nil, err
	}
	file, err := store.Open(enclave)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	raw, err := io.ReadAll(file)
	if err != nil {
		return nil, err
	}
	record := map[string]json.RawMessage{}
	return record, json.Unmarshal(raw, &record)
}

// The folder of her computer's own store that holds what it keeps of its imports' enclaves, or of their receipts.
func (self *userImportRoomWorld) importStore(t testing.TB, name string) sidecar.SidecarStore {
	t.Helper()
	store, err := self.desk.core.LocalStore().Directory(name, name)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

// What her own computer keeps of it.
func (self *userImportRoomWorld) roomRecord(t testing.TB, enclave string) map[string]json.RawMessage {
	t.Helper()
	record, err := userImportRoomRecord(self.desk.core, enclave)
	if err != nil {
		t.Fatal(err)
	}
	return record
}

// Writes the record a laptop keeps of an import's enclave, as the case changed it.
func (self *userImportRoomWorld) keepRoomRecord(t testing.TB, enclave string, record map[string]json.RawMessage) {
	t.Helper()
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	file, err := self.importStore(t, "program-import-rooms").Create(enclave)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := file.Commit(); err != nil {
		t.Fatal(err)
	}
}

// The person's launch source, which says what a signed policy's room image pin says.
type userImportProductSource struct {
	*userImportRoomSource
}

var _ sidecar.ProgramImportRoomsSource = (*userImportProductSource)(nil)

// The image that every room of the import runs.
func (self *userImportProductSource) ImportRoomsImage() *sidecar.ProgramImportRoomsImage {
	image := self.world.ImportImage()
	return &sidecar.ProgramImportRoomsImage{Root: image.Root, Skills: append([]string{}, image.Skills...)}
}

// What the product's room of one incarnation runs on.
type userImportProductRoom struct {
	// The import's folder on the enclave's disk: root, the container's changed files; programs, the image's, outside them;
	// and scratch.
	base   string
	writes *sidecar.ProgramImportWritesHolder
	hosted bool

	stateLock sync.Mutex
	// What each command of the daemon's in the container ran, in order.
	ran []string
	// Whether a socket of ur's stood in the container's root as a setup command began, and what named a token in its
	// environment.
	exposed []string
	// The last setup's container, which keeps what its commands wrote.
	setup *userImportRoomSystem
	start *sidecar.ProgramImportDriverStart
	// What the daemon's egress plan set of the machine, nil before it did.
	edge *par15RoomEdge
	// Whether one of the person's devices has the session open.
	attached bool
}

// Reserves the guest's import scope before its Sidecar starts, as the image's boot does.
func (self *userImportRoom) reserveProduct(settings *sidecar.SidecarSettings) error {
	program := *settings.Program
	settings.Program = &program
	writes, err := program.ReserveProgramImport(settings.ClockOrReal())
	if err != nil {
		return err
	}
	self.product = &userImportProductRoom{writes: writes}
	return nil
}

// The folder of an import's enclave, one for all its starts.
func (self *userImportRoomWorld) productFolder(enclaveId sidecar.Id) (string, error) {
	self = self.root()
	self.stateLock.Lock()
	base := self.productFolders[enclaveId]
	self.stateLock.Unlock()
	if base != "" {
		return base, nil
	}
	base, err := self.newDirectory("ur-import-")
	if err != nil {
		return "", err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.productFolders == nil {
		self.productFolders = map[sidecar.Id]string{}
	}
	self.productFolders[enclaveId] = base
	return base, nil
}

// Makes the empty root of this start, the image's programs beside it, and what the image gives each process.
func (self *userImportRoom) prepareProduct(target sidecar.EnclaveLifecycleTarget, resolver netip.Addr) error {
	base, err := self.world.productFolder(target.EnclaveId)
	if err != nil {
		return err
	}
	root, programs := filepath.Join(base, "root"), filepath.Join(base, "programs")
	if _, err := os.Stat(root); err == nil {
		if err := os.Rename(root, fmt.Sprintf("%s.before-%d", root, target.Incarnation)); err != nil {
			return err
		}
	}
	if err := errors.Join(os.RemoveAll(programs), os.Mkdir(root, 0o755), os.MkdirAll(filepath.Join(programs, "session"), 0o755),
		os.MkdirAll(filepath.Join(programs, "release"), 0o755)); err != nil {
		return err
	}
	binary, err := os.Executable()
	if err != nil {
		return err
	}
	for name, target := range map[string]string{
		userImportRoomUrName: binary, userImportResolveName: binary, userImportPluginName: binary, "release/ur": self.world.root().executable,
		"session/" + userFlClaude: binary, "session/" + userFlCodex: binary,
	} {
		if err := os.Symlink(target, filepath.Join(programs, name)); err != nil {
			return err
		}
	}
	for name, text := range userImportImagePrograms {
		if err := os.WriteFile(filepath.Join(programs, name), []byte(text), 0o755); err != nil {
			return err
		}
	}
	if err := errors.Join(os.WriteFile(filepath.Join(programs, "ur"), []byte(userImportRoomUr), 0o755),
		os.WriteFile(filepath.Join(programs, "resolver.js"), []byte(userImportNodeResolver), 0o644)); err != nil {
		return err
	}
	self.product.base, self.product.hosted, self.root = base, true, root
	roots := os.Getenv("SSL_CERT_FILE")
	self.env = []string{
		"HOME=" + self.path("home"), "XDG_RUNTIME_DIR=" + self.path("run"), "XDG_STATE_HOME=" + self.path("home/.local/state"),
		"XDG_CONFIG_HOME=" + self.path("home/.config"), "UR_INSTANCE=" + userImportRoomInstance,
		"PATH=" + self.searchPath(), "TERM=dumb", userImportRoomTimesEnv + "=" + filepath.Join(base, "token-times"),
		userImportRootEnv + "=" + root, "UR_IMPORT_ROOM_RESOLVER=" + resolver.String(), "CURL_CA_BUNDLE=" + roots, "NODE_EXTRA_CA_CERTS=" + roots,
		"NODE_OPTIONS=--require=" + filepath.Join(programs, "resolver.js"), "npm_config_prefix=" + filepath.Join(root, "usr/local"),
		"npm_config_update_notifier=false",
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.target = target
	self.claim.EnclaveId = target.EnclaveId
	return nil
}

// Where the product's room has what the stand-in's keeps at name.
func (self *userImportProductRoom) path(root string, name string) string {
	folder, rest, _ := strings.Cut(name, "/")
	switch folder {
	case "home":
		folder = "home/agent"
	case "trust":
		folder = "var/lib/ur-import/trust"
	case "bin":
		return filepath.Join(self.base, "programs", rest)
	}
	return filepath.Join(root, folder, rest)
}

// Serves an import's enclave as startUrEnclaveImport does.
func (self *userImportRoom) hostProduct(ctx context.Context, binding *sidecar.EnclaveSshBinding, address netip.Addr, file *sidecar.EnclaveSettingsFile,
	read func(context.Context) (*sidecar.EnclaveDaemonSponsorSettings, error)) (*sidecar.EnclaveDaemonService, error) {
	core := self.room.guest.Sidecar()
	// a failed setup's room can be gone before the case asks whose sessions were its
	self.noteClient()
	target := sidecar.EnclaveLifecycleTarget{EnclaveId: file.EnclaveId, SidecarId: core.Identity().SidecarId}
	for _, incarnation := range file.Incarnations {
		target.Incarnation = max(target.Incarnation, incarnation.Incarnation)
	}
	if err := self.prepareProduct(target, sidecar.DefaultEnclaveContainerSettings().SetupResolverAddress); err != nil {
		return nil, err
	}
	edge := &par15RoomEdge{}
	egress, removeEgress, err := installUserImportEgressOn(ctx, core, edge, sidecar.EnclaveEgressMode(file.Egress))
	if err != nil {
		return nil, fmt.Errorf("put the import's room on its egress: %w", err)
	}
	func() {
		self.product.stateLock.Lock()
		defer self.product.stateLock.Unlock()
		self.product.edge = edge
	}()
	var driver sidecar.ProgramImportDriver = &userImportProductDriver{room: self}
	if self.world.settings.ProductDriver != nil {
		driver = self.world.settings.ProductDriver(self)
	}
	hosted, err := core.HostProgramImportRoom(ctx, sidecar.ProgramImportRoomArgs{
		Settings: sidecar.DefaultProgramImportRoomSettings(), EnclaveId: target.EnclaveId, Incarnation: target.Incarnation,
		Refused: func(op string, err error) {
			self.product.stateLock.Lock()
			setup := self.product.setup
			self.product.stateLock.Unlock()
			said := ""
			if setup != nil {
				said = setup.rootSaid.String()
			}
			dials := self.world.public.siteDials()
			self.world.t.Logf("%s refused %s: %v\nits setup wrote: %s\nthe last sites its network's exits dialed: %+v", self.room.id, op, err, said, dials[max(0, len(dials)-3):])
		},
		LayerPath: self.root, ScratchPath: filepath.Join(self.product.base, "scratch"), ResolverAddress: sidecar.DefaultEnclaveContainerSettings().SetupResolverAddress,
		StartSetup: func(ctx context.Context) (sidecar.ProgramImportRoomContainer, error) {
			system := &userImportRoomSystem{userParContainer: &userParContainer{root: self.root, bin: self.path("bin")}, guest: self.root, room: self}
			system.setup = true
			func() {
				self.product.stateLock.Lock()
				defer self.product.stateLock.Unlock()
				self.product.setup = system
			}()
			settings := sidecar.DefaultEnclaveContainerSettings()
			self.fitContainer(settings)
			container, err := sidecar.NewEnclaveContainer(&sidecar.EnclaveContainerArgs{
				Settings: settings, Role: sidecar.EnclaveContainerRoleSetup, System: system, Firewall: system,
			})
			if err != nil {
				return nil, fmt.Errorf("plan the setup's container: %w", err)
			}
			return container, container.Start(ctx)
		},
		StartAgents: func(ctx context.Context) (sidecar.ProgramImportRoomContainer, *sidecar.EnclaveDaemonService, error) {
			if err := os.MkdirAll(self.path("run/ur"), 0o700); err != nil {
				return nil, nil, err
			}
			service, err := self.serve(ctx, binding, address, read)
			return self.container, service, err
		},
		Driver: driver, Writes: self.product.writes, Log: self.room.guest.Settings.Log,
		Egress: func() sidecar.EnclaveEgressMode {
			if applied, ok := egress.Applied(); ok {
				return applied.Mode
			}
			return ""
		},
	})
	if err != nil {
		removeEgress()
		return nil, fmt.Errorf("host the import's room: %w", err)
	}
	return &sidecar.EnclaveDaemonService{Done: hosted.Done(), Close: func() {
		binding.Close()
		hosted.Close()
		removeEgress()
	}}, nil
}

// Applies the egress mode the room was launched with by the daemon's own plan, over the routes and packet filter of a
// machine that has none, before the room serves.
func installUserImportEgress(ctx context.Context, core *sidecar.Sidecar, mode sidecar.EnclaveEgressMode) (*sidecar.EnclaveEgressPlan, func(), error) {
	return installUserImportEgressOn(ctx, core, &par15RoomEdge{}, mode)
}

// As installUserImportEgress, over the caller's edge, which then says what the plan set.
func installUserImportEgressOn(ctx context.Context, core *sidecar.Sidecar, edge *par15RoomEdge, mode sidecar.EnclaveEgressMode) (*sidecar.EnclaveEgressPlan, func(), error) {
	firewall := sidecar.NewEnclaveHostFirewall(&sidecar.EnclaveHostFirewallArgs{System: edge})
	if err := firewall.Install(ctx, &sidecar.EnclaveFirewallPlan{TunInterface: "ur-ur", Mode: sidecar.EnclaveEgressNone}); err != nil {
		return nil, nil, err
	}
	plan, err := sidecar.NewEnclaveEgressPlan(&sidecar.EnclaveEgressPlanArgs{Tun: edge, Firewall: firewall})
	if err != nil {
		return nil, nil, err
	}
	if err := plan.Apply(ctx, &sidecar.EnclaveEgressState{Mode: mode}); err != nil {
		return nil, nil, err
	}
	remove, err := core.InstallWebFetchEnclaveEgress(plan)
	return plan, remove, err
}

// Whether the daemon's plan has the machine's default route open, as it left the edge.
func (self *userImportRoom) routed() bool {
	self.product.stateLock.Lock()
	edge := self.product.edge
	self.product.stateLock.Unlock()
	if edge == nil {
		return false
	}
	edge.stateLock.Lock()
	defer edge.stateLock.Unlock()
	return edge.routed
}

// A command of the daemon's as the container of this room runs it: its container paths mapped into the root, and what the
// image gives each process beside what the command sets.
func (self *userImportRoom) enter(argv []string, environ []string) ([]string, []string) {
	mapped := slices.Clone(argv)
	for index, argument := range mapped {
		mapped[index] = self.outside(argument)
	}
	entered, given := []string{}, map[string]bool{}
	for _, entry := range environ {
		name, value, _ := strings.Cut(entry, "=")
		given[name] = true
		entered = append(entered, name+"="+self.outside(value))
	}
	for _, entry := range self.env {
		if name, _, _ := strings.Cut(entry, "="); !given[name] {
			entered = append(entered, entry)
		}
	}
	return mapped, entered
}

// A path of the container's as the runner has it. One that already is the runner's, and any other text, stays.
func (self *userImportRoom) outside(text string) string {
	if strings.HasPrefix(text, self.product.base+"/") {
		return text
	}
	return userImportOutside(self.root, text)
}

// The same for a program that knows the container's root alone.
func userImportOutside(root string, text string) string {
	// the runner's own folder for a test can begin with /work too
	if strings.HasPrefix(text, root+"/") {
		return text
	}
	for _, folder := range userImportContainerFolders {
		if text == folder || strings.HasPrefix(text, folder+"/") {
			return filepath.Join(root, text)
		}
	}
	return text
}

// Notes a command as it begins and, in a setup, what it could reach of the container's socket or a token.
func (self *userImportRoom) entered(argv []string, environ []string, setup bool) {
	exposed := []string{}
	if setup {
		if _, err := os.Stat(self.path("run/ur")); err == nil {
			exposed = append(exposed, "the socket's folder")
		}
		for _, entry := range environ {
			if strings.Contains(entry, sidecar.GatewayTokenPrefix) {
				exposed = append(exposed, "a gateway token")
			}
		}
	}
	self.product.stateLock.Lock()
	defer self.product.stateLock.Unlock()
	self.product.ran = append(self.product.ran, strings.Join(argv, " "))
	self.product.exposed = append(self.product.exposed, exposed...)
}

// Starts the recorded harness as the import's agent.
type userImportProductDriver struct {
	room *userImportRoom
}

var _ sidecar.ProgramImportDriver = (*userImportProductDriver)(nil)

// Keeps what the product asks of the import's harness, and starts the room on it.
func (self *userImportProductDriver) StartImport(ctx context.Context, start *sidecar.ProgramImportDriverStart) (sidecar.ProgramImportDriven, error) {
	if start.Home != "/home/agent" || start.Workspace != "/work" || start.User != "1000:1000" || start.Container == nil || start.Check == nil {
		return nil, fmt.Errorf("the import's harness was given %+v", start)
	}
	command := []string{"ur", "install", start.Harness, "--gateway"}
	func() {
		self.room.product.stateLock.Lock()
		defer self.room.product.stateLock.Unlock()
		self.room.product.start = start
		self.room.stateLock.Lock()
		defer self.room.stateLock.Unlock()
		self.room.install = &sidecar.ProgramImportInstall{Command: command, Workspace: start.Workspace, Model: start.Model, Environment: start.Environment}
	}()
	if err := self.room.start(ctx); err != nil {
		return nil, err
	}
	return &userImportProductDriven{room: self.room, name: start.Name, done: make(chan struct{})}, nil
}

// The recorded harness as the room watches it.
type userImportProductDriven struct {
	room *userImportRoom
	name string
	once sync.Once
	done chan struct{}
}

var _ sidecar.ProgramImportDriven = (*userImportProductDriven)(nil)

// At work once the room has begun a turn.
func (self *userImportProductDriven) Agent() sidecar.HarnessManageAgent {
	self.room.stateLock.Lock()
	defer self.room.stateLock.Unlock()
	status := sidecar.AgentStateIdle
	if 0 < self.room.turns {
		status = sidecar.AgentStateWorking
	}
	return sidecar.HarnessManageAgent{Name: self.name, Id: self.room.agentId, Model: self.room.install.Model, Run: self.room.runId, Status: status}
}

// The commands the harness was given in its room.
func (self *userImportProductDriven) Commands() map[string]string {
	commands, err := self.room.commands()
	if err != nil {
		self.room.world.t.Errorf("the import's commands: %v", err)
	}
	return commands
}

// Whether the product has attached to the harness.
func (self *userImportProductDriven) Attached() bool {
	self.room.product.stateLock.Lock()
	defer self.room.product.stateLock.Unlock()
	return self.room.product.attached
}

// Closes with the harness.
func (self *userImportProductDriven) Done() <-chan struct{} { return self.done }

// May be called more than once.
func (self *userImportProductDriven) Close() {
	self.once.Do(func() { close(self.done) })
}

// Asks the import's owner whether a turn may start, nil before its agent started.
func (self *userImportRoom) productCheck() func(context.Context) error {
	self.product.stateLock.Lock()
	defer self.product.stateLock.Unlock()
	if self.product.start == nil {
		return nil
	}
	return self.product.start.Check
}

// Every command the daemon ran in the container of this room, in order.
func (self *userImportRoom) productRuns() []string {
	self.product.stateLock.Lock()
	defer self.product.stateLock.Unlock()
	return slices.Clone(self.product.ran)
}

// What a setup's commands could reach that no setup may.
func (self *userImportRoom) productExposed() []string {
	self.product.stateLock.Lock()
	defer self.product.stateLock.Unlock()
	return slices.Clone(self.product.exposed)
}

// The import's archives in the person's vault as their own desk reads them, by file name; none where nothing answers.
func (self *userImportRoomWorld) productArchives(ctx context.Context, enclave string) (map[string][]byte, error) {
	client := self.desk.core.EvsClient()
	if client == nil {
		return nil, errors.New("the desk reads no vault")
	}
	archives := map[string][]byte{}
	for _, name := range []string{"snapshot.tar.zst", "pack.tar.gz"} {
		out := &strings.Builder{}
		_, err := client.Repo(self.vaultId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: path.Join("imports", enclave, name), Fresh: true, MaxByteCount: 256 * 1024 * 1024}, out)
		if errors.Is(err, sidecar.ErrEvsPathAbsent) {
			continue
		}
		if err != nil {
			return nil, err
		}
		archives[name] = []byte(out.String())
	}
	return archives, nil
}
