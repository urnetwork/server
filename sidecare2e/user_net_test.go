//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// NET-1 to NET-4 as their people drive them (INTEGRATION.md section 11): the stock `ur` on each computer, the phone's
// approval cards and `ur mcp`, against one world's services. What the wire carries for each, on in-process devices, is in
// user_net_addresses_test.go, user_net_routes_test.go, user_net_forward_test.go and user_net_partner_share_test.go.

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// NET-3's world: Dana's laptop, the one whose ports she asks for, and the phone that person answers on. In a Team that
// is Ben's; on Community, which is one person's, both are Dana's own.
type net3World struct {
	world    *userVariantWorld
	settings *userNetSettings
	laptop   *userVariantNative
	target   *userVariantNative
	approver *casePerson
	phone    *userSdkPhone
	// the record that takes the receipts of who reached a device: the Team's, or the one member's own
	recordId sidecar.Id
	// nil on Community, whose log the close reads as the phone's reader holds it
	team   *userNetTeam
	reader *sidecar.ConfigClient
}

// NET-3's devices and its approver: on hosted two people of a Team, elsewhere one person alone.
func newNet3World(ctx context.Context, t testing.TB, world *userVariantWorld, closing *caseClose) *net3World {
	t.Helper()
	self := &net3World{world: world, settings: defaultUserNetSettings()}
	if world.Settings.Variant == userVariantHosted {
		self.team = newUserNetTeam(ctx, t, world, closing, "acme")
		ben := self.team.join(ctx, t, "ben", bridge.MemberRole_MEMBER_ROLE_MEMBER)
		dana := self.team.join(ctx, t, "dana", bridge.MemberRole_MEMBER_ROLE_MEMBER)
		self.target, self.laptop = ben.computer(ctx, t, "ben-laptop"), dana.computer(ctx, t, userVariantLaptop)
		self.team.nameDevices(ctx, t, self.target, self.laptop)
		self.approver, self.phone, self.recordId = ben.casePerson, ben.Phone, self.team.recordId
		return self
	}
	world.SignUp(ctx, t)
	world.OpenDevices(ctx, t)
	world.AllowPhoneApprovals(ctx, t)
	self.laptop, self.target = world.Laptop, world.AddNative(ctx, t, "ben-laptop")
	self.reader = world.Phone.app.Core().ConfigFollower().Client()
	hearUserNetLog(ctx, t, closing, self.reader)
	world.NameDevice(ctx, t, self.target.Binding.SidecarId, self.target.Name)
	hearUserNetLog(ctx, t, closing, self.reader)
	self.approver, self.phone = newCasePerson(closing, "dana", nil), world.Phone
	self.recordId = awaitWorldMemberVault(ctx, t, world.Phone.app.Core().ConfigFollower(), world.Network.MemberId())
	return self
}

// Puts the network under a policy whose people reach only port open of each other's devices without asking.
func (self *net3World) openOnly(ctx context.Context, t testing.TB, closing *caseClose, open int) {
	t.Helper()
	reach := []string{fmt.Sprintf(`{ "src": ["autogroup:member"], "dst": ["autogroup:member"], "allow": ["dial"], "ip": ["tcp:%d"] }`, open)}
	if self.team != nil {
		self.team.savePolicy(ctx, t, userNetPolicy(t, false, reach), self.laptop, self.target)
		return
	}
	hearUserNetLog(ctx, t, closing, self.reader)
	version := self.world.savePolicy(ctx, t, []byte(userNetPolicy(t, true, reach)))
	hearUserNetLog(ctx, t, closing, self.reader)
	self.laptop.AwaitConfig(ctx, t, version)
	self.target.AwaitConfig(ctx, t, version)
}

// The card the other device's person reads before a forward of Dana's laptop: the port asked, and who asks.
func (self *net3World) card(port int, localPort int) *casePersonCard {
	return &casePersonCard{Kind: sdk.SidecarApprovalKindRequest, Action: "forward", Reads: []string{
		fmt.Sprintf("sealed_detail.target_port: %d", port), fmt.Sprintf("local_port: %d", localPort),
		"asked by sidecar " + self.laptop.Binding.SidecarId.String(),
	}}
}

