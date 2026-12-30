//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// TEAM-4's narrowing change. Ben edits the team's rules at his own terminal, on a stock `ur` that is his second device
// in the team. The change takes a socket, a forward, a publish and a shared inbox from Cleo, who has all four open, and
// leaves the ones beside them alone.
//
// A rule change is one config writer's signed head (DESIGN.md 8.8, owner decision 110), so Ben saves it alone. What takes
// two signatures is an authority statement (7.9), which user_team_acl_test.go completes with two admins, and which here
// must not complete with the signature an admin left behind.
package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	mathrand "math/rand/v2"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// What the team calls things in its rules, which no server may read, and the ports of build1.
const (
	userTeam4Contractors = "contractors-north"
	userTeam4Host        = "build1"
	userTeam4PortRule    = "contractors-reach-build1"
	userTeam4PortNote    = "Shell and preview for the northern contractors"
	userTeam4ShellSocket = "build1-shell-console"
	userTeam4NotesSocket = "build1-release-notes"
	userTeam4DemoHost    = "cleo-demo"
	userTeam4DocsHost    = "cleo-docs"
	userTeam4ShellPort   = 22
	userTeam4PreviewPort = 8080
	userTeam4DesktopPort = 3389
	userTeam4Message     = "message-1.txt"
	userTeam4SavedEffect = "rule change"
	userTeam4ActsWithin  = 5 * time.Second
)

// One change of the team's rules takes four open flows from Cleo within five seconds and leaves the four beside them
// running. Ben asks first who reaches what, and every answer is what the devices then do.
func TestE2eUserTeam4NarrowsAContractor(t *testing.T) {
	qualification := qualifyUserTeam(t, "TEAM-4", 2, "")
	closing := newCaseClose(t, "TEAM-4", nil)
	closing.leaveOut("the case moves a few lines over flows whose meters NET and WEB read", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case reads who signed each rule change in the network's own log", sidecartest.CaseCheckRecord)
	e2eTestEnv().Run(t, func(t testing.TB) {
		narrow := newUserTeam4Narrow(t, closing)
		defer installSite1DeviceGrant(t)()
		ctx, cancel := narrow.world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		narrow.open(ctx, t)

		// Ben asks whether contractors reach build1's port 22, on his own terminal, over the rules in force.
		allowed := narrow.ask(ctx, t, true, narrow.portCheck(userTeam4ShellPort))
		narrow.closing.Screens().Showed("ben's laptop", "ur acl test", allowed)
		narrow.closing.Screens().Says("ben's laptop", "ur acl test", "1 tests, 1 checks passed")
		for _, name := range []string{userTeam4ShellSocket, userTeam4NotesSocket} {
			narrow.ask(ctx, t, true, "sock:"+name+"#dial")
		}
		narrow.checkRuleNamed(ctx, t)
		narrow.checkMatrix(ctx, t, true)

		flows := narrow.openFlows(ctx, t)
		flows.exchange(ctx, t, "before the change", true)

		// Two admins save at once: Ben has his preview on the screen while Ana saves, so his yes signs nothing.
		tip := narrow.ana.Follower().Client().Pin().GetVersion()
		pushing := narrow.push(ctx, t, "ben-first.hujson", narrow.document(t, &userTeam4Rules{}))
		awaitUserPolicySave(t, pushing)
		anaPin := narrow.saveAs(ctx, t, narrow.ana, &userTeam4Rules{open: true, desktop: true})
		narrow.saved(t, anaPin.GetVersion(), "ana lets operators reach the desktop port")
		if anaPin.GetVersion() <= tip {
			t.Fatalf("Ana's save landed at %d after %d", anaPin.GetVersion(), tip)
		}
		pushing.Answer("yes")
		words, err := pushing.End()
		if err == nil || !strings.Contains(words, "the config ref or its policy changed") {
			t.Fatalf("Ben's save over Ana's: %v\n%s", err, words)
		}
		narrow.closing.Screens().Showed("ben's laptop", "ur acl push over a newer head", words)
		narrow.closing.Screens().Says("ben's laptop", "ur acl push over a newer head", "the config ref or its policy changed", "Run the ACL preview again")
		if now := narrow.ana.Follower().Client().Pin().GetVersion(); now != anaPin.GetVersion() {
			t.Fatalf("the refused save moved the log from %d to %d", anaPin.GetVersion(), now)
		}
		// Ana's save left Cleo's rules alone, so with it in force at both ends of her flows not one of them has blinked
		if err := narrow.bridges.AwaitAdopted(ctx, anaPin.GetVersion()); err != nil {
			t.Fatal(err)
		}
		flows.exchange(ctx, t, "after the refused save", true)

		// A preview Ben declines changes nothing either.
		declined := narrow.push(ctx, t, "ben-declined.hujson", narrow.document(t, &userTeam4Rules{desktop: true}))
		awaitUserPolicySave(t, declined)
		declined.Answer("no")
		if words := declined.Finish(); !strings.Contains(words, "nothing changed") {
			t.Fatalf("Ben's declined save said %q", words)
		}

		// He previews again over Ana's rules and saves. Cleo's denied flows end; the others never notice. A chaos run loses
		// api's answer to his save: his terminal says that it failed, never that the policy is saved, and Cleo is cut off all
		// the same from the version that his ur acl log then shows.
		ends := flows.watch()
		narrowing := narrow.push(ctx, t, "ben-second.hujson", narrow.document(t, &userTeam4Rules{desktop: true}))
		awaitUserPolicySave(t, narrowing)
		var landed time.Time
		var version uint64
		if qualification.falls() {
			lost := qualification.put(t, narrow.world, userLostConfigBase())
			narrowing.Answer("yes")
			words, err := narrowing.End()
			landed = time.Now()
			lost()
			if err == nil || strings.Contains(words, "the policy is saved") {
				t.Fatalf("Ben saves and no answer comes: %v\n%s", err, words)
			}
			narrow.closing.Screens().Showed("ben's laptop", "ur acl push with no answer", words)
			version = userTeamTip(ctx, t, narrow.ana)
		} else {
			narrowing.Answer("yes")
			words = narrowing.Finish()
			landed = time.Now()
			version = userTeam4SavedAt(t, words)
			narrow.closing.Screens().Showed("ben's laptop", "ur acl push", words)
			narrow.closing.Screens().Says("ben's laptop", "ur acl push", "the policy is saved")
		}
		narrow.saved(t, version, "ben narrows the contractors")
		for _, end := range ends {
			end.require(t, landed.Add(userTeam4ActsWithin))
		}
		flows.requireInboxClosed(ctx, t, landed.Add(userTeam4ActsWithin))
		t.Logf("the change at %d ended Cleo's four flows within %s", version, time.Since(landed))
		flows.redialPreview(ctx, t)
		flows.exchange(ctx, t, "after the change", false)
		if err := narrow.team.Sync(ctx, version); err != nil {
			t.Fatal(err)
		}
		flows.requireNoReturn(ctx, t, landed.Add(userTeam4ActsWithin))
		narrow.awaitShellPortRefused(ctx, t, landed.Add(userTeam4ActsWithin))
		narrow.checkMatrix(ctx, t, false)
		narrow.checkLeftSignature(ctx, t, qualification)
		narrow.checkAudit(ctx, t, anaPin.GetVersion(), version)
		narrow.checkTeamViews(ctx, t)
		narrow.closing.finish(ctx, t)
		qualification.finish(t)
	})
}

// What a version of the team's rules lets contractors and operators do beside what stays.
type userTeam4Rules struct {
	// contractors hold the shell, the demo and the shared inbox
	open bool
	// operators reach build1's desktop port, Ana's change
	desktop bool
}

// The team, its people's devices and build1, and what the case knows of each change to the rules.
type userTeam4Narrow struct {
	closing *caseClose
	world   *World
	base    *userVariantWorld
	team    *WorldTeam
	bridges *ItBridgeWorld

	// Ana's laptop, build1 and the phones of Ben, Fay, Gus and Cleo; Ben's laptop is a stock ur
	ana, build1, benPhone, fayPhone, gusPhone, cleoLaptop *sidecart3.T3Device
	ben, fay, gus, cleo                                   *WorldTeamMember
	benLaptop                                             *userVariantNative

	host, fayWire, cleoWire *itBridgeDevice
	address                 netip.Addr
	services                map[uint16]*itBridgeService
	inbox, handbook         *sidecar.EvsRepo
	zone                    string
	expires                 time.Time

	marker uint64
	// every head Ana's log named since marker, by its config version: her device keeps the bases from the one before its
	// newest, so the case looks at each save
	heads map[uint64]sidecar.AclLogEntry
	saves map[uint64]string
}

// The world of the case, before the team is in it.
func newUserTeam4Narrow(t testing.TB, closing *caseClose) *userTeam4Narrow {
	t.Helper()
	settings := DefaultUserVariantSettings(userVariantHosted)
	settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockDns, WorldBlockTlsedge}
	settings.Configure = append(settings.Configure, func(settings *WorldSettings) {
		settings.T3.FollowerBridgeBodyJudge = true
		settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
	})
	base := newUserVariantBase(t, settings)
	return &userTeam4Narrow{closing: closing, world: base.World, base: base, services: map[uint16]*itBridgeService{},
		expires: time.Now().Add(12 * time.Hour), saves: map[uint64]string{}, heads: map[uint64]sidecar.AclLogEntry{}}
}

