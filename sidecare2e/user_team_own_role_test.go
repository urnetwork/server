//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// TEAM-3's address ranges: a role of the team's own (DESIGN.md 7.5, 8.5, 17.4; owner decisions 909, 911 and 1286), which
// Ana, the Owner, makes at a stock `ur`, an entry of the access policy with its people in a group, whose devices get
// their addresses in its range and reach what the group's rule allows. Her phone adds the second person, and at her
// terminal she gives a third person's laptop its address. She then puts herself and that third person in the role, whose
// devices stand outside its range: each moves into it by itself, and what was open to the old address ends. The role goes
// at the terminal again: the devices keep the addresses they hold then, since no range is left for them to stand in, and
// its people keep what its group's rule allows until she takes that rule away too.
package sidecare2e

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	mathrand "math/rand/v2"
	"net"
	"net/netip"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The role, which no server may read, and build1's ports: the one its rule names and the one beside it.
const (
	userTeam3RoleName    = "northern-crew"
	userTeam3RolePort    = 22
	userTeam3PrivatePort = 8080
)

// Cleo and Eli stand in the role's range and reach the one port its rule allows, Eli once Ana's phone put him in it.
// Fay, in no role, stands outside the range and reaches nothing, until Ana puts Fay and herself in it: Fay's laptop and
// build1 move into the range, build1's port is reached there and no more at its old address, and an open connection of
// Cleo's ends. When Ana takes the role away every device keeps the address it holds and the next one goes on; when she
// takes the rule away it ends, and nobody reaches the port. Under chaos api's answer to one of the two saves is lost: Ana is told so, and finds the change in
// force once.
func TestE2eUserTeam3OwnRole(t *testing.T) {
	requireUserSdkFixture(t)
	run := newUserVariantRun(t, "TEAM-3", userVariantHosted)
	closing := newCaseClose(t, "TEAM-3", nil)
	closing.leaveOut("the case moves a few lines over flows whose meters NET and WEB read", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case reads who signed each change in the network's own log", sidecartest.CaseCheckRecord)
	closing.leaveOut("each save of the role is read where it lands", sidecartest.CaseCheckOnce)
	e2eTestEnv().Run(t, func(t testing.TB) {
		variant := DefaultUserVariantSettings(userVariantHosted)
		variant.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		variant.Configure = append(variant.Configure, func(settings *WorldSettings) {
			settings.T3.FollowerBridgeBodyJudge = true
			settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		})
		base := newUserVariantBase(t, variant)
		world := base.World
		defer installSite1DeviceGrant(t)()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		settings := DefaultWorldTeamSettings()
		settings.Name, settings.OwnerDeviceCount, settings.Tags = "northern-build", 2, []string{"build"}
		settings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			world.FailProgress(t, "create the team", err, nil)
		}
		ana, build1 := team.Owner.Devices()[0], team.Owner.Devices()[1]
		cleo, cleoLaptop := enrollUserTeam4Member(ctx, t, world, team, ana, "cleo", bridge.MemberRole_MEMBER_ROLE_MEMBER)
		eli, eliLaptop := enrollUserTeam4Member(ctx, t, world, team, ana, "eli", bridge.MemberRole_MEMBER_ROLE_MEMBER)
		fay, fayLaptop := enrollUserTeam4Member(ctx, t, world, team, ana, "fay", bridge.MemberRole_MEMBER_ROLE_MEMBER)
		phone, closePhone := openUserDecTeamPhone(ctx, t, world, strings.TrimPrefix(team.Owner.Root, "Bearer "))
		defer closePhone()
		userFindAdmitPhone(ctx, t, ana, phone.app)
		closing.Plant(world.T3().Net().Capture(), "the role's name", userTeam3RoleName)

		handles := *base
		handles.Network, handles.Credential = team.T3Network, strings.TrimPrefix(team.Owner.Root, "Bearer ")
		laptop := handles.openNative(ctx, t, "ana-laptop")
		// ur's own sign-in is an OAuth client, which trusts Go's system roots alone
		laptop.profile.env = append(slices.Clone(laptop.profile.env), "SSL_CERT_FILE="+base.Ingress.RootPath)
		laptop.env = laptop.profile.env
		approveUserStartSelectionDevice(ctx, t, ana, laptop.Binding, team.Owner.MemberId)
		laptop.AwaitStorage(ctx, t, sidecar.StorageModeHosted)

		role := &userTeam3Role{closing: closing, team: team, base: base, ana: ana, laptop: laptop, addresses: map[*itBridgeDevice]netip.Addr{}}
		role.openBridges(ctx, t, map[string]*sidecart3.T3Device{"build1": build1, "cleo": cleoLaptop, "eli": eliLaptop, "fay": fayLaptop})
		if words := laptop.Terminal(ctx, t, "acl", "role").Finish(); !strings.Contains(words, "no role of its own yet") {
			t.Fatalf("ur acl role of a team that made none: %q", words)
		}
		role.claim(ctx, t, "build1")
		role.version = role.standing(ctx, t)
		role.requireReach(ctx, t, "cleo", userTeam3RolePort, false)

		// 1. Ana makes the role at her terminal, puts Cleo in it, and gives its group the one port of build1 it reaches.
		to := "sidecar:" + build1.Sidecar().Identity().SidecarId.String()
		over := run.Disturb(t, world, 0, 2, userLostConfigBase())
		words, err := role.change(ctx, t, false, "role", "add", userTeam3RoleName, "--range=24")
		over()
		if lost := run.Picks(0, 2); lost != (err != nil) {
			t.Fatalf("ur acl role add with its answer lost %t: %v\n%s", lost, err, words)
		} else if lost {
			// she is told that no answer came, and her list shows the role all the same
			role.adopted(ctx, t, role.standing(ctx, t), laptop.Binding.SidecarId)
		} else {
			role.adopted(ctx, t, userTeam4SavedAt(t, words), laptop.Binding.SidecarId)
		}
		words = role.save(ctx, t, laptop.Binding.SidecarId, true, "group", "add", userTeam3RoleName, cleo.Email)
		closing.Screens().Showed("ana's laptop", "ur acl group add", words)
		// she signs for the member the server's directory says Cleo's email is, so the change names it before she confirms
		closing.Screens().Says("ana's laptop", "ur acl group add", userTeam3RoleName, strings.ToLower(cleo.Email), fmt.Sprintf("is member %s", cleo.MemberId))
		words = role.save(ctx, t, laptop.Binding.SidecarId, false, "rule", "add", "--src=group:"+userTeam3RoleName, "--dst="+to, "--allow=dial",
			fmt.Sprintf("--ports=tcp:%d", userTeam3RolePort))
		closing.Screens().Showed("ana's laptop", "ur acl rule add", words)
		closing.Screens().Says("ana's laptop", "ur acl rule add", userTeam3RoleName, fmt.Sprintf("tcp:%d", userTeam3RolePort))
		listed := laptop.Terminal(ctx, t, "acl", "role").Finish()
		shown := regexp.MustCompile(regexp.QuoteMeta(userTeam3RoleName)+` \(\S+\)  1 person, 1 device, addresses (\S+)`).FindAllStringSubmatch(listed, -1)
		if len(shown) != 1 {
			t.Fatalf("ur acl role lists the role as %q", listed)
		}
		block := role.bridges.block
		blockBytes := block.Addr().As4()
		// the policy writes a range without the block's own two numbers
		ranged := netip.MustParsePrefix(fmt.Sprintf("%d.%d.%s", blockBytes[0], blockBytes[1], shown[0][1]))
		if ranged.Bits() != 24 || !block.Contains(ranged.Addr()) || ranged.Addr() == block.Addr() {
			t.Fatalf("the role's range is %s in %s", ranged, block)
		}

		// 2. Her phone's Team screen shows the same role, and puts Eli in it.
		roleKey := role.awaitOnPhone(ctx, t, phone, ranged, 1, 0, false)
		over = run.Disturb(t, world, 1, 2, userLostConfigBase())
		version := role.addOnPhone(ctx, t, phone, roleKey, eli, run.Picks(1, 2))
		over()
		role.adopted(ctx, t, version, phone.app.Core().Identity().SidecarId)

		// 3. A device's first address is in its first role's range, and one in no role's stays out of it.
		for _, name := range []string{"cleo", "eli"} {
			before := role.seenBy(name)
			if address := role.claim(ctx, t, name); !ranged.Contains(address) {
				t.Fatalf("%s's laptop stands at %s, outside %s; it read %s before its claim and reads %s", name, address, ranged,
					before, role.seenBy(name))
			}
		}
		// Fay's laptop takes none for itself: Ana gives it one at her terminal
		if address := role.assign(ctx, t, "fay"); ranged.Contains(address) {
			t.Fatalf("Fay's laptop, in no role, stands at %s in %s", address, ranged)
		}
		role.awaitOnPhone(ctx, t, phone, ranged, 2, 2, false)

		// 4. The role's people reach the port its rule names, and nothing beside it; Fay reaches neither.
		for _, name := range []string{"cleo", "eli"} {
			role.requireReach(ctx, t, name, userTeam3RolePort, true)
			role.requireReach(ctx, t, name, userTeam3PrivatePort, false)
		}
		role.requireReach(ctx, t, "fay", userTeam3RolePort, false)
		role.requireReach(ctx, t, "fay", userTeam3PrivatePort, false)
		open, reader := role.dial(ctx, t, "cleo", userTeam3RolePort)
		defer open.Close()

		// 5. Ana puts herself and Fay in the role: build1 and Fay's laptop, which stood outside its range, move into it by
		// themselves. The connection open to build1 ends, nothing answers at its old address, and all of them reach it at
		// its new one. Cleo's and Eli's laptops stay where they stood.
		role.save(ctx, t, laptop.Binding.SidecarId, true, "group", "add", userTeam3RoleName, fay.Email, team.Owner.Email)
		left := role.addresses[role.wires["build1"]]
		role.awaitMoved(ctx, t, ranged, "build1", "fay")
		role.requireEnded(t, "cleo", open, reader, userTeam3RolePort)
		attempt, stop := context.WithTimeout(ctx, role.bridges.settings.AttemptTimeout)
		if conn, err := role.wires["cleo"].currentWire().DialTcp(attempt, netip.AddrPortFrom(left, userTeam3RolePort)); err == nil {
			conn.Close()
			t.Errorf("build1 answers at %s still, which it left", left)
		}
		stop()
		for _, name := range []string{"eli", "fay"} {
			role.requireReach(ctx, t, name, userTeam3RolePort, true)
			role.requireReach(ctx, t, name, userTeam3PrivatePort, false)
		}
		role.awaitOnPhone(ctx, t, phone, ranged, 4, 4, true)
		moved, movedReader := role.dial(ctx, t, "cleo", userTeam3RolePort)
		defer moved.Close()

		// 6. The role goes: no device's address moves, and its group's rule stands, so the open connection goes on. The rule
		// goes: the connection ends, and the port is shut to all.
		if words = role.save(ctx, t, laptop.Binding.SidecarId, false, "role", "remove", userTeam3RoleName); !strings.Contains(words, "the rules that name them stay") {
			t.Errorf("ur acl role remove does not say what stays: %q", words)
		}
		if words := laptop.Terminal(ctx, t, "acl", "role").Finish(); !strings.Contains(words, "no role of its own yet") {
			t.Errorf("ur acl role after the role went: %q", words)
		}
		role.requireAddresses(ctx, t)
		if err := net3RoundTrip(moved, movedReader, role.bridges, "cleo", role.services[userTeam3RolePort].owner,
			netip.AddrPortFrom(role.addresses[role.wires["build1"]], userTeam3RolePort)); err != nil {
			t.Errorf("Cleo's open connection after the role alone went: %v", err)
		}
		role.save(ctx, t, laptop.Binding.SidecarId, false, "rule", "remove", role.ruleId(t))
		role.requireEnded(t, "cleo", moved, movedReader, userTeam3RolePort)
		for _, name := range []string{"cleo", "eli", "fay"} {
			role.requireReach(ctx, t, name, userTeam3RolePort, false)
		}
		role.requireAddresses(ctx, t)
		closing.finish(ctx, t)
		run.Complete()
	})
}