// NET-3, stack leg: Dana borrows a port of Ben's laptop for an hour, and her agent another.
func TestE2eUserNet3(t *testing.T) {
	run := newUserVariantRun(t, "NET-3", userVariantHosted, userVariantStore)
	closing := newCaseClose(t, "NET-3", nil)
	settings := DefaultUserVariantSettings(run.Variant)
	settings.Configure = append(settings.Configure, closing.join, allowUserNetSaves)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), caseBound("NET-3"))
		defer cancel()
		case3 := newNet3World(ctx, t, world, closing)
		capture := world.World.T3().Net().Capture()
		row := capture.CanaryText("net3 row")
		database, page := newUserNetService(t, "ben's database", row), newUserNetService(t, "ben's page", "page")
		const open = 8080
		laptop, target, timeout := case3.laptop, case3.target, case3.settings.DialTimeout
		loopback := func(port int) string { return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) }

		// With a network's first bridge each device's own listing says it stands before anybody asks for anything.
		case3.openOnly(ctx, t, closing, open)
		for _, native := range []*userVariantNative{laptop, target} {
			awaitUserNetListing(ctx, t, native, []string{"(enforcing_doc)", "  block      100."})
		}

		// 1. Ben maps a port of his laptop to a program he runs, which the network's policy lets its people reach.
		exposed, err := target.run(ctx, "bridge", "expose", fmt.Sprintf(":%d=127.0.0.1:%d", open, page.Port()))
		if err != nil {
			t.Fatalf("ben maps a port: %v\n%s", err, target.recentLogs())
		}
		address := regexp.MustCompile(`exposed    (100\.[0-9.]+):8080, rule ([0-9a-f]+)`).FindStringSubmatch(exposed)
		if address == nil || strings.Contains(exposed, "approval pending") {
			t.Fatalf("the map does not say where it answers: %q", exposed)
		}
		awaitUserNetListing(ctx, t, laptop, []string{address[1] + " " + target.Name, address[2]})

		// Dana asks for the database's port. Until Ben answers nothing listens on her side.
		var fault *userVariantFaultRun
		if run.Chaos {
			// the services lose or refuse one call of the laptop that asks
			disturbed := userVariantFault{Device: laptop.Name, Count: 1}
			if run.Variant == userVariantHosted {
				disturbed.Service = "evs"
			}
			if run.Seed%2 == 1 {
				disturbed.Status = 503
			}
			fault = world.Ingress.AddFault(disturbed)
		}
		local := userNetFreePort(t)
		asking := laptop.Terminal(ctx, t, "bridge", "forward", fmt.Sprintf("%s:%d:%d", target.Name, database.Port(), local))
		awaitUserNetPending(t, asking)
		if err := userNetClosed(ctx, local, timeout); err != nil {
			t.Fatalf("before Ben's yes: %v", err)
		}
		asked := time.Now()
		case3.approver.approve(ctx, t, "phone", case3.phone.app, case3.card(database.Port(), local))
		closing.Screens().Says("phone", "approval", case3.card(database.Port(), local).Reads...)
		words := asking.Finish()
		forward := readUserNetForward(t, words)
		// her daemon listens on this host alone, which a forward that names no address keeps to
		if forward.Target != target.Binding.SidecarId.String() || forward.Port != database.Port() || forward.Exposure != "loopback only" ||
			strings.Contains(words, "warning: ") || forward.Addresses != loopback(local) {
			t.Fatalf("the forward is not the one Ben read: %q", words)
		}
		if length := forward.Until.Sub(asked); length < 55*time.Minute || 65*time.Minute < length {
			t.Fatalf("the grant ends %s after it was asked, not an hour", length)
		}
		// Ben's laptop may hear of his yes after hers does. Her daemon waits for it, so the first connection answers.
		client := userNetReach(ctx, t, database, loopback(local), "select 1", timeout)
		showUserNet(closing, laptop.Name, "forward", words, target.Binding.SidecarId.String(), "loopback only")
		showUserNet(closing, laptop.Name, "the database's answer", row, row)

		// Ben's laptop drops off its network and comes back at another address. The forward goes on.
		world.Ingress.SetOffline(target.Name, true)
		world.Ingress.SetOffline(target.Name, false)
		if err := s5Wait(ctx, func() error {
			again, err := dialUserNet(ctx, loopback(local), timeout)
			if err != nil {
				return err
			}
			defer again.close()
			return again.ask(database, "select 2")
		}); err != nil {
			t.Fatalf("the forward does not outlive the laptop's change of network: %v\n%s", err, target.recentLogs())
		}
		client.close()

		// What the policy leaves open needs no yes, and a local port in use is said, with nothing left behind.
		taken, err := laptop.run(ctx, "bridge", "forward", fmt.Sprintf("%s:%d:127.0.0.1:%d", target.Name, open, local))
		if err == nil || !strings.Contains(err.Error()+taken, sidecar.ErrDaemonLocalPortTaken.Error()) {
			t.Fatalf("a forward on a port in use: %v %q", err, taken)
		}
		pageLocal := userNetFreePort(t)
		shown, err := laptop.run(ctx, "bridge", "forward", fmt.Sprintf("%s:%d:0.0.0.0:%d", target.Name, open, pageLocal))
		if err != nil {
			t.Fatalf("reach the page Ben exposed: %v\n%s", err, laptop.recentLogs())
		}
		if standing := readUserNetForward(t, shown); standing.Exposure != "LAN-exposed" || strings.Contains(shown, "approval pending") ||
			!strings.Contains(shown, "warning: this forward serves every host that reaches the listener") {
			t.Fatalf("the exposed port asked for a yes, or is open to her LAN unsaid: %q", shown)
		}
		userNetReach(ctx, t, page, loopback(pageLocal), "hello", timeout).close()

		// A port Ben says no to stays shut on both sides.
		other := newUserNetService(t, "ben's notes", "notes")
		refusedLocal := userNetFreePort(t)
		refused := laptop.Terminal(ctx, t, "bridge", "forward", fmt.Sprintf("%s:%d:%d", target.Name, other.Port(), refusedLocal))
		awaitUserNetPending(t, refused)
		case3.approver.decline(ctx, t, "phone", case3.phone.app, case3.card(other.Port(), refusedLocal))
		if words, err := refused.End(); err == nil {
			t.Fatalf("a declined forward ended well: %q", words)
		}
		if err := userNetClosed(ctx, refusedLocal, timeout); err != nil {
			t.Fatalf("after Ben's no: %v", err)
		}
		if _, conns := other.Conns(); conns != 0 {
			t.Fatalf("Ben's notes took %d connections nobody allowed", conns)
		}

		// 2. Dana's agent asks for another port through MCP. It waits for a person, and its grant ends when it said.
		session, endSession := openUserBot3LaptopMcp(ctx, t, laptop.s5NativeUr)
		defer endSession()
		logs := newUserNetService(t, "ben's logs", "logs")
		agentLocal := userNetFreePort(t)
		// a decision is spent and a grant covers its use no later than the clock's skew before its end
		ends := time.Now().Add(sidecar.DefaultAclEngineSettings().ClockSkew + 90*time.Second).Truncate(time.Second)
		agentAsks := map[string]any{"target": target.Name, "port": logs.Port(), "local_port": agentLocal, "expires": ends.UTC().Format(time.RFC3339)}
		answer := callUserNetMcp(ctx, t, session, "bridge_forward", agentAsks)
		if answer.Status != "approval_pending" || answer.ApprovalId == "" {
			t.Fatalf("the agent's forward did not wait for a person: %+v", answer)
		}
		if err := userNetClosed(ctx, agentLocal, timeout); err != nil {
			t.Fatalf("before anybody's yes to the agent: %v", err)
		}
		case3.approver.approve(ctx, t, "phone", case3.phone.app, case3.card(logs.Port(), agentLocal))
		if err := s5Wait(ctx, func() error {
			answer = callUserNetMcp(ctx, t, session, "bridge_forward", agentAsks)
			if answer.Status != "forwarding" {
				return fmt.Errorf("the agent's forward is %s", answer.Status)
			}
			return nil
		}); err != nil {
			t.Fatalf("the agent's forward after the yes: %v\n%s", err, laptop.recentLogs())
		}
		agentConn := userNetReach(ctx, t, logs, loopback(agentLocal), "tail", timeout)

		// Also: Dana and her agent hold the same forward at once, each on its own port. No hook binds this agent's session to
		// a run, so it counts as tainted and Dana's own grant is not its to use: a person answers it too, for a grant of
		// its own.
		sharedLocal := userNetFreePort(t)
		sharedAsks := map[string]any{"target": target.Name, "port": database.Port(), "local_port": sharedLocal}
		shared := callUserNetMcp(ctx, t, session, "bridge_forward", sharedAsks)
		if shared.Status != "approval_pending" || shared.ApprovalId == "" || shared.ApprovalId == answer.ApprovalId {
			t.Fatalf("the agent's forward of a port Dana holds did not wait for a person: %+v", shared)
		}
		if err := userNetClosed(ctx, sharedLocal, timeout); err != nil {
			t.Fatalf("before anybody's yes to the agent's second forward: %v", err)
		}
		case3.approver.approve(ctx, t, "phone", case3.phone.app, case3.card(database.Port(), sharedLocal))
		if err := s5Wait(ctx, func() error {
			shared = callUserNetMcp(ctx, t, session, "bridge_forward", sharedAsks)
			if shared.Status != "forwarding" {
				return fmt.Errorf("the agent's second forward is %s", shared.Status)
			}
			return nil
		}); err != nil {
			t.Fatalf("the agent's forward of a port Dana holds, after the yes: %v\n%s", err, laptop.recentLogs())
		}
		listed := listUserNetMcp(ctx, t, session)
		grants := map[string]string{}
		for _, each := range listed.Forwards {
			grants[each.ForwardId] = each.GrantId
			if each.Target != target.Binding.SidecarId.String() {
				t.Errorf("the list names a forward to %s", each.Target)
			}
		}
		held := map[string]bool{grants[forward.Id]: true, grants[shared.ForwardId]: true, grants[answer.ForwardId]: true}
		if len(grants) != 4 || len(held) != 3 || held[""] {
			t.Fatalf("the agent's list is not the four forwards, three on a grant each: %+v", listed.Forwards)
		}
		dana, agent := userNetReach(ctx, t, database, loopback(local), "select 3", timeout), userNetReach(ctx, t, database, loopback(sharedLocal), "select 4", timeout)
		if closed := callUserNetMcp(ctx, t, session, "bridge_close", map[string]any{"id": shared.ForwardId}); closed.Status != "forward_closed" {
			t.Fatalf("the agent ends its forward: %+v", closed)
		}
		if _, err := agent.awaitEnd(timeout); err != nil {
			t.Fatalf("the agent's closed forward: %v", err)
		}
		if err := dana.ask(database, "select 5"); err != nil {
			t.Fatalf("Dana's forward ended with her agent's: %v", err)
		}

		// The agent's grant, minutes here for its hour, ends with the connection it carries.
		ended, err := agentConn.awaitEnd(time.Until(ends) + case3.settings.DialTimeout)
		if err != nil {
			t.Fatalf("the agent's grant ended: %v", err)
		}
		if ended.Before(ends) {
			t.Fatalf("the agent's connection ended %s early", ends.Sub(ended))
		}
		if err := userNetClosed(ctx, agentLocal, timeout); err != nil {
			t.Fatalf("after the agent's grant: %v", err)
		}
		logs.awaitIdle(ctx, t)
		// Dana's own grant and forward stand. Ben's laptop tells the connections of one computer to one address of its
		// apart by no grant (DESIGN-DETAILS 12.2.2), so the end of one it admits by resets them all: her client connects
		// again through the forward she has, and nobody is asked.
		dana = awaitUserNetReach(ctx, t, database, loopback(local), "select 6", timeout)
		defer func() {
			if t.Failed() {
				t.Logf("%s\n%s", userNetSignals(target), target.recentLogs())
			}
		}()
		receipt := awaitUserNetReceipt(ctx, t, case3.phone, case3.recordId, laptop.Binding.SidecarId, grants[answer.ForwardId])
		// it counts the connections: each is decided before its first byte, and no byte of it after (bridge_reach.go)
		if receipt.GetStreamCount() == 0 {
			t.Fatalf("the receipt counts no connection: %+v", receipt)
		}

		// Dana gives the hour back early: her connection ends with the grant, and the page Ben exposed stays.
		if words, err := laptop.run(ctx, "bridge", "close", grants[forward.Id]); err != nil || !strings.Contains(words, "revoked    grant "+grants[forward.Id]) {
			t.Fatalf("end the grant: %v %q", err, words)
		}
		if _, err := dana.awaitEnd(timeout); err != nil {
			t.Fatalf("the revoked grant: %v", err)
		}
		// Ben's laptop ends the connection and Dana's its port, each as the revocation reaches it
		if err := s5Wait(ctx, func() error { return userNetClosed(ctx, local, timeout) }); err != nil {
			t.Fatalf("after the revocation: %v", err)
		}
		database.awaitIdle(ctx, t)
		listing := awaitUserNetListing(ctx, t, laptop, []string{fmt.Sprintf("to %s:%d", target.Binding.SidecarId, open)}, forward.Id, answer.ForwardId)
		if forwards := readUserNetForwards(t, listing); len(forwards) != 1 {
			t.Fatalf("the laptop still lists %d forwards: %q", len(forwards), listing)
		}
		showUserNet(closing, laptop.Name, "bridge", listing, target.Binding.SidecarId.String())
		if fault != nil {
			acted := fault.Stop()
			if acted == 0 {
				t.Fatal("no call of the laptop's met the fault")
			}
			run.AddFaults(acted)
		}
		case3.close(ctx, t, closing)
	})
	run.Complete()
}