// The team, its devices, build1 on the private network, and the rules contractors start with.
func (self *userTeam4Narrow) open(ctx context.Context, t testing.TB) {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount, settings.Tags = "northern-build", 2, nil
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := self.world.AddTeamNetwork(ctx, settings)
	if err != nil {
		self.world.FailProgress(t, "create the team", err, nil)
	}
	self.team, self.ana, self.build1 = team, team.Owner.Devices()[0], team.Owner.Devices()[1]
	self.ben, self.benPhone = enrollUserTeam4Member(ctx, t, self.world, team, self.ana, "ben", bridge.MemberRole_MEMBER_ROLE_ADMIN)
	self.fay, self.fayPhone = enrollUserTeam4Member(ctx, t, self.world, team, self.ana, "fay", bridge.MemberRole_MEMBER_ROLE_ADMIN)
	self.gus, self.gusPhone = enrollUserTeam4Member(ctx, t, self.world, team, self.ana, "gus", bridge.MemberRole_MEMBER_ROLE_ADMIN)
	self.cleo, self.cleoLaptop = enrollUserTeam4Member(ctx, t, self.world, team, self.ana, "cleo", bridge.MemberRole_MEMBER_ROLE_MEMBER)

	// Ben's laptop is a stock ur. Ana admits it before he is an Admin, whose new devices take two signatures.
	handles := *self.base
	handles.Network, handles.Credential = team.T3Network, strings.TrimPrefix(self.ben.Root, "Bearer ")
	self.benLaptop = handles.openNative(ctx, t, "ben-laptop")
	// ur's own sign-in is an OAuth client, which trusts Go's system roots alone
	self.benLaptop.profile.env = append(slices.Clone(self.benLaptop.profile.env), "SSL_CERT_FILE="+self.base.Ingress.RootPath)
	self.benLaptop.env = self.benLaptop.profile.env
	if err := self.closing.Surprises().Expect("Ben's phone warns of a device under his name that none of his signed (DESIGN.md 5.6)",
		sidecartest.CaseSurpriseAlarm, "^"+string(sidecar.SidecarEventAdmissionAlarm)+`\b`, 1, 1); err != nil {
		t.Fatal(err)
	}
	approveUserStartSelectionDevice(ctx, t, self.ana, self.benLaptop.Binding, self.ben.MemberId)
	self.benLaptop.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
	self.confirmLaptop(ctx, t)

	if _, err := team.FileStatement(ctx, self.ana, bridge.SignedType_SIGNED_ADMIN_SET, self.adminSet(self.ben, self.fay, self.gus)); err != nil {
		self.world.FailProgress(t, "make Ben, Fay and Gus admins", err, nil)
	}
	if k, n := self.ana.Follower().Client().State().Threshold(); k != 2 || n != 4 {
		t.Fatalf("the team's authority is %d of %d, want 2 of 4", k, n)
	}
	// api goes by its own row of a role, which a task writes from the log
	for _, admin := range []*WorldTeamMember{self.ben, self.fay, self.gus} {
		if err := team.AwaitServerRole(ctx, admin, model.NetworkMemberRoleAdmin); err != nil {
			self.world.FailProgress(t, admin.Name+"'s role at api", err, nil)
		}
	}

	installUserTeam4SocketKey(ctx, t, team, self.ana)
	self.openHost(ctx, t)
	self.openRepos(ctx, t)
	// the team is on the Team plan, so the data it bought verifies it and changes no plan
	if err := self.world.VerifyNetwork(ctx, team.WorldNetwork, false, nil); err != nil {
		t.Fatal(err)
	}
	self.marker = self.ana.Follower().Client().Pin().GetVersion()
	self.saved(t, self.saveAs(ctx, t, self.ana, &userTeam4Rules{open: true}).GetVersion(), "ana writes the first rules")

	capture := self.world.T3().Net().Capture()
	for kind, text := range map[string]string{
		"the contractors' group": userTeam4Contractors, "a rule's name": userTeam4PortRule, "a rule's note": userTeam4PortNote,
		"the shell socket": userTeam4ShellSocket, "the notes socket": userTeam4NotesSocket,
	} {
		self.closing.Plant(capture, kind, text)
	}
	for _, device := range []*sidecart3.T3Device{self.build1, self.fayPhone, self.cleoLaptop} {
		if err := self.world.StartSockets(ctx, device); err != nil {
			t.Fatal(err)
		}
	}
}

// Ana as the one Owner, with these Admins.
func (self *userTeam4Narrow) adminSet(admins ...*WorldTeamMember) *protocol.AdminSet {
	set := &protocol.AdminSet{Owners: [][]byte{self.team.Owner.MemberId.Bytes()}}
	for _, admin := range admins {
		set.Admins = append(set.Admins, admin.MemberId.Bytes())
	}
	return set
}

// build1 on the team's private addresses, with a service on each of its ports, and the wires of the devices that dial it.
func (self *userTeam4Narrow) openHost(ctx context.Context, t testing.TB) {
	t.Helper()
	settings := DefaultItBridgeSettings()
	settings.Seed = 4
	exchange := self.world.T3().Settings().Exchange
	// the bridge's random choices come from its seed, so a failed run can be made again
	self.bridges = &ItBridgeWorld{
		t: t, settings: settings, world: self.world, network: self.team.WorldNetwork,
		random: mathrand.New(mathrand.NewPCG(settings.Seed, 0)), exchangeSettings: exchange,
		clientStrategy: connect.NewClientStrategy(self.world.T3().Context(), exchange.ClientStrategy), transportSettings: exchange.Transport,
	}
	t.Cleanup(self.bridges.Close)
	root := t.TempDir()
	for _, each := range []struct {
		name   string
		device *sidecart3.T3Device
		wire   **itBridgeDevice
	}{{userTeam4Host, self.build1, &self.host}, {"fay", self.fayPhone, &self.fayWire}, {"cleo", self.cleoLaptop, &self.cleoWire}} {
		peer := &itBridgeDevice{world: self.bridges, t3: each.device, settings: settings.Wire, name: each.name,
			postureDirectory: filepath.Join(root, each.name), dialer: newItBridgeDialer(each.name)}
		self.bridges.devices = append(self.bridges.devices, peer)
		if err := peer.startWire(); err != nil {
			t.Fatal(err)
		}
		*each.wire = peer
	}
	self.bridges.owner = self.host
	loopback := netip.PrefixFrom(netip.MustParseAddr("127.0.0.1"), 32)
	for _, port := range []uint16{userTeam4ShellPort, userTeam4PreviewPort, userTeam4DesktopPort} {
		service, err := newItBridgeService(fmt.Sprintf("%s-%d", userTeam4Host, port), settings.ReadByteCount)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(service.close)
		self.services[port] = service
		self.host.dialer.AddSubnet(loopback, port, service)
	}
	block, err := self.bridges.readBlock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	self.bridges.block = block
	if self.host.filer, err = self.bridges.newFiler(self.host); err != nil {
		t.Fatal(err)
	}
	claimed, err := self.host.filer.ClaimAddress(ctx, &sidecar.BridgeFileOrigin{Act: sidecar.SidecarActConfirmed}, netip.Addr{})
	if err != nil || claimed == nil || !block.Contains(claimed.Address) {
		t.Fatalf("build1's address: %+v, %v", claimed, err)
	}
	self.address = claimed.Address
	names, err := proto.Marshal(&protocol.ConfigNameTable{Names: []*protocol.ConfigName{{SidecarId: self.host.SidecarId().Bytes(), Name: userTeam4Host}}})
	if err != nil {
		t.Fatal(err)
	}
	writer := &itBridgeHeadWriter{world: self.bridges, device: self.host}
	if _, err := writer.SaveHead(ctx, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
		return head.WithFile(sidecar.ConfigHeadNamesPath, names)
	}); err != nil {
		self.world.FailProgress(t, "name build1", err, nil)
	}
}

