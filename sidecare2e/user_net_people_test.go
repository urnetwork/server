//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// The people of NET-1 to NET-4 and what they hold (INTEGRATION.md section 11's private network): each has a phone app
// and computers that run the stock `ur`, in one Team, in two that share a port, or alone on Community. What one member
// asks another waits in the Team's record, which its Owner opened.

package sidecare2e

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// How long the steps of a NET case may take.
type userNetSettings struct {
	// How long one step of a case may take: a device's start, a decision's way back, a rule's to every device.
	StepTimeout time.Duration
	// How long a dial that must fail may take to do so, and one exchange on a connection that stands.
	DialTimeout time.Duration
}

// The values the cases run with.
func defaultUserNetSettings() *userNetSettings {
	return &userNetSettings{StepTimeout: 90 * time.Second, DialTimeout: 15 * time.Second}
}

// Lets a network save its configuration as often as a case's people act, which in life is minutes apart.
func allowUserNetSaves(settings *WorldSettings) {
	settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
}

// A Team on a hosted world. Its Owner's desk signed its genesis, admits its people's devices and names them.
type userNetTeam struct {
	team     *WorldTeam
	world    *userVariantWorld
	settings *userNetSettings
	closing  *caseClose
	recordId sidecar.Id

	// every device the Team admitted, by the name the case tells it by, and what its people's coming wrote to its log
	deviceNames map[sidecar.Id]string
	statements  []string
}

// One of a Team's people.
type userNetPerson struct {
	*casePerson
	Member *WorldTeamMember
	Phone  *userSdkPhone
	// Where the person's record is, which their devices alone read.
	VaultId sidecar.Id
	// The world as this person's session sees it.
	side *userVariantWorld
	team *userNetTeam
}

// Opens name's Team with its record.
func newUserNetTeam(ctx context.Context, t testing.TB, world *userVariantWorld, closing *caseClose, name string) *userNetTeam {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount, settings.Tags = name, 1, nil
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := world.World.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatalf("open %s: %v", name, err)
	}
	self := &userNetTeam{team: team, world: world, settings: defaultUserNetSettings(), closing: closing, deviceNames: map[sidecar.Id]string{}}
	self.deviceNames[self.desk().Sidecar().Identity().SidecarId] = "desk"
	self.recordId = team.RecordId()
	self.statements = append(self.statements, "repo_create(directory) by desk")
	return self
}

// The Owner's desk.
func (self *userNetTeam) desk() *sidecart3.T3Device {
	return self.team.Owner.Devices()[0]
}

// The Team's network.
func (self *userNetTeam) networkId() sidecar.Id {
	return sidecar.Id(self.team.NetworkId)
}