// The case's end: each device admitted once and the network's log as its people wrote it.
func (self *net3World) close(ctx context.Context, t testing.TB, closing *caseClose) {
	t.Helper()
	asks := []string{"bridge_address by ben-laptop", "bridge_map by ben-laptop", "grant_activate by laptop", "grant_activate by laptop", "grant_activate by laptop", "grant_revoke by laptop"}
	if self.team != nil {
		closing.expect(self.team.expected(asks...))
		closing.finish(ctx, t)
		return
	}
	closing.expect(&caseNetwork{
		network: self.world.Network, client: self.reader, community: true,
		deviceNames: map[sidecar.Id]string{
			self.world.Nas.Binding.SidecarId: "nas", self.laptop.Binding.SidecarId: "laptop",
			self.target.Binding.SidecarId: "ben-laptop", self.phone.app.Core().Identity().SidecarId: "phone",
		},
		statements: append([]string{"indexer_set by nas", "sidecar_admit by nas", "sidecar_admit by nas", "key_register by phone",
			"sidecar_admit by nas"}, asks...),
	})
	closing.finish(ctx, t)
}

// The card an admin reads before a site's subnets open: which, and who asks.
func net2Card(office *userVariantNative, prefixes ...string) *casePersonCard {
	card := &casePersonCard{Kind: sdk.SidecarApprovalKindRequest, Action: "expose", Reads: []string{"asked by sidecar " + office.Binding.SidecarId.String()}}
	card.Reads = append(card.Reads, prefixes...)
	return card
}

