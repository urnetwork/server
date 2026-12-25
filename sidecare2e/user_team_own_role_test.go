//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// TEAM-3's address ranges: a role of the team's own (DESIGN.md 7.5, 8.5, 17.4; owner decisions 909 and 911), which Ana,
// the Owner, makes at a stock `ur`, whose people get their devices' addresses in its range and reach what its rule
// allows. Her phone adds the second person, and the role goes at the terminal again.
//
// A device keeps the address it holds when its role goes: no held address moves yet (DESIGN.md 17.4).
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
	"testing"
	"time"

	"github.com/urnetwork/connect"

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
// Fay, in no role, stands outside the range and reaches nothing. When Ana takes the role away an open connection of
// Cleo's ends, nobody reaches the port, and every device keeps the address it holds. Under chaos api's answer to one of
// the two saves is lost: Ana is told so, and finds the change in force once.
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
		_, fayLaptop := enrollUserTeam4Member(ctx, t, world, team, ana, "fay", bridge.MemberRole_MEMBER_ROLE_MEMBER)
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
		if words := laptop.Terminal(ctx, t, "admin", "roles").Finish(); !strings.Contains(words, "no role of the team's own") {
			t.Fatalf("ur admin roles of a team that made none: %q", words)
		}
		role.claim(ctx, t, "build1")
		role.version = role.standing(ctx, t)
		role.requireReach(ctx, t, "cleo", userTeam3RolePort, false)

		// 1. Ana makes the role at her terminal, for Cleo, with the one port of build1 it reaches.
		to := "sidecar:" + build1.Sidecar().Identity().SidecarId.String()
		over := run.Disturb(t, world, 0, 2, userLostConfigBase())
		words, err := role.change(ctx, t, "add", userTeam3RoleName, "--range=/24", "--person="+cleo.Email, fmt.Sprintf("--reach=%s#tcp:%d", to, userTeam3RolePort))
		over()
		if lost := run.Picks(0, 2); lost != (err != nil) {
			t.Fatalf("ur admin roles add with its answer lost %t: %v\n%s", lost, err, words)
		} else if lost {
			// she is told that no answer came, and her list shows the role all the same
			role.adopted(ctx, t, role.standing(ctx, t), laptop.Binding.SidecarId)
		} else {
			role.adopted(ctx, t, userTeam4SavedAt(t, words), laptop.Binding.SidecarId)
		}
		if listed := laptop.Terminal(ctx, t, "admin", "roles").Finish(); strings.Count(listed, "group:"+userTeam3RoleName) != 1 {
			t.Fatalf("ur admin roles lists the role as %q", listed)
		}
		shown := regexp.MustCompile(regexp.QuoteMeta(userTeam3RoleName) + ` (\S+), 0 of 254 addresses in use`).FindStringSubmatch(words)
		if shown == nil {
			t.Fatalf("ur admin roles add shows no range: %q", words)
		}
		closing.Screens().Showed("ana's laptop", "ur admin roles add", words)
		// she signs for the member the server's directory says Cleo's email is, so the change names it before she confirms
		closing.Screens().Says("ana's laptop", "ur admin roles add", userTeam3RoleName, strings.ToLower(cleo.Email), fmt.Sprintf("tcp:%d", userTeam3RolePort),
			fmt.Sprintf("user %s is member %s (member)", strings.ToLower(cleo.Email), cleo.MemberId))
		ranged := netip.MustParsePrefix(shown[1])
		block := role.bridges.block
		if ranged.Bits() != 24 || !block.Contains(ranged.Addr()) || ranged.Addr() == block.Addr() {
			t.Fatalf("the role's range is %s in %s", ranged, block)
		}

		// 2. Her phone's Team screen shows the same role, and puts Eli in it.
		role.awaitOnPhone(ctx, t, phone, ranged, 1, 0)
		over = run.Disturb(t, world, 1, 2, userLostConfigBase())
		version := role.addOnPhone(ctx, t, phone, eli, run.Picks(1, 2))
		over()
		role.adopted(ctx, t, version, phone.app.Core().Identity().SidecarId)

		// 3. A device's first address is in its first role's range, and one in no role's stays out of it.
		for _, name := range []string{"cleo", "eli"} {
			before := role.seenBy(ctx, name)
			if address := role.claim(ctx, t, name); !ranged.Contains(address) {
				t.Fatalf("%s's laptop stands at %s, outside %s; it read %s before its claim and reads %s", name, address, ranged,
					before, role.seenBy(ctx, name))
			}
		}
		if address := role.claim(ctx, t, "fay"); ranged.Contains(address) {
			t.Fatalf("Fay's laptop, in no role, stands at %s in %s", address, ranged)
		}
		role.awaitOnPhone(ctx, t, phone, ranged, 2, 2)

		// 4. The role's people reach the port its rule names, and nothing beside it; Fay reaches neither.
		for _, name := range []string{"cleo", "eli"} {
			role.requireReach(ctx, t, name, userTeam3RolePort, true)
			role.requireReach(ctx, t, name, userTeam3PrivatePort, false)
		}
		role.requireReach(ctx, t, "fay", userTeam3RolePort, false)
		role.requireReach(ctx, t, "fay", userTeam3PrivatePort, false)
		open, reader := role.dial(ctx, t, "cleo", userTeam3RolePort)
		defer open.Close()

		// 5. The role goes: the open connection ends, the port is shut to both, and no device's address moves.
		if words, err = role.change(ctx, t, "rm", userTeam3RoleName); err != nil {
			t.Fatalf("ur admin roles rm: %v\n%s", err, words)
		}
		role.adopted(ctx, t, userTeam4SavedAt(t, words), laptop.Binding.SidecarId)
		role.requireEnded(t, "cleo", open, reader, userTeam3RolePort)
		for _, name := range []string{"cleo", "eli"} {
			role.requireReach(ctx, t, name, userTeam3RolePort, false)
		}
		role.requireAddresses(ctx, t)
		if words := laptop.Terminal(ctx, t, "admin", "roles").Finish(); !strings.Contains(words, "no role of the team's own") {
			t.Errorf("ur admin roles after the role went: %q", words)
		}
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
	for _, device := range self.bridges.devices {
		if device.filer, err = self.bridges.newFiler(device); err != nil {
			t.Fatal(err)
		}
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

// The team's roles as name's own device reads them, and the log's version it reads them at, for a failure's words.
func (self *userTeam3Role) seenBy(ctx context.Context, name string) string {
	device := self.wires[name].t3
	version := device.Follower().Client().Pin().GetVersion()
	views, err := device.Sidecar().TeamRoles(ctx)
	if err != nil {
		return fmt.Sprintf("no roles at %d: %v", version, err)
	}
	words, err := json.Marshal(sidecar.TeamRolesAnswerOf(views))
	if err != nil {
		return fmt.Sprintf("no roles at %d: %v", version, err)
	}
	return fmt.Sprintf("%s at %d as %s", words, version, device.Sidecar().Identity().SidecarId)
}

// Every device holds the address it claimed, as Ana's laptop reads the team's signed log.
func (self *userTeam3Role) requireAddresses(ctx context.Context, t testing.TB) {
	t.Helper()
	follower := self.ana.Follower()
	userRecoveryWait(ctx, t, "every device at the address it claimed", func() (bool, error) {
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
		for device, address := range self.addresses {
			held, bytes := ledger.Address(device.SidecarId()), address.As4()
			if held == nil || held.HostBits != uint32(binary.BigEndian.Uint16(bytes[2:])) {
				return false, fmt.Errorf("%s claimed %s and the log holds %+v", device.name, address, held)
			}
		}
		return true, nil
	})
}

// `ur admin roles` with a change on Ana's laptop, which she confirms. The team's rules name people by email, so ur first
// asks to read the team's members, which she approves at the page it names once the page shows her terminal's code; a
// change that leaves nobody named asks for none. The answer is the change as it showed it, and what it did.
func (self *userTeam3Role) change(ctx context.Context, t testing.TB, arguments ...string) (string, error) {
	t.Helper()
	terminal := self.laptop.Terminal(ctx, t, append([]string{"admin", "roles"}, arguments...)...)
	if arguments[0] != "rm" {
		prompt := userTeam4CommandPrompt.FindStringSubmatch(terminal.Await("Approve only if the page shows this code:\r\n\r\n") + terminal.Await("\r\n\r\n"))
		if prompt == nil {
			t.Fatalf("ur admin roles shows no page and code: %q", terminal.screen())
		}
		owner := self.team.Owner
		signIn := strings.TrimPrefix(worldTeamCredential(self.team.NetworkId, self.team.networkName, owner.UserId, server.Id(owner.MemberId)), "Bearer ")
		if code := answerUserCommandConsent(ctx, t, self.base, "ana's laptop", prompt[1], signIn, "/network/members", true); code != prompt[2] {
			t.Fatalf("the page shows the code %s and Ana's terminal %s", code, prompt[2])
		}
	}
	shown := terminal.Await("[y/N] ")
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
// the log that far.
func (self *userTeam3Role) awaitOnPhone(ctx context.Context, t testing.TB, phone *userSdkPhone, ranged netip.Prefix, people int, held int) {
	t.Helper()
	userRecoveryWait(ctx, t, "the role on Ana's phone", func() (bool, error) {
		shown, err := phone.app.Team().OwnRoles()
		if err != nil {
			return false, err
		}
		answer := &struct {
			Ok    bool                      `json:"ok"`
			Roles []*sidecar.TeamRoleAnswer `json:"roles"`
		}{}
		if err := json.Unmarshal([]byte(shown), answer); err != nil {
			return false, err
		}
		if !answer.Ok || len(answer.Roles) != 1 || answer.Roles[0].Name != userTeam3RoleName || answer.Roles[0].Range != ranged.String() ||
			len(answer.Roles[0].People) != people || answer.Roles[0].HeldCount != held {
			return false, fmt.Errorf("it shows %s", shown)
		}
		return true, nil
	})
}

// Ana puts person in the role on her phone's Team screen, which plans the change, shows it with the one member it newly
// names, and saves it. The answer is the version it is in force from; with the save's answer lost the phone says that
// none came.
func (self *userTeam3Role) addOnPhone(ctx context.Context, t testing.TB, phone *userSdkPhone, person *WorldTeamMember, lost bool) uint64 {
	t.Helper()
	request := &sidecar.TeamRoleRequest{Name: userTeam3RoleName, AddPeople: []string{person.Email}}
	ask := func(call func(requestJson string) (string, error), reply any) (string, error) {
		encoded, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		words, err := call(string(encoded))
		if err != nil {
			t.Fatal(err)
		}
		return words, json.Unmarshal([]byte(words), reply)
	}
	planned := &struct {
		Ok   bool                        `json:"ok"`
		Plan *sidecar.TeamRolePlanAnswer `json:"plan"`
	}{}
	if words, err := ask(phone.app.Team().PlanOwnRole, planned); err != nil || !planned.Ok || planned.Plan == nil ||
		planned.Plan.Role == nil || len(planned.Plan.Role.People) != 2 || planned.Plan.PreviewOnly || planned.Plan.Rules == nil ||
		len(planned.Plan.Rules.Resolutions) != 1 || planned.Plan.Rules.Resolutions[0].Text != strings.ToLower(person.Email) ||
		planned.Plan.Rules.Resolutions[0].Id != person.MemberId.String() {
		t.Fatalf("the phone's plan: %s, %v", words, err)
	}
	request.Digest = planned.Plan.Digest
	saved := &struct {
		Ok    bool                        `json:"ok"`
		Saved *sidecar.TeamRoleSaveAnswer `json:"saved"`
	}{}
	if words, err := ask(phone.app.Team().SaveOwnRole, saved); err != nil || saved.Ok == lost || saved.Ok != (saved.Saved != nil) {
		t.Fatalf("the phone's save with its answer lost %t: %s, %v", lost, words, err)
	}
	if lost {
		return self.standing(ctx, t)
	}
	return saved.Saved.EntryVersion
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