// Invites name, who joins as role with a phone, a record of their own and leave to ask in the Team's.
func (self *userNetTeam) join(ctx context.Context, t testing.TB, name string, role bridge.MemberRole) *userNetPerson {
	t.Helper()
	account, err := self.world.World.NewPerson(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	invite, err := self.team.Invite(ctx, self.team.Owner, self.desk(), account.Email, role)
	if err != nil {
		t.Fatalf("invite %s: %v", name, err)
	}
	t.Cleanup(invite.invite.Erase)
	member, err := self.team.Accept(ctx, account, invite)
	if err != nil {
		t.Fatalf("%s accepts: %v", name, err)
	}
	if _, err := self.team.AdmitMember(ctx, self.desk(), member); err != nil {
		t.Fatalf("admit %s: %v", name, err)
	}
	self.statements = append(self.statements, "member_admit by desk")
	return self.person(ctx, t, name, member, invite)
}

// The Owner with a phone beside the desk.
func (self *userNetTeam) owner(ctx context.Context, t testing.TB, name string) *userNetPerson {
	t.Helper()
	return self.person(ctx, t, name, self.team.Owner, nil)
}

// One of the Team's people on a phone of theirs, admitted, able to approve and with a record of their own. A teammate's
// phone is their first device, which only their invite lets in.
func (self *userNetTeam) person(ctx context.Context, t testing.TB, name string, member *WorldTeamMember, invite *WorldTeamInvite) *userNetPerson {
	t.Helper()
	side := *self.world
	side.Network, side.Credential, side.Owner = self.team.WorldNetwork.T3Network, strings.TrimPrefix(member.Root, "Bearer "), self.desk()
	person := &userNetPerson{casePerson: newCasePerson(self.closing, name, nil), Member: member, side: &side, team: self}
	person.Phone = openUserSdkPhoneWithApp(ctx, t, self.world.Space, side.Credential, func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
		phone.presence = newUserHumanAuthenticator(t)
		return openUserSdkApp(t, phone)
	}, sdk.SidecarComponentEvs)
	t.Cleanup(func() { person.Phone.close(t) })
	side.Phone = person.Phone
	identity := person.Phone.app.Core().Identity()
	if phone := name + "'s phone"; member == self.team.Owner {
		self.admit(ctx, t, phone, member, &sidecar.SidecarIdentityBinding{SidecarId: identity.SidecarId, IdentityPublicKey: identity.IdentityPublicKey})
	} else {
		// it asks with the proof of the link they opened, and alone speaks for them until it admits another (§7.5, §8.5)
		if err := self.team.joinCoreByInvite(ctx, member, invite, phone, person.Phone.app.Core()); err != nil {
			t.Fatalf("admit %s: %v", phone, err)
		}
		self.admitted(ctx, t, phone, identity.SidecarId, self.desk().Sidecar())
	}
	client, err := person.Phone.app.Core().ConfigFollower().WaitStanding(ctx)
	if err == nil {
		_, err = client.WaitFor(ctx, self.desk().Follower().Client().Pin().GetVersion())
	}
	if err != nil {
		t.Fatalf("%s's phone did not verify the Team: %v", name, err)
	}
	allowUserSdkPresence(ctx, t, person.Phone, member.MemberId)
	// their app makes their own record, now that it may decide what is asked there
	person.VaultId = awaitWorldMemberVault(ctx, t, person.Phone.app.Core().ConfigFollower(), member.MemberId)
	if _, err := self.team.Grant(ctx, self.desk(), self.recordId, member.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
		t.Fatalf("let %s ask in the Team's record: %v", name, err)
	}
	self.statements = append(self.statements, "key_register by "+name+"'s phone", "repo_grant by desk")
	return person
}

// The Owner admits a device of member's on the desk.
func (self *userNetTeam) admit(ctx context.Context, t testing.TB, name string, member *WorldTeamMember, binding *sidecar.SidecarIdentityBinding) {
	t.Helper()
	self.admitBy(ctx, t, self.desk().Sidecar(), nil, name, member, binding)
}

// The person at admitter, a device the Team knows, admits a device of member's, by check where the device has a passkey.
func (self *userNetTeam) admitBy(ctx context.Context, t testing.TB, admitter *sidecar.Sidecar, check sidecar.SidecarPresenceCheck, name string, member *WorldTeamMember, binding *sidecar.SidecarIdentityBinding) {
	t.Helper()
	approval, err := admitter.OpenAdmission(&sidecar.SidecarAdmissionRequest{
		SidecarId: binding.SidecarId, MemberId: member.MemberId, IdentityPublicKey: binding.IdentityPublicKey,
	})
	if err != nil {
		t.Fatalf("open %s's admission: %v", name, err)
	}
	if err := admitter.DecideApproval(ctx, approval, sidecar.SidecarDecisionApprove, sidecar.SidecarActConfirmed, check); err != nil {
		t.Fatalf("admit %s: %v", name, err)
	}
	self.admitted(ctx, t, name, binding.SidecarId, admitter)
}

// Notes for the close that admitter let the device sidecarId in, which the case calls name.
func (self *userNetTeam) admitted(ctx context.Context, t testing.TB, name string, sidecarId sidecar.Id, admitter *sidecar.Sidecar) {
	t.Helper()
	self.deviceNames[sidecarId] = name
	self.statements = append(self.statements, "sidecar_admit by "+self.deviceNames[admitter.Identity().SidecarId])
	hearUserNetLog(ctx, t, self.closing, self.desk().Follower().Client())
}

// Signs the person's computer in, a stock `ur`, and waits until it uses the Team's store. A member's phone admits it, since
// only a member's own device makes another a reader of their record; the Owner's desk is the Owner's own.
func (self *userNetPerson) computer(ctx context.Context, t testing.TB, name string) *userVariantNative {
	t.Helper()
	native := self.side.openNative(ctx, t, name)
	if self.Member == self.team.team.Owner {
		self.team.admit(ctx, t, name, self.Member, native.Binding)
	} else {
		person, ok := self.Phone.presence.(*userHumanAuthenticator)
		if !ok {
			t.Fatal("the person's phone has no passkey")
		}
		self.team.admitBy(ctx, t, self.Phone.app.Core(), person.presenceCheck(), name, self.Member, native.Binding)
	}
	native.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
	return native
}