// The rule id that ends a row of the listing.
var net2RuleId = regexp.MustCompile(`^[0-9a-f]+`)

var net2ExposedLine = regexp.MustCompile(`exposed    ([0-9./, ]+), rule ([0-9a-f]+)`)

// NET-2, stack leg: an office's network opens to Cleo at home once Ana says so on her phone, and to nobody before. What
// crosses it, by which site and until when, is TestE2eUserNet2Offices'.
func TestE2eUserNet2(t *testing.T) {
	run := newUserVariantRun(t, "NET-2", userVariantHosted)
	closing := newCaseClose(t, "NET-2", nil)
	settings := DefaultUserVariantSettings(run.Variant)
	settings.Configure = append(settings.Configure, closing.join, allowUserNetSaves)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), caseBound("NET-2"))
		defer cancel()
		acme := newUserNetTeam(ctx, t, world, closing, "acme")
		// the offices' machines are the admin's, whose owner a machine's exposure asks (section 16.6)
		ana := acme.owner(ctx, t, "ana")
		cleo := acme.join(ctx, t, "cleo", bridge.MemberRole_MEMBER_ROLE_MEMBER)
		office1, office2, home := ana.computer(ctx, t, "office1"), ana.computer(ctx, t, "office2"), cleo.computer(ctx, t, "home")
		acme.nameDevices(ctx, t, office1, office2, home)
		const lan, wing, site = "192.168.50.0/24", "192.168.50.128/25", "--site=office"
		acme.savePolicy(ctx, t, userNetPolicy(t, false,
			[]string{`{ "src": ["autogroup:member"], "dst": ["autogroup:member"], "allow": ["dial"] }`},
			`{ "src": ["autogroup:member"], "dst": ["ip:192.168.0.0/16"], "allow": ["route"], "approver": ["autogroup:admin"], "maxExpiry": "30d" }`,
		), office1, office2, home)
		for _, native := range []*userVariantNative{office1, office2, home} {
			awaitUserNetListing(ctx, t, native, []string{"(enforcing_doc)", "  block      100."})
		}
		route := func(prefix string, office *userVariantNative, state string) string {
			owner := office.Binding.SidecarId.String()
			return fmt.Sprintf("  %-10s %s by %s (%s), ", "route", prefix, owner, state)
		}

		// Also: a very large range is refused with its reason, and asks nobody. The whole internet is an exit, never a
		// subnet beside others.
		for _, refused := range []*struct {
			ranges []string
			reason string
		}{
			{ranges: []string{"0.0.0.0/1"}, reason: "0.0.0.0/1 is too wide for a subnet"},
			{ranges: []string{lan, "128.0.0.0/2"}, reason: "128.0.0.0/2 is too wide for a subnet"},
			{ranges: []string{lan, "0.0.0.0/0"}, reason: "0.0.0.0/0 is this host's exit, advertised alone"},
		} {
			words, err := office1.run(ctx, append([]string{"bridge", "expose"}, refused.ranges...)...)
			if err == nil || strings.Contains(words, "approval pending") || !strings.Contains(words, refused.reason) {
				t.Fatalf("expose %q: %v %q, not a refusal that says %q", refused.ranges, err, words, refused.reason)
			}
		}

		// 1. office1 asks. Until Ana answers no device routes its network. Under faults its first filing meets a config
		// service that is away for that one call.
		var fault *userVariantFaultRun
		faulted := false
		if run.Chaos {
			fault = world.Ingress.AddFault(userVariantFault{Device: office1.Name, Service: "api", Method: "POST",
				PathPrefix: "/network/config/delta", Status: http.StatusServiceUnavailable, Count: 1})
		}
		expose := func(office *userVariantNative, prefix string, options ...string) string {
			t.Helper()
			asking := office.Terminal(ctx, t, append([]string{"bridge", "expose", prefix}, options...)...)
			awaitUserNetPending(t, asking)
			if listing, err := userNetListing(ctx, home); err != nil || strings.Contains(listing, route(prefix, office, "active")) {
				t.Fatalf("before Ana's yes Cleo's laptop lists %s's network: %v %q", office.Name, err, listing)
			}
			ana.approve(ctx, t, "phone", ana.Phone.app, net2Card(office, prefix))
			closing.Screens().Says("phone", "approval", net2Card(office, prefix).Reads...)
			words, err := asking.End()
			if fault != nil && office == office1 && 0 < fault.Acted() && !faulted {
				// the command says its filing is signed and goes again, and office1's daemon files it by itself: nobody asks,
				// approves or runs anything more
				faulted = true
				if err == nil || !strings.Contains(words, "their post goes again") {
					t.Fatalf("%s's exposure while the config service was away: %v %q", office.Name, err, words)
				}
				listing := awaitUserNetListing(ctx, t, home, []string{route(prefix, office, "active")})
				_, after, _ := strings.Cut(listing, route(prefix, office, "active"))
				ruleId := net2RuleId.FindString(after)
				if ruleId == "" {
					t.Fatalf("%s's route names no rule: %q", office.Name, listing)
				}
				return ruleId
			}
			if err != nil {
				t.Fatalf("%s's exposure: %v %q\n%s", office.Name, err, words, office.recentLogs())
			}
			exposed := net2ExposedLine.FindStringSubmatch(words)
			if exposed == nil || exposed[1] != prefix || !strings.Contains(words, "ur bridge close "+exposed[2]+" withdraws it") {
				t.Fatalf("%s's exposure: %q\n%s", office.Name, words, office.recentLogs())
			}
			return exposed[2]
		}
		first := expose(office1, lan, site)
		if fault != nil {
			acted := fault.Stop()
			if !faulted {
				t.Fatal("no filing of office1's met the fault")
			}
			run.AddFaults(acted)
		}
		listing := awaitUserNetListing(ctx, t, home, []string{route(lan, office1, "active") + first})
		if strings.Count(listing, route(lan, office1, "active")) != 1 {
			t.Fatalf("one yes filed more than one rule: %q", listing)
		}
		showUserNet(closing, home.Name, "bridge", listing, first)

		// 2. office2 serves the same network. Also: as another site it may not, which it is told before anybody is asked,
		// while a wing of the network overlaps freely, the longer range winning.
		awaitUserNetListing(ctx, t, office2, []string{route(lan, office1, "active") + first})
		for _, other := range [][]string{{}, {"--site=annex"}} {
			words, err := office2.run(ctx, append([]string{"bridge", "expose", lan}, other...)...)
			if err == nil || strings.Contains(words, "approval pending") || !strings.Contains(words, "another host routes one of these ranges") {
				t.Errorf("office2 exposes the office's network as %q: %v %q, not a refusal that says whose it is", other, err, words)
			}
		}
		second := expose(office2, lan, site)
		awaitUserNetListing(ctx, t, home, []string{route(lan, office1, "active") + first, route(lan, office2, "active") + second})
		wingRule := expose(office2, wing)
		awaitUserNetListing(ctx, t, home, []string{route(lan, office2, "active") + second, route(wing, office2, "active") + wingRule})

		// office1 is withdrawn, and its network stays reachable through office2. It comes back by a new yes.
		withdrawn, err := office1.run(ctx, "bridge", "close", first)
		if err != nil || !strings.Contains(withdrawn, "withdrawn  rule "+first) {
			t.Fatalf("withdraw office1: %v %q", err, withdrawn)
		}
		awaitUserNetListing(ctx, t, home, []string{route(lan, office2, "active") + second}, route(lan, office1, "active"))
		third := expose(office1, lan, site)
		if third == first {
			t.Fatal("office1 came back under the rule it withdrew")
		}
		awaitUserNetListing(ctx, t, home, []string{route(lan, office1, "active") + third, route(lan, office2, "active") + second})

		// office2 sleeps and wakes: its rules are the log's, and it serves them again.
		expectUserNetUnsent(ctx, t, closing, "office2 while it slept", office2, acme.team.NetworkId)
		office2.Stop()
		awaitUserNetListing(ctx, t, home, []string{route(lan, office2, "active") + second})
		office2.Start(ctx, t)
		awaitUserNetListing(ctx, t, office2, []string{"route      " + lan + " by this host (active), " + second})

		// An agent there asks for one more network, and Ana declines while evs takes nothing from her phone: the agent
		// waits on until her answer went out. It may withdraw what its own host exposed.
		session, endSession := openUserBot3LaptopMcp(ctx, t, office2.s5NativeUr)
		defer endSession()
		annex := map[string]any{"cidrs": []string{"192.168.60.0/24"}}
		asked := callUserNetMcp(ctx, t, session, "bridge_expose", annex)
		if asked.Status != "approval_pending" || asked.ApprovalId == "" {
			t.Fatalf("the agent's exposure did not wait for a person: %+v", asked)
		}
		ana.answersUnsent(ctx, t, world.World, "phone", ana.Phone.app, net2Card(office2, "192.168.60.0/24"), sdk.SidecarDecisionDeny, func() {
			if waiting := callUserNetMcp(ctx, t, session, "bridge_expose", annex); waiting.Status != "approval_pending" || waiting.ApprovalId != asked.ApprovalId {
				t.Fatalf("before Ana's answer went out the agent reads %+v, not that %s waits", waiting, asked.ApprovalId)
			}
		})
		awaitUserNetMcpRefusal(ctx, t, session, "bridge_expose", annex, "it was denied")
		closed := callUserNetMcp(ctx, t, session, "bridge_close", map[string]any{"id": wingRule})
		if closed.Status != "closed" || closed.RuleId != wingRule {
			t.Fatalf("the agent withdraws the wing: %+v", closed)
		}
		awaitUserNetListing(ctx, t, home, []string{route(lan, office2, "active") + second}, route(wing, office2, "active"), "192.168.60.0/24")

		// Ana revokes office1: its rule goes with the device, on every other one.
		expectUserNetUnsent(ctx, t, closing, "office1 once revoked", office1, acme.team.NetworkId)
		revokeUserNetDevice(ctx, t, ana, office1.Binding.SidecarId)
		awaitUserNetListing(ctx, t, home, []string{route(lan, office2, "active") + second}, route(lan, office1, "active"))
		awaitUserNetListing(ctx, t, office2, []string{second}, route(lan, office1, "active"))
		closing.expect(acme.expected("bridge_route by office1", "bridge_route by office2", "bridge_route by office2", "bridge_withdraw by office1",
			"bridge_route by office1", "bridge_withdraw by office2", "sidecar_revoke by ana's phone"))
		closing.finish(ctx, t)
	})
	run.Complete()
}