// The team's shared inbox and its handbook, each with one file of Ana's.
func (self *userTeam4Narrow) openRepos(ctx context.Context, t testing.TB) {
	t.Helper()
	evs, err := self.ana.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	for _, each := range []struct {
		repo **sidecar.EvsRepo
		args *sidecar.EvsCreateRepoArgs
	}{
		{&self.inbox, &sidecar.EvsCreateRepoArgs{Kind: protocol.RepoKind_REPO_KIND_GENERAL, Inbox: protocol.RepoInbox_REPO_INBOX_GROUP, Confirmed: true}},
		{&self.handbook, &sidecar.EvsCreateRepoArgs{Kind: protocol.RepoKind_REPO_KIND_GENERAL, Confirmed: true}},
	} {
		repo, err := evs.CreateRepo(ctx, each.args)
		if err != nil {
			t.Fatalf("Ana makes a shared repo: %v", err)
		}
		*each.repo = repo
		self.write(ctx, t, repo, userTeam4Message)
	}
	if err := self.team.Sync(ctx, self.ana.Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatal(err)
	}
}

// Ana writes a file that says its own path, for a reader to know it by.
func (self *userTeam4Narrow) write(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, path string) {
	t.Helper()
	content := "for the team: " + path
	if _, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(content), Size: int64(len(content))}); err != nil {
		t.Fatalf("Ana writes %s: %v", path, err)
	}
}