// Saves the names the Team calls these devices by, which its private zone answers, and waits until each knows them.
func (self *userNetTeam) nameDevices(ctx context.Context, t testing.TB, natives ...*userVariantNative) {
	t.Helper()
	table := &protocol.ConfigNameTable{}
	for _, native := range natives {
		table.Names = append(table.Names, &protocol.ConfigName{SidecarId: native.Binding.SidecarId.Bytes(), Name: native.Name})
	}
	encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(table)
	if err != nil {
		t.Fatal(err)
	}
	client := self.desk().Follower().Client()
	save := func() (*bridge.AuthPin, error) {
		return client.ConfirmedWriter().SaveHead(ctx, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
			return head.WithFile(sidecar.ConfigHeadNamesPath, encoded)
		})
	}
	pin, err := save()
	for errors.Is(err, sidecar.ErrConfigHeadConflict) {
		// another device's head landed first, as a laptop's does that renews its share's signer right after a removal: the
		// names go on top of that one
		if err := client.CatchUp(ctx); err != nil {
			t.Fatalf("read the head that landed before the Team's names: %v", err)
		}
		pin, err = save()
	}
	if err != nil {
		t.Fatalf("name the Team's devices: %v", err)
	}
	hearUserNetLog(ctx, t, self.closing, client)
	for _, native := range natives {
		native.AwaitConfig(ctx, t, pin.GetVersion())
	}
}

// Saves the Team's policy from the desk and waits until each of these devices follows it.
func (self *userNetTeam) savePolicy(ctx context.Context, t testing.TB, policy string, natives ...*userVariantNative) {
	t.Helper()
	// the policy is the Team's own: no service reads what its admin notes in it
	note := self.world.World.T3().Net().Capture().CanaryText("net policy note")
	policy = "// " + note + "\n" + policy
	pin, err := self.team.SaveAclPolicy(ctx, self.desk(), policy)
	if err != nil {
		t.Fatalf("save the Team's policy: %v", err)
	}
	hearUserNetLog(ctx, t, self.closing, self.desk().Follower().Client())
	for _, native := range natives {
		native.AwaitConfig(ctx, t, pin.GetVersion())
	}
	// the desk reads back what the Team's log holds, note and all
	plan, err := self.desk().Sidecar().PlanAclPolicy(ctx, []byte(policy))
	if err != nil {
		t.Fatalf("read the Team's policy: %v", err)
	}
	stored := string(plan.BaseHead.File(sidecar.ConfigHeadPolicyPath))
	if stored != policy {
		t.Errorf("the Team's log holds another policy than its admin saved: %q", stored)
	}
	showUserNet(self.closing, "desk", "the Team's policy", stored, note)
}

// What a network without a policy allows, but for its people's standing reach to each other's devices and their word on a
// network's subnets: reach is the grants that stay, and all else a device asks for, by the starting policy's own requests
// and those of asks.
func userNetPolicy(t testing.TB, community bool, reach []string, asks ...string) string {
	t.Helper()
	const requests = `"requests": [`
	implicit, allowed := string(sidecar.AclImplicitPolicySource()), `"allow": ["*"] }`
	verbs := `"listen", "read", "write", "admin", "publish", "deposit", "send"`
	if community {
		// a Community network's own document takes no standing publish, and shares with nobody
		implicit = userVariantCommunityPolicy(t, implicit)
		allowed = `"allow": ["dial", "listen", "route", "read", "write", "admin", "deposit", "send"] }`
		verbs = `"listen", "read", "write", "admin", "deposit", "send"`
	}
	if strings.Count(implicit, allowed) != 1 || strings.Count(implicit, requests) != 1 {
		t.Fatal("the starting policy has another shape")
	}
	// a device goes on dialing its network's sockets, which is how it finds and reaches a store
	grants := append([]string{`"allow": [` + verbs + `] }`, `{ "src": ["autogroup:member", "autogroup:untagged"], "dst": ["sock:*"], "allow": ["dial"] }`}, reach...)
	policy := strings.Replace(implicit, allowed, strings.Join(grants, ", "), 1)
	return strings.Replace(policy, requests, requests+" "+strings.Join(append(slices.Clone(asks), ""), ", "), 1)
}

