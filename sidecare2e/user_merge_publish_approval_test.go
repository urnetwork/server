//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Who lets a site open to whom, and what a site's rules then do.
package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// The first CanonicalAction version that carries a publish's open routes and who pays (QD-1510).
const merge8SignInVersion = 6

// MERGE-8: Cleo, a member of Dana's Team, publishes from her laptop. Another member may let her invite people by name;
// only an admin may let her open a site to every account, or any page of one to strangers. What the pages and the
// invitations are, Dana says at her terminal.
func TestE2eUserMerge8(t *testing.T) {
	runMergeTls(t, "MERGE-8", 3, nil, func(ctx context.Context, t testing.TB, world *mergeTlsWorld) {
		team, dana := world.team(ctx, t, "dana-gate", mergeTlsRequests(t, "autogroup:member", "cafe", "till", "shop", "wiki"))
		cleo, devices := joinMergeTeam(ctx, t, team, "cleo", 2, world.configure)
		desk := newMerge8Desk(ctx, t, world, team, dana, cleo, devices)

		cafe, wiki := desk.publish(ctx, t)
		desk.rules(ctx, t, cafe, wiki)
		desk.routes(ctx, t, cafe, wiki)
		merge8Standalone(ctx, t, world)
		desk.expect()
	})
}

// Someone who may answer Cleo's requests, on a device of theirs that reads the Team's record.
type merge8Approver struct {
	name     string
	device   *sidecart3.T3Device
	record   *sidecar.SidecarRecord
	approver *sidecar.ApprovalApprover
	// the same requests as the device's app lists them and signs their answers
	approvals *sdk.SidecarApprovals
}

// Cleo's laptop, which asks, and the devices that answer.
type merge8Desk struct {
	world  *mergeTlsWorld
	dana   *mergeTlsPublisher
	laptop *mergeTlsPublisher
	// the Team's record, as the laptop writes and reads it where Cleo may
	recordId sidecar.Id
	record   *sidecar.SidecarRecord
	// Cleo's own phone, and Dana's desktop
	member, admin *merge8Approver
	// Cleo's other approving device, where she has one
	tablet *merge8Approver
	// Dana's desktop as a release before the sign-in fields reads the same requests
	older *sidecar.ApprovalApprover
	// how many sites Dana declined
	declined int
}

// The Team's record as a release before the sign-in fields reads it.
type merge8OlderLog struct {
	*sidecar.RecordApprovals
}

// Reads each request's bytes again as that release does, which knows no version from the sign-in fields on.
func (self merge8OlderLog) Pending(ctx context.Context) ([]*sidecar.RecordPendingApproval, error) {
	rows, err := self.RecordApprovals.Pending(ctx)
	for _, row := range rows {
		if row.Request != nil {
			row.Request, row.Refused = sidecar.ParseStoredApprovalRequestForTest(row.Request.Bytes, func(version uint32) bool {
				return version < merge8SignInVersion && sidecar.CanonicalActionVersionKnown(version)
			})
		}
	}
	return rows, err
}

// The Team keeps one record, which its members' requests to each other go through.
func newMerge8Desk(ctx context.Context, t testing.TB, world *mergeTlsWorld, team *WorldTeam, dana *mergeTlsPublisher, cleo *WorldTeamMember, devices []*sidecart3.T3Device) *merge8Desk {
	t.Helper()
	recordId := team.RecordId()
	for _, member := range []*WorldTeamMember{team.Owner, cleo} {
		if _, err := team.Grant(ctx, dana.device, recordId, member.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
			t.Fatalf("let %s write the Team's record: %v", member.Name, err)
		}
	}
	makeUserDayTeamVault(ctx, t, dana.device, team.Owner.MemberId)
	if err := devices[0].Follower().Client().CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	makeUserDayTeamVault(ctx, t, devices[0], cleo.MemberId)
	open := func(device *sidecart3.T3Device) *sidecar.SidecarRecord {
		t.Helper()
		record, _ := userDayTeamRecord(ctx, t, device)
		if _, err := worldKeysAwaitGeneration(ctx, device, recordId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("%s reads the Team's record: %v", device.Name, err)
		}
		return record
	}
	approver := func(name string, device *sidecart3.T3Device) *merge8Approver {
		t.Helper()
		record := open(device)
		approver, err := device.Sidecar().ApprovalApprover()
		if err != nil {
			t.Fatal(err)
		}
		return &merge8Approver{name: name, device: device, record: record, approver: approver, approvals: sdk.NewSidecarApprovalsForTest(t, device.Sidecar())}
	}
	self := &merge8Desk{world: world, dana: dana, recordId: recordId, record: open(devices[0])}
	self.laptop = world.publisher(ctx, t, team.WorldNetwork, devices[0])
	self.member, self.admin = approver("Cleo's phone", devices[1]), approver("Dana's desktop", dana.device)
	self.older = sidecar.NewApprovalApprover(dana.device.Sidecar(), merge8OlderLog{RecordApprovals: self.admin.record.Approvals()})
	return self
}