// The team's private network and Ana's laptop, at which she changes its roles.
type userTeam3Role struct {
	closing *caseClose
	team    *WorldTeam
	base    *userVariantWorld
	ana     *sidecart3.T3Device
	laptop  *userVariantNative

	bridges   *ItBridgeWorld
	wires     map[string]*itBridgeDevice
	services  map[uint16]*itBridgeService
	addresses map[*itBridgeDevice]netip.Addr
	// the log's position at the last change of the role
	version uint64
}

// The wires of devices on the team's private network, and a service on both of build1's ports.
func (self *userTeam3Role) openBridges(ctx context.Context, t testing.TB, devices map[string]*sidecart3.T3Device) {
	t.Helper()
	world := self.base.World
	settings := DefaultItBridgeSettings()
	settings.Seed = 3
	exchange := world.T3().Settings().Exchange
	// the bridge's random choices come from its seed, so a failed run can be made again
	self.bridges = &ItBridgeWorld{
		t: t, settings: settings, world: world, network: self.team.WorldNetwork,
		random: mathrand.New(mathrand.NewPCG(settings.Seed, 0)), exchangeSettings: exchange,
		clientStrategy: connect.NewClientStrategy(world.T3().Context(), exchange.ClientStrategy), transportSettings: exchange.Transport,
	}
	t.Cleanup(self.bridges.Close)
	root := t.TempDir()
	self.wires, self.services = map[string]*itBridgeDevice{}, map[uint16]*itBridgeService{}
	for name, device := range devices {
		peer := &itBridgeDevice{world: self.bridges, t3: device, settings: settings.Wire, name: name,
			postureDirectory: filepath.Join(root, name), dialer: newItBridgeDialer(name)}
		self.bridges.devices = append(self.bridges.devices, peer)
		if err := peer.startWire(); err != nil {
			t.Fatal(err)
		}
		self.wires[name] = peer
	}
	self.bridges.owner = self.wires["build1"]
	for _, port := range []uint16{userTeam3RolePort, userTeam3PrivatePort} {
		service, err := newItBridgeService(fmt.Sprintf("build1-%d", port), settings.ReadByteCount)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(service.close)
		self.services[port] = service
		self.wires["build1"].dialer.AddSubnet(netip.PrefixFrom(netip.MustParseAddr("127.0.0.1"), 32), port, service)
	}
	block, err := self.bridges.readBlock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	self.bridges.block = block
	// each computer keeps its address in its first role's range, as `ur daemon` does beside its bridge
	followCtx, stop := context.WithCancel(context.Background())
	followers := sync.WaitGroup{}
	t.Cleanup(func() {
		stop()
		followers.Wait()
	})
	for _, device := range self.bridges.devices {
		if device.filer, err = self.bridges.newFiler(device); err != nil {
			t.Fatal(err)
		}
		followers.Add(1)
		go func() {
			defer followers.Done()
			device.filer.FollowAddress(followCtx)
		}()
	}
}