// One program on a person's computer, on loopback. It answers each line with its name, the line and a row that is the
// person's own.
type userNetService struct {
	name     string
	row      string
	listener net.Listener
	workers  sync.WaitGroup

	stateLock sync.Mutex
	conns     map[net.Conn]bool
	taken     int
}

// A teammate's service on loopback, which the test's end closes.
func newUserNetService(t testing.TB, name string, row string) *userNetService {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	self := &userNetService{name: name, row: row, listener: listener, conns: map[net.Conn]bool{}}
	self.workers.Go(self.accept)
	t.Cleanup(self.close)
	return self
}

// Takes connections until the service closes, and answers each line of one with its own name and row.
func (self *userNetService) accept() {
	for {
		conn, err := self.listener.Accept()
		if err != nil {
			return
		}
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.conns[conn] = true
			self.taken++
		}()
		self.workers.Go(func() {
			defer func() {
				conn.Close()
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				delete(self.conns, conn)
			}()
			lines := bufio.NewScanner(conn)
			for lines.Scan() {
				if _, err := fmt.Fprintf(conn, "%s %s %s\n", self.name, lines.Text(), self.row); err != nil {
					return
				}
			}
		})
	}
}

// Ends the listener and each connection, and waits for them.
func (self *userNetService) close() {
	self.listener.Close()
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		for conn := range self.conns {
			conn.Close()
		}
	}()
	self.workers.Wait()
}

// The port it listens on.
func (self *userNetService) Port() int {
	return self.listener.Addr().(*net.TCPAddr).Port
}

// The connections it holds now, and those it ever took.
func (self *userNetService) Conns() (int, int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.conns), self.taken
}

// Waits until the program holds no connection.
func (self *userNetService) awaitIdle(ctx context.Context, t testing.TB) {
	t.Helper()
	if err := s5Wait(ctx, func() error {
		if open, _ := self.Conns(); open != 0 {
			return fmt.Errorf("%s still holds %d connections", self.name, open)
		}
		return nil
	}); err != nil {
		t.Error(err)
	}
}

// A connection a person's own client holds open.
type userNetConn struct {
	conn    net.Conn
	reader  *bufio.Reader
	timeout time.Duration
}

// Connects a client on a person's computer to address there.
func dialUserNet(ctx context.Context, address string, timeout time.Duration) (*userNetConn, error) {
	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(dialCtx, "tcp4", address)
	if err != nil {
		return nil, err
	}
	return &userNetConn{conn: conn, reader: bufio.NewReader(conn), timeout: timeout}, nil
}

// Sends line and holds the answer to the service's own.
func (self *userNetConn) ask(service *userNetService, line string) error {
	if err := self.conn.SetDeadline(time.Now().Add(self.timeout)); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(self.conn, "%s\n", line); err != nil {
		return err
	}
	answer, err := self.reader.ReadString('\n')
	if err != nil {
		return err
	}
	if want := service.name + " " + line + " " + service.row + "\n"; answer != want {
		return fmt.Errorf("the answer is %q, not %s's", answer, service.name)
	}
	return nil
}

// Waits until the other side ends the connection, and answers when it did. A timeout is no end.
func (self *userNetConn) awaitEnd(timeout time.Duration) (time.Time, error) {
	if err := self.conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return time.Time{}, err
	}
	var netErr net.Error
	_, err := self.reader.ReadByte()
	switch {
	case err == nil:
		return time.Time{}, errors.New("the connection answered a line nobody asked for")
	case errors.As(err, &netErr) && netErr.Timeout():
		return time.Time{}, fmt.Errorf("the connection still stands after %s", timeout)
	}
	return time.Now(), nil
}

// Ends the connection, and with it the reads on it.
func (self *userNetConn) close() {
	self.conn.Close()
}

// Connects to address, asks once and answers the connection, which the case closes.
func userNetReach(ctx context.Context, t testing.TB, service *userNetService, address string, line string, timeout time.Duration) *userNetConn {
	t.Helper()
	conn, err := dialUserNet(ctx, address, timeout)
	if err != nil {
		t.Fatalf("connect to %s at %s: %v", service.name, address, err)
	}
	t.Cleanup(conn.close)
	if err := conn.ask(service, line); err != nil {
		t.Fatalf("ask %s at %s: %v", service.name, address, err)
	}
	return conn
}