// The team's rules as an admin writes them, with the tests that hold them to what they say. Every test is a row of the
// matrix the devices are then held to.
func (self *userTeam4Narrow) document(t testing.TB, rules *userTeam4Rules) string {
	t.Helper()
	contractors, operators := []string{"group:" + userTeam4Contractors}, []string{"group:operators"}
	host := []string{"sidecar:" + self.host.SidecarId().String()}
	ports, operatorPorts := []string{fmt.Sprintf("tcp:%d", userTeam4PreviewPort)}, []string{fmt.Sprintf("tcp:%d", userTeam4ShellPort), fmt.Sprintf("tcp:%d", userTeam4PreviewPort)}
	sockets, repos, hosts := []string{"sock:" + userTeam4NotesSocket}, []string{"evs:" + self.handbook.RepoId().String()}, []string{userTeam4DocsHost}
	if rules.open {
		ports = append(ports, fmt.Sprintf("tcp:%d", userTeam4ShellPort))
		sockets = append(sockets, "sock:"+userTeam4ShellSocket)
		repos = append(repos, "evs:"+self.inbox.RepoId().String())
		hosts = append(hosts, userTeam4DemoHost)
	}
	if rules.desktop {
		operatorPorts = append(operatorPorts, fmt.Sprintf("tcp:%d", userTeam4DesktopPort))
	}
	grants := []map[string]any{
		{"id": userTeam4PortRule, "note": userTeam4PortNote, "src": contractors, "dst": host, "allow": []string{"dial"}, "ip": ports},
		{"id": "operators-reach-build1", "src": operators, "dst": host, "allow": []string{"dial"}, "ip": operatorPorts},
		{"id": "build1-listens", "src": host, "dst": []string{"sock:" + userTeam4ShellSocket, "sock:" + userTeam4NotesSocket}, "allow": []string{"listen"}},
		{"id": "contractors-sockets", "src": contractors, "dst": sockets, "allow": []string{"dial"}},
		{"id": "contractors-read", "src": contractors, "dst": repos, "allow": []string{"read"}},
	}
	for _, name := range hosts {
		grants = append(grants, map[string]any{"id": "contractors-publish-" + name, "src": contractors, "dst": []string{"dns:" + name, "sock:tls/443/" + name},
			"allow": []string{"publish", "listen"}, "audience": "public", "app_mode": "raw", "expires": self.expires.UTC().Format(time.RFC3339)})
	}
	document := map[string]any{
		"groups": map[string]any{"group:" + userTeam4Contractors: []string{self.cleo.Email}, "group:operators": []string{self.fay.Email}},
		"grants": grants,
		"tests":  self.tests(rules),
	}
	if rules.open {
		// a forward is asked under a requests rule, though the ports in grants pass it with nobody to decide
		document["requests"] = []map[string]any{{"id": "contractors-forward", "src": contractors, "dst": host, "allow": []string{"dial"}, "approver": []string{"autogroup:admin"}}}
	}
	encoded, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// Every subject against every port and socket of build1.
func (self *userTeam4Narrow) tests(rules *userTeam4Rules) []map[string]any {
	tests := []map[string]any{}
	for _, subject := range []string{userTeam4Contractors, "operators"} {
		accept, deny := []string{}, []string{}
		for _, port := range []uint16{userTeam4ShellPort, userTeam4PreviewPort, userTeam4DesktopPort} {
			check := self.portCheck(port)
			if self.reachesPort(rules, subject, port) {
				accept = append(accept, check)
			} else {
				deny = append(deny, check)
			}
		}
		for _, name := range []string{userTeam4ShellSocket, userTeam4NotesSocket} {
			if self.reachesSocket(rules, subject, name) {
				accept = append(accept, "sock:"+name+"#dial")
			} else {
				deny = append(deny, "sock:"+name+"#dial")
			}
		}
		tests = append(tests, map[string]any{"src": "group:" + subject, "accept": accept, "deny": deny})
	}
	return tests
}

// A dial to one of build1's ports, as a test in the rules names it.
func (self *userTeam4Narrow) portCheck(port uint16) string {
	return fmt.Sprintf("sidecar:%s#dial:tcp:%d", self.host.SidecarId(), port)
}

// Whether the rules let a group dial one of build1's ports.
func (self *userTeam4Narrow) reachesPort(rules *userTeam4Rules, subject string, port uint16) bool {
	switch port {
	case userTeam4ShellPort:
		return subject != userTeam4Contractors || rules.open
	case userTeam4PreviewPort:
		return true
	}
	return subject != userTeam4Contractors && rules.desktop
}

// Whether the rules let a group dial a socket.
func (self *userTeam4Narrow) reachesSocket(rules *userTeam4Rules, subject string, name string) bool {
	return subject == userTeam4Contractors && (rules.open || name == userTeam4NotesSocket)
}

// The members the rules name by email.
func (self *userTeam4Narrow) subjects() *sidecar.AclWriterSubjects {
	return &sidecar.AclWriterSubjects{Members: map[string]sidecar.Id{
		strings.ToLower(self.cleo.Email): self.cleo.MemberId, strings.ToLower(self.fay.Email): self.fay.MemberId,
	}}
}

// An admin saves rules on a phone or laptop of the app: the preview, then exactly it.
func (self *userTeam4Narrow) saveAs(ctx context.Context, t testing.TB, admin *sidecart3.T3Device, rules *userTeam4Rules) *bridge.AuthPin {
	t.Helper()
	source := []byte(self.document(t, rules))
	subjects := self.subjects()
	plan, err := admin.Sidecar().PlanAclPolicyWithSubjects(ctx, source, subjects)
	if err != nil {
		t.Fatalf("%s previews the rules: %v", admin.Name, err)
	}
	if err := plan.Tests.Err(); err != nil {
		t.Fatalf("%s's rules: %v", admin.Name, err)
	}
	pin, err := admin.Sidecar().SaveAclPolicyWithSubjects(ctx, source, plan.Digest, sidecar.SidecarActConfirmed, subjects)
	if err != nil {
		t.Fatalf("%s saves the rules: %v", admin.Name, err)
	}
	if err := self.team.Sync(ctx, pin.GetVersion()); err != nil {
		t.Fatal(err)
	}
	if err := self.bridges.AwaitAdopted(ctx, pin.GetVersion()); err != nil {
		self.bridges.FailProgress(t, "the devices take the rules", err, nil)
	}
	self.benLaptop.AwaitConfig(ctx, t, pin.GetVersion())
	return pin
}

// `ur acl push` of source on Ben's laptop. The rules name people by email, so ur first asks to read the team's members.
func (self *userTeam4Narrow) push(ctx context.Context, t testing.TB, name string, source string) *userVariantTerminal {
	t.Helper()
	pushing := self.benLaptop.Terminal(ctx, t, "acl", "push", self.file(t, name, source))
	self.letReadMembers(ctx, t, pushing)
	return pushing
}

// Ben says on his phone that the laptop is his, which the phone warns of since Ana alone let it in: what it approves
// counts as his from then on (DESIGN 8.5, 16.6).
func (self *userTeam4Narrow) confirmLaptop(ctx context.Context, t testing.TB) {
	t.Helper()
	phone, laptop := self.benPhone.Sidecar(), self.benLaptop.Binding
	anchor, err := phone.LogAnchor()
	if err != nil {
		t.Fatal(err)
	}
	number, err := sidecar.SafetyNumber(anchor.GenesisSha256, bridge.SigningKeyHash(laptop.IdentityPublicKey))
	if err != nil {
		t.Fatal(err)
	}
	var warning *sidecar.SidecarApprovalItem
	awaitPassiveVaultT3(t, ctx, "the warning of Ben's laptop on his phone", func(context.Context) (bool, error) {
		items, err := phone.PendingApprovals()
		if err != nil {
			return false, err
		}
		for _, item := range items {
			if item.Kind == sidecar.SidecarApprovalAdmissionAlarm && item.SidecarId != nil && *item.SidecarId == laptop.SidecarId {
				warning = item
				return true, nil
			}
		}
		return false, nil
	})
	if warning.SafetyNumber != number {
		t.Fatalf("Ben's phone shows %q for his laptop, whose number is %q", warning.SafetyNumber, number)
	}
	if err := phone.DecideApproval(ctx, warning.ApprovalId, sidecar.SidecarDecisionApprove, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("Ben confirms his laptop on his phone: %v", err)
	}
	awaitPassiveVaultT3(t, ctx, "Ben's word for his laptop at Ana's device", func(ctx context.Context) (bool, error) {
		if err := self.ana.Follower().Client().CatchUp(ctx); err != nil {
			return false, err
		}
		acl, err := self.ana.Follower().Client().State().Acl()
		return err == nil && acl.ConsentedFor(laptop.SidecarId, self.ben.MemberId), err
	})
}

// Ben lets the command in terminal read the team's members: he approves it at the page it names, signed in there as
// himself, once he typed his terminal's code and the page shows the other one.
func (self *userTeam4Narrow) letReadMembers(ctx context.Context, t testing.TB, terminal *userVariantTerminal) {
	t.Helper()
	signIn := strings.TrimPrefix(worldTeamCredential(self.team.NetworkId, self.team.networkName, self.ben.UserId, server.Id(self.ben.MemberId)), "Bearer ")
	self.base.consentCommand(ctx, t, "ben's laptop", terminal, signIn, "/network/members")
}

// Leaves a file of rules on Ben's laptop, and returns its path.
func (self *userTeam4Narrow) file(t testing.TB, name string, source string) string {
	t.Helper()
	path := filepath.Join(self.benLaptop.dir, name)
	if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// Notes what a saved change was for, and reads the heads in force since.
func (self *userTeam4Narrow) saved(t testing.TB, version uint64, what string) {
	t.Helper()
	self.saves[version] = what
	self.closing.Effects().Did(userTeam4SavedEffect, what)
	if _, err := self.headsInForce(); err != nil {
		t.Fatal(err)
	}
}

// The heads Ana's log names now, oldest first, each kept in heads at the first base that named it.
func (self *userTeam4Narrow) headsInForce() ([]sidecar.AclLogEntry, error) {
	entries, err := self.ana.Sidecar().AclLog()
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if _, seen := self.heads[entry.ConfigVersion]; !seen && self.marker < entry.N {
			self.heads[entry.ConfigVersion] = entry
		}
	}
	return entries, nil
}

// The position `ur acl push` says the rules are in force from.
func userTeam4SavedAt(t testing.TB, words string) uint64 {
	t.Helper()
	saved := regexp.MustCompile(`[Ii]n force from the base at ([0-9]+)`).FindStringSubmatch(words)
	if saved == nil {
		t.Fatalf("ur acl saved nothing: %q", words)
	}
	version, err := strconv.ParseUint(saved[1], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return version
}

// Whether contractors hold what check names, as Ben asks `ur acl test` on his terminal: his question as the only test of
// the rules in force. What it says.
func (self *userTeam4Narrow) ask(ctx context.Context, t testing.TB, open bool, check string) string {
	t.Helper()
	question := func(list string) string {
		document := map[string]any{}
		if err := json.Unmarshal([]byte(self.document(t, &userTeam4Rules{open: open, desktop: !open})), &document); err != nil {
			t.Fatal(err)
		}
		document["tests"] = []map[string]any{{"src": "group:" + userTeam4Contractors, list: []string{check}}}
		encoded, err := json.Marshal(document)
		if err != nil {
			t.Fatal(err)
		}
		return self.file(t, "question-"+list+".hujson", string(encoded))
	}
	yes, no := "accept", "deny"
	if !open {
		yes, no = no, yes
	}
	words := self.benLaptop.Terminal(ctx, t, "acl", "test", question(yes)).Finish()
	refused, err := self.benLaptop.Terminal(ctx, t, "acl", "test", question(no)).End()
	if err == nil || !strings.Contains(refused, "FAIL tests[0]."+no+"[0] group:"+userTeam4Contractors) {
		t.Fatalf("the opposite of what the rules say: %v\n%s", err, refused)
	}
	self.closing.Screens().Showed("ben's laptop", "ur acl test of the opposite", refused)
	return words
}

// acl_check on Cleo's own device, through her agent, names the grant that lets her in, and Ben's phone shows which rule
// that is, with the note its author left.
func (self *userTeam4Narrow) checkRuleNamed(ctx context.Context, t testing.TB) {
	t.Helper()
	grantId, reason := self.askAgent(ctx, t, self.cleoLaptop, "dial", "sidecar:"+self.host.SidecarId().String())
	if grantId == "" {
		t.Fatalf("Cleo's agent may not reach build1: %s", reason)
	}
	rules := self.benPhone.Follower().AclLocal().Rules
	index := slices.IndexFunc(rules, func(rule sidecar.AclLocalRule) bool { return hex.EncodeToString(rule.RuleId.Bytes()) == grantId })
	if index < 0 || rules[index].DocumentId != userTeam4PortRule || rules[index].Note != userTeam4PortNote {
		t.Fatalf("Ben's phone names no rule for the grant %s", grantId)
	}
	self.closing.Screens().Showed("ben's phone", "the rule", rules[index].DocumentId+": "+rules[index].Note)
	self.closing.Screens().Says("ben's phone", "the rule", userTeam4PortRule, userTeam4PortNote)
}

// What an agent on device is told by acl_check, and that acl_grants lists the grant it names.
func (self *userTeam4Narrow) askAgent(ctx context.Context, t testing.TB, device *sidecart3.T3Device, action string, resource string) (string, string) {
	t.Helper()
	// the grants are read from the config the device follows, which ur daemon hands its tools
	session, closeSession, err := openAgentsMcpOver(ctx, device, "rules-reader",
		mcp.McpTeamNetworkOf(device.Sidecar(), device.Follower().AclEngine(), device.Follower().Client()))
	if err != nil {
		t.Fatal(err)
	}
	defer closeSession()
	call := func(name string, arguments map[string]any, data any) {
		t.Helper()
		reply, err := session.CallTool(ctx, &mcpclient.CallToolParams{Name: name, Arguments: arguments})
		if err != nil || reply.IsError {
			t.Fatalf("%s %v on %s: %+v, %v", name, arguments, device.Name, reply, err)
		}
		encoded, err := json.Marshal(reply.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		answer := &struct {
			Data json.RawMessage `json:"data"`
		}{}
		if err := json.Unmarshal(encoded, answer); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(answer.Data, data); err != nil {
			t.Fatalf("%s answered %s: %v", name, encoded, err)
		}
	}
	check := struct {
		Allowed bool   `json:"allowed"`
		GrantId string `json:"grant_id"`
		Reason  string `json:"reason"`
	}{}
	call("acl_check", map[string]any{"action": action, "resource": resource}, &check)
	if check.Allowed != (check.GrantId != "") {
		t.Fatalf("acl_check of %s %s: %+v", action, resource, check)
	}
	grants := struct {
		Grants []struct {
			GrantId string `json:"grant_id"`
		} `json:"grants"`
	}{}
	call("acl_grants", map[string]any{"action": action}, &grants)
	if check.Allowed && !slices.ContainsFunc(grants.Grants, func(grant struct {
		GrantId string `json:"grant_id"`
	}) bool {
		return grant.GrantId == check.GrantId
	}) {
		t.Fatalf("acl_grants leaves out the grant %s of %s %s", check.GrantId, action, resource)
	}
	return check.GrantId, check.Reason
}

// Every subject at every port and socket: what the document's tests say, which `ur acl test` holds against the state on
// Ben's laptop, is what a new flow finds.
func (self *userTeam4Narrow) checkMatrix(ctx context.Context, t testing.TB, open bool) {
	t.Helper()
	rules := &userTeam4Rules{open: open, desktop: !open}
	words := self.benLaptop.Terminal(ctx, t, "acl", "test", self.file(t, "matrix.hujson", self.document(t, rules))).Finish()
	if !strings.Contains(words, "2 tests, 10 checks passed") {
		t.Fatalf("ur acl test of the matrix said %q", words)
	}
	for subject, wire := range map[string]*itBridgeDevice{userTeam4Contractors: self.cleoWire, "operators": self.fayWire} {
		for port, service := range self.services {
			address, want := netip.AddrPortFrom(self.address, port), self.reachesPort(rules, subject, port)
			if want {
				conn := openNet2Lan(t, ctx, self.bridges, wire, address)
				if err := net3RoundTrip(conn.conn, conn.reader, self.bridges, wire.name, service.owner, address); err != nil {
					t.Errorf("%s at port %d: %v", wire.name, port, err)
				}
				conn.conn.Close()
			} else {
				net3Denied(t, ctx, self.bridges, wire, service, address)
			}
		}
		for _, name := range []string{userTeam4ShellSocket, userTeam4NotesSocket} {
			grantId, reason := self.askAgent(ctx, t, wire.t3, "dial", "sock:"+name)
			if want := self.reachesSocket(rules, subject, name); (grantId != "") != want {
				t.Errorf("acl_check of %s for %s: %q, %s, want allowed %t", name, wire.name, grantId, reason, want)
			} else if !want {
				denyUserTeam4Socket(ctx, t, wire.t3, name)
			}
		}
	}
}

// Dials build1's shell port past Cleo's laptop until build1 itself refuses it, which it does by deadline: the flows end
// where each is held, and build1's rules may follow them. The matrix then finds no port open again.
func (self *userTeam4Narrow) awaitShellPortRefused(ctx context.Context, t testing.TB, deadline time.Time) {
	t.Helper()
	asked := time.Time{}
	userRecoveryWait(ctx, t, "build1 refuses Cleo's shell port", func() (bool, error) {
		probe, cancel := context.WithTimeout(ctx, self.bridges.settings.AttemptTimeout)
		defer cancel()
		asked = time.Now()
		conn, err := self.cleoWire.currentWire().DialTcp(probe, netip.AddrPortFrom(self.address, userTeam4ShellPort))
		if err != nil {
			return true, nil
		}
		return false, conn.Close()
	})
	if late := asked.Sub(deadline); 0 < late {
		t.Errorf("build1 took Cleo's new connections until %s after the five seconds", late)
	}
}

// Cleo's eight open flows, in pairs: the first of each pair is what the change takes.
type userTeam4Flows struct {
	narrow *userTeam4Narrow

	listeners      map[string]*sidecar.SocketListener
	shell, notes   *userTeam4SocketFlow
	bridges        *sidecar.DaemonBridges
	forwards       map[uint16]*sidecar.DaemonBridgeForwardStatus
	conns          map[uint16]*userTeam4Forwarded
	visits         map[string]*userTeam4Visit
	published      map[string]*sidecar.SocketListener
	inbox          *sidecar.EvsRepo
	handbook       *sidecar.EvsRepo
	inboxChanges   atomic.Int64
	handbookChange chan struct{}
	round          int
}

// One connection through a forward's local listener.
type userTeam4Forwarded struct {
	conn    net.Conn
	reader  *bufio.Reader
	address netip.AddrPort
	service *itBridgeService
}

// Has build1 listen, and opens all of what Cleo has open when the change comes.
func (self *userTeam4Narrow) openFlows(ctx context.Context, t testing.TB) *userTeam4Flows {
	t.Helper()
	flows := &userTeam4Flows{narrow: self, listeners: map[string]*sidecar.SocketListener{}, forwards: map[uint16]*sidecar.DaemonBridgeForwardStatus{},
		conns: map[uint16]*userTeam4Forwarded{}, visits: map[string]*userTeam4Visit{}, published: map[string]*sidecar.SocketListener{},
		handbookChange: make(chan struct{}, 1)}
	for name, flow := range map[string]**userTeam4SocketFlow{userTeam4ShellSocket: &flows.shell, userTeam4NotesSocket: &flows.notes} {
		listener, err := self.world.Listen(ctx, self.build1, name, nil, nil)
		if err != nil {
			self.world.FailProgress(t, "build1 listens on "+name, err, nil)
		}
		t.Cleanup(func() { listener.Close() })
		flows.listeners[name] = listener
		*flow = openUserTeam4Socket(ctx, t, self.cleoLaptop, listener, name)
	}
	if _, err := self.world.InstallApprovalGate(ctx, self.cleoLaptop); err != nil {
		t.Fatal(err)
	}
	flows.openForwards(ctx, t)
	flows.openPublishes(ctx, t)
	flows.openRepos(ctx, t)
	return flows
}

// `ur bridge forward` of both ports to Cleo's own loopback, by the bridges her daemon composes, and a connection on each.
func (self *userTeam4Flows) openForwards(ctx context.Context, t testing.TB) {
	t.Helper()
	narrow := self.narrow
	core, follower := narrow.cleoLaptop.Sidecar(), narrow.cleoLaptop.Follower()
	grants := sidecar.NewAclGrantFiler(core, follower.AclEngine())
	t.Cleanup(core.RegisterEffectLookup(sidecar.SidecarActionForward, grants.Lookup))
	record, err := core.Record()
	if err != nil {
		t.Fatal(err)
	}
	filer, err := sidecar.NewBridgeFiler(&sidecar.BridgeFilerArgs{Sidecar: core, Config: follower.Client(), Heads: follower.Heads(), AclLocal: follower.AclLocal,
		Grants: grants, Records: func() (sidecar.RecordWriter, error) { return record.Writer(), nil }})
	if err != nil {
		t.Fatal(err)
	}
	backend := &net3BridgeBackend{BridgeFiler: filer, endpoint: narrow.cleoWire}
	directory := filepath.Join(t.TempDir(), "daemon")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{Instance: "cleo", StateDirectory: directory, SocketPath: filepath.Join(directory, "ur.sock"),
		Local: sidecar.DefaultSidecarSettings().LocalSettings})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(daemon.Close)
	networkId := core.Identity().NetworkId
	self.bridges, err = sidecar.NewDaemonBridges(ctx, &sidecar.DaemonBridgesArgs{
		Backend: func(context.Context, sidecar.Id, *sidecar.Sidecar) (sidecar.DaemonBridgeBackend, error) {
			return backend, nil
		},
		Listen: daemon.LocalListen,
	})
	if err != nil {
		t.Fatal(err)
	}
	// the daemon tells its bridges of each policy the follower installs (cli/bridge_filing_config.go)
	watchCtx, stopWatch := context.WithCancel(ctx)
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		for {
			state, detail := follower.AclFollower().RulesChanged()
			self.bridges.GrantsChanged(networkId)
			select {
			case <-watchCtx.Done():
				return
			case <-state:
			case <-detail:
			}
		}
	}()
	t.Cleanup(func() {
		stopWatch()
		<-watched
		self.bridges.Close()
	})
	for _, port := range []uint16{userTeam4ShellPort, userTeam4PreviewPort} {
		reply, err := self.forward(ctx, port)
		if err != nil || reply.Forward == nil || len(reply.Forward.LocalAddresses) != 1 {
			t.Fatalf("Cleo forwards port %d of build1: %+v, %v", port, reply, err)
		}
		self.forwards[port] = reply.Forward
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp4", reply.Forward.LocalAddresses[0])
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		self.conns[port] = &userTeam4Forwarded{conn: conn, reader: bufio.NewReader(conn), address: netip.AddrPortFrom(narrow.address, port), service: narrow.services[port]}
	}
}

// Cleo has her laptop forward one of build1's ports to her.
func (self *userTeam4Flows) forward(ctx context.Context, port uint16) (*sidecar.DaemonBridgeFilingReply, error) {
	core := self.narrow.cleoLaptop.Sidecar()
	return self.bridges.Forward(ctx, core.Identity().NetworkId, core, &sidecar.BridgeFileOrigin{Act: sidecar.SidecarActConfirmed},
		&sidecar.DaemonBridgeForwardParams{Target: userTeam4Host, Port: uint32(port), Listen: []string{"127.0.0.1"}})
}

// A visitor's connection to one of Cleo's publishes, through the lb and the edge.
type userTeam4Visit struct {
	conn   *tls.Conn
	reader *bufio.Reader
}

// Cleo publishes two hosts, and a visitor stays on each.
func (self *userTeam4Flows) openPublishes(ctx context.Context, t testing.TB) {
	t.Helper()
	narrow, device := self.narrow, self.narrow.cleoLaptop
	dns, err := narrow.ana.Sidecar().Dns()
	if err != nil {
		t.Fatal(err)
	}
	zone, err := dns.Zone(ctx)
	if err != nil || zone.Apex() == "" {
		t.Fatalf("the team's zone: %+v, %v", zone, err)
	}
	narrow.zone = zone.Apex()
	if err := narrow.world.IssueTlsCertificateRow(ctx, device, zone, nil); err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{userTeam4DemoHost, userTeam4DocsHost} {
		listener, err := narrow.world.Listen(ctx, device, "tls/443/"+host, &sidecar.SocketListenSettings{AppMode: "raw"}, nil)
		if err != nil {
			narrow.world.FailProgress(t, "Cleo publishes "+host, err, nil)
		}
		self.published[host] = listener
		serveUserTeam4Publish(t, device, listener, worldTlsServerName(host, narrow.zone))
		request := []byte("a first visit to " + host)
		spki, err := worldTlsKeySpkiSha256(device)
		if err != nil {
			t.Fatal(err)
		}
		if err := narrow.world.AwaitTlsVisit(ctx, worldTlsServerName(host, narrow.zone), spki, request, request, nil); err != nil {
			narrow.world.FailProgress(t, "a visitor reaches "+host, err, nil)
		}
		visit, err := self.visit(ctx, host)
		if err != nil {
			t.Fatalf("a visitor stays on %s: %v", host, err)
		}
		t.Cleanup(func() { visit.conn.Close() })
		self.visits[host] = visit
	}
}

// Answers each line of each visitor with the same line, for as long as the visitor stays.
func serveUserTeam4Publish(t testing.TB, device *sidecart3.T3Device, listener *sidecar.SocketListener, serverName string) {
	t.Helper()
	certificate, err := device.Sidecar().TlsDeviceCertificate([]string{serverName})
	if err != nil {
		t.Fatal(err)
	}
	config := &tls.Config{Certificates: []tls.Certificate{*certificate}, MinVersion: tls.VersionTLS12}
	handlers := make(chan struct{})
	go func() {
		defer close(handlers)
		done := []chan struct{}{}
		for {
			conn, err := listener.Accept()
			if err != nil {
				break
			}
			ended := make(chan struct{})
			done = append(done, ended)
			go func() {
				defer close(ended)
				server := tls.Server(conn, config)
				defer server.Close()
				reader := bufio.NewReader(server)
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						return
					}
					if _, err := io.WriteString(server, line); err != nil {
						return
					}
				}
			}()
		}
		for _, ended := range done {
			<-ended
		}
	}()
	t.Cleanup(func() {
		listener.Close()
		<-handlers
	})
}