// The first address name's device takes for itself.
func (self *userTeam3Role) claim(ctx context.Context, t testing.TB, name string) netip.Addr {
	t.Helper()
	device := self.wires[name]
	claimed, err := device.filer.ClaimAddress(ctx, &sidecar.BridgeFileOrigin{Act: sidecar.SidecarActConfirmed}, netip.Addr{})
	if err != nil || claimed == nil || !claimed.AddressFiled || !self.bridges.block.Contains(claimed.Address) {
		t.Fatalf("%s's address: %+v, %v", name, claimed, err)
	}
	self.addresses[device] = claimed.Address
	return claimed.Address
}

// The first address of name's device as Ana gives it at her terminal, an admin's assignment: her no leaves the device
// without one, her yes gives it the one ur shows, and every device hears of it.
func (self *userTeam3Role) assign(ctx context.Context, t testing.TB, name string) netip.Addr {
	t.Helper()
	device := self.wires[name]
	answer := func(line string) (string, error) {
		terminal := self.laptop.Terminal(ctx, t, "tun", "ip", "auto", "--device="+device.SidecarId().String())
		terminal.Await("[y/N] ")
		terminal.Answer(line)
		return terminal.End()
	}
	if words, err := answer("no"); err == nil || !strings.Contains(words, "not confirmed") {
		t.Fatalf("ur tun ip --device after a no: %v\n%s", err, words)
	}
	self.awaitLedger(ctx, t, name+" without an address", func(ledger *sidecar.BridgeLedger) error {
		if held := ledger.Address(device.SidecarId()); held != nil {
			return fmt.Errorf("the log holds %+v", held)
		}
		return nil
	})
	words, err := answer("yes")
	if err != nil {
		t.Fatalf("ur tun ip --device: %v\n%s", err, words)
	}
	shown := regexp.MustCompile(`(?m)^assigned\s+(\S+?)\r?$`).FindStringSubmatch(words)
	if shown == nil {
		t.Fatalf("ur tun ip --device names no address: %q", words)
	}
	address, err := netip.ParseAddr(shown[1])
	if err != nil || !self.bridges.block.Contains(address) {
		t.Fatalf("ur tun ip --device gave %s in %s: %v", shown[1], self.bridges.block, err)
	}
	self.addresses[device] = address
	self.requireAddresses(ctx, t)
	if err := self.bridges.AwaitAdopted(ctx, self.standing(ctx, t)); err != nil {
		self.bridges.FailProgress(t, "the devices take the assigned address", err, nil)
	}
	return address
}