// userNetReach after another grant of the same two computers ended: the host then resets every connection between them
// (DESIGN-DETAILS 12.2.2), so the first may end once more, and the person's program connects again. A way that was just
// opened needs no such patience: the person's daemon waits for the host to hold the grant.
func awaitUserNetReach(ctx context.Context, t testing.TB, service *userNetService, address string, line string, timeout time.Duration) *userNetConn {
	t.Helper()
	var reached *userNetConn
	if err := s5Wait(ctx, func() error {
		conn, err := dialUserNet(ctx, address, timeout)
		if err != nil {
			return err
		}
		if err := conn.ask(service, line); err != nil {
			conn.close()
			return err
		}
		reached = conn
		return nil
	}); err != nil {
		t.Fatalf("reach %s at %s: %v", service.name, address, err)
	}
	t.Cleanup(reached.close)
	return reached
}

// Nothing on this computer listens on port.
func userNetClosed(ctx context.Context, port int, timeout time.Duration) error {
	conn, err := dialUserNet(ctx, net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), timeout)
	if err != nil {
		return nil
	}
	conn.close()
	return fmt.Errorf("port %d answers", port)
}

// A port of this computer's no program listens on now.
func userNetFreePort(t testing.TB) int {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

// The request a waiting `ur` command names, and where the person approves it: the command tries this computer's own
// unlock first (owner decision 1151), which these computers can't ask for. It says "on this computer or another" where its
// daemon doesn't list the request yet.
var userNetPendingLine = regexp.MustCompile(`approval pending: run ur approve ([0-9a-f-]{36}) on (?:this computer|another approval-capable device|this computer or another device that can approve it); waiting`)

// Waits until a command says it waits for a person, and answers the request it names.
func awaitUserNetPending(t testing.TB, terminal *userVariantTerminal) string {
	t.Helper()
	named := userNetPendingLine.FindStringSubmatch(terminal.Await("; waiting"))
	if named == nil {
		t.Fatalf("%s names no request: %q", terminal.name, terminal.screen())
	}
	return named[1]
}

// A forward as `ur bridge forward` and `ur bridge` print it.
type userNetForward struct {
	Addresses string
	Target    string
	Port      int
	Exposure  string
	Open      int
	Until     time.Time
	Id        string
}

var userNetForwardLine = regexp.MustCompile(`forward    tcp ([^\r\n]+) to ([0-9a-f-]{36}):([0-9]+) \((loopback only|LAN-exposed)\), ([0-9]+) open(?:, until ([^,\r\n]+))?, ([0-9a-f]+)`)

// Every forward text lists, in its order.
func readUserNetForwards(t testing.TB, text string) []*userNetForward {
	t.Helper()
	forwards := []*userNetForward{}
	for _, fields := range userNetForwardLine.FindAllStringSubmatch(text, -1) {
		forward := &userNetForward{Addresses: fields[1], Target: fields[2], Exposure: fields[4], Id: fields[7]}
		var err error
		if forward.Port, err = strconv.Atoi(fields[3]); err != nil {
			t.Fatal(err)
		}
		if forward.Open, err = strconv.Atoi(fields[5]); err != nil {
			t.Fatal(err)
		}
		if fields[6] != "" {
			if forward.Until, err = time.Parse(time.RFC3339, fields[6]); err != nil {
				t.Fatal(err)
			}
		}
		forwards = append(forwards, forward)
	}
	return forwards
}

// The one forward a command printed.
func readUserNetForward(t testing.TB, text string) *userNetForward {
	t.Helper()
	forwards := readUserNetForwards(t, text)
	if len(forwards) != 1 {
		t.Fatalf("the command prints %d forwards: %q", len(forwards), text)
	}
	return forwards[0]
}

// The bridge as `ur bridge` lists it on the device.
func userNetListing(ctx context.Context, native *userVariantNative) (string, error) {
	return native.run(ctx, "bridge")
}

// Waits until `ur bridge` on the device says every part and none of without.
func awaitUserNetListing(ctx context.Context, t testing.TB, native *userVariantNative, parts []string, without ...string) string {
	t.Helper()
	listing := ""
	if err := s5Wait(ctx, func() error {
		shown, err := userNetListing(ctx, native)
		if err != nil {
			return err
		}
		listing = shown
		for _, part := range parts {
			if !strings.Contains(shown, part) {
				return fmt.Errorf("the listing does not say %q", part)
			}
		}
		for _, part := range without {
			if strings.Contains(shown, part) {
				return fmt.Errorf("the listing still says %q", part)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("ur bridge on the %s: %v\n%s\n%s\n%s", native.Name, err, listing, userNetSignals(native), native.recentLogs())
	}
	return listing
}

// What native's daemon, and the NAS's where one keeps the network, said of the network's log, keys and policy, and every
// warning: a daemon's last lines alone are its connections'.
func userNetSignals(native *userVariantNative) string {
	devices := []*userVariantNative{native}
	if nas := native.world.Nas; nas != nil && nas != native {
		devices = append(devices, nas)
	}
	signal := regexp.MustCompile(`^[WEF] |\[(config|acl|gkm|evs|bridge|store)\]|fatal error|^goroutine 1 `)
	said := []string{}
	for _, device := range devices {
		kept, err := os.ReadFile(device.profile.log)
		if err != nil {
			said = append(said, "the "+device.Name+"'s daemon: "+err.Error())
			continue
		}
		lines := []string{}
		for line := range strings.Lines(string(kept)) {
			if line = strings.TrimSpace(line); signal.MatchString(line) {
				lines = append(lines, line[:min(len(line), 300)])
			}
		}
		said = append(said, "the "+device.Name+"'s daemon on its network:")
		said = append(said, lines[max(0, len(lines)-40):]...)
	}
	return strings.Join(said, "\n")
}

// Waits for the receipt that the record in logId, as the phone reads it, holds of peer's reach under a grant that ended.
func awaitUserNetReceipt(ctx context.Context, t testing.TB, phone *userSdkPhone, logId sidecar.Id, peer sidecar.Id, grantId string) *protocol.ReachReceipt {
	t.Helper()
	record := prepareUserBotFileRecord(ctx, t, phone.app.Core())
	var found *protocol.ReachReceipt
	if err := s5Wait(ctx, func() error {
		if err := record.Reader().Sync(ctx, logId); err != nil {
			return err
		}
		reaches := func(entry *sidecar.RecordReadEntry) bool { return entry.Kind() == sidecar.RecordKindReach }
		if _, err := record.Reader().FetchBodies(ctx, logId, reaches); err != nil {
			return err
		}
		seen := []string{}
		for _, entry := range record.Reader().Entries(logId) {
			if !reaches(entry) || entry.State != sidecar.RecordEntryLive || entry.BodyInvalid || len(entry.Body) == 0 {
				continue
			}
			receipt := &protocol.ReachReceipt{}
			if err := proto.Unmarshal(entry.Body, receipt); err != nil {
				return err
			}
			if hex.EncodeToString(receipt.GetGrantId()) != grantId {
				seen = append(seen, hex.EncodeToString(receipt.GetGrantId()))
				continue
			}
			if len(receipt.GetPeers()) != 1 || !slices.Equal(receipt.GetPeers()[0], peer.Bytes()) {
				return fmt.Errorf("the receipt of grant %s names %d peers, not %s alone", grantId, len(receipt.GetPeers()), peer)
			}
			found = receipt
			return nil
		}
		return fmt.Errorf("the record's receipts are of the grants %q, not %s", seen, grantId)
	}); err != nil {
		t.Fatalf("the record holds no receipt of %s: %v", peer, err)
	}
	return found
}

// What `ur mcp` answers a filing tool of the bridge.
type userNetMcpFiling struct {
	Status     string `json:"status"`
	ApprovalId string `json:"approval_id"`
	GrantId    string `json:"grant_id"`
	RuleId     string `json:"rule_id"`
	Address    string `json:"address"`
	ForwardId  string `json:"forward_id"`
	LocalPort  int    `json:"local_port"`
}

// Calls a tool over MCP, and reads what it filed.
func callUserNetMcp(ctx context.Context, t testing.TB, session *mcpclient.ClientSession, tool string, arguments map[string]any) *userNetMcpFiling {
	t.Helper()
	filing := &userNetMcpFiling{}
	readUserRecordMcp(ctx, t, session, tool, arguments, filing)
	return filing
}

// Waits until the tool refuses the same call and says why. A refusal is the call's one error, with the code of refusals
// (D-MCP-3), never a result.
func awaitUserNetMcpRefusal(ctx context.Context, t testing.TB, session *mcpclient.ClientSession, tool string, arguments map[string]any, why string) {
	t.Helper()
	userRevokeWait(ctx, t, tool+" to be refused", func() (bool, error) {
		reply, err := session.CallTool(ctx, &mcpclient.CallToolParams{Name: tool, Arguments: arguments})
		if err == nil {
			said, err := json.Marshal(reply)
			return false, fmt.Errorf("it answers %s: %v", said, err)
		}
		code, _, ok := mcp.McpErrorCode(err)
		return ok && code == mcp.McpCodeRefused && strings.Contains(err.Error(), why), err
	})
}

// One private name as an agent's tool lists it.
type userNetMcpName struct {
	Name    string `json:"name"`
	Address string `json:"address"`
}

// One rule of the network as an agent's tool lists it.
type userNetMcpRule struct {
	RuleId   string   `json:"rule_id"`
	Kind     string   `json:"kind"`
	Owner    string   `json:"owner"`
	Own      bool     `json:"own"`
	State    string   `json:"state"`
	Prefixes []string `json:"prefixes"`
	Ports    []string `json:"ports"`
}

// One forward the laptop holds, as an agent's tool lists it.
type userNetMcpHeldForward struct {
	ForwardId  string `json:"forward_id"`
	Target     string `json:"target"`
	Port       int    `json:"port"`
	LocalPort  int    `json:"local_port"`
	LanExposed bool   `json:"lan_exposed"`
	GrantId    string `json:"grant_id"`
	ConnCount  int    `json:"conn_count"`
}

// The bridge as `ur mcp` lists it.
type userNetMcpList struct {
	State         string                   `json:"state"`
	Block         string                   `json:"block"`
	PreviousBlock string                   `json:"previous_block"`
	Addresses     []string                 `json:"addresses"`
	Names         []*userNetMcpName        `json:"names"`
	Rules         []*userNetMcpRule        `json:"rules"`
	Forwards      []*userNetMcpHeldForward `json:"forwards"`
}

// The bridges as the MCP tool lists them.
func listUserNetMcp(ctx context.Context, t testing.TB, session *mcpclient.ClientSession) *userNetMcpList {
	t.Helper()
	list := &userNetMcpList{}
	readUserRecordMcp(ctx, t, session, "bridge_list", map[string]any{}, list)
	return list
}

// The Team as the close expects it: every device its Owner admitted, and its log's statements, its people's coming and
// their devices' first and then the case's own.
func (self *userNetTeam) expected(statements ...string) *caseNetwork {
	return &caseNetwork{
		network: self.team.WorldNetwork.T3Network, client: self.desk().Follower().Client(), deviceNames: self.deviceNames,
		statements: append(slices.Clone(self.statements), statements...),
		// its devices reach each other through a relay, and its configuration is on evs
		reached: true, draws: map[string]int64{sidecar.QuotaMeterEvs: 1},
	}
}

// Removes a device on the person's phone, as lost, and waits until the log holds it.
func revokeUserNetDevice(ctx context.Context, t testing.TB, person *userNetPerson, sidecarId sidecar.Id) {
	t.Helper()
	id, err := sdk.ParseId(sidecarId.String())
	if err != nil {
		t.Fatal(err)
	}
	desk := person.team.desk().Follower().Client()
	hearUserNetLog(ctx, t, person.team.closing, desk)
	defer hearUserNetLog(ctx, t, person.team.closing, desk)
	approvals := person.Phone.app.GetApprovals()
	callback, plans := connect.NewBlockingApiCallback[*sdk.SidecarRevokePlan](ctx)
	approvals.PreviewRevokeDevice(id, sdk.SidecarRevokeLost, 0, 0, callback)
	var plan *sdk.SidecarRevokePlan
	select {
	case shown := <-plans:
		if plan = shown.Result; shown.Error != nil || plan == nil || plan.Code != "" || plan.PlanId == nil {
			t.Fatalf("preview the removal of a lost device: %+v, %v", plan, shown.Error)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	s12SdkResult(ctx, t, "remove a lost device", func(callback sdk.SidecarResultCallback) { approvals.RevokeDevice(plan.PlanId, nil, callback) })
}