var (
	net4InviteLines = regexp.MustCompile(`share      ([0-9a-f-]{36})\r?\ncode       (\S+)`)
	net4AliasLine   = regexp.MustCompile(`alias      target 0 at (\.[0-9]+\.[0-9]+/32) of this network's block`)
	net4KeyLine     = regexp.MustCompile(`share key  (\S+)`)
	net4GrantLine   = regexp.MustCompile(`activated  share ([0-9a-f-]{36}) for network ([0-9a-f-]{36}), under grant ([0-9a-f]+)`)
)

// Waits until the Team's signed configuration holds the share's signer of a later generation than after, which holder
// writes: the laptop that accepted the share.
func (self *userNetTeam) shareSigner(ctx context.Context, t testing.TB, holder *userVariantNative, shareId string, after uint64) *sidecar.BridgeShareSignerFile {
	t.Helper()
	id, err := sidecar.ParseId(shareId)
	if err != nil {
		t.Fatal(err)
	}
	follower := self.desk().Follower()
	var signer *sidecar.BridgeShareSignerFile
	if err := s5Wait(ctx, func() error {
		base := follower.VerifiedState().Base()
		head, err := follower.Heads().ReadConfigHead(ctx, base.GetConfigVersion(), base.GetConfigHeadSha256())
		if err != nil {
			return err
		}
		signer, err = sidecar.ReadBridgeShareSigner(head, id)
		if err != nil {
			return err
		}
		if signer == nil || signer.Generation <= after {
			return fmt.Errorf("the configuration at version %d holds no signer past generation %d: %v", base.GetConfigVersion(), after, signer)
		}
		return nil
	}); err != nil {
		t.Fatalf("the %s renewed no signer of the share: %v\n%s", holder.Name, err, holder.recentLogs())
	}
	return signer
}