// The team's roles as name's own device reads them, and the log's version it reads them at, for a failure's words.
func (self *userTeam3Role) seenBy(name string) string {
	device := self.wires[name].t3
	version := device.Follower().Client().Pin().GetVersion()
	access, err := device.Sidecar().TeamAccess()
	if err != nil {
		return fmt.Sprintf("no roles at %d: %v", version, err)
	}
	words, err := json.Marshal(slices.DeleteFunc(access.Roles, func(role *sidecar.TeamAccessRole) bool { return role.Kind != sidecar.TeamAccessRoleOwn }))
	if err != nil {
		return fmt.Sprintf("no roles at %d: %v", version, err)
	}
	return fmt.Sprintf("%s at %d as %s", words, version, device.Sidecar().Identity().SidecarId)
}

// Every device holds the address it claimed, as Ana's laptop reads the team's signed log.
func (self *userTeam3Role) requireAddresses(ctx context.Context, t testing.TB) {
	t.Helper()
	self.awaitLedger(ctx, t, "every device at the address it holds", func(ledger *sidecar.BridgeLedger) error {
		for device, address := range self.addresses {
			held, bytes := ledger.Address(device.SidecarId()), address.As4()
			if held == nil || held.HostBits != uint32(binary.BigEndian.Uint16(bytes[2:])) {
				return fmt.Errorf("%s stands at %s and the log holds %+v", device.name, address, held)
			}
		}
		return nil
	})
}