// Visits one of Cleo's publishes. The certificate has to be on her laptop's own key.
func (self *userTeam4Flows) visit(ctx context.Context, host string) (*userTeam4Visit, error) {
	narrow, settings := self.narrow, DefaultWorldTlsSettings()
	spki, err := worldTlsKeySpkiSha256(narrow.cleoLaptop)
	if err != nil {
		return nil, err
	}
	dialCtx, cancel := context.WithTimeout(ctx, settings.VisitTimeout)
	defer cancel()
	conn, err := narrow.world.DialLb(dialCtx, settings.VisitorAddress, netip.AddrPortFrom(narrow.world.Settings().LbAddress, worldTlsPort))
	if err != nil {
		return nil, err
	}
	client := tls.Client(conn, &tls.Config{ServerName: worldTlsServerName(host, narrow.zone), MinVersion: tls.VersionTLS12,
		// the leaf is self-signed on the device's own key, which is pinned below
		InsecureSkipVerify: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 {
				return errors.New("no certificate")
			}
			key, err := x509.MarshalPKIXPublicKey(state.PeerCertificates[0].PublicKey)
			if err != nil {
				return err
			}
			if digest := sha256.Sum256(key); !bytes.Equal(digest[:], spki) {
				return errors.New("the leaf is on another device's key")
			}
			return nil
		}})
	if err := client.HandshakeContext(dialCtx); err != nil {
		conn.Close()
		return nil, err
	}
	return &userTeam4Visit{conn: client, reader: bufio.NewReader(client)}, nil
}