// Answers one yes on a terminal of the device and gives what the command printed.
func net4Yes(ctx context.Context, t testing.TB, native *userVariantNative, question string, arguments ...string) (string, error) {
	t.Helper()
	terminal := native.Terminal(ctx, t, arguments...)
	terminal.Await(question)
	terminal.Answer("yes")
	return terminal.End()
}

// Tries a code on the device that offers it nothing: the look before the yes (§17.9) is refused, so the command ends with
// nothing shown and nothing asked. An error says which of that did not hold, with what the command printed.
func net4Unread(ctx context.Context, t testing.TB, native *userVariantNative, code string) (string, error) {
	t.Helper()
	words, err := native.Terminal(ctx, t, "bridge", "accept-invite", code).End()
	switch {
	case err == nil:
		return words, errors.New("the code was taken")
	case strings.Contains(words, "from       network ") || strings.Contains(words, "Accept this invite?") || strings.Contains(words, "Accepted."):
		return words, errors.New("the code still offers something")
	case !strings.Contains(words, "the invite was not read"):
		return words, fmt.Errorf("refused for another reason: %w", err)
	}
	return words, nil
}

// NET-4, stack leg: Ana lends Globex one port of Acme's build server and takes it back. What Globex's laptops reach
// through it, whom Acme's hook sees and who pays is TestE2eUserNet4Traffic's.
func TestE2eUserNet4(t *testing.T) {
	run := newUserVariantRun(t, "NET-4", userVariantHosted)
	closing := newCaseClose(t, "NET-4", nil)
	settings := DefaultUserVariantSettings(run.Variant)
	settings.Configure = append(settings.Configure, closing.join, allowUserNetSaves)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), caseBound("NET-4"))
		defer cancel()
		acme, globex, initech := newUserNetTeam(ctx, t, world, closing, "acme"), newUserNetTeam(ctx, t, world, closing, "globex"), newUserNetTeam(ctx, t, world, closing, "initech")
		// a network in its first week shares nothing outbound, which api reads as its process does at its start
		if err := worldAgeNetwork(ctx, acme.team.NetworkId, DefaultItBridgeSettings().ShareNetworkAge); err != nil {
			t.Fatal(err)
		}
		world.World.T3().OnClose(itBridgeInstallAbuseStanding(world.World.T3().Context()))
		ana, hal, peter := acme.owner(ctx, t, "ana"), globex.owner(ctx, t, "hal"), initech.owner(ctx, t, "peter")
		laptop, build := ana.computer(ctx, t, "ana-laptop"), ana.computer(ctx, t, "build")
		hals, lost, peters := hal.computer(ctx, t, "hal-laptop"), hal.computer(ctx, t, "lost-laptop"), peter.computer(ctx, t, "peter-laptop")
		acme.nameDevices(ctx, t, laptop, build)
		globex.nameDevices(ctx, t, hals, lost)
		initech.nameDevices(ctx, t, peters)
		// Also: the policy a Team starts with lets no other network be granted anything, so an invite no activation could
		// follow is refused with the reason, before there is a code to pass on.
		const invites, accepts = "Invite one other network to reach ", "Accept this invite?"
		if words, err := net4Yes(ctx, t, laptop, invites, "bridge", "invite", "build=192.0.2.10/32,tcp:443"); err == nil || net4InviteLines.MatchString(words) ||
			!strings.Contains(words, "no requests rule from network:* or another network to these devices") {
			t.Fatalf("invite another network under a policy that shares nothing: %v %q\n%s", err, words, laptop.recentLogs())
		}
		// a Team shares nothing until its policy says who may grant it: here the policy of a network without one, whose last
		// word on network:* a Team's starting document leaves out
		acme.savePolicy(ctx, t, userNetPolicy(t, false, []string{`{ "src": ["autogroup:member"], "dst": ["autogroup:member"], "allow": ["dial"] }`}), laptop, build)
		page := newUserNetService(t, "build", "page")
		served, err := build.run(ctx, "bridge", "expose", fmt.Sprintf(":443=127.0.0.1:%d", page.Port()))
		if err != nil {
			t.Fatalf("serve the build page: %v %q\n%s", err, served, build.recentLogs())
		}
		address := regexp.MustCompile(`exposed    (100\.[0-9.]+):443, rule `).FindStringSubmatch(served)
		if address == nil {
			t.Fatalf("the build server names no address: %q", served)
		}
		awaitUserNetListing(ctx, t, laptop, []string{address[1] + " build"})
		for _, native := range []*userVariantNative{hals, peters} {
			awaitUserNetListing(ctx, t, native, []string{"  block      100."})
		}

		// 1. Ana invites Globex to port 443 of it. The code is shown to her alone, once.
		var fault *userVariantFaultRun
		if run.Chaos {
			disturbed := userVariantFault{Device: hals.Name, Service: "evs", Count: 1}
			if run.Seed%2 == 1 {
				disturbed.Status = 503
			}
			fault = world.Ingress.AddFault(disturbed)
		}
		target := "build=" + address[1] + "/32,tcp:443"
		words, err := net4Yes(ctx, t, laptop, invites, "bridge", "invite", target)
		invited := net4InviteLines.FindStringSubmatch(words)
		if err != nil || invited == nil || !strings.Contains(words, "expires    ") {
			t.Fatalf("invite Globex: %v %q\n%s", err, words, laptop.recentLogs())
		}
		shareId, code := invited[1], invited[2]
		if early, err := laptop.Terminal(ctx, t, "bridge", "activate", shareId).End(); err == nil || !strings.Contains(early, "the other network has not accepted the invite yet") {
			t.Fatalf("activate an invite nobody accepted: %v %q", err, early)
		}
		// Hal is shown what the code offers before he says yes to it (§17.9): whose it is, and each address with its host.
		accepting := hals.Terminal(ctx, t, "bridge", "accept-invite", code)
		offer := accepting.Await(accepts)
		for _, part := range []string{"from       network " + acme.networkId().String(), "target 0   " + address[1] + "/32 tcp 443 on host " + build.Binding.SidecarId.String(), "expires    "} {
			if !strings.Contains(offer, part) {
				t.Errorf("the offer does not say %q: %q", part, offer)
			}
		}
		accepting.Answer("yes")
		words, err = accepting.End()
		alias, key := net4AliasLine.FindStringSubmatch(words), net4KeyLine.FindStringSubmatch(words)
		if err != nil || alias == nil || key == nil || !strings.Contains(words, "share      "+shareId) ||
			!strings.Contains(words, "from       network "+acme.networkId().String()) || strings.Contains(words, address[1]) {
			t.Fatalf("Hal accepts: %v %q\n%s", err, words, hals.recentLogs())
		}
		showUserNet(closing, hals.Name, "accept", words, shareId, alias[1])
		_, accepted, _ := strings.Cut(words, "share      "+shareId)

		// Also: a third network has the code, which Globex used. It is shown nothing, so there is nothing to say yes to.
		if words, err := net4Unread(ctx, t, peters, code); err != nil {
			t.Fatalf("a third network reads Globex's invite: %v %q", err, words)
		}

		// Ana sees who accepted, compares the key Hal reads to her, and activates that.
		activating := laptop.Terminal(ctx, t, "bridge", "activate", shareId)
		preview := activating.Await("Activate this share for 7d? Network " + globex.networkId().String() + " then reaches each target above")
		for _, part := range []string{
			"network    " + globex.networkId().String() + " accepted the invite", address[1] + "/32 tcp 443 on host " + build.Binding.SidecarId.String(),
			"alias " + alias[1] + " of that network's block", "share key  " + key[1],
		} {
			if !strings.Contains(preview, part) {
				t.Errorf("the preview does not say %q: %q", part, preview)
			}
		}
		activating.Answer("yes")
		awaitUserNetPending(t, activating)
		ana.approve(ctx, t, "phone", ana.Phone.app, &casePersonCard{Kind: sdk.SidecarApprovalKindRequest, Action: "forward", Reads: []string{
			"Share with another network", "asked by sidecar " + laptop.Binding.SidecarId.String(),
		}})
		closing.Screens().Says("phone", "approval", "asked by sidecar "+laptop.Binding.SidecarId.String())
		words, err = activating.End()
		activated := net4GrantLine.FindStringSubmatch(words)
		if err != nil || activated == nil || activated[1] != shareId || activated[2] != globex.networkId().String() {
			t.Fatalf("Ana activates: %v %q\n%s", err, words, laptop.recentLogs())
		}
		showUserNet(closing, laptop.Name, "activate", words, shareId, globex.networkId().String())

		// The code was for one use, which Hal's was. An accept that was cut off is taken up by the same command, so his
		// code answers him the share he holds, under the same alias and key, and files nothing (§8.11).
		words, err = net4Yes(ctx, t, hals, accepts, "bridge", "accept-invite", code)
		if _, again, found := strings.Cut(words, "share      "+shareId); err != nil || !found || again != accepted {
			t.Fatalf("Hal accepts the invite he accepted: %v %q, not again %q\n%s", err, words, accepted, hals.recentLogs())
		}

		if model.GetSidecarIdentity(ctx, globex.team.NetworkId, server.Id(build.Binding.SidecarId), 0) == nil {
			t.Fatal("Globex cannot read the identity of the device it was given")
		}

		// 2. Hal loses his other laptop and removes it on his phone. The next save of Globex's configuration, the phone's
		// own or the one that drops its name, takes a new key, and his laptop certifies a fresh signer of the share under
		// it, so the lost one's copy ends with the key.
		first := globex.shareSigner(ctx, t, hals, shareId, 0)
		// the share still binds the two networks here
		expectUserNetUnsent(ctx, t, closing, "the lost laptop once revoked", lost, globex.team.NetworkId, acme.team.NetworkId)
		revokeUserNetDevice(ctx, t, hal, lost.Binding.SidecarId)
		globex.nameDevices(ctx, t, hals)
		if renewed := globex.shareSigner(ctx, t, hals, shareId, first.Generation); bytes.Equal(renewed.CertSigned, first.CertSigned) {
			t.Error("the share kept the signer that the lost laptop holds")
		}

		// Ana ends the share: its grant is revoked. Hal gives up the alias, which frees its place, and then neither
		// side has a share to end.
		const ends = "End this share for both networks, at once?"
		words, err = net4Yes(ctx, t, laptop, ends, "bridge", "end", shareId)
		if err != nil || !strings.Contains(words, "ended      share "+shareId+", revoking its grants (1)") {
			t.Fatalf("Ana ends the share: %v %q\n%s", err, words, laptop.recentLogs())
		}
		// From then on api binds the two networks by nothing: Globex reads no identity of Acme's devices, nor Acme of
		// Globex's.
		if model.GetSidecarIdentity(ctx, globex.team.NetworkId, server.Id(build.Binding.SidecarId), 0) != nil ||
			model.GetSidecarIdentity(ctx, acme.team.NetworkId, server.Id(hals.Binding.SidecarId), 0) != nil {
			t.Fatal("a share that ended still shows one network the other's devices")
		}
		words, err = net4Yes(ctx, t, hals, ends, "bridge", "end", shareId)
		if err != nil || !strings.Contains(words, "ended      share "+shareId+", releasing its aliases (1)") {
			t.Fatalf("Hal gives up the alias: %v %q\n%s", err, words, hals.recentLogs())
		}
		if words, err := net4Yes(ctx, t, hals, ends, "bridge", "end", shareId); err == nil || !strings.Contains(words, "this network has no such share") {
			t.Fatalf("Hal ends a share he no longer holds: %v %q", err, words)
		}
		// The code ended with the share: Hal, whom it answered while he held the share, is shown nothing by it now.
		if words, err := net4Unread(ctx, t, hals, code); err != nil {
			t.Fatalf("Hal reads an invite whose share ended: %v %q", err, words)
		}
		if _, conns := page.Conns(); conns != 0 {
			t.Fatalf("the build page took %d connections nobody made", conns)
		}
		if fault != nil {
			acted := fault.Stop()
			if acted == 0 {
				t.Fatal("no call of Hal's laptop met the fault")
			}
			run.AddFaults(acted)
		}
		closing.expect(acme.expected("bridge_address by build", "bridge_map by build", "grant_activate by ana-laptop", "grant_revoke by ana-laptop"),
			globex.expected("bridge_alias by hal-laptop", "sidecar_revoke by hal's phone", "bridge_alias by hal-laptop"), initech.expected())
		closing.finish(ctx, t)
	})
	run.Complete()
}