// The id of the one rule that names the role's group, as Ana's laptop reads the policy in force.
func (self *userTeam3Role) ruleId(t testing.TB) string {
	t.Helper()
	access, err := self.ana.Sidecar().TeamAccess()
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, rule := range access.Rules {
		if slices.Contains(rule.Src, "group:"+userTeam3RoleName) {
			ids = append(ids, rule.RuleId.String())
		}
	}
	if len(ids) != 1 {
		t.Fatalf("%d rules name the role's group", len(ids))
	}
	return ids[0]
}

// A change that must be saved, which every device then takes, and what ur said of it.
func (self *userTeam3Role) save(ctx context.Context, t testing.TB, signer sidecar.Id, names bool, arguments ...string) string {
	t.Helper()
	words, err := self.change(ctx, t, names, arguments...)
	if err != nil {
		t.Fatalf("ur acl %s: %v\n%s", strings.Join(arguments[:2], " "), err, words)
	}
	self.adopted(ctx, t, userTeam4SavedAt(t, words), signer)
	return words
}

// `ur acl` with a change on Ana's laptop, which she confirms. The team's rules name people by email, so for one that
// names somebody new to them ur first asks to read the team's members, which she approves at the page it names, where
// she types her terminal's code. The answer is the change as it showed it, and what it did.
func (self *userTeam3Role) change(ctx context.Context, t testing.TB, names bool, arguments ...string) (string, error) {
	t.Helper()
	terminal := self.laptop.Terminal(ctx, t, append([]string{"acl"}, arguments...)...)
	if names {
		owner := self.team.Owner
		signIn := strings.TrimPrefix(worldTeamCredential(self.team.NetworkId, self.team.networkName, owner.UserId, server.Id(owner.MemberId)), "Bearer ")
		self.base.consentCommand(ctx, t, "ana's laptop", terminal, signIn, "/network/members")
	}
	shown := ""
	if arguments[0] == "rule" && arguments[1] == "remove" {
		// Ana has the role's group too by now, and the team has no other rule: ur asks about each by itself before it asks
		// to save
		for _, question := range []string{"You lose access that you have now.", "No rule is left, so nobody reaches anything."} {
			asked := terminal.Await("[y/N] ")
			if !strings.HasSuffix(asked, question+" Go on? [y/N] ") {
				t.Fatalf("%s doesn't ask %q first: %q", terminal.name, question, asked)
			}
			terminal.Answer("yes")
			shown += asked
		}
	}
	shown += terminal.Await("[y/N] ")
	terminal.Answer("yes")
	did, err := terminal.End()
	return shown + did, err
}