// Asks to publish settings, which nobody has let Cleo do yet.
func (self *merge8Desk) ask(ctx context.Context, t testing.TB, settings *sidecar.TlsPublishSettings) sidecar.Id {
	t.Helper()
	result, err := self.laptop.device.Sidecar().PublishTls(ctx, settings)
	var pending *sidecar.ApprovalPendingError
	if result != nil || !errors.As(err, &pending) {
		t.Fatalf("%s is published with nobody's approval: %+v, %v", settings.Host, result, err)
	}
	if err := flushCaseRecord(ctx, self.record); err != nil {
		t.Fatal(err)
	}
	return pending.ApprovalId
}

// What the Team's signed log holds at the close: who joined it, the repos of its record, and one grant for each publish
// that an approval it takes let through. A request a member's word was not enough for left nothing there.
func (self *merge8Desk) expect() {
	names := map[sidecar.Id]string{}
	for name, device := range map[string]*sidecart3.T3Device{self.admin.name: self.admin.device, self.member.name: self.member.device, "Cleo's laptop": self.laptop.device} {
		names[device.Sidecar().Identity().SidecarId] = name
	}
	record := self.world.keepsRecord("Dana's Team", self.dana.device.Follower().Client(), names)
	for _, entry := range []struct {
		kind, signer string
		count        int
	}{
		// Dana's second device, then the Team's directory and its record
		{kind: "sidecar_admit", signer: self.admin.name, count: 1}, {kind: "repo_create(directory)", signer: self.admin.name, count: 1},
		{kind: "repo_create(team_record)", signer: self.admin.name, count: 1},
		{kind: "member_admit", signer: self.admin.name, count: 1},
		{kind: "sidecar_admit", signer: self.admin.name, count: 1}, {kind: "sidecar_admit", signer: "Cleo's laptop", count: 1},
		{kind: "repo_grant", signer: self.admin.name, count: 2}, {kind: "repo_create(vault)", signer: self.admin.name, count: 1},
		{kind: "repo_create(vault)", signer: "Cleo's laptop", count: 1}, {kind: "grant_activate", signer: "Cleo's laptop", count: 4},
	} {
		for range entry.count {
			record.Holds(entry.kind, "by "+entry.signer)
		}
	}
}

// The request as who's device shows it, once the Team's record brings it.
func (self *merge8Desk) shown(ctx context.Context, t testing.TB, who *merge8Approver, id sidecar.Id) *sidecar.SidecarRequestItem {
	t.Helper()
	var shown *sidecar.SidecarRequestItem
	self.await(ctx, t, who.name+" shows the request", func(ctx context.Context) error {
		items, err := who.approver.Pending(ctx)
		if err != nil {
			return err
		}
		index := slices.IndexFunc(items, func(item *sidecar.SidecarRequestItem) bool { return item.ApprovalId == id })
		if index < 0 {
			return fmt.Errorf("%d other requests wait", len(items))
		}
		shown = items[index]
		return nil
	})
	return shown
}

// Checks until it holds. Past the world's bound for its sites it fails with what the last check said.
func (self *merge8Desk) await(ctx context.Context, t testing.TB, what string, check func(ctx context.Context) error) {
	t.Helper()
	settings := self.world.stack.settings.Tls
	waitCtx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	if err := dnsCertsRetry(waitCtx, settings.RetryInterval, func() error { return check(waitCtx) }); err != nil {
		t.Fatalf("%s: %v", what, err)
	}
}