// The shared inbox and the handbook, read and then watched for what comes next.
func (self *userTeam4Flows) openRepos(ctx context.Context, t testing.TB) {
	t.Helper()
	narrow := self.narrow
	evs, err := narrow.cleoLaptop.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	self.inbox, self.handbook = evs.Repo(narrow.inbox.RepoId()), evs.Repo(narrow.handbook.RepoId())
	for _, repo := range []*sidecar.EvsRepo{self.inbox, self.handbook} {
		if _, err := worldKeysAwaitGeneration(ctx, narrow.cleoLaptop, repo.RepoId(), 1, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("Cleo's key of a shared repo: %v", err)
		}
		if err := self.read(ctx, repo, userTeam4Message); err != nil {
			t.Fatalf("Cleo opens a shared repo: %v", err)
		}
	}
	for _, each := range []struct {
		repo    *sidecar.EvsRepo
		changes sidecar.EvsRepoChangeFunction
	}{
		{self.inbox, func(*sidecar.EvsRepoChange) { self.inboxChanges.Add(1) }},
		{self.handbook, func(*sidecar.EvsRepoChange) {
			select {
			case self.handbookChange <- struct{}{}:
			default:
			}
		}},
	} {
		subscription, err := each.repo.Subscribe(ctx, &sidecar.EvsSubscribeArgs{Changes: each.changes})
		if err != nil {
			t.Fatalf("Cleo watches a shared repo: %v", err)
		}
		t.Cleanup(subscription.Close)
	}
}

// Reads a file that Ana wrote, from evs and not from a copy.
func (self *userTeam4Flows) read(ctx context.Context, repo *sidecar.EvsRepo, path string) error {
	body := &bytes.Buffer{}
	if _, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true, MaxByteCount: 1024}, body); err != nil {
		return err
	}
	if body.String() != "for the team: "+path {
		return fmt.Errorf("%s reads %q", path, body)
	}
	return nil
}