// Where the team's log stands, as Ana's laptop reads it: where a save whose answer was lost is in force.
func (self *userTeam3Role) standing(ctx context.Context, t testing.TB) uint64 {
	t.Helper()
	client := self.ana.Follower().Client()
	if err := client.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	return client.Pin().GetVersion()
}

// Every device takes the log at version, the one a save put its change in force from, and the log names signer, the
// device the change was made on, for a config head since the change before it.
func (self *userTeam3Role) adopted(ctx context.Context, t testing.TB, version uint64, signer sidecar.Id) {
	t.Helper()
	if err := self.team.Sync(ctx, version); err != nil {
		t.Fatal(err)
	}
	if err := self.bridges.AwaitAdopted(ctx, version); err != nil {
		self.bridges.FailProgress(t, "the devices take the role", err, nil)
	}
	self.laptop.AwaitConfig(ctx, t, version)
	entries := sidecar.AclLog(self.ana.Follower().Client().State())
	if !slices.ContainsFunc(entries, func(entry sidecar.AclLogEntry) bool {
		return self.version < entry.N && entry.N <= version && entry.SignerSidecarId == signer
	}) {
		t.Fatalf("the log names no config head of %s past %d through %d: %+v", signer, self.version, version, entries)
	}
	self.version = version
}

// Ana's phone lists the role in the range her terminal showed, with its people and the addresses in use, once it has read
// the log that far, and with moved that the team's addresses move with their devices' roles. The answer is the role's key
// on its pages.
func (self *userTeam3Role) awaitOnPhone(ctx context.Context, t testing.TB, phone *userSdkPhone, ranged netip.Prefix, people int64, held int64, moved bool) string {
	t.Helper()
	page := phone.app.OpenTeamRolesViewController(phone.space.GetApi())
	defer page.Close()
	page.Start()
	key := ""
	userRecoveryWait(ctx, t, "the role on Ana's phone", func() (bool, error) {
		snapshot := page.GetSnapshot()
		own := []*sdk.SidecarTeamAccessRoleRow{}
		for i := range snapshot.Rows.Len() {
			if row := snapshot.Rows.Get(i); row.KindId == sdk.SidecarTeamAccessOwn {
				own = append(own, row)
			}
		}
		if len(own) != 1 || own[0].Name != userTeam3RoleName || own[0].Range != ranged.String() || own[0].PersonCount != people || own[0].RangeTaken != held {
			// the page reads the log again as the person asks
			page.Refresh()
			words, err := json.Marshal(own)
			return false, errors.Join(err, fmt.Errorf("it shows %s", words))
		}
		if moves, err := phone.app.Core().TeamAddressMoves(); err != nil || moved && (moves == nil || !moves.On) {
			return false, errors.Join(err, fmt.Errorf("the addresses move: %+v", moves))
		}
		key = own[0].Key
		return true, nil
	})
	return key
}