// who approves the request to publish host on the card their app shows.
func (self *merge8Desk) answer(ctx context.Context, t testing.TB, who *merge8Approver, id sidecar.Id, host string) {
	t.Helper()
	self.shown(ctx, t, who, id)
	card := awaitUserRecordApprovalItem(ctx, t, who.approvals, id)
	if card.Kind != sdk.SidecarApprovalKindRequest || card.Action != "publish" || card.Refused != "" ||
		!card.Decisions.Contains(sdk.SidecarDecisionApprove) || !strings.Contains(card.Text, "host: "+host+"\n") {
		t.Fatalf("%s may not approve the request it shows for %s: %+v", who.name, host, card)
	}
	s12SdkResult(ctx, t, who.name+" approves "+host, func(callback sdk.SidecarResultCallback) {
		userDecideShown(who.approvals, card, sdk.SidecarDecisionApprove, callback)
	})
	if err := flushCaseRecord(ctx, who.record); err != nil {
		t.Fatal(err)
	}
}

// who approves the request as answer does, and Cleo's laptop hears that it has what it needs.
func (self *merge8Desk) approve(ctx context.Context, t testing.TB, who *merge8Approver, id sidecar.Id, host string) {
	t.Helper()
	self.answer(ctx, t, who, id, host)
	self.await(ctx, t, "Cleo's laptop hears of the approval", func(ctx context.Context) error {
		inbox := self.laptop.gate.Inbox()
		if err := inbox.Poll(ctx); err != nil {
			return err
		}
		status, err := inbox.Status(id)
		if err == nil && status.State != sidecar.ApprovalStatusApproved {
			err = fmt.Errorf("the request is %s", status.State)
		}
		return err
	})
}

// Nobody serves host, and the network's rules name no publish of it.
func (self *merge8Desk) requireUnpublished(ctx context.Context, t testing.TB, when, host string) {
	t.Helper()
	leases, err := model.NewSocketStore(nil, nil).ListListeners(ctx, connect.Id(self.laptop.network.NetworkId), []byte("tls/443/"+host))
	if err != nil || len(leases) != 0 {
		t.Errorf("%s: %s has %d listeners, %v", when, host, len(leases), err)
	}
	if err := self.laptop.device.Follower().Client().CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(self.laptop.device.Follower().AclEngine().State().PublishedNames(time.Now()), func(name *sidecar.AclPublishedName) bool { return name.Host == host }) {
		t.Errorf("%s: the network's rules let %s be published", when, host)
	}
}