// A line each way on every flow that stands: all of them, or those the change leaves.
func (self *userTeam4Flows) exchange(ctx context.Context, t testing.TB, when string, all bool) {
	t.Helper()
	self.round++
	line := fmt.Sprintf("round %d, %s", self.round, when)
	self.notes.exchange(t, line)
	for port, forwarded := range self.conns {
		if !all && port == userTeam4ShellPort {
			continue
		}
		if err := net3RoundTrip(forwarded.conn, forwarded.reader, self.narrow.bridges, "cleo", forwarded.service.owner, forwarded.address); err != nil {
			t.Errorf("Cleo's forward of port %d %s: %v", port, when, err)
		}
		if err := forwarded.conn.SetDeadline(time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	for host, visit := range self.visits {
		if !all && host == userTeam4DemoHost {
			continue
		}
		if err := visit.exchange(line); err != nil {
			t.Errorf("the visitor on %s %s: %v", host, when, err)
		}
	}
	if err := self.read(ctx, self.handbook, userTeam4Message); err != nil {
		t.Errorf("Cleo reads the handbook %s: %v", when, err)
	}
	if all {
		self.shell.exchange(t, line)
		if err := self.read(ctx, self.inbox, userTeam4Message); err != nil {
			t.Errorf("Cleo reads the shared inbox %s: %v", when, err)
		}
	}
}

// Connects again through the forward of the preview, which the change allows. build1 cannot tell a subject's flows to one
// of its addresses apart by their ports, so losing the shell's port ends the preview's connection too
// (sidecar/device/bridge_disposition.go: a tag's flows end with any row they may have stood on). The forward itself
// stands and takes the next connection at once.
func (self *userTeam4Flows) redialPreview(ctx context.Context, t testing.TB) {
	t.Helper()
	held := self.conns[userTeam4PreviewPort]
	if err := net3RoundTrip(held.conn, held.reader, self.narrow.bridges, "cleo", held.service.owner, held.address); err != nil {
		t.Logf("the preview's connection ended with the shell's: %v", err)
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp4", self.forwards[userTeam4PreviewPort].LocalAddresses[0])
	if err != nil {
		t.Fatalf("the preview's forward takes no connection after the change: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	self.conns[userTeam4PreviewPort] = &userTeam4Forwarded{conn: conn, reader: bufio.NewReader(conn), address: held.address, service: held.service}
}

// Sends a line, which the publish's service has to say back.
func (self *userTeam4Visit) exchange(line string) error {
	if err := self.conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return err
	}
	if _, err := io.WriteString(self.conn, line+"\n"); err != nil {
		return err
	}
	answer, err := self.reader.ReadString('\n')
	if err != nil {
		return err
	}
	if answer != line+"\n" {
		return fmt.Errorf("answered %q", answer)
	}
	return self.conn.SetDeadline(time.Time{})
}

// When and how a flow ended, read by one that waits on it.
type userTeam4End struct {
	name string
	// a socket's end names its code, which must say the grant was taken back
	socket bool
	ended  chan error
	at     time.Time
}

// Waits on each flow the change takes, from before it.
func (self *userTeam4Flows) watch() []*userTeam4End {
	wait := func(name string, socket bool, flow interface {
		io.Reader
		SetReadDeadline(time.Time) error
	}) *userTeam4End {
		end := &userTeam4End{name: name, socket: socket, ended: make(chan error, 1)}
		go func() {
			if err := flow.SetReadDeadline(time.Now().Add(2 * time.Minute)); err != nil {
				end.ended <- err
				return
			}
			_, err := flow.Read(make([]byte, 1))
			end.at = time.Now()
			end.ended <- err
		}()
		return end
	}
	return []*userTeam4End{
		wait("Cleo's end of the shell socket", true, self.shell.dialer), wait("build1's end of the shell socket", true, self.shell.listener),
		wait("Cleo's forward of the shell port", false, self.conns[userTeam4ShellPort].conn), wait("the visitor on the demo", false, self.visits[userTeam4DemoHost].conn),
	}
}

// Fails unless the flow ended by the deadline, and a socket for the grant that was taken back.
func (self *userTeam4End) require(t testing.TB, deadline time.Time) {
	t.Helper()
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case err := <-self.ended:
		if err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
			t.Errorf("%s did not end: %v", self.name, err)
		}
		var reset *sidecar.SocketCodeError
		if self.socket && (!errors.As(err, &reset) || reset.ResetCode != protocol.StreamResetCode_RST_REVOKED) {
			t.Errorf("%s ended as %v, want revoked", self.name, err)
		}
		if deadline.Before(self.at) {
			t.Errorf("%s ended %s past the bound", self.name, self.at.Sub(deadline))
		}
	case <-timer.C:
		t.Errorf("%s stands %s after the change", self.name, userTeam4ActsWithin)
	}
}

// Cleo's open inbox answers no more, and what comes next never reaches her.
func (self *userTeam4Flows) requireInboxClosed(ctx context.Context, t testing.TB, deadline time.Time) {
	t.Helper()
	readCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		err := self.read(readCtx, self.inbox, userTeam4Message)
		if err != nil && readCtx.Err() == nil {
			break
		}
		select {
		case <-readCtx.Done():
			t.Errorf("Cleo still reads the shared inbox %s after the change: %v", userTeam4ActsWithin, err)
			return
		case <-ticker.C:
		}
	}
	narrow := self.narrow
	granted, err := controlPlaneGrantedScopes(ctx, narrow.world, narrow.cleoLaptop, WorldBlockEvs,
		[]string{controlPlaneRepoScope(self.inbox.RepoId(), "r"), controlPlaneRepoScope(self.handbook.RepoId(), "r")})
	if err != nil || granted[controlPlaneRepoScope(self.inbox.RepoId(), "r")] || !granted[controlPlaneRepoScope(self.handbook.RepoId(), "r")] {
		t.Errorf("Cleo's new token grants %v: %v", granted, err)
	}
	seen := self.inboxChanges.Load()
	const next = "message-2.txt"
	narrow.write(ctx, t, narrow.inbox, next)
	select {
	case <-self.handbookChange:
	default:
	}
	narrow.write(ctx, t, narrow.handbook, next)
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	select {
	case <-self.handbookChange:
	case <-timer.C:
		t.Error("Cleo's open handbook heard nothing of its next page")
	}
	if err := self.read(ctx, self.handbook, next); err != nil {
		t.Errorf("Cleo reads the handbook's next page: %v", err)
	}
	if err := self.read(ctx, self.inbox, next); err == nil {
		t.Error("Cleo reads a message that came after the change")
	}
	if now := self.inboxChanges.Load(); now != seen {
		t.Errorf("Cleo's closed inbox heard of %d changes after the rules", now-seen)
	}
}

// The shell's forward closes by deadline, and none of the four opens again.
func (self *userTeam4Flows) requireNoReturn(ctx context.Context, t testing.TB, deadline time.Time) {
	t.Helper()
	narrow := self.narrow
	networkId := narrow.cleoLaptop.Sidecar().Identity().NetworkId
	userRecoveryWait(ctx, t, "the shell's forward closes", func() (bool, error) {
		return len(self.bridges.Forwards(networkId)) < 2, nil
	})
	if late := time.Since(deadline); 0 < late {
		t.Errorf("the shell's forward closed %s after the five seconds", late)
	}
	denyUserTeam4Socket(ctx, t, narrow.cleoLaptop, userTeam4ShellSocket)
	if conn, err := net.DialTimeout("tcp4", self.forwards[userTeam4ShellPort].LocalAddresses[0], time.Second); err == nil {
		conn.Close()
		t.Error("the shell forward still listens on Cleo's laptop")
	}
	if standing := self.bridges.Forwards(networkId); len(standing) != 1 || standing[0].Port != userTeam4PreviewPort {
		t.Errorf("Cleo's laptop lists %d forwards, want the preview's alone", len(standing))
	}
	if reply, err := self.forward(ctx, userTeam4ShellPort); err == nil && reply.Forward != nil {
		t.Error("Cleo forwards the shell port again")
	}
	if visit, err := self.visit(ctx, userTeam4DemoHost); err == nil {
		visit.conn.Close()
		t.Error("a new visitor reaches the demo")
	}
	listenCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if listener, err := narrow.cleoLaptop.Sidecar().Listen(listenCtx, "tls/443/"+userTeam4DemoHost, &sidecar.SocketListenSettings{AppMode: "raw"}); err == nil {
		listener.Close()
		t.Error("Cleo publishes the demo again")
	}
}

// Fay signs the first half of suspending Ben's laptop and is then removed from the admins by Ana and Ben. Ana's
// signature on what Fay left does not complete it: Fay's no longer counts. Nor can Fay's phone save rules.
func (self *userTeam4Narrow) checkLeftSignature(ctx context.Context, t testing.TB, qualification *userTeamQualification) {
	t.Helper()
	laptopId := self.benLaptop.Binding.SidecarId
	suspendId := sidecar.NewId()
	_, leftId := proposeUserTeam4Authority(ctx, t, self.team, self.fayPhone, bridge.SignedType_SIGNED_SUSPEND, &bridge.Suspend{Subject: laptopId.Bytes(), SuspendId: suspendId.Bytes()})

	// Ana's device proposes it, and Ben reads it and signs on his laptop
	proposed, err := self.ana.Sidecar().ChangeMemberRole(ctx, &sidecar.MemberRoleArgs{
		MemberId: self.fay.MemberId, Role: bridge.MemberRole_MEMBER_ROLE_MEMBER, Origin: sidecar.SidecarActConfirmed,
	})
	if err != nil || proposed.Entry != nil || len(proposed.ProposalId) == 0 || proposed.Plan.Signatures != 2 {
		t.Fatalf("Ana proposes the admins without Fay: %+v, %v", proposed, err)
	}
	if role := self.ana.Follower().Client().State().Member(self.fay.MemberId).GetRole(); role != bridge.MemberRole_MEMBER_ROLE_ADMIN {
		t.Fatalf("Ana's signature alone made Fay %s", role)
	}
	proposalId := hex.EncodeToString(proposed.ProposalId)
	userRecoveryWait(ctx, t, "Ana's proposal on Ben's laptop", func() (bool, error) {
		return strings.Contains(self.benLaptop.Terminal(ctx, t, "approve").Finish(), proposalId), nil
	})
	// ur names whom the change is about by the team's member list, which Ben lets it read
	approving := self.benLaptop.Terminal(ctx, t, "approve", proposalId)
	self.letReadMembers(ctx, t, approving)
	words := approving.Await("[y/N] ")
	// or api's answer to Ben's signature is lost: his terminal says so, and Fay is no admin all the same
	done, lost := "Signed. In force from ", func() {}
	if qualification.falls() {
		done = "Signed. The network's answer was lost, so the same signature is sent again until it lands."
		lost = qualification.put(t, self.world, userLostStatement(self.benLaptop.Binding.ClientId))
	}
	approving.Answer("yes")
	words += approving.Finish()
	lost()
	if !strings.Contains(words, fmt.Sprintf("member %s: Admin now, Member then", self.fay.MemberId)) || !strings.Contains(words, "1 of 2 signatures, by ") ||
		!strings.Contains(words, "member "+self.team.Owner.MemberId.String()+". It ends ") || !strings.Contains(words, done) {
		t.Fatalf("ur approve of Ana's proposal: %q", words)
	}
	self.closing.Screens().Showed("ben's laptop", "ur approve", words)
	self.closing.Screens().Says("ben's laptop", "ur approve", self.fay.MemberId.String())
	if err := self.ana.Follower().Client().CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	if err := self.team.Sync(ctx, self.ana.Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatal(err)
	}
	state := self.ana.Follower().Client().State()
	if k, n := state.Threshold(); k != 2 || n != 3 || state.Member(self.fay.MemberId).GetRole() != bridge.MemberRole_MEMBER_ROLE_MEMBER {
		t.Fatalf("after Fay left, the authority is %d of %d and she is %s", k, n, state.Member(self.fay.MemberId).GetRole())
	}
	if state.Suspended(laptopId) {
		t.Fatal("removing Fay completed what she had signed")
	}
	cosigned, err := self.team.FileStatement(ctx, self.ana, bridge.SignedType_SIGNED_AUTHORITY_COSIGN, &protocol.AuthorityCosign{ProposalId: leftId})
	if self.ana.Follower().Client().State().Suspended(laptopId) {
		t.Fatalf("Ana's signature completed Fay's proposal at %d", cosigned.GetVersion())
	}
	t.Logf("Ana's signature on Fay's proposal: at %d, %v", cosigned.GetVersion(), err)

	source := []byte(self.document(t, &userTeam4Rules{open: true, desktop: true}))
	before := self.ana.Follower().Client().Pin().GetVersion()
	if _, err := self.fayPhone.Follower().Client().WaitFor(ctx, before); err != nil {
		t.Fatal(err)
	}
	plan, err := self.fayPhone.Sidecar().PlanAclPolicyWithSubjects(ctx, source, self.subjects())
	if err == nil {
		_, err = self.fayPhone.Sidecar().SaveAclPolicyWithSubjects(ctx, source, plan.Digest, sidecar.SidecarActConfirmed, self.subjects())
	}
	if !errors.Is(err, sidecar.ErrConfigWriterNotWriter) {
		t.Fatalf("Fay's phone saves rules after she left the admins: %v", err)
	}
	if err := self.ana.Follower().Client().CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	if now := self.ana.Follower().Client().Pin().GetVersion(); now != before {
		t.Fatalf("Fay's refused save moved the log from %d to %d", before, now)
	}
	self.closing.Effects().Refused(userTeam4SavedEffect, "fay opens it again")

	// A role outside the admin set takes one admin's signature. Ben gives it to Fay at his laptop.
	// ur says whose rights grow by the team's member list, which Ben lets it read.
	making := self.benLaptop.Terminal(ctx, t, "admin", "members", "role", self.fay.MemberId.String(), "auditor")
	self.letReadMembers(ctx, t, making)
	made := making.Await("[y/N] ")
	making.Answer("yes")
	made += making.Finish()
	if !strings.Contains(made, fmt.Sprintf("%s, member %s: Member now, Auditor then", self.fay.Email, self.fay.MemberId)) ||
		!strings.Contains(made, "Signed. In force from ") {
		t.Fatalf("ur admin members role: %q", made)
	}
	self.closing.Screens().Showed("ben's laptop", "ur admin members role", made)
	self.closing.Screens().Says("ben's laptop", "ur admin members role", self.fay.MemberId.String())
	if err := self.team.AwaitServerRole(ctx, self.fay, model.NetworkMemberRoleAuditor); err != nil {
		t.Fatal(err)
	}
	if err := self.ana.Follower().Client().CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	if role := self.ana.Follower().Client().State().Member(self.fay.MemberId).GetRole(); role != bridge.MemberRole_MEMBER_ROLE_AUDITOR {
		t.Fatalf("the log holds Fay as %s", role)
	}
}

// `ur acl log` on Ben's laptop names who signed each change, and the network's log holds each of them once.
func (self *userTeam4Narrow) checkAudit(ctx context.Context, t testing.TB, anaVersion uint64, benVersion uint64) {
	t.Helper()
	if _, err := self.headsInForce(); err != nil {
		t.Fatal(err)
	}
	words := self.benLaptop.Terminal(ctx, t, "acl", "log").Finish()
	for version, signer := range map[uint64]sidecar.Id{anaVersion: self.ana.Sidecar().Identity().SidecarId, benVersion: self.benLaptop.Binding.SidecarId} {
		if !strings.Contains(words, fmt.Sprintf("base %d  signer %s", version, signer)) {
			t.Errorf("ur acl log does not say who signed base %d:\n%s", version, words)
		}
	}
	self.closing.Screens().Showed("ben's laptop", "ur acl log", words)
	self.closing.Screens().Says("ben's laptop", "ur acl log", self.benLaptop.Binding.SidecarId.String())
	self.closing.Effects().Read(userTeam4SavedEffect, func(context.Context) ([]string, error) {
		if _, err := self.headsInForce(); err != nil {
			return nil, err
		}
		keys := []string{}
		for _, entry := range self.heads {
			key, ok := self.saves[entry.N]
			if !ok {
				key = fmt.Sprintf("an unexpected head at %d by %s", entry.N, entry.SignerSidecarId)
			}
			keys = append(keys, key)
		}
		return keys, nil
	})
}

// The team's scopes, versioning rules and directory on Ben's laptop, and what he changes of them at his terminal.
func (self *userTeam4Narrow) checkTeamViews(ctx context.Context, t testing.TB) {
	t.Helper()
	if words := self.benLaptop.Terminal(ctx, t, "admin", "scopes").Finish(); !strings.Contains(words, "no Team scope") {
		t.Errorf("ur admin scopes of a team with none: %q", words)
	}
	if words := self.benLaptop.Terminal(ctx, t, "admin", "versioning").Finish(); !strings.Contains(words, "versionless above 64 MiB") {
		t.Errorf("ur admin versioning of a team with no rules: %q", words)
	}
	binding := self.benLaptop.Terminal(ctx, t, "admin", "scopes", "add", "north", "--member="+self.cleo.MemberId.String())
	binding.Await("[y/N] ")
	binding.Answer("yes")
	if words := binding.Finish(); !strings.Contains(words, "filed north member "+self.cleo.MemberId.String()) {
		t.Errorf("ur admin scopes add: %q", words)
	}
	self.savedByBen(ctx, t, "ben binds a scope")
	if words := self.benLaptop.Terminal(ctx, t, "admin", "scopes").Finish(); !strings.Contains(words, "north member "+self.cleo.MemberId.String()) {
		t.Errorf("ur admin scopes after the binding: %q", words)
	}

	if words := self.benLaptop.Terminal(ctx, t, "admin", "directory").Finish(); !strings.Contains(words, "directory settings: runs auto, workers on") {
		t.Errorf("ur admin directory of a team that changed nothing: %q", words)
	}
	asking := self.benLaptop.Terminal(ctx, t, "admin", "directory", "--runs=prompt")
	asking.Await("[y/N] ")
	asking.Answer("yes")
	if words := asking.Finish(); !strings.Contains(words, "ServiceSettings.directory filed: runs prompt, workers on") {
		t.Errorf("ur admin directory --runs=prompt: %q", words)
	}
	self.savedByBen(ctx, t, "ben has runs ask first")
	if words := self.benLaptop.Terminal(ctx, t, "admin", "directory").Finish(); !strings.Contains(words, "directory settings: runs prompt, workers on") {
		t.Errorf("ur admin directory after the change: %q", words)
	}
}

// Waits for the head Ben's laptop just signed to be in force in the network's log, and on the laptop.
func (self *userTeam4Narrow) savedByBen(ctx context.Context, t testing.TB, what string) {
	t.Helper()
	userRecoveryWait(ctx, t, what, func() (bool, error) {
		if err := self.ana.Follower().Client().CatchUp(ctx); err != nil {
			return false, err
		}
		entries, err := self.headsInForce()
		if err != nil || len(entries) == 0 {
			return false, err
		}
		last := entries[len(entries)-1]
		if _, known := self.saves[last.N]; known || last.N <= self.marker {
			return false, nil
		}
		if last.SignerSidecarId != self.benLaptop.Binding.SidecarId {
			return false, fmt.Errorf("the head at %d is signed by %s", last.N, last.SignerSidecarId)
		}
		self.saved(t, last.N, what)
		self.benLaptop.AwaitConfig(ctx, t, last.N)
		return true, nil
	})
}