// Ana puts person in the role on her phone's page of its people, which plans the change, shows it with the one member it
// newly names, and saves it once she confirms it. The answer is the version it is in force from; with the save's answer
// lost the phone says that none came, or finds the change made as it reads the rules again.
func (self *userTeam3Role) addOnPhone(ctx context.Context, t testing.TB, phone *userSdkPhone, roleKey string, person *WorldTeamMember, lost bool) uint64 {
	t.Helper()
	page := phone.app.OpenTeamGroupViewController(phone.space.GetApi(), roleKey)
	defer page.Close()
	page.Start()
	await := func(what string, shows func(page *sdk.SidecarTeamGroupSnapshot) bool) *sdk.SidecarTeamGroupSnapshot {
		t.Helper()
		var snapshot *sdk.SidecarTeamGroupSnapshot
		userRecoveryWait(ctx, t, what+" on the phone's page of the role's people", func() (bool, error) {
			snapshot = page.GetSnapshot()
			if !shows(snapshot) {
				words, err := json.Marshal(snapshot)
				return false, errors.Join(err, fmt.Errorf("it shows %s", words))
			}
			return true, nil
		})
		return snapshot
	}
	email := strings.ToLower(person.Email)
	marked := func(snapshot *sdk.SidecarTeamGroupSnapshot) bool {
		for i := range snapshot.Rows.Len() {
			if row := snapshot.Rows.Get(i); strings.ToLower(row.Email) == email {
				return row.MarkId == sdk.SidecarTeamRulesMarkAdded && row.MemberId == person.MemberId.String()
			}
		}
		return false
	}
	await("the role", func(snapshot *sdk.SidecarTeamGroupSnapshot) bool {
		return snapshot.Role != nil && snapshot.EditReasonId == ""
	})
	// the server's list of the team's members comes on its own
	await("the added person", func(snapshot *sdk.SidecarTeamGroupSnapshot) bool {
		if marked(snapshot) {
			return true
		}
		page.AddPerson(person.Email)
		return false
	})
	page.Review()
	planned := await("the change", func(snapshot *sdk.SidecarTeamGroupSnapshot) bool {
		return snapshot.Change != nil && snapshot.Change.StateId != sdk.SidecarTeamRulesStepReading
	}).Change
	if planned.StateId != sdk.SidecarTeamRulesStepConfirm || !planned.CanConfirm || planned.People.Len() != 1 ||
		strings.ToLower(planned.People.Get(0).Email) != email || planned.People.Get(0).MemberId != person.MemberId.String() {
		words, _ := json.Marshal(planned)
		t.Fatalf("the phone's plan: %s", words)
	}
	page.ConfirmChange(planned.Id)
	saved := await("the save's end", func(snapshot *sdk.SidecarTeamGroupSnapshot) bool {
		return snapshot.Change != nil && snapshot.Change.StateId != sdk.SidecarTeamRulesStepConfirm && snapshot.Change.StateId != sdk.SidecarTeamRulesStepSaving
	}).Change
	if saved.StateId != sdk.SidecarTeamRulesStepDone && !(lost && saved.StateId == sdk.SidecarTeamRulesStepFailed) {
		t.Fatalf("the phone's save with its answer lost %t: %s %s", lost, saved.StateId, saved.ErrorId)
	}
	return self.standing(ctx, t)
}

// A connection of name's device to build1's port, a line having gone each way.
func (self *userTeam3Role) dial(ctx context.Context, t testing.TB, name string, port uint16) (net.Conn, *bufio.Reader) {
	t.Helper()
	address := netip.AddrPortFrom(self.addresses[self.wires["build1"]], port)
	var conn net.Conn
	userRecoveryWait(ctx, t, fmt.Sprintf("%s reaches %s", name, address), func() (bool, error) {
		attempt, cancel := context.WithTimeout(ctx, self.bridges.settings.AttemptTimeout)
		defer cancel()
		var err error
		conn, err = self.wires[name].currentWire().DialTcp(attempt, address)
		return err == nil, err
	})
	reader := bufio.NewReader(conn)
	if err := net3RoundTrip(conn, reader, self.bridges, name, self.services[port].owner, address); err != nil {
		t.Fatalf("%s's line to %s: %v", name, address, err)
	}
	return conn, reader
}