// Step 1: each way Cleo asks to open a site, and whose word it takes: a payment asked of members is a member's to let,
// and an account anyone may open or a page with no sign-in is an admin's, whether the site asks a payment or not.
func (self *merge8Desk) publish(ctx context.Context, t testing.TB) (cafe, wiki *mergeTlsSite) {
	t.Helper()
	sites := map[string]*mergeTlsSite{}
	for _, row := range []struct {
		settings *sidecar.TlsPublishSettings
		// what the request says past its host, and the version it is
		fields  map[string]string
		version uint32
		// whether an admin alone lets it
		admin bool
	}{
		{
			settings: &sidecar.TlsPublishSettings{Host: "cafe", SignIn: true, Audience: sidecar.TlsPublishAudienceInvited},
			fields:   map[string]string{"audience": "6 (invited)"}, version: 1,
		},
		{
			settings: &sidecar.TlsPublishSettings{Host: "till", SignIn: true, Audience: sidecar.TlsPublishAudienceMembers, VisitorPays: "ask"},
			fields:   map[string]string{"visitor_pays": "2 (ask)"}, version: merge8SignInVersion,
		},
		{
			settings: &sidecar.TlsPublishSettings{Host: "shop", SignIn: true, Audience: sidecar.TlsPublishAudienceAccounts},
			fields:   map[string]string{"audience": "5 (accounts)"}, version: 1, admin: true,
		},
		{
			settings: &sidecar.TlsPublishSettings{Host: "wiki", SignIn: true, Audience: sidecar.TlsPublishAudienceMembers, OpenRoutes: true},
			fields:   map[string]string{"open_routes": "true"}, version: merge8SignInVersion, admin: true,
		},
	} {
		host, core := row.settings.Host, self.laptop.device.Sidecar()
		service := startMergeTlsService(t)
		row.settings.Target = strings.TrimPrefix(service.server.URL, "http://")
		row.settings.ExpiresAt = time.Now().UTC().Add(time.Hour).Truncate(time.Millisecond)
		id := self.ask(ctx, t, row.settings)
		self.requireShown(ctx, t, id, host, row.fields, row.version)
		self.requireUnpublished(ctx, t, "before anyone answered", host)
		if row.admin {
			// a member's word is not enough: the same request waits on, and Dana answers it
			self.answer(ctx, t, self.member, id, host)
			self.await(ctx, t, "Cleo's laptop hears that a member's word is not enough", func(ctx context.Context) error {
				if err := self.laptop.gate.Inbox().Poll(ctx); err != nil {
					return err
				}
				result, err := core.PublishTls(ctx, row.settings)
				if result != nil {
					t.Fatalf("a member's word opened %s: %+v, %v", host, result, err)
				}
				if sidecar.SpendRefusalCodeOf(err) != sidecar.SpendRefusalQuorum {
					return fmt.Errorf("the publish answers %w", err)
				}
				return nil
			})
			self.requireUnpublished(ctx, t, "on a member's word", host)
			if again := self.ask(ctx, t, row.settings); again != id {
				t.Fatalf("%s: a member's word filed another request, %s beside %s", host, again, id)
			}
			self.approve(ctx, t, self.admin, id, host)
		} else {
			answered := func() {}
			if host == "cafe" {
				// Cleo's yes is in the Team's record, and her phone hears nothing of it
				answered = self.world.disturb(t, mergeLostPushOf(self.member.device))
			}
			self.approve(ctx, t, self.member, id, host)
			answered()
		}
		requireUserDecidedOnce(ctx, t, self.record, self.recordId, id, map[bool]int{false: 1, true: 2}[row.admin])
		if host == "till" && self.world.qualification.falls() {
			// the publish the approval lets through is in the network's log, and the laptop, which hears nothing of it, asks
			// Cleo to publish again: once the laptop has read the log, that finds the grant there and uses no second approval
			published := self.world.qualification.put(t, self.world.World, userLostConfigDelta())
			if result, err := self.laptop.publishTls(ctx, row.settings); !errors.Is(err, sidecar.ErrSidecarActPending) {
				t.Fatalf("a publish that had no answer: %+v, %v", result, err)
			}
			published()
			if err := self.laptop.device.Follower().Client().CatchUp(ctx); err != nil {
				t.Fatalf("the laptop reads the network's log: %v", err)
			}
		}
		result, err := self.laptop.publishTls(ctx, row.settings)
		if err != nil || len(result.GrantId) == 0 {
			t.Fatalf("publish %s once approved: %+v, %v", host, result, err)
		}
		sites[host] = self.laptop.serve(ctx, t, row.settings, result, service)
	}
	return sites["cafe"], sites["wiki"]
}

// Dana's desktop shows the whole request. The release before the sign-in fields shows it too where it sets neither,
// and otherwise refuses it whole and can answer nothing.
func (self *merge8Desk) requireShown(ctx context.Context, t testing.TB, id sidecar.Id, host string, fields map[string]string, version uint32) {
	t.Helper()
	item := self.shown(ctx, t, self.admin, id)
	if item.Render == nil || item.Render.Version != version || !item.Render.Whole() {
		t.Fatalf("the request to publish %s reads %+v", host, item)
	}
	shown := map[string]string{}
	for _, field := range item.Render.Fields {
		shown[field.Name] = field.Value
	}
	for name, value := range fields {
		if shown[name] != value {
			t.Errorf("the request to publish %s shows %s as %q, want %q", host, name, shown[name], value)
		}
	}
	items, err := self.older.Pending(ctx)
	index := slices.IndexFunc(items, func(older *sidecar.SidecarRequestItem) bool {
		return older.LogId == item.LogId && older.EntryId == item.EntryId
	})
	if err != nil || index < 0 {
		t.Fatalf("an older release does not list the request to publish %s: %v", host, err)
	}
	older := items[index]
	if version < merge8SignInVersion {
		if older.Refused != "" || older.Render == nil || !slices.Contains(older.Decisions, sidecar.SidecarDecisionApprove) {
			t.Errorf("an older release refuses a request that sets no field it lacks: %+v", older)
		}
		return
	}
	if older.Refused == "" || older.Render != nil || len(older.Decisions) != 0 {
		t.Errorf("an older release shows part of the request to publish %s: %+v", host, older)
	}
	if err := self.older.Decide(ctx, id, &sidecar.SidecarRequestDecision{Decision: sidecar.SidecarDecisionApprove}, sidecar.SidecarActConfirmed, nil); !errors.Is(err, sidecar.ErrSidecarApprovalUnknown) {
		t.Errorf("an older release answers the request to publish %s: %v", host, err)
	}
}

// Everything the network's rules hold in the clear, and the private head beside it, as device verified them last.
func merge8Config(ctx context.Context, t testing.TB, device *sidecart3.T3Device) ([]byte, *sidecar.ConfigHead) {
	t.Helper()
	follower := device.Follower()
	if err := follower.Client().CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	state := follower.VerifiedState()
	rows, err := proto.Marshal(state.Rows())
	if err != nil {
		t.Fatal(err)
	}
	base, err := proto.Marshal(state.Base())
	if err != nil {
		t.Fatal(err)
	}
	if state.Base() == nil {
		// nobody saved the network's config yet
		return rows, &sidecar.ConfigHead{}
	}
	head, err := follower.Heads().ReadConfigHead(ctx, state.Base().GetConfigVersion(), state.Base().GetConfigHeadSha256())
	if err != nil {
		t.Fatal(err)
	}
	return append(rows, base...), head
}

// Step 2 on a network with a policy document: the pages and the invitations are Dana's to say, at a terminal, and
// they stay between the Team's devices.
func (self *merge8Desk) rules(ctx context.Context, t testing.TB, cafe, wiki *mergeTlsSite) {
	t.Helper()
	const guest, question = "guest-canary-91c4@outside.example", "Write these to the network's config?"
	self.world.closing.Plant(self.world.T3().Net().Capture(), "an invited person's address", guest)
	terminal := newUserReviewTerminal(t, ctx, userReviewRuntimeDirectory(t), "dana", self.dana.device.Sidecar())
	terminal.serve(t, sidecar.DaemonTlsMethods())
	table := func(host string, routes ...string) []string {
		args := []string{"bridge", "public-tls", "--rules", host}
		for _, route := range routes {
			args = append(args, "--route="+route)
		}
		return args
	}
	guests := append(table(cafe.host), "--invite="+guest)
	version := func() uint64 {
		t.Helper()
		// Dana's desktop lets go of what stands before its last base but one, and each write below makes one
		if err := self.world.closing.hearLog(ctx, self.dana.device.Follower().Client()); err != nil {
			t.Fatal(err)
		}
		return self.dana.device.Follower().VerifiedState().Base().GetConfigVersion()
	}
	before := version()
	for _, args := range [][]string{table(wiki.host, "/api=public"), guests} {
		// a script has no terminal to ask on, and a person may still say no
		command := terminal.terminal.command(ctx, terminal.terminal.executable, args...)
		if output, err := runUserCliWithoutTty(command); err == nil || !strings.Contains(string(output), "this needs a terminal") {
			t.Errorf("ur %s with nobody there: %v\n%s", strings.Join(args, " "), err, output)
		}
		command = terminal.terminal.command(ctx, terminal.terminal.executable, args...)
		if output, err := answerUserCliPrompt(t, command, question, "[y/N] ", "n", nil); err == nil {
			t.Errorf("ur %s wrote the rules against a no:\n%s", strings.Join(args, " "), output)
		}
	}
	core, networkId := self.dana.device.Sidecar(), sidecar.Id(self.dana.network.NetworkId)
	open := []sidecar.TlsSignInRoute{{Prefix: "/api", Mode: "public"}}
	for _, origin := range []sidecar.SidecarActOrigin{sidecar.SidecarActUnconfirmed, sidecar.SidecarActMcp, sidecar.SidecarActHook} {
		if _, err := core.SetTlsRoutes(ctx, networkId, wiki.name(), open, origin); !errors.Is(err, sidecar.ErrSidecarActMode) {
			t.Errorf("a call of origin %v writes routes: %v", origin, err)
		}
		if _, err := core.SetTlsInvites(ctx, networkId, cafe.name(), []string{guest}, origin); !errors.Is(err, sidecar.ErrSidecarActMode) {
			t.Errorf("a call of origin %v writes invitations: %v", origin, err)
		}
	}
	// Cleo may publish, and still not say what is open
	if result, err := self.laptop.device.Sidecar().SetTlsRoutes(ctx, networkId, wiki.name(), open, sidecar.SidecarActConfirmed); err != nil || result.Rules != sidecar.TlsSignInRulesNotConfigWriter {
		t.Errorf("a member writes the Team's routes: %+v, %v", result, err)
	}
	if after := version(); after != before {
		t.Errorf("a write nobody confirmed made version %d of the config from %d", after, before)
	}

	for _, row := range []struct {
		args []string
		// whether ur says the site was let in with every page closed
		closed bool
	}{
		{args: table(wiki.host, "/=required", "/docs=optional", "/api=public")},
		{args: table(cafe.host, "/api=public"), closed: true},
		{args: guests},
	} {
		self.world.hears(ctx, t, self.dana.device.Follower().Client())
		output, rules := "", "saved in the network's config"
		if row.closed {
			self.world.qualification.savesOnce(ctx, t, self.world.World, self.dana.device, func(again bool) error {
				if again {
					rules = "the network's config holds them already"
				}
				printed, err := answerUserCliPrompt(t, terminal.terminal.command(ctx, terminal.terminal.executable, row.args...), question, "[y/N] ", "y", nil)
				output = string(printed)
				return err
			})
		} else {
			output = terminal.confirm(t, ctx, question, "y", row.args...)
		}
		version()
		self.world.closing.Screens().Showed("Dana's terminal", "the rules", output)
		if !strings.Contains(output, rules) || strings.Contains(output, "carries no open routes") != row.closed {
			t.Errorf("ur %s: %s", strings.Join(row.args, " "), output)
		}
	}
	self.world.closing.Screens().Says("Dana's terminal", "the rules", "saved in the network's config")
	if version() == before {
		t.Fatal("the confirmed rules made no version of the config")
	}
	projection, head := merge8Config(ctx, t, self.dana.device)
	document := string(head.File(sidecar.ConfigHeadPolicyPath))
	if !strings.Contains(document, guest) || !strings.Contains(document, "/docs") || head.HasFile(sidecar.ConfigHeadTlsPath) {
		t.Errorf("the rules are not in the network's policy document alone:\n%s", document)
	}
	if strings.Contains(string(projection), guest) || strings.Contains(string(projection), "outside.example") {
		t.Error("the rules the network's servers read name an invited person")
	}

	// the laptop that serves the sites compiled them for itself
	cafe.follow(ctx, t)
	state, err := self.laptop.device.Sidecar().TlsSignInState()
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		site    *mergeTlsSite
		routes  []sidecar.TlsSignInRoute
		invites []string
	}{
		{site: wiki, routes: []sidecar.TlsSignInRoute{{Prefix: "/", Mode: "required"}, {Prefix: "/api", Mode: "public"}, {Prefix: "/docs", Mode: "optional"}}},
		{site: cafe, routes: []sidecar.TlsSignInRoute{{Prefix: "/", Mode: "required"}, {Prefix: "/api", Mode: "public"}}, invites: []string{guest}},
	} {
		index := slices.IndexFunc(state.Endpoints, func(endpoint *sidecar.TlsSignInEndpoint) bool { return endpoint.Name == row.site.name() })
		if index < 0 || !slices.Equal(state.Endpoints[index].Routes, row.routes) || !slices.Equal(state.Endpoints[index].Invites, row.invites) {
			held := []sidecar.TlsSignInEndpoint{}
			for _, endpoint := range state.Endpoints {
				held = append(held, *endpoint)
			}
			t.Errorf("the laptop's rules for %s: %+v", row.site.host, held)
		}
	}
	if state.MayEditRules {
		t.Error("a member's laptop offers to edit the Team's rules")
	}
}