// name's open connection to build1's port is at its end: what she sends next reaches nobody and is answered with a
// reset, by her own device where that took the change first (DESIGN.md D-BRIDGE-7), and build1's reset, where it
// was the first, has ended it already. An idle end hears of the change only so.
func (self *userTeam3Role) requireEnded(t testing.TB, name string, conn net.Conn, reader *bufio.Reader, port uint16) {
	t.Helper()
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	arrivals := len(self.services[port].Arrivals())
	address := netip.AddrPortFrom(self.addresses[self.wires["build1"]], port)
	_, err := conn.Write(itBridgeRequest(name, self.bridges.nonce(), address.String()))
	if err == nil {
		_, err = reader.ReadByte()
	}
	var timeout net.Error
	if err == nil || errors.As(err, &timeout) && timeout.Timeout() {
		t.Errorf("%s's open connection outlives the role: %v", name, err)
	}
	if len(self.services[port].Arrivals()) != arrivals {
		t.Errorf("a line %s sent after the role went reached build1's port %d", name, port)
	}
}

// name's device reaches build1's port, or has its connection refused at the first try.
func (self *userTeam3Role) requireReach(ctx context.Context, t testing.TB, name string, port uint16, reaches bool) {
	t.Helper()
	if reaches {
		conn, _ := self.dial(ctx, t, name, port)
		conn.Close()
		return
	}
	arrivals := len(self.services[port].Arrivals())
	attempt, cancel := context.WithTimeout(ctx, self.bridges.settings.AttemptTimeout)
	defer cancel()
	conn, err := self.wires[name].currentWire().DialTcp(attempt, netip.AddrPortFrom(self.addresses[self.wires["build1"]], port))
	// the tunnel's stack words a refusal, which a dial that goes nowhere never gets
	var refused *net.OpError
	if err == nil {
		conn.Close()
		t.Errorf("%s reaches build1's port %d", name, port)
	} else if !errors.As(err, &refused) || refused.Err == nil || refused.Err.Error() != "connection was refused" {
		t.Errorf("%s's dial of build1's port %d ends with no refusal: %v", name, port, err)
	}
	if len(self.services[port].Arrivals()) != arrivals {
		t.Errorf("a line of %s's reached build1's port %d", name, port)
	}
}

// The devices of names move into ranged by themselves, no other device's address changing, and every device takes the
// log past the last move.
func (self *userTeam3Role) awaitMoved(ctx context.Context, t testing.TB, ranged netip.Prefix, names ...string) {
	t.Helper()
	block := self.bridges.block.Addr().As4()
	self.awaitLedger(ctx, t, "the devices in their role's range", func(ledger *sidecar.BridgeLedger) error {
		for _, name := range names {
			device := self.wires[name]
			held := ledger.Address(device.SidecarId())
			if held == nil {
				return fmt.Errorf("%s holds no address", name)
			}
			address := netip.AddrFrom4([4]byte{block[0], block[1], byte(held.HostBits >> 8), byte(held.HostBits)})
			if !ranged.Contains(address) {
				return fmt.Errorf("%s stands at %s, outside %s", name, address, ranged)
			}
			self.addresses[device] = address
		}
		return nil
	})
	self.requireAddresses(ctx, t)
	version := self.standing(ctx, t)
	if err := self.bridges.AwaitAdopted(ctx, version); err != nil {
		self.bridges.FailProgress(t, "the devices take the moves", err, nil)
	}
	self.laptop.AwaitConfig(ctx, t, version)
}

// Waits until check passes on the ledger Ana's computer reads from the team's signed log.
func (self *userTeam3Role) awaitLedger(ctx context.Context, t testing.TB, phase string, check func(ledger *sidecar.BridgeLedger) error) {
	t.Helper()
	follower := self.ana.Follower()
	userRecoveryWait(ctx, t, phase, func() (bool, error) {
		state, head, _, err := follower.Client().ReadMemberView(ctx)
		if err != nil {
			return false, err
		}
		rows, err := sidecar.NewBridgeLedgerHeadRows(head, nil)
		if err != nil {
			return false, err
		}
		ledger, err := sidecar.OpenBridgeLedger(rows, &sidecar.BridgeLedgerReader{State: state, RepoKeyAt: follower.RepoKeyAt})
		if err != nil {
			return false, err
		}
		if err := check(ledger); err != nil {
			return false, err
		}
		return true, nil
	})
}