// Step 3: a page is open where the table opens it and an admin let the site open pages, and under no other spelling.
func (self *merge8Desk) routes(ctx context.Context, t testing.TB, cafe, wiki *mergeTlsSite) {
	t.Helper()
	anyone := self.world.browser(t, "", "203.0.113.80")
	for _, row := range []struct {
		site   *mergeTlsSite
		open   bool
		routes []string
	}{
		{site: cafe, routes: []string{"/", "/api", "/api/x"}},
		{site: wiki, open: true, routes: []string{"/api", "/api/", "/api/x", "/api/x?page=2", "/docs/start"}},
		{site: wiki, routes: []string{
			"/", "/apix", "/ap", "/API/x", "/docsx", "/api%2Fx", "/api%2fx", "/api%5Cx", "//api/x", "/api//x", "/api/./x", "/api/../api/x", "/api/x/..", "/api/%2e%2e/x", "/docs/../api/x",
		}},
	} {
		for _, path := range row.routes {
			answer := anyone.visit(ctx, t, row.site.origin+path)
			if row.open {
				if answer.StatusCode != http.StatusOK {
					t.Errorf("%s of %s is open and answers %d", path, row.site.host, answer.StatusCode)
				}
				if request := row.site.service.only(t, "on "+path); request.uri != path || request.bearer != "" {
					t.Errorf("%s of %s reaches the service as %s", path, row.site.host, request.uri)
				}
				continue
			}
			self.world.login(t, answer, row.site.origin)
			if answer := anyone.fetch(ctx, t, row.site.origin+path); answer.StatusCode != http.StatusUnauthorized {
				t.Errorf("%s of %s answers a script %d", path, row.site.host, answer.StatusCode)
			}
			row.site.service.requireNone(t, "on "+path)
		}
	}
}

// Step 2 on a network with no policy document: the block stands in a file of its own, which one confirmation writes.
func merge8Standalone(ctx context.Context, t testing.TB, world *mergeTlsWorld) {
	t.Helper()
	const guest = "guest-canary-5e02@outside.example"
	world.T3().Net().Capture().Forbid("an invited person's address", []byte(guest))
	network, err := world.AddNetwork(ctx, "sam-plain", 1, world.configure)
	if err != nil {
		t.Fatal(err)
	}
	device := network.Owner()
	_, head := merge8Config(ctx, t, device)
	if head.HasFile(sidecar.ConfigHeadPolicyPath) || head.HasFile(sidecar.ConfigHeadTlsPath) {
		t.Fatal("Sam's network starts with a policy document, so the case proves nothing")
	}
	const name = "tls/443/blog"
	routes := []sidecar.TlsSignInRoute{{Prefix: "/", Mode: "required"}, {Prefix: "/feed", Mode: "public"}}
	core, networkId := device.Sidecar(), sidecar.Id(network.NetworkId)
	write := func(origin sidecar.SidecarActOrigin) []error {
		t.Helper()
		errs := []error{}
		for _, set := range []func(ctx context.Context) (*sidecar.TlsSignInRulesResult, error){
			func(ctx context.Context) (*sidecar.TlsSignInRulesResult, error) {
				return core.SetTlsRoutes(ctx, networkId, name, routes, origin)
			},
			func(ctx context.Context) (*sidecar.TlsSignInRulesResult, error) {
				return core.SetTlsInvites(ctx, networkId, name, []string{guest}, origin)
			},
		} {
			_, err := saveWorldBase(ctx, world.settings.RateLimitWaitTimeout, func(ctx context.Context) (*bridge.AuthPin, error) {
				result, err := set(ctx)
				if err == nil && result.Rules != sidecar.TlsSignInRulesSaved {
					err = fmt.Errorf("the rules are %s", result.Rules)
				}
				return nil, err
			})
			errs = append(errs, err)
		}
		return errs
	}
	world.hears(ctx, t, device.Follower().Client())
	for _, err := range write(sidecar.SidecarActUnconfirmed) {
		if !errors.Is(err, sidecar.ErrSidecarActMode) {
			t.Errorf("a write nobody confirmed: %v", err)
		}
	}
	if _, head := merge8Config(ctx, t, device); head.HasFile(sidecar.ConfigHeadTlsPath) {
		t.Error("a write nobody confirmed left a file")
	}
	if err := errors.Join(write(sidecar.SidecarActConfirmed)...); err != nil {
		t.Fatalf("Sam's confirmed rules: %v", err)
	}
	projection, head := merge8Config(ctx, t, device)
	record := string(head.File(sidecar.ConfigHeadTlsPath))
	if !strings.Contains(record, guest) || !strings.Contains(record, "/feed") || head.HasFile(sidecar.ConfigHeadPolicyPath) {
		t.Errorf("the rules are not in a file of their own:\n%s", record)
	}
	if strings.Contains(string(projection), guest) || strings.Contains(string(projection), "outside.example") {
		t.Error("the rules the network's servers read name an invited person")
	}
	// his rules are the config's, and no statement of his network's log carries them
	world.keepsRecord("Sam's network", device.Follower().Client(), map[sidecar.Id]string{device.Sidecar().Identity().SidecarId: "Sam's desktop"}).
		HoldsNothing("Sam sets the rules of a name he has not published, on the one desktop he has")
	local := device.Follower().AclLocal().TlsEndpointRules(name)
	if !slices.Equal(sidecar.TlsSignInRoutesOf(local.Routes), routes) || !slices.Equal(local.Invites, []string{guest}) {
		t.Errorf("Sam's desktop reads the rules %+v", local)
	}
}
